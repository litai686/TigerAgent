package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/backend"
	"github.com/tigerAgent/tigerAgent/internal/proto"
)

const (
	// gitQueryTimeout bounds the read-only status/diff helpers, matching the
	// backend git probe timeout.
	gitQueryTimeout = 10 * time.Second
	// gitStatusStdoutLimit caps pathological repositories; like the other
	// limits it is a safety net, not a normal path.
	gitStatusStdoutLimit = 8 << 20
	gitStatusMaxEntries  = 5000
	gitDiffMaxBytes      = 2 << 20

	// Nested repository discovery limits: a plain folder may contain many
	// repositories, but scanning must stay bounded on big trees.
	nestedRepoMaxDepth = 5
	nestedRepoMaxScan  = 2000
	nestedRepoMaxCount = 20
)

// handleGetWorkspaceGitStatus returns a repository status snapshot. "Not a
// repository" and "git is not installed" are successful responses: the UI
// uses them to disable Git affordances instead of showing an error.
//
//	@Summary		Get workspace git status
//	@Tags			git
//	@Produce		json
//	@Param			id	path		string	true	"Workspace ID"
//	@Success		200	{object}	proto.GitStatus
//	@Failure		404	{object}	proto.Error
//	@Failure		500	{object}	proto.Error
//	@Router			/workspaces/{id}/git/status [get]
func (c *controllerV1) handleGetWorkspaceGitStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ws, err := c.backend.GetWorkspace(id)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	info, err := c.backend.GitInfo(r.Context(), id)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	out := proto.GitStatus{
		Exists:       info.Exists,
		IsRepo:       info.IsRepo,
		GitInstalled: info.GitInstalled,
		Entries:      []proto.GitStatusEntry{},
	}
	if !info.Exists {
		jsonEncode(w, out)
		return
	}
	if !info.IsRepo {
		// A plain folder can still contain repositories (multi-project roots).
		// Aggregate their statuses so the tree can colour nested projects;
		// is_repo stays false because repository-scoped commands still do not
		// apply to the folder itself.
		if !info.GitInstalled {
			jsonEncode(w, out)
			return
		}
		repos := findNestedGitRepos(ws.Path)
		if len(repos) == 0 {
			jsonEncode(w, out)
			return
		}
		out.NestedRepos = repos
		root, rootErr := backend.WorkspaceRoot(ws.Path)
		if rootErr != nil {
			jsonError(w, http.StatusInternalServerError, "无法解析项目目录: "+rootErr.Error())
			return
		}
		entries := make([]proto.GitStatusEntry, 0, len(repos))
		for _, repoRel := range repos {
			repoDir := filepath.Join(root, filepath.FromSlash(repoRel))
			raw, statusErr := gitQuery(r.Context(), repoDir, "-c", "core.quotepath=false",
				"status", "--porcelain=v1", "-z", "--untracked-files=all")
			if statusErr != nil {
				continue
			}
			repoEntries, repoTruncated := parsePorcelainStatus(raw, "", gitStatusMaxEntries)
			if repoTruncated {
				out.Truncated = true
			}
			for _, entry := range repoEntries {
				entry.Path = joinRelPath(repoRel, entry.Path)
				if entry.OrigPath != "" {
					entry.OrigPath = joinRelPath(repoRel, entry.OrigPath)
				}
				entries = append(entries, entry)
			}
		}
		sort.SliceStable(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
		if len(entries) > gitStatusMaxEntries {
			entries = entries[:gitStatusMaxEntries]
			out.Truncated = true
		}
		out.Entries = entries
		jsonEncode(w, out)
		return
	}

	prefix, prefixErr := gitQuery(r.Context(), ws.Path, "rev-parse", "--show-prefix")
	if prefixErr != nil {
		jsonError(w, http.StatusInternalServerError, "git rev-parse 失败: "+firstLine(prefixErr.Error()))
		return
	}
	statusRaw, statusErr := gitQuery(r.Context(), ws.Path, "-c", "core.quotepath=false",
		"status", "--porcelain=v1", "-z", "--untracked-files=all")
	if statusErr != nil {
		jsonError(w, http.StatusInternalServerError, "git status 失败: "+firstLine(statusErr.Error()))
		return
	}
	out.Entries, out.Truncated = parsePorcelainStatus(statusRaw, strings.TrimSpace(prefix), gitStatusMaxEntries)

	if branch, branchErr := gitQuery(r.Context(), ws.Path, "symbolic-ref", "--short", "-q", "HEAD"); branchErr == nil {
		out.Branch = strings.TrimSpace(branch)
	}
	if head, headErr := gitQuery(r.Context(), ws.Path, "rev-parse", "--short", "HEAD"); headErr == nil {
		out.Head = strings.TrimSpace(head)
	}
	if out.Branch == "" && out.Head != "" {
		out.Detached = true
	}
	if counts, countErr := gitQuery(r.Context(), ws.Path, "rev-list", "--left-right", "--count", "HEAD...@{upstream}"); countErr == nil {
		fields := strings.Fields(counts)
		if len(fields) == 2 {
			out.Ahead, _ = strconv.Atoi(fields[0])
			out.Behind, _ = strconv.Atoi(fields[1])
		}
	}
	jsonEncode(w, out)
}

