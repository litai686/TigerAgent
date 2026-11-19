package tools

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/csync"
	"github.com/tigerAgent/tigerAgent/internal/fsext"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// regexCache provides thread-safe caching of compiled regex patterns
type regexCache struct {
	*csync.Map[string, *regexp.Regexp]
}

// newRegexCache creates a new regex cache
func newRegexCache() *regexCache {
	return &regexCache{
		Map: csync.NewMap[string, *regexp.Regexp](),
	}
}

// get retrieves a compiled regex from cache or compiles and caches it
func (rc *regexCache) get(pattern string) (*regexp.Regexp, error) {
	re, ok := rc.Get(pattern)
	if ok && re != nil {
		return re, nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	rc.Set(pattern, re)
	return re, nil
}

// ResetCache clears compiled regex caches to prevent unbounded growth across sessions.
func ResetCache() {
	searchRegexCache.Reset(map[string]*regexp.Regexp{})
	globRegexCache.Reset(map[string]*regexp.Regexp{})
}

// Global regex cache instances
var (
	searchRegexCache = newRegexCache()
	globRegexCache   = newRegexCache()
	// Pre-compiled regex for glob conversion (used frequently)
	globBraceRegex = regexp.MustCompile(`\{([^}]+)\}`)
)

type GrepParams struct {
	Pattern     string `json:"pattern" description:"The regex pattern to search for in file contents"`
	Path        string `json:"path,omitempty" description:"The directory to search in. Defaults to the current working directory."`
	Include     string `json:"include,omitempty" description:"File pattern to include in the search (e.g. \"*.js\", \"*.{ts,tsx}\")"`
	LiteralText bool   `json:"literal_text,omitempty" description:"If true, the pattern will be treated as literal text with special regex characters escaped. Default is false."`

	// The parameters below exist so the model can bound a search instead of
	// re-running near-identical queries: narrowing beats re-grepping.
	FileTypes     []string `json:"file_types,omitempty" description:"Restrict to file types such as [\"go\"] or [\"ts\",\"tsx\"]. Uses ripgrep's type names; requires ripgrep on PATH."`
	ModifiedAfter string   `json:"modified_after,omitempty" description:"Only include files modified after this time: a duration (30m, 24h, 7d) or an RFC3339 timestamp."`
	Context       int      `json:"context,omitempty" description:"Lines of context shown before and after each match (0-10, default 0); larger values are clamped to 10." minimum:"0" maximum:"10"`
	MaxPerFile    int      `json:"max_per_file,omitempty" description:"Maximum matches returned per file (default 20)."`
	Sort          string   `json:"sort,omitempty" enum:"mtime,path" description:"Result order: mtime (newest first, default) or path."`
	Preview       string   `json:"preview,omitempty" enum:"lines,paths,full" description:"Output detail: lines (default), paths (only file paths, no match text) or full (no per-line truncation). Unknown values fall back to lines."`
}

type grepMatch struct {
	path     string
	modTime  time.Time
	lineNum  int
	charNum  int
	lineText string

	// hits is how many times the pattern occurs on this line. The line is
	// reported once and the count keeps the totals honest without printing
	// the same text over and over.
	hits int

	// Context lines captured around the match when requested. contextStart is
	// the file line number of contextBefore[0].
	contextBefore []string
	contextAfter  []string
	contextStart  int
}

// GrepResponseMetadata tells the caller how complete the answer is. Truncated
// used to be the only signal; Engine/Exhaustive/TimedOut make it explicit that
// a capped result list must never be read as "there is nothing else".
type GrepResponseMetadata struct {
	NumberOfMatches int    `json:"number_of_matches"`
	NumberOfFiles   int    `json:"number_of_files"`
	Truncated       bool   `json:"truncated"`
	Exhaustive      bool   `json:"exhaustive"`
	Engine          string `json:"engine,omitempty"`
	TimedOut        bool   `json:"timed_out,omitempty"`
	Sort            string `json:"sort,omitempty"`
}

const (
	GrepToolName        = "grep"
	maxGrepContentWidth = 500

	// defaultMaxMatchesPerFile bounds how many hits one noisy file can
	// contribute so it cannot consume the whole result budget.
	defaultMaxMatchesPerFile = 20
	// maxGrepContextLines bounds the requested context window.
	maxGrepContextLines = 10
	// grepContextFileSizeLimit is the largest file re-read to attach context
	// lines. Larger files keep their match lines only.
	grepContextFileSizeLimit = 4 << 20
	// grepRegexWalkMinCap bounds the legacy regex walker so an unbounded tree
	// cannot exhaust memory when ripgrep is unavailable.
	grepRegexWalkMinCap = 400
)

const (
	grepEngineRipgrep = "rg"
	grepEngineGoRegex = "go-regex"
)

const (
	grepSortMTime = "mtime"
	grepSortPath  = "path"
)

const (
	grepPreviewLines = "lines"
	grepPreviewPaths = "paths"
	grepPreviewFull  = "full"
)

var (
	errRipgrepNotFound = errors.New("ripgrep not found in $PATH")
	errRipgrepUsage    = errors.New("ripgrep rejected the arguments")
)

//go:embed grep.md.tpl
var grepDescriptionTmpl []byte

var grepDescriptionTpl = template.Must(
	template.New("grepDescription").
		Parse(string(grepDescriptionTmpl)),
)

type grepDescriptionData struct {
	MaxResults  int
	Timeout     string
	SkippedDirs string
}

func grepDescription(maxResults int, timeout time.Duration) string {
	return renderTemplate(grepDescriptionTpl, grepDescriptionData{
		MaxResults:  maxResults,
		Timeout:     timeout.String(),
		SkippedDirs: strings.Join(fsext.CommonIgnoredDirNames(), ", "),
	})
}

// grepOptions carries everything the search backends need. The zero value is
// valid: maxPerFile and sortBy are filled in by normalized().
type grepOptions struct {
	include       string
	fileTypes     []string
	modifiedAfter time.Time
	contextLines  int
	maxPerFile    int
	sortBy        string
}

func (o grepOptions) normalized() grepOptions {
	if o.maxPerFile <= 0 {
		o.maxPerFile = defaultMaxMatchesPerFile
	}
	if o.contextLines < 0 {
		o.contextLines = 0
	}
	if o.contextLines > maxGrepContextLines {
		o.contextLines = maxGrepContextLines
	}
	switch strings.ToLower(strings.TrimSpace(o.sortBy)) {
	case grepSortPath:
		o.sortBy = grepSortPath
	default:
		o.sortBy = grepSortMTime
	}
	return o
}

// grepSearch is one search's outcome: the hits plus everything the result
// contract needs to describe their completeness.
type grepSearch struct {
	matches       []grepMatch
	engine        string
	truncated     bool
	perFileCapped bool
	timedOut      bool
	// walkCapped records that the regex walker stopped at its own hard cap,
	// so a list that looks short is never reported as complete.
	walkCapped bool
}

// escapeRegexPattern escapes special regex characters so they're treated as literal characters
func escapeRegexPattern(pattern string) string {
	specialChars := []string{"\\", ".", "+", "*", "?", "(", ")", "[", "]", "{", "}", "^", "$", "|"}
	escaped := pattern

	for _, char := range specialChars {
		escaped = strings.ReplaceAll(escaped, char, "\\"+char)
	}

	return escaped
}

func NewGrepTool(workingDir string, config config.ToolGrep) fantasy.AgentTool {
	limit := config.GetMaxResults()
	timeout := config.GetTimeout()
	return fantasy.NewAgentTool(
		GrepToolName,
		grepDescription(limit, timeout),
		func(ctx context.Context, params GrepParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Pattern == "" {
				return fantasy.NewTextErrorResponse("pattern is required"), nil
			}

			opts, err := params.grepOptions()
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			preview, previewNote := normalizeGrepPreview(params.Preview)

			searchPattern := params.Pattern
			if params.LiteralText {
				searchPattern = escapeRegexPattern(params.Pattern)
			}

			searchPath := cmp.Or(params.Path, workingDir)

			searchCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			result, err := searchFilesWithOptions(searchCtx, searchPattern, searchPath, opts, limit)
			if err != nil {
				if errors.Is(err, errRipgrepUsage) {
					return fantasy.NewTextErrorResponse(fmt.Sprintf(
						"%v (check the pattern, the include glob and file_types)", err)), nil
				}
				return fantasy.NewTextErrorResponse(fmt.Sprintf("error searching files: %v", err)), nil
			}

			if opts.contextLines > 0 {
				attachGrepContext(result.matches, opts.contextLines)
			}

			output := formatGrepOutput(result, opts, limit, preview, timeout)
			// A clamped context is reported instead of rejected: the search result
			// is still correct, and the model must know it got fewer lines than it
			// asked for. Paths preview never renders context, so skip the note there.
			if preview != grepPreviewPaths && params.Context != opts.contextLines {
				output = fmt.Sprintf("[note: context %d clamped to %d (allowed 0-%d)]\n%s",
					params.Context, opts.contextLines, maxGrepContextLines, output)
			}
			if previewNote != "" {
				output = previewNote + "\n" + output
			}

			return fantasy.WithResponseMetadata(
				fantasy.NewTextResponse(output),
				GrepResponseMetadata{
					NumberOfMatches: countGrepHits(result.matches),
					NumberOfFiles:   countGrepFiles(result.matches),
					Truncated:       result.truncated,
					Exhaustive:      !result.truncated && !result.perFileCapped && !result.timedOut && !result.walkCapped,
					Engine:          result.engine,
					TimedOut:        result.timedOut,
					Sort:            opts.sortBy,
				},
			), nil
		},
	)
}

// grepOptions validates the model-facing parameters. Range-only knobs are
// clamped by normalized() instead of rejected: a smaller context window still
// yields a correct search, while a hard error costs the model a whole step (and
// counts toward the consecutive-failure breaker). Parameters that change what
// is searched (sort, modified_after, file_types) stay hard errors; preview only
// changes presentation and clamps in normalizeGrepPreview.
func (p GrepParams) grepOptions() (grepOptions, error) {
	if p.MaxPerFile < 0 {
		return grepOptions{}, fmt.Errorf("max_per_file must not be negative")
	}
	opts := grepOptions{
		include:      p.Include,
		fileTypes:    p.FileTypes,
		contextLines: p.Context,
		maxPerFile:   p.MaxPerFile,
		sortBy:       strings.ToLower(strings.TrimSpace(p.Sort)),
	}
	if opts.sortBy == "" {
		opts.sortBy = grepSortMTime
	}
	if opts.sortBy != grepSortMTime && opts.sortBy != grepSortPath {
		return grepOptions{}, fmt.Errorf("invalid sort %q: use %q or %q", p.Sort, grepSortMTime, grepSortPath)
	}
	after, err := parseModifiedAfter(p.ModifiedAfter)
	if err != nil {
		return grepOptions{}, err
	}
	opts.modifiedAfter = after
	return opts.normalized(), nil
}

// grepPreviewAliases maps output-detail vocabulary borrowed from other grep
// tools onto the supported modes. Models trained on them emit "content" or
// "files_with_matches"; failing the whole search over a presentation flag
// wastes a step and counts toward the consecutive-failure breaker.
var grepPreviewAliases = map[string]string{
	"content":            grepPreviewLines,
	"text":               grepPreviewLines,
	"matches":            grepPreviewLines,
	"raw":                grepPreviewFull,
	"files":              grepPreviewPaths,
	"file":               grepPreviewPaths,
	"file_paths":         grepPreviewPaths,
	"files_with_matches": grepPreviewPaths,
}

// normalizeGrepPreview returns the mode to render plus a note for the model when
// the request had to be adjusted. Preview is presentation-only, so an unknown
// value clamps to lines instead of failing the search.
func normalizeGrepPreview(raw string) (preview, note string) {
	value := strings.ToLower(strings.TrimSpace(raw))
	switch value {
	case "", grepPreviewLines:
		return grepPreviewLines, ""
	case grepPreviewPaths, grepPreviewFull:
		return value, ""
	}
	preview = grepPreviewAliases[value]
	if preview == "" {
		preview = grepPreviewLines
	}
	return preview, fmt.Sprintf("[note: preview %q mapped to %q (allowed: %s, %s, %s)]",
		raw, preview, grepPreviewLines, grepPreviewPaths, grepPreviewFull)
}

// parseModifiedAfter accepts a Go duration (30m, 24h), a day/week shorthand
// (7d, 2w) or an absolute date, always returning a lower bound in local time.
func parseModifiedAfter(raw string) (time.Time, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return time.Time{}, nil
	}
	if d, err := time.ParseDuration(value); err == nil {
		return time.Now().Add(-d), nil
	}
	if n, unit, ok := splitDayDuration(value); ok {
		switch unit {
		case 'd':
			return time.Now().AddDate(0, 0, -n), nil
		case 'w':
			return time.Now().AddDate(0, 0, -7*n), nil
		}
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, value, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid modified_after %q: use a duration (30m, 24h, 7d) or an RFC3339 timestamp", raw)
}

func splitDayDuration(value string) (int, byte, bool) {
	if len(value) < 2 {
		return 0, 0, false
	}
	unit := value[len(value)-1]
	if unit != 'd' && unit != 'w' {
		return 0, 0, false
	}
	n, err := strconv.Atoi(value[:len(value)-1])
	if err != nil || n < 0 {
		return 0, 0, false
	}
	return n, unit, true
}

// searchFilesWithOptions is the single entry point both backends feed into.
// A ripgrep timeout never restarts the search on the slower regex walker: the
// partial hits are returned and flagged instead.
func searchFilesWithOptions(ctx context.Context, pattern, rootPath string, opts grepOptions, limit int) (grepSearch, error) {
	opts = opts.normalized()

	if getRg() != "" {
		matches, err := searchWithRipgrepOptions(ctx, pattern, rootPath, opts)
		if err == nil {
			return finalizeGrepMatches(matches, opts, limit, grepEngineRipgrep, false), nil
		}
		if isContextDone(ctx) {
			return finalizeGrepMatches(matches, opts, limit, grepEngineRipgrep, true), nil
		}
		if len(opts.fileTypes) > 0 && errors.Is(err, errRipgrepUsage) {
			// A bad -t value must be reported; falling back would silently
			// drop the file-type filter.
			return grepSearch{}, err
		}
	}

	if isContextDone(ctx) {
		return grepSearch{engine: grepEngineRipgrep, timedOut: true}, nil
	}

	if len(opts.fileTypes) > 0 {
		if err := validateGrepFileTypes(opts.fileTypes); err != nil {
			return grepSearch{}, err
		}
	}

	matches, walkCapped, err := searchFilesWithRegexCtx(ctx, pattern, rootPath, opts)
	if err != nil && !isContextDone(ctx) {
		return grepSearch{}, err
	}
	result := finalizeGrepMatches(matches, opts, limit, grepEngineGoRegex, isContextDone(ctx))
	result.walkCapped = walkCapped
	return result, nil
}

func isContextDone(ctx context.Context) bool {
	return ctx.Err() != nil
}

// finalizeGrepMatches applies the filters that must behave identically on both
// backends, then sorts and caps the list.
func finalizeGrepMatches(matches []grepMatch, opts grepOptions, limit int, engine string, timedOut bool) grepSearch {
	if !opts.modifiedAfter.IsZero() {
		kept := matches[:0]
		for _, m := range matches {
			if !m.modTime.Before(opts.modifiedAfter) {
				kept = append(kept, m)
			}
		}
		matches = kept
	}

	perFile := make(map[string]int, 16)
	perFileCapped := false
	kept := matches[:0]
	for _, m := range matches {
		// The cap counts occurrences, not printed lines: a line with several
		// hits must not look like a single match when the budget is checked.
		hits := matchHits(m)
		if perFile[m.path] > 0 && perFile[m.path]+hits > opts.maxPerFile {
			perFileCapped = true
			continue
		}
		perFile[m.path] += hits
		kept = append(kept, m)
	}
	matches = kept

	sortGrepMatches(matches, opts.sortBy)

	truncated := false
	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
		truncated = true
	}

	return grepSearch{
		matches:       matches,
		engine:        engine,
		truncated:     truncated,
		perFileCapped: perFileCapped,
		timedOut:      timedOut,
	}
}

