package backend

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
)

// gitProbeTimeout bounds `git rev-parse`: a hung git (network filesystem, broken
// index) must not pin the HTTP handler.
const gitProbeTimeout = 10 * time.Second

// GitInfo reports whether a workspace directory exists and is a git work tree,
// probed on the host that owns the files. The desktop used to run this probe
// locally, which answers about the client machine: with a remote server the
// path does not exist there and the undo hint claimed "not a git repo" for a
// perfectly normal project.
type GitInfo struct {
	Path         string
	Exists       bool
	GitInstalled bool
	IsRepo       bool
}

// GitInfo probes the workspace path with `git rev-parse --is-inside-work-tree`.
// A missing path and a missing git binary are reported as separate facts, so
// the UI can tell "directory gone" from "git not installed".
func (b *Backend) GitInfo(ctx context.Context, workspaceID string) (GitInfo, error) {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return GitInfo{}, err
	}

	info := GitInfo{Path: ws.Path}
	if ws.Path == "" {
		return info, nil
	}
	stat, statErr := os.Stat(ws.Path)
	if statErr != nil || !stat.IsDir() {
		return info, nil
	}
	info.Exists = true

	runCtx, cancel := context.WithTimeout(ctx, gitProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", "rev-parse", "--is-inside-work-tree")
	cmd.Dir = ws.Path
	out, runErr := cmd.Output()

	// A start failure means git itself is unavailable (not installed or not on
	// PATH); a non-zero exit means git ran but the directory is not a work tree.
	var execErr *exec.Error
	if errors.As(runErr, &execErr) {
		return info, nil
	}
	info.GitInstalled = true
	info.IsRepo = runErr == nil && strings.TrimSpace(string(out)) == "true"
	return info, nil
}