// handleGetWorkspaceGitDiff returns a single-file unified diff (workspace vs
// index, or index vs HEAD when staged=1).
//
//	@Summary		Get workspace git diff
//	@Tags			git
//	@Produce		json
//	@Param			id		path		string	true	"Workspace ID"
//	@Param			path	query		string	true	"Workspace relative file path"
//	@Param			staged	query		string	false	"1 = diff index against HEAD"
//	@Success		200		{object}	proto.GitDiff
//	@Failure		400		{object}	proto.Error
//	@Failure		403		{object}	proto.Error
//	@Failure		404		{object}	proto.Error
//	@Failure		500		{object}	proto.Error
//	@Router			/workspaces/{id}/git/diff [get]
func (c *controllerV1) handleGetWorkspaceGitDiff(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ws, err := c.backend.GetWorkspace(id)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	relPath := r.URL.Query().Get("path")
	if strings.TrimSpace(relPath) == "" {
		jsonError(w, http.StatusBadRequest, "缺少 path 参数")
		return
	}
	staged := r.URL.Query().Get("staged") == "1"

	root, err := backend.WorkspaceRoot(ws.Path)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "无法解析项目目录: "+err.Error())
		return
	}
	cleaned, err := backend.CleanWorkspaceRel(relPath)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	if _, err := backend.ResolveWorkspacePath(root, cleaned); err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}

	info, err := c.backend.GitInfo(r.Context(), id)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	if !info.Exists {
		jsonError(w, http.StatusNotFound, "项目目录不存在")
		return
	}
	// The workspace itself may be a plain folder containing repositories.
	// Resolve the repository that encloses the requested file and run git
	// there; git sees a repo-relative path while the response keeps the
	// workspace relative path.
	repoDir := root
	pathInRepo := cleaned
	if !info.IsRepo {
		repoRel, ok := findEnclosingRepo(root, cleaned)
		if !ok {
			jsonError(w, http.StatusBadRequest, "非 Git 仓库")
			return
		}
		if repoRel != "" {
			repoDir = filepath.Join(root, filepath.FromSlash(repoRel))
			pathInRepo = strings.TrimPrefix(cleaned, repoRel+"/")
			if pathInRepo == cleaned || pathInRepo == "" {
				jsonError(w, http.StatusBadRequest, "非 Git 仓库")
				return
			}
		}
	}

	out := proto.GitDiff{Path: cleaned, Staged: staged}
	if _, untrackedErr := gitQuery(r.Context(), repoDir, "ls-files", "--error-unmatch", "--", pathInRepo); untrackedErr != nil {
		out.Untracked = true
		jsonEncode(w, out)
		return
	}

	args := []string{"-c", "core.quotepath=false", "diff", "--no-color", "--no-ext-diff",
		"--no-textconv", "--unified=3", "--relative"}
	if staged {
		args = append(args, "--cached")
	}
	args = append(args, "--", pathInRepo)
	diffText, diffErr := gitQuery(r.Context(), repoDir, args...)
	if diffErr != nil {
		jsonError(w, http.StatusInternalServerError, "git diff 失败: "+firstLine(diffErr.Error()))
		return
	}
	if strings.Contains(diffText, "Binary files ") || strings.Contains(diffText, "GIT binary patch") {
		out.Binary = true
		jsonEncode(w, out)
		return
	}
	if len(diffText) > gitDiffMaxBytes {
		cut := gitDiffMaxBytes
		if idx := strings.LastIndexByte(diffText[:cut], '\n'); idx > 0 {
			cut = idx
		} else {
			cut = len(validUTF8Prefix([]byte(diffText[:cut])))
		}
		diffText = diffText[:cut] + "\n[差异已截断]"
		out.Truncated = true
	}
	out.Diff = diffText
	jsonEncode(w, out)
}