func sortGrepMatches(matches []grepMatch, sortBy string) {
	if sortBy == grepSortPath {
		sort.SliceStable(matches, func(i, j int) bool {
			if matches[i].path != matches[j].path {
				return matches[i].path < matches[j].path
			}
			return matches[i].lineNum < matches[j].lineNum
		})
		return
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if !matches[i].modTime.Equal(matches[j].modTime) {
			return matches[i].modTime.After(matches[j].modTime)
		}
		if matches[i].path != matches[j].path {
			return matches[i].path < matches[j].path
		}
		return matches[i].lineNum < matches[j].lineNum
	})
}

func countGrepFiles(matches []grepMatch) int {
	seen := make(map[string]struct{}, 8)
	for _, m := range matches {
		seen[m.path] = struct{}{}
	}
	return len(seen)
}

// matchHits reports how many occurrences the entry stands for. Entries built
// without an explicit count are a single hit.
func matchHits(m grepMatch) int {
	if m.hits > 0 {
		return m.hits
	}
	return 1
}

func countGrepHits(matches []grepMatch) int {
	total := 0
	for _, m := range matches {
		total += matchHits(m)
	}
	return total
}

// grepPathSkipped reports whether path is invisible to the search. The check
// runs on the path relative to the search root, so an explicitly requested
// directory is searched even when it is hidden or named like a build output.
func grepPathSkipped(rootPath, path string) bool {
	rel, err := filepath.Rel(rootPath, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return fsext.SkipHidden(rel)
}

// dropGrepSkipped keeps both engines on the same scan policy: hits under
// hidden or build directories the tool documents as skipped are removed.
func dropGrepSkipped(matches []grepMatch, rootPath string) []grepMatch {
	if len(matches) == 0 {
		return matches
	}
	skip := make(map[string]bool, 16)
	kept := matches[:0]
	for _, m := range matches {
		skipped, ok := skip[m.path]
		if !ok {
			skipped = grepPathSkipped(rootPath, m.path)
			skip[m.path] = skipped
		}
		if !skipped {
			kept = append(kept, m)
		}
	}
	return kept
}

// searchFiles is the legacy entry point kept for the LSP fallbacks
// (lsp_helpers.go, references.go). Unlike the tool, these callers cannot
// report partial results, so a timed-out search is returned as an error.
func searchFiles(ctx context.Context, pattern, rootPath, include string, limit int) ([]grepMatch, bool, error) {
	result, err := searchFilesWithOptions(ctx, pattern, rootPath, grepOptions{include: include}.normalized(), limit)
	if err != nil {
		return nil, false, err
	}
	if result.timedOut {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result.matches, result.truncated, ctxErr
		}
		return result.matches, result.truncated, context.DeadlineExceeded
	}
	return result.matches, result.truncated, nil
}

