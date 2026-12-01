package prompt

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"text/template"
	"time"
	"unicode/utf8"

	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/filepathext"
	"github.com/tigerAgent/tigerAgent/internal/fsext"
	"github.com/tigerAgent/tigerAgent/internal/home"
	"github.com/tigerAgent/tigerAgent/internal/shell"
	"github.com/tigerAgent/tigerAgent/internal/skills"
)

// Prompt represents a template-based prompt generator.
type Prompt struct {
	name       string
	template   string
	now        func() time.Time
	platform   string
	workingDir string

	// skillSnapshot, when skillSnapshotSet is true, replaces the prompt's own
	// skills discovery. The coordinator already discovered skills for the
	// workspace, so re-walking the skill directories on every prompt build
	// only duplicated that work.
	skillSnapshot    []*skills.Skill
	skillSnapshotSet bool
}

type PromptDat struct {
	Provider           string
	Model              string
	Config             config.Config
	WorkingDir         string
	IsGitRepo          bool
	Platform           string
	Date               string
	GitStatus          string
	ContextFiles       []ContextFile
	GlobalContextFiles []ContextFile
	AvailSkillXML      string
	FileTree           string
}

// ---------------------------------------------------------------------------
// Git snapshot cache
//
// The snapshot costs one shell subprocess for the status/branch and one for
// the recent commits; spawning git is ~20ms per call on Windows. The same
// working directory is rendered for every agent built from one coordinator
// (coder prompt + task sub-agent prompt), so a short TTL cache removes the
// duplicate spawns without letting the injected state drift noticeably.
// ---------------------------------------------------------------------------

type gitSnapshotEntry struct {
	at    time.Time
	text  string
	isGit bool
}

var (
	gitSnapshotMu    sync.Mutex
	gitSnapshotCache = map[string]gitSnapshotEntry{}
)

const gitSnapshotTTL = 10 * time.Second

// gitStatusMaxLines bounds the status snapshot injected into the prompt so a
// huge dirty tree cannot grow the fixed prefix without bound.
const gitStatusMaxLines = 20

// getGitSnapshot returns the <env> git block for dir and whether dir is inside
// a git working tree. Results are cached per directory for gitSnapshotTTL.
func getGitSnapshot(ctx context.Context, dir string) (string, bool) {
	gitSnapshotMu.Lock()
	if entry, ok := gitSnapshotCache[dir]; ok && time.Since(entry.at) < gitSnapshotTTL {
		gitSnapshotMu.Unlock()
		return entry.text, entry.isGit
	}
	gitSnapshotMu.Unlock()

	text, isGit := buildGitSnapshot(ctx, dir)

	gitSnapshotMu.Lock()
	gitSnapshotCache[dir] = gitSnapshotEntry{at: time.Now(), text: text, isGit: isGit}
	gitSnapshotMu.Unlock()
	return text, isGit
}

