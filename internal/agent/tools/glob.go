package tools

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"html/template"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/filepathext"
	"github.com/tigerAgent/tigerAgent/internal/fsext"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

const GlobToolName = "glob"

//go:embed glob.md.tpl
var globDescriptionTmpl []byte

var globDescriptionTpl = template.Must(
	template.New("globDescription").
		Parse(string(globDescriptionTmpl)),
)

type globDescriptionData struct {
	MaxResults  int
	SkippedDirs string
}

func globDescription(maxResults int) string {
	return renderTemplate(globDescriptionTpl, globDescriptionData{
		MaxResults:  maxResults,
		SkippedDirs: strings.Join(fsext.CommonIgnoredDirNames(), ", "),
	})
}

type GlobParams struct {
	Pattern string `json:"pattern" description:"The glob pattern to match files against"`
	Path    string `json:"path,omitempty" description:"The directory to search in. Defaults to the current working directory."`
	Sort    string `json:"sort,omitempty" description:"Result order: path (shortest paths first, default) or mtime (newest first)."`
}

type GlobResponseMetadata struct {
	NumberOfFiles int    `json:"number_of_files"`
	Truncated     bool   `json:"truncated"`
	Engine        string `json:"engine,omitempty"`
	Sort          string `json:"sort,omitempty"`
}

func NewGlobTool(workingDir string, cfg config.ToolGlob) fantasy.AgentTool {
	limit := cfg.GetMaxResults()
	return fantasy.NewAgentTool(
		GlobToolName,
		globDescription(limit),
		func(ctx context.Context, params GlobParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Pattern == "" {
				return fantasy.NewTextErrorResponse("pattern is required"), nil
			}

			sortBy, err := normalizeGlobSort(params.Sort)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}

			searchPath := cmp.Or(params.Path, workingDir)

			searchCtx, cancel := context.WithTimeout(ctx, cfg.GetTimeout())
			defer cancel()

			pool := max(limit*5, limit)

			files, capped, engine, err := globFilesWithEngine(searchCtx, params.Pattern, searchPath, pool)
			if err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("error finding files: %v", err)), nil
			}
			files = sortGlobFiles(files, sortBy, limit)
			truncated := capped || (limit > 0 && len(files) >= limit)

			var output string
			if len(files) == 0 {
				output = fmt.Sprintf("No files found (engine: %s)", engine)
			} else {
				normalizeFilePaths(files)
				var b strings.Builder
				fmt.Fprintf(&b, "Found %d files (engine: %s; sort: %s; max %d)\n", len(files), engine, sortBy, limit)
				b.WriteString(strings.Join(files, "\n"))
				if truncated {
					b.WriteString("\n\n(Results are capped — this is NOT an exhaustive list. Narrow the path or pattern, or raise tools.glob.max_results.)")
				}
				output = b.String()
			}

			return fantasy.WithResponseMetadata(
				fantasy.NewTextResponse(output),
				GlobResponseMetadata{
					NumberOfFiles: len(files),
					Truncated:     truncated,
					Engine:        engine,
					Sort:          sortBy,
				},
			), nil
		},
	)
}

func globFiles(ctx context.Context, pattern, searchPath string, limit int) ([]string, bool, error) {
	files, truncated, _, err := globFilesWithEngine(ctx, pattern, searchPath, limit)
	return files, truncated, err
}

func globFilesWithEngine(ctx context.Context, pattern, searchPath string, limit int) ([]string, bool, string, error) {
	prefix, rest := filepathext.SplitGlobPrefix(pattern)
	walkRoot := searchPath
	walkPattern := pattern
	if prefix != "" {
		walkRoot = filepath.Join(searchPath, prefix)
		walkPattern = rest
	}

	cmdRg := getRgCmd(ctx, walkPattern)
	if cmdRg != nil {
		cmdRg.Dir = walkRoot
		matches, err := runRipgrep(cmdRg, walkRoot, limit)
		if err == nil {
			return matches, len(matches) >= limit && limit > 0, globEngineRipgrep, nil
		}
		slog.Warn("Ripgrep execution failed, falling back to doublestar", "error", err)
	}

	files, truncated, err := fsext.GlobGitignoreAwareCtx(ctx, walkPattern, walkRoot, limit)
	return files, truncated, globEngineDoublestar, err
}

const (
	globSortPath  = "path"
	globSortMTime = "mtime"

	globEngineRipgrep    = "rg"
	globEngineDoublestar = "doublestar"
)

func normalizeGlobSort(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", globSortPath:
		return globSortPath, nil
	case globSortMTime:
		return globSortMTime, nil
	default:
		return "", fmt.Errorf("invalid sort %q: use %q or %q", raw, globSortPath, globSortMTime)
	}
}

func sortGlobFiles(files []string, sortBy string, limit int) []string {
	if sortBy != globSortMTime {
		sort.SliceStable(files, func(i, j int) bool {
			if len(files[i]) != len(files[j]) {
				return len(files[i]) < len(files[j])
			}
			return files[i] < files[j]
		})
		if limit > 0 && len(files) > limit {
			files = files[:limit]
		}
		return files
	}

	type entry struct {
		path    string
		modTime time.Time
	}
	entries := make([]entry, 0, len(files))
	for _, file := range files {
		fi, err := os.Stat(file)
		if err != nil {
			continue
		}
		entries = append(entries, entry{path: file, modTime: fi.ModTime()})
	}

	sort.SliceStable(entries, func(i, j int) bool {
		if !entries[i].modTime.Equal(entries[j].modTime) {
			return entries[i].modTime.After(entries[j].modTime)
		}
		return entries[i].path < entries[j].path
	})

	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.path)
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func runRipgrep(cmd *exec.Cmd, searchRoot string, limit int) ([]string, error) {
	candidatePool := max(limit*20, 1000)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("ripgrep: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("ripgrep: %w", err)
	}

	var matches []string
	reader := bufio.NewReader(stdout)
	for {
		path, err := reader.ReadString(0)
		if len(path) > 0 {
			path = strings.TrimRight(path, "\x00")
			if path != "" {
				absPath := filepathext.SmartJoin(searchRoot, path)
				if !fsext.SkipHidden(absPath) {
					matches = append(matches, absPath)
				}
			}
		}
		if err != nil {
			break
		}
		if len(matches) >= candidatePool {
			break
		}
	}

	_ = stdout.Close()
	waitErr := cmd.Wait()
	if waitErr != nil && len(matches) == 0 {
		if ee, ok := waitErr.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("ripgrep: %w\n%s", waitErr, stderr.String())
	}

	sort.SliceStable(matches, func(i, j int) bool {
		return len(matches[i]) < len(matches[j])
	})

	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, nil
}

func normalizeFilePaths(paths []string) {
	for i, p := range paths {
		paths[i] = filepath.ToSlash(p)
	}
}