// searchWithRipgrep keeps the historical single-pattern signature used by
// tests.
func searchWithRipgrep(ctx context.Context, pattern, path, include string) ([]grepMatch, error) {
	return searchWithRipgrepOptions(ctx, pattern, path, grepOptions{include: include}.normalized())
}

// searchFilesWithRegex keeps the historical signature used by tests.
func searchFilesWithRegex(pattern, rootPath, include string) ([]grepMatch, error) {
	matches, _, err := searchFilesWithRegexCtx(context.Background(), pattern, rootPath, grepOptions{include: include}.normalized())
	return matches, err
}

func searchWithRipgrepOptions(ctx context.Context, pattern, path string, opts grepOptions) ([]grepMatch, error) {
	cmd := getRgSearchCmd(ctx, pattern, path, opts)
	if cmd == nil {
		return nil, errRipgrepNotFound
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("ripgrep: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("ripgrep: %w", err)
	}

	matches := make([]grepMatch, 0, 64)
	statCache := make(map[string]time.Time, 16)
	reader := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			matches = append(matches, parseRipgrepMatches(line, statCache)...)
		}
		if readErr != nil {
			break
		}
		if ctx.Err() != nil {
			break
		}
	}

	matches = dropGrepSkipped(matches, path)

	waitErr := cmd.Wait()
	if waitErr == nil {
		return matches, nil
	}

	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) && exitErr.ExitCode() == 1 {
		return matches, nil // no matches
	}
	if ctx.Err() != nil {
		return matches, ctx.Err()
	}
	if errors.As(waitErr, &exitErr) && exitErr.ExitCode() == 2 {
		return matches, fmt.Errorf("%w: %s", errRipgrepUsage, strings.TrimSpace(stderr.String()))
	}
	return matches, fmt.Errorf("ripgrep: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
}