// handleGetWorkspaceGitCommands returns the static built-in command catalog.
//
//	@Summary		Get workspace git command catalog
//	@Tags			git
//	@Produce		json
//	@Param			id	path		string	true	"Workspace ID"
//	@Success		200	{object}	proto.GitCommandList
//	@Failure		404	{object}	proto.Error
//	@Router			/workspaces/{id}/git/commands [get]
func (c *controllerV1) handleGetWorkspaceGitCommands(w http.ResponseWriter, r *http.Request) {
	if _, err := c.backend.GetWorkspace(r.PathValue("id")); err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, backend.GitCommandCatalog())
}

// handlePostWorkspaceGitExec runs one built-in Git command with structured
// parameters. A non-zero git exit is returned as 200 with exit_code; only
// validation, lock contention and process-start failures are HTTP errors.
//
//	@Summary		Execute workspace git command
//	@Tags			git
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string				true	"Workspace ID"
//	@Param			request	body		proto.GitExecRequest	true	"Command id, params and ack"
//	@Success		200		{object}	proto.GitExecResult
//	@Failure		400		{object}	proto.Error
//	@Failure		403		{object}	proto.Error
//	@Failure		404		{object}	proto.Error
//	@Failure		409		{object}	proto.Error
//	@Failure		500		{object}	proto.Error
//	@Router			/workspaces/{id}/git/exec [post]
func (c *controllerV1) handlePostWorkspaceGitExec(w http.ResponseWriter, r *http.Request) {
	var req proto.GitExecRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	result, err := c.backend.RunGitCommand(r.Context(), r.PathValue("id"), req)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, result)
}

// gitQuery runs a read-only git command in dir and returns stdout. stderr is
// folded into the error so callers can surface git's own message.
func gitQuery(ctx context.Context, dir string, args ...string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, gitQueryTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_LITERAL_PATHSPECS=1",
		"GIT_PAGER=cat",
		"PAGER=cat",
	)
	cmd.Stdin = nil
	stdout := &gitLimitedBuffer{limit: gitStatusStdoutLimit}
	stderr := &gitLimitedBuffer{limit: 8 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", &gitQueryError{msg: msg}
	}
	return stdout.String(), nil
}

type gitQueryError struct{ msg string }

func (e *gitQueryError) Error() string { return e.msg }

func firstLine(s string) string {
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		return s[:idx]
	}
	return s
}

// nestedRepoSkipDirs are directory names never scanned for nested
// repositories: dependency trees and agent data would be huge and are not
// user projects.
var nestedRepoSkipDirs = map[string]struct{}{
	".git":         {},
	"node_modules": {},
	".tigerAgent":  {},
	".cache":       {},
}