// buildGitSnapshot renders branch + status + recent commits. It replaces the
// old four-subprocess probe (rev-parse for repo detection, then branch,
// status and log): `git status --porcelain=v2 --branch` answers "is this a
// repo", "which branch" and "what changed" in a single spawn.
func buildGitSnapshot(ctx context.Context, dir string) (string, bool) {
	sh := shell.NewShell(&shell.Options{WorkingDir: dir})
	out, _, err := sh.Exec(ctx, "git status --porcelain=v2 --branch 2>/dev/null")
	if err != nil {
		return "", false
	}

	var branch string
	var changed []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "# branch.head ") {
			head := strings.TrimSpace(strings.TrimPrefix(line, "# branch.head "))
			// (detached) is git's placeholder for HEAD without a branch; the
			// old `git branch --show-current` printed nothing there, so keep
			// the branch line out instead of rendering the placeholder.
			if head != "" && head != "(detached)" {
				branch = head
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		changed = append(changed, line)
	}

	var sb strings.Builder
	if branch != "" {
		sb.WriteString("Current branch: " + branch + "\n")
	}
	if len(changed) == 0 {
		sb.WriteString("Status: clean\n")
	} else {
		sb.WriteString("Status:\n" + firstLines(strings.Join(changed, "\n"), gitStatusMaxLines) + "\n")
	}

	if logOut, _, err := sh.Exec(ctx, "git log --oneline -n 3 2>/dev/null"); err == nil {
		if trimmed := strings.TrimSpace(logOut); trimmed != "" {
			sb.WriteString("Recent commits:\n" + trimmed + "\n")
		}
	}
	return sb.String(), true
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

// WithSkillSnapshot supplies the already-discovered skills so Build does not
// re-walk the skill directories. The coordinator discovers skills once per
// workspace; passing that snapshot keeps the prompt consistent with the tool
// catalogue and removes a full directory scan from every agent build.
func WithSkillSnapshot(list []*skills.Skill) Option {
	return func(p *Prompt) {
		p.skillSnapshot = list
		p.skillSnapshotSet = true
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

// maxContextFileBytes bounds ONE injected context file, maxContextBytes the
// whole injected context. Context paths are user-authored memory (AGENTS.md
// and similar) and the text rides along in every request, so both caps are
// needed: the per-file cut stops one huge file, the total stops a directory
// path from injecting an unbounded number of individually small files. Any
// cut is announced with an explicit marker instead of silently eating the
// fixed prefix.
const (
	maxContextFileBytes = 32 * 1024
	maxContextBytes     = 64 * 1024
)

// contextBudget tracks how much context text may still be injected. Omissions
// are counted so the prompt can say how many files were dropped; project and
// user context share one budget, so the total cap covers both together.
type contextBudget struct {
	remaining int
	omitted   int
}

// add charges content against the budget and reports whether it fits.
func (b *contextBudget) add(content []byte) bool {
	if len(content) > b.remaining {
		b.omitted++
		return false
	}
	b.remaining -= len(content)
	return true
}

// truncateUTF8 cuts content to limit bytes on a rune boundary so the injected
// text stays valid UTF-8. Callers must check len(content) > limit first.
func truncateUTF8(content []byte, limit int) []byte {
	cut := limit
	for cut > 0 && !utf8.RuneStart(content[cut]) {
		cut--
	}
	return content[:cut:cut]
}

func processFile(filePath string, budget *contextBudget) *ContextFile {
	if budget.remaining <= 0 {
		// 预算只减不增：剩余文件不可能再入 prompt，不再读盘，只计数用于省略提示。
		budget.omitted++
		return nil
	}
	// 最多只读「本文件能贡献的字节数 + 1」：per-file 上限与剩余总预算取小。
	// 这样超大文件不会被整读进内存，装不下的文件也只要多读 1 字节就能判定。
	limit := min(maxContextFileBytes, budget.remaining)
	file, err := os.Open(filePath)
	if err != nil {
		return nil
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil
	}
	if len(content) > limit {
		if limit < maxContextFileBytes {
			// 剩余总预算连 per-file 上限都装不下，本文件直接丢弃。
			budget.omitted++
			return nil
		}
		content = append(truncateUTF8(content, maxContextFileBytes), fmt.Sprintf("\n... (truncated at %d bytes; read the rest with the view tool)\n", maxContextFileBytes)...)
	}
	if !budget.add(content) {
		return nil
	}
	return &ContextFile{
		Path:    filePath,
		Content: string(content),
	}
}

func processContextPath(p string, store *config.ConfigStore, budget *contextBudget) []ContextFile {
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
				if result := processFile(path, budget); result != nil {
					contexts = append(contexts, *result)
				}
			}
			return nil
		})
	} else {
		result := processFile(fullPath, budget)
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

// formatDate renders the <env> date: unambiguous ISO order plus the server's
// UTC offset, so "today" is the same day the user means.
func formatDate(t time.Time) string {
	return t.Format("2006-01-02 (UTC-07:00)")
}

// loadContextFiles loads context files in the configured order, deduplicates
// paths, and charges every file against the shared budget. Order is preserved
// (config order, then WalkDir's sorted order) because this text is part of the
// provider-cache prefix: map iteration order would make it unstable.
func loadContextFiles(paths []string, store *config.ConfigStore, budget *contextBudget) []ContextFile {
	var files []ContextFile
	seen := make(map[string]bool, len(paths))
	for _, pth := range paths {
		expanded := expandPath(pth, store)
		pathKey := strings.ToLower(expanded)
		if seen[pathKey] {
			continue
		}
		seen[pathKey] = true
		files = append(files, processContextPath(expanded, store, budget)...)
	}
	if budget.omitted > 0 {
		files = append(files, ContextFile{
			Path:    "(omitted)",
			Content: fmt.Sprintf("... (%d context file(s) omitted: injected context is capped at %d KiB in total; use the view tool to read them)\n", budget.omitted, maxContextBytes/1024),
		})
		budget.omitted = 0
	}
	return files
}

// InjectedContextFiles returns the context files the system prompt injects in
// full (project context plus global context). The write guard uses this to
// recognise an overwrite whose current bytes the model has already seen.
func InjectedContextFiles(store *config.ConfigStore) []ContextFile {
	cfg := store.Config()
	budget := &contextBudget{remaining: maxContextBytes}
	var files []ContextFile
	files = append(files, loadContextFiles(cfg.Options.ContextPaths, store, budget)...)
	files = append(files, loadContextFiles(cfg.Options.GlobalContextPaths, store, budget)...)
	return files
}

func (p *Prompt) promptData(ctx context.Context, provider, model string, store *config.ConfigStore) (PromptDat, error) {
	workingDir := cmp.Or(p.workingDir, store.WorkingDir())
	platform := cmp.Or(p.platform, runtime.GOOS)

	cfg := store.Config()
	budget := &contextBudget{remaining: maxContextBytes}
	contextFiles := loadContextFiles(cfg.Options.ContextPaths, store, budget)
	globalContextFiles := loadContextFiles(cfg.Options.GlobalContextPaths, store, budget)

	// Discover and load skills metadata.
	var availSkillXML string

	if p.skillSnapshotSet {
		// The coordinator already discovered (and state-filtered) skills for
		// this workspace; re-walking the directories here would only repeat
		// that scan for every agent built from the same coordinator.
		if len(p.skillSnapshot) > 0 {
			availSkillXML = skills.ToPromptXML(p.skillSnapshot)
		}
	} else {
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
	}

	gitStatus, isGit := getGitSnapshot(ctx, workingDir)
	data := PromptDat{

		Provider:   provider,
		Model:      model,
		Config:     *cfg,
		WorkingDir: filepath.ToSlash(workingDir),
		IsGitRepo:  isGit,
		Platform:   platform,
		// ISO date plus explicit UTC offset: a bare "1/2/2006" is ambiguous
		// (month-first) and carries no timezone, which makes "today" answers
		// off by a day near midnight for users outside the server's zone.
		Date: formatDate(p.now()),

		AvailSkillXML: availSkillXML,
		GitStatus:     gitStatus,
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

	data.ContextFiles = contextFiles
	data.GlobalContextFiles = globalContextFiles

	return data, nil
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

// firstLines keeps the first n lines of s and returns s unchanged when it is
// already short enough.
func firstLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[:n], "\n")
}

func (p *Prompt) Name() string {
	return p.name
}