func parseRipgrepMatches(payload []byte, statCache map[string]time.Time) []grepMatch {
	var record ripgrepMatch
	if err := json.Unmarshal(payload, &record); err != nil {
		return nil
	}
	if record.Type != "match" {
		return nil
	}

	path := strings.TrimRight(record.Data.Path.Text, "\x00")
	modTime, ok := statCache[path]
	if !ok {
		fi, err := os.Stat(path)
		if err != nil {
			return nil // skip files we cannot access
		}
		modTime = fi.ModTime()
		statCache[path] = modTime
	}

	if len(record.Data.Submatches) == 0 {
		return nil
	}
	// One entry per line: a line with several hits is reported once with the
	// occurrence count, so repeated text never floods the result list.
	rawLine := record.Data.Lines.Text
	return []grepMatch{{
		path:     path,
		modTime:  modTime,
		lineNum:  record.Data.LineNumber,
		charNum:  runeColumn(rawLine, record.Data.Submatches[0].Start),
		lineText: strings.TrimSpace(rawLine),
		hits:     len(record.Data.Submatches),
	}}
}

// runeColumn converts a byte offset into a 1-based display column so columns
// stay meaningful for CJK and other multi-byte content.
func runeColumn(line string, byteOffset int) int {
	if byteOffset <= 0 {
		return 1
	}
	if byteOffset > len(line) {
		byteOffset = len(line)
	}
	return utf8.RuneCountInString(line[:byteOffset]) + 1
}