// findNestedGitRepos returns workspace relative roots of git repositories
// directly below the given non-repository workspace. It is bounded by depth,
// scanned directories and result count so a pathological tree cannot make the
// status request expensive.
func findNestedGitRepos(root string) []string {
	type scanItem struct {
		abs   string
		rel   string
		depth int
	}
	queue := []scanItem{{abs: root, depth: 0}}
	scanned := 0
	var repos []string
	for len(queue) > 0 && scanned < nestedRepoMaxScan && len(repos) < nestedRepoMaxCount {
		item := queue[0]
		queue = queue[1:]
		entries, err := os.ReadDir(item.abs)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			name := entry.Name()
			if _, skip := nestedRepoSkipDirs[name]; skip {
				continue
			}
			childAbs := filepath.Join(item.abs, name)
			childRel := name
			if item.rel != "" {
				childRel = item.rel + "/" + name
			}
			scanned++
			if _, statErr := os.Lstat(filepath.Join(childAbs, ".git")); statErr == nil {
				repos = append(repos, childRel)
				continue
			}
			if item.depth+1 < nestedRepoMaxDepth {
				queue = append(queue, scanItem{abs: childAbs, rel: childRel, depth: item.depth + 1})
			}
			if scanned >= nestedRepoMaxScan || len(repos) >= nestedRepoMaxCount {
				break
			}
		}
	}
	sort.Strings(repos)
	return repos
}

// findEnclosingRepo walks up from the file's directory looking for a .git
// entry and returns its workspace relative root ("" when the workspace root
// itself is the repository).
func findEnclosingRepo(root, relPath string) (string, bool) {
	dirRel := path.Dir(relPath)
	if dirRel == "." {
		dirRel = ""
	}
	for {
		check := root
		if dirRel != "" {
			check = filepath.Join(root, filepath.FromSlash(dirRel))
		}
		if info, err := os.Lstat(filepath.Join(check, ".git")); err == nil && (info.IsDir() || info.Mode().IsRegular()) {
			return dirRel, true
		}
		if dirRel == "" {
			return "", false
		}
		dirRel = path.Dir(dirRel)
		if dirRel == "." {
			dirRel = ""
		}
	}
}

func joinRelPath(prefix, rel string) string {
	if prefix == "" {
		return rel
	}
	if rel == "" {
		return prefix
	}
	return prefix + "/" + rel
}

// parsePorcelainStatus parses `git status --porcelain=v1 -z` output. With -z
// fields are NUL separated and paths are not quoted; R/C entries carry the
// original path as one extra field. Paths are relative to the repository
// root, so entries outside the workspace prefix are dropped.
func parsePorcelainStatus(raw, prefix string, limit int) ([]proto.GitStatusEntry, bool) {
	prefix = filepath.ToSlash(prefix)
	fields := strings.Split(raw, "\x00")
	entries := make([]proto.GitStatusEntry, 0, len(fields))
	for i := 0; i < len(fields); i++ {
		field := fields[i]
		if len(field) < 4 {
			continue
		}
		x, y := field[0], field[1]
		newPath := field[3:]
		origPath := ""
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			if i+1 < len(fields) {
				origPath = fields[i+1]
				i++
			}
		}
		rel, ok := trimStatusPrefix(newPath, prefix)
		if !ok {
			continue
		}
		entry := proto.GitStatusEntry{
			Path:      rel,
			Index:     string(x),
			Worktree:  string(y),
			Untracked: x == '?' && y == '?',
			Ignored:   x == '!' && y == '!',
		}
		if origPath != "" {
			if trimmed, ok := trimStatusPrefix(origPath, prefix); ok {
				entry.OrigPath = trimmed
			}
		}
		entries = append(entries, entry)
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	truncated := false
	if len(entries) > limit {
		entries = entries[:limit]
		truncated = true
	}
	return entries, truncated
}

func trimStatusPrefix(p, prefix string) (string, bool) {
	p = filepath.ToSlash(p)
	if prefix == "" {
		return p, true
	}
	if !strings.HasPrefix(p, prefix) {
		return "", false
	}
	return strings.TrimPrefix(p, prefix), true
}

// gitLimitedBuffer collects at most limit bytes and drops the rest.
type gitLimitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *gitLimitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *gitLimitedBuffer) String() string { return b.buf.String() }
