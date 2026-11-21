package prompt

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"
	"time"

	"github.com/admAgent/admAgent/internal/config"
	"github.com/admAgent/admAgent/internal/filepathext"
	"github.com/admAgent/admAgent/internal/fsext"
	"github.com/admAgent/admAgent/internal/home"
	"github.com/admAgent/admAgent/internal/shell"
	"github.com/admAgent/admAgent/internal/skills"
)

// Prompt represents a template-based prompt generator.
type Prompt struct {
	name       string
	template   string
	now        func() time.Time
	platform   string
	workingDir string
}

type PromptDat struct {
	Provider           string
	Model              string
	Config             config.Config
	WorkingDir         string
	IsGitRepo          bool
	LSPEnabled         bool
	Platform           string
	Date               string
	GitStatus          string
	ContextFiles       []ContextFile
	GlobalContextFiles []ContextFile
	AvailSkillXML      string
	FileTree           string
}

type ContextFile struct {
	Path    string
	Content string
}

type Option func(*Prompt)

func WithTimeFunc(fn func() time.Time) Option {
	return func(p *Prompt) {
		p.now = fn
	}
}

func WithPlatform(platform string) Option {
	return func(p *Prompt) {
		p.platform = platform
	}
}

func WithWorkingDir(workingDir string) Option {
	return func(p *Prompt) {
		p.workingDir = workingDir
	}
}

func NewPrompt(name, promptTemplate string, opts ...Option) (*Prompt, error) {
	p := &Prompt{
		name:     name,
		template: promptTemplate,
		now:      time.Now,
	}
	for _, opt := range opts {
		opt(p)
	}
	return p, nil
}

func (p *Prompt) Build(ctx context.Context, provider, model string, store *config.ConfigStore) (string, error) {
	t, err := template.New(p.name).Parse(p.template)
	if err != nil {
		return "", fmt.Errorf("parsing template: %w", err)
	}
	var sb strings.Builder
	d, err := p.promptData(ctx, provider, model, store)
	if err != nil {
		return "", err
	}
	if err := t.Execute(&sb, d); err != nil {
		return "", fmt.Errorf("executing template: %w", err)
	}

	return sb.String(), nil
}

func processFile(filePath string) *ContextFile {
	content, err := os.ReadFile(filePath)
	if err != nil {
		return nil
	}
	return &ContextFile{
		Path:    filePath,
		Content: string(content),
	}
}

func processContextPath(p string, store *config.ConfigStore) []ContextFile {
	var contexts []ContextFile
	fullPath := filepathext.SmartJoin(store.WorkingDir(), p)
	info, err := os.Stat(fullPath)
	if err != nil {
		return contexts
	}
	if info.IsDir() {
		filepath.WalkDir(fullPath, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				if result := processFile(path); result != nil {
					contexts = append(contexts, *result)
				}
			}
			return nil
		})
	} else {
		result := processFile(fullPath)
		if result != nil {
			contexts = append(contexts, *result)
		}
	}
	return contexts
}

// expandPath expands ~ and environment variables in file paths
func expandPath(path string, store *config.ConfigStore) string {
	path = home.Long(path)
	// Handle environment variable expansion using the same pattern as config
	if strings.HasPrefix(path, "$") {
		if expanded, err := store.Resolver().ResolveValue(path); err == nil {
			path = expanded
		}
	}

	return path
}

// loadContextFiles loads and deduplicates context files from a list of paths.
func loadContextFiles(paths []string, store *config.ConfigStore) map[string][]ContextFile {
	files := map[string][]ContextFile{}
	for _, pth := range paths {
		expanded := expandPath(pth, store)
		pathKey := strings.ToLower(expanded)
		if _, ok := files[pathKey]; ok {
			continue
		}
		files[pathKey] = processContextPath(expanded, store)
	}
	return files
}