type ripgrepMatch struct {
	Type string `json:"type"`
	Data struct {
		Path struct {
			Text string `json:"text"`
		} `json:"path"`
		Lines struct {
			Text string `json:"text"`
		} `json:"lines"`
		LineNumber int `json:"line_number"`
		Submatches []struct {
			Start int `json:"start"`
		} `json:"submatches"`
	} `json:"data"`
}

func searchFilesWithRegexCtx(ctx context.Context, pattern, rootPath string, opts grepOptions) ([]grepMatch, bool, error) {
	matches := []grepMatch{}

	regex, err := searchRegexCache.get(pattern)
	if err != nil {
		return nil, false, fmt.Errorf("invalid regex pattern: %w", err)
	}

	if len(opts.fileTypes) > 0 {
		if err := validateGrepFileTypes(opts.fileTypes); err != nil {
			return nil, false, err
		}
	}

	maxPerFile := opts.maxPerFile + 1
	walkCap := max(grepRegexWalkMinCap, maxPerFile*4)
	walkCapped := false

	var includePattern *regexp.Regexp
	if opts.include != "" {
		includePattern, err = globRegexCache.get(globToRegex(opts.include))
		if err != nil {
			return nil, false, fmt.Errorf("invalid include pattern: %w", err)
		}
	}

	// Create walker with gitignore and tigerAgentignore support
	walker := fsext.NewFastGlobWalker(rootPath)

	err = filepath.Walk(rootPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // Skip errors
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if grepPathSkipped(rootPath, path) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if info.IsDir() {
			if walker.ShouldSkip(path) {
				return filepath.SkipDir
			}
			return nil
		}

		if walker.ShouldSkip(path) {
			return nil
		}

		if includePattern != nil && !includePattern.MatchString(path) {
			return nil
		}
		if !fileTypeAllowed(path, opts.fileTypes) {
			return nil
		}
		if !opts.modifiedAfter.IsZero() && info.ModTime().Before(opts.modifiedAfter) {
			return nil
		}

		fileMatches := searchFileWithRegex(path, regex, maxPerFile)
		if len(fileMatches) == 0 {
			return nil
		}
		for i := range fileMatches {
			fileMatches[i].modTime = info.ModTime()
		}
		matches = append(matches, fileMatches...)

		if len(matches) >= walkCap {
			walkCapped = true
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return matches, walkCapped, err
	}

	return matches, walkCapped, nil
}

// searchFileWithRegex returns every match in the file (up to maxPerFile) so the
// fallback reports the same hits as the ripgrep backend.
func searchFileWithRegex(filePath string, pattern *regexp.Regexp, maxPerFile int) []grepMatch {
	if pattern == nil {
		return nil
	}
	// Only search text files.
	if !isTextFile(filePath) {
		return nil
	}

	file, err := os.Open(filePath)
	if err != nil {
		return nil
	}
	defer file.Close()

	var matches []grepMatch
	reader := bufio.NewReader(file)
	lineNum := 0
	for {
		line, readErr := reader.ReadString('\n')
		if lineNum++; len(line) > 0 {
			line = strings.TrimSuffix(line, "\n")
			line = strings.TrimSuffix(line, "\r")
			if locs := pattern.FindAllStringIndex(line, -1); len(locs) > 0 {
				matches = append(matches, grepMatch{
					path:     filePath,
					lineNum:  lineNum,
					charNum:  runeColumn(line, locs[0][0]),
					lineText: strings.TrimSpace(line),
					hits:     len(locs),
				})
				if maxPerFile > 0 && len(matches) >= maxPerFile {
					return matches
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return matches
		}
	}
	return matches
}

// attachGrepContext reads each matched file once and fills the requested
// context window. Files above grepContextFileSizeLimit keep match lines only.
func attachGrepContext(matches []grepMatch, lines int) {
	if lines <= 0 || len(matches) == 0 {
		return
	}

	byPath := make(map[string][]int, 8)
	order := make([]string, 0, 8)
	for i, m := range matches {
		if _, ok := byPath[m.path]; !ok {
			order = append(order, m.path)
		}
		byPath[m.path] = append(byPath[m.path], i)
	}

	for _, path := range order {
		fi, err := os.Stat(path)
		if err != nil || fi.Size() > grepContextFileSizeLimit {
			continue
		}
		content, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		fileLines := strings.Split(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n")
		// A trailing newline must not become a phantom context line.
		if len(fileLines) > 0 && fileLines[len(fileLines)-1] == "" {
			fileLines = fileLines[:len(fileLines)-1]
		}
		for _, idx := range byPath[path] {
			m := &matches[idx]
			// The file may have been rewritten since the scan; a line number
			// past the end must not index fileLines out of range.
			if m.lineNum > len(fileLines) {
				continue
			}
			start := max(1, m.lineNum-lines)
			end := min(len(fileLines), m.lineNum+lines)
			m.contextStart = start
			for ln := start; ln < m.lineNum; ln++ {
				m.contextBefore = append(m.contextBefore, fileLines[ln-1])
			}
			for ln := m.lineNum + 1; ln <= end; ln++ {
				m.contextAfter = append(m.contextAfter, fileLines[ln-1])
			}
		}
	}
}

func formatGrepOutput(result grepSearch, opts grepOptions, limit int, preview string, timeout time.Duration) string {
	var b strings.Builder

	if len(result.matches) == 0 {
		fmt.Fprintf(&b, "No matches found (engine: %s)", result.engine)
		if result.timedOut {
			fmt.Fprintf(&b, "; the search hit the %s timeout before finishing", timeout)
		}
		return b.String()
	}

	// Matches are grouped by path by sortGrepMatches, so one pass gives both
	// the per-file counts and the display order.
	perFile := make(map[string]int, 8)
	order := make([]string, 0, 8)
	totalHits := 0
	for _, m := range result.matches {
		if _, ok := perFile[m.path]; !ok {
			order = append(order, m.path)
		}
		hits := matchHits(m)
		perFile[m.path] += hits
		totalHits += hits
	}

	fmt.Fprintf(&b, "Found %d %s in %d %s (engine: %s; sort: %s; max %d)\n",
		totalHits, pluralize(totalHits, "match", "matches"),
		len(order), pluralize(len(order), "file", "files"),
		result.engine, opts.sortBy, limit)

	if preview == grepPreviewPaths {
		for _, path := range order {
			fmt.Fprintf(&b, "%s (%d)\n", filepath.ToSlash(path), perFile[path])
		}
	} else {
		idx := 0
		for _, path := range order {
			fmt.Fprintf(&b, "\n%s (%d %s):\n",
				filepath.ToSlash(path), perFile[path], pluralize(perFile[path], "match", "matches"))
			for idx < len(result.matches) && result.matches[idx].path == path {
				writeGrepMatch(&b, result.matches[idx], preview)
				idx++
			}
		}
	}

	if result.truncated {
		fmt.Fprintf(&b, "\n(Results capped at %d — this is NOT an exhaustive list. Narrow path/include/file_types, or raise tools.grep.max_results to see more.)\n", limit)
	}
	if result.perFileCapped {
		fmt.Fprintf(&b, "(Some files show only the first %d %s.)\n", opts.maxPerFile, pluralize(opts.maxPerFile, "match", "matches"))
	}
	if result.timedOut {
		fmt.Fprintf(&b, "(Search stopped after %s with partial results — treat this list as incomplete and narrow the path or pattern.)\n", timeout)
	}
	if result.walkCapped {
		fmt.Fprintf(&b, "(The fallback regex walker stopped at its internal cap — results are incomplete. Narrow the search, or install ripgrep for complete results.)\n")
	}
	return b.String()
}

func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

func writeGrepMatch(b *strings.Builder, m grepMatch, preview string) {
	limitWidth := func(s string) string {
		if preview == grepPreviewFull {
			return s
		}
		if ansi.StringWidth(s) > maxGrepContentWidth {
			return ansi.Truncate(s, maxGrepContentWidth, "...")
		}
		return s
	}

	if len(m.contextBefore) > 0 || len(m.contextAfter) > 0 {
		fmt.Fprintf(b, "  L%d:\n", m.lineNum)
		for i, line := range m.contextBefore {
			fmt.Fprintf(b, "    %d  %s\n", m.contextStart+i, limitWidth(strings.TrimSuffix(line, "\r")))
		}
		fmt.Fprintf(b, "    %d> %s\n", m.lineNum, limitWidth(m.lineText))
		for i, line := range m.contextAfter {
			fmt.Fprintf(b, "    %d  %s\n", m.lineNum+1+i, limitWidth(strings.TrimSuffix(line, "\r")))
		}
		return
	}

	if m.charNum > 0 {
		fmt.Fprintf(b, "  L%d, col %d: %s\n", m.lineNum, m.charNum, limitWidth(m.lineText))
		return
	}
	fmt.Fprintf(b, "  L%d: %s\n", m.lineNum, limitWidth(m.lineText))
}

// grepFileTypeExtensions maps the file types we can resolve without ripgrep to
// their extensions. ripgrep handles the full catalog when it is installed.
var grepFileTypeExtensions = map[string][]string{
	"go":      {".go"},
	"ts":      {".ts", ".tsx", ".mts", ".cts"},
	"js":      {".js", ".jsx", ".mjs", ".cjs"},
	"py":      {".py", ".pyi"},
	"rust":    {".rs"},
	"java":    {".java"},
	"kotlin":  {".kt", ".kts"},
	"c":       {".c", ".h"},
	"cpp":     {".cc", ".cpp", ".cxx", ".hpp", ".hh", ".hxx"},
	"cs":      {".cs"},
	"rb":      {".rb"},
	"php":     {".php"},
	"sh":      {".sh", ".bash", ".zsh"},
	"md":      {".md", ".markdown"},
	"json":    {".json"},
	"yaml":    {".yaml", ".yml"},
	"toml":    {".toml"},
	"sql":     {".sql"},
	"html":    {".html", ".htm"},
	"css":     {".css", ".scss", ".sass", ".less"},
	"lua":     {".lua"},
	"swift":   {".swift"},
	"scala":   {".scala"},
	"dart":    {".dart"},
	"proto":   {".proto"},
	"docker":  {"Dockerfile", ".dockerfile"},
	"make":    {"Makefile", ".mk"},
	"graphql": {".graphql", ".gql"},
}

var grepFileTypeAliases = map[string]string{
	"rs": "rust", "kt": "kotlin", "yml": "yaml", "tsx": "ts", "jsx": "js",
}

func normalizeGrepFileType(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if alias, ok := grepFileTypeAliases[n]; ok {
		return alias
	}
	return n
}

func validateGrepFileTypes(types []string) error {
	var unknown []string
	for _, t := range types {
		if _, ok := grepFileTypeExtensions[normalizeGrepFileType(t)]; !ok {
			unknown = append(unknown, t)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	supported := make([]string, 0, len(grepFileTypeExtensions))
	for name := range grepFileTypeExtensions {
		supported = append(supported, name)
	}
	sort.Strings(supported)
	return fmt.Errorf("%w: unknown file_types %s (supported without ripgrep: %s)",
		errRipgrepUsage, strings.Join(unknown, ", "), strings.Join(supported, ", "))
}

func fileTypeAllowed(path string, types []string) bool {
	if len(types) == 0 {
		return true
	}
	base := filepath.Base(path)
	ext := strings.ToLower(filepath.Ext(base))
	for _, t := range types {
		for _, want := range grepFileTypeExtensions[normalizeGrepFileType(t)] {
			if strings.HasPrefix(want, ".") {
				if ext == want {
					return true
				}
				continue
			}
			if base == want {
				return true
			}
		}
	}
	return false
}

// isTextFile checks if a file is a text file by examining its MIME type.
func isTextFile(filePath string) bool {
	file, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer file.Close()

	// Read first 512 bytes for MIME type detection.
	buffer := make([]byte, 512)
	n, err := file.Read(buffer)
	if err != nil && err != io.EOF {
		return false
	}

	// Detect content type.
	contentType := http.DetectContentType(buffer[:n])

	// Check if it's a text MIME type.
	return strings.HasPrefix(contentType, "text/") ||
		contentType == "application/json" ||
		contentType == "application/xml" ||
		contentType == "application/javascript" ||
		contentType == "application/x-sh"
}

func globToRegex(glob string) string {
	regexPattern := strings.ReplaceAll(glob, ".", "\\.")
	regexPattern = strings.ReplaceAll(regexPattern, "*", ".*")
	regexPattern = strings.ReplaceAll(regexPattern, "?", ".")

	// Use pre-compiled regex instead of compiling each time
	regexPattern = globBraceRegex.ReplaceAllStringFunc(regexPattern, func(match string) string {
		inner := match[1 : len(match)-1]
		return "(" + strings.ReplaceAll(inner, ",", "|") + ")"
	})

	return regexPattern
}