func (p *Prompt) promptData(ctx context.Context, provider, model string, store *config.ConfigStore) (PromptDat, error) {
	workingDir := cmp.Or(p.workingDir, store.WorkingDir())
	platform := cmp.Or(p.platform, runtime.GOOS)

	cfg := store.Config()
	contextFiles := loadContextFiles(cfg.Options.ContextPaths, store)
	globalContextFiles := loadContextFiles(cfg.Options.GlobalContextPaths, store)

	// Discover and load skills metadata.
	var availSkillXML string

	// Start with builtin skills.
	allSkills := skills.DiscoverBuiltin()
	builtinNames := make(map[string]bool, len(allSkills))
	for _, s := range allSkills {
		builtinNames[s.Name] = true
	}

	// Discover user skills from configured paths.
	if len(cfg.Options.SkillsPaths) > 0 {
		expandedPaths := make([]string, 0, len(cfg.Options.SkillsPaths))
		for _, pth := range cfg.Options.SkillsPaths {
			expandedPaths = append(expandedPaths, expandPath(pth, store))
		}
		for _, userSkill := range skills.Discover(expandedPaths) {
			if builtinNames[userSkill.Name] {
				slog.Warn("User skill overrides builtin skill", "name", userSkill.Name)
			}
			allSkills = append(allSkills, userSkill)
		}
	}

	// Deduplicate: user skills override builtins with the same name.
	allSkills = skills.Deduplicate(allSkills)

	// Filter out disabled skills.
	allSkills = skills.Filter(allSkills, cfg.Options.DisabledSkills)

	if len(allSkills) > 0 {
		availSkillXML = skills.ToPromptXML(allSkills)
	}

	isGit := isGitRepo(ctx, workingDir)
	data := PromptDat{
		Provider:      provider,
		Model:         model,
		Config:        *cfg,
		WorkingDir:    filepath.ToSlash(workingDir),
		IsGitRepo:     isGit,
		LSPEnabled:    cfg.LSPToolsEnabled(),
		Platform:      platform,
		// ISO-8601: the old "1/2/2006" layout renders day and month in an
		// order the model has to guess, which shows up in wrong date math.
		Date:          p.now().Format("2006-01-02"),
		AvailSkillXML: availSkillXML,
	}

	// Build a depth-limited snapshot of the project's file tree so the model
	// knows the real layout and stops guessing non-existent paths. It is
	// intentionally bounded (depth + file count) to stay cheap on small local
	// models with limited context windows: this text rides along in EVERY
	// request, so a deep tree on a big repository grows the fixed prefix
	// linearly. Depth defaults to 2 (see options.project_tree_depth) because
	// ls / glob / grep cover anything deeper. Failures are non-fatal: the
	// prompt simply omits the tree.
	if tree, terr := fsext.BuildProjectTree(workingDir, projectTreeDepth(cfg.Options), projectTreeMaxFiles); terr == nil {
		data.FileTree = tree
	} else {
		slog.Debug("Failed to build project tree for system prompt", "error", terr)
	}

	if isGit {
		var err error
		data.GitStatus, err = getGitStatus(ctx, workingDir)
		if err != nil {
			return PromptDat{}, err
		}
	}

	for _, files := range contextFiles {
		data.ContextFiles = append(data.ContextFiles, files...)
	}
	for _, files := range globalContextFiles {
		data.GlobalContextFiles = append(data.GlobalContextFiles, files...)
	}
	return data, nil
}

// isGitRepo reports whether dir is inside a git working tree. It asks git
// instead of stat-ing .git so a workspace opened on a subdirectory of a
// repository (or a linked worktree) is still detected; the old os.Stat probe
// answered "no" there, which silently dropped the whole <env> git snapshot.
func isGitRepo(ctx context.Context, dir string) bool {
	sh := shell.NewShell(&shell.Options{
		WorkingDir: dir,
	})
	out, _, err := sh.Exec(ctx, "git rev-parse --is-inside-work-tree 2>/dev/null")
	return err == nil && strings.TrimSpace(out) == "true"
}

// projectTreeMaxFiles bounds how many entries the <project_structure> snapshot
// may list. The walk stops early at this count and the prompt says so, which
// keeps the injected text bounded even on a repository that never stops
// growing.
const projectTreeMaxFiles = 200

// projectTreeDepthRange is the accepted range for options.project_tree_depth.
const (
	projectTreeDepthDefault = 2
	projectTreeDepthMin     = 1
	projectTreeDepthMax     = 8
)

// projectTreeDepth resolves options.project_tree_depth for the injected
// snapshot: unset (0) keeps the shallow default and out-of-range values clamp,
// so a bad config can neither drop the tree entirely nor blow up the fixed
// per-request prefix.
func projectTreeDepth(opts *config.Options) int {
	depth := projectTreeDepthDefault
	if opts != nil && opts.ProjectTreeDepth > 0 {
		depth = opts.ProjectTreeDepth
	}
	return min(max(depth, projectTreeDepthMin), projectTreeDepthMax)
}

func getGitStatus(ctx context.Context, dir string) (string, error) {
	sh := shell.NewShell(&shell.Options{
		WorkingDir: dir,
	})
	branch, err := getGitBranch(ctx, sh)
	if err != nil {
		return "", err
	}
	status, err := getGitStatusSummary(ctx, sh)
	if err != nil {
		return "", err
	}
	commits, err := getGitRecentCommits(ctx, sh)
	if err != nil {
		return "", err
	}
	return branch + status + commits, nil
}

func getGitBranch(ctx context.Context, sh *shell.Shell) (string, error) {
	out, _, err := sh.Exec(ctx, "git branch --show-current 2>/dev/null")
	if err != nil {
		return "", nil
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return "", nil
	}
	return fmt.Sprintf("Current branch: %s\n", out), nil
}

// gitStatusMaxLines bounds the status snapshot injected into the prompt so a
// huge dirty tree cannot grow the fixed prefix without bound.
const gitStatusMaxLines = 20

func getGitStatusSummary(ctx context.Context, sh *shell.Shell) (string, error) {
	// Truncate in Go instead of piping to "head": head comes from PATH and is
	// missing on Windows installs without external coreutils, which made the
	// whole snapshot silently disappear there (the error is swallowed below).
	out, _, err := sh.Exec(ctx, "git status --short 2>/dev/null")
	if err != nil {
		return "", nil
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return "Status: clean\n", nil
	}
	return fmt.Sprintf("Status:\n%s\n", firstLines(out, gitStatusMaxLines)), nil
}

// firstLines keeps the first n lines of s and returns s unchanged when it is
// already short enough.
func firstLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[:n], "\n")
}

func getGitRecentCommits(ctx context.Context, sh *shell.Shell) (string, error) {
	out, _, err := sh.Exec(ctx, "git log --oneline -n 3 2>/dev/null")
	if err != nil || out == "" {
		return "", nil
	}
	out = strings.TrimSpace(out)
	return fmt.Sprintf("Recent commits:\n%s\n", out), nil
}

func (p *Prompt) Name() string {
	return p.name
}
