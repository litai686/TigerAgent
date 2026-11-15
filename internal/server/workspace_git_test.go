package server

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/backend"
	"github.com/tigerAgent/tigerAgent/internal/proto"
)

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), string(out))
	return string(out)
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Tiger Test")
	runGit(t, dir, "config", "commit.gpgsign", "false")
}

func commitAll(t *testing.T, dir, message string) {
	t.Helper()
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-m", message)
}

func TestWorkspaceGitStatus(t *testing.T) {
	requireGit(t)
	h := newE2EHarness(t)
	root := h.workspace.Path
	initGitRepo(t, root)
	writeTestFile(t, root, "a.txt", "a\n")
	commitAll(t, root, "init")

	statusURL := "/v1/workspaces/" + h.workspace.ID + "/git/status"
	code, status := getWorkspaceJSON[proto.GitStatus](t, h, statusURL)
	require.Equal(t, 200, code)
	require.True(t, status.Exists)
	require.True(t, status.IsRepo)
	require.True(t, status.GitInstalled)
	require.False(t, status.Detached)
	require.NotEmpty(t, status.Head)
	require.Empty(t, status.Entries)

	writeTestFile(t, root, "a.txt", "a\nb\n")
	writeTestFile(t, root, "new.txt", "n\n")
	require.NoError(t, os.WriteFile(filepath.Join(root, "staged.txt"), []byte("s\n"), 0o644))
	runGit(t, root, "add", "staged.txt")
	runGit(t, root, "mv", "a.txt", "renamed.txt")

	code, status = getWorkspaceJSON[proto.GitStatus](t, h, statusURL)
	require.Equal(t, 200, code)
	byPath := map[string]proto.GitStatusEntry{}
	for _, entry := range status.Entries {
		byPath[entry.Path] = entry
	}
	_, ok := byPath["new.txt"]
	require.True(t, ok, "untracked file missing: %+v", status.Entries)
	require.True(t, byPath["new.txt"].Untracked)
	require.Equal(t, "?", byPath["new.txt"].Index)
	require.Equal(t, "?", byPath["new.txt"].Worktree)

	_, ok = byPath["staged.txt"]
	require.True(t, ok)
	require.Equal(t, "A", byPath["staged.txt"].Index)

	// The rename keeps the old path in orig_path.
	entry, ok := byPath["renamed.txt"]
	require.True(t, ok, "rename entry missing: %+v", status.Entries)
	require.Equal(t, "R", entry.Index)
	require.Equal(t, "a.txt", entry.OrigPath)
}

func TestWorkspaceGitStatusSubdirWorkspace(t *testing.T) {
	requireGit(t)
	h := newE2EHarness(t)
	repoRoot := t.TempDir()
	initGitRepo(t, repoRoot)
	writeTestFile(t, repoRoot, "outside.txt", "o\n")
	writeTestFile(t, repoRoot, "sub/inside.txt", "i\n")
	commitAll(t, repoRoot, "init")

	writeTestFile(t, repoRoot, "outside.txt", "o2\n")
	writeTestFile(t, repoRoot, "sub/inside.txt", "i2\n")
	writeTestFile(t, repoRoot, "sub/new.txt", "n\n")

	h.workspace.Path = filepath.Join(repoRoot, "sub")
	code, status := getWorkspaceJSON[proto.GitStatus](t, h, "/v1/workspaces/"+h.workspace.ID+"/git/status")
	require.Equal(t, 200, code)
	paths := make([]string, 0, len(status.Entries))
	for _, entry := range status.Entries {
		paths = append(paths, entry.Path)
	}
	sort.Strings(paths)
	require.Equal(t, []string{"inside.txt", "new.txt"}, paths, "paths must be relative to the workspace, not the repo root")
}

func TestWorkspaceGitDiff(t *testing.T) {
	requireGit(t)
	h := newE2EHarness(t)
	root := h.workspace.Path
	initGitRepo(t, root)
	writeTestFile(t, root, "a.txt", "one\n")
	writeTestFile(t, root, "bin.dat", "\x00\x01\x02")
	commitAll(t, root, "init")

	writeTestFile(t, root, "a.txt", "one\ntwo\n")
	code, diff := getWorkspaceJSON[proto.GitDiff](t, h, "/v1/workspaces/"+h.workspace.ID+"/git/diff?path=a.txt")
	require.Equal(t, 200, code)
	require.False(t, diff.Untracked)
	require.False(t, diff.Binary)
	require.Contains(t, diff.Diff, "+two")
	require.Contains(t, diff.Diff, "--- a/a.txt")

	// Staged side is still empty at this point.
	code, staged := getWorkspaceJSON[proto.GitDiff](t, h, "/v1/workspaces/"+h.workspace.ID+"/git/diff?path=a.txt&staged=1")
	require.Equal(t, 200, code)
	require.Equal(t, "", staged.Diff)

	runGit(t, root, "add", "a.txt")
	code, staged = getWorkspaceJSON[proto.GitDiff](t, h, "/v1/workspaces/"+h.workspace.ID+"/git/diff?path=a.txt&staged=1")
	require.Equal(t, 200, code)
	require.Contains(t, staged.Diff, "+two")

	writeTestFile(t, root, "new.txt", "brand new\n")
	code, untracked := getWorkspaceJSON[proto.GitDiff](t, h, "/v1/workspaces/"+h.workspace.ID+"/git/diff?path=new.txt")
	require.Equal(t, 200, code)
	require.True(t, untracked.Untracked)
	require.Equal(t, "", untracked.Diff)

	writeTestFile(t, root, "bin.dat", "\x00\x01\x03")
	code, binary := getWorkspaceJSON[proto.GitDiff](t, h, "/v1/workspaces/"+h.workspace.ID+"/git/diff?path=bin.dat")
	require.Equal(t, 200, code)
	require.False(t, binary.Untracked)
	require.True(t, binary.Binary)
	require.Equal(t, "", binary.Diff)

	code, _ = getWorkspaceJSON[proto.GitDiff](t, h, "/v1/workspaces/"+h.workspace.ID+"/git/diff?path=.git/config")
	require.Equal(t, 403, code)
}

func TestWorkspaceGitNestedRepo(t *testing.T) {
	requireGit(t)
	h := newE2EHarness(t)
	root := h.workspace.Path
	sub := filepath.Join(root, "pi")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	initGitRepo(t, sub)
	writeTestFile(t, sub, "a.txt", "one\n")
	commitAll(t, sub, "init")
	writeTestFile(t, sub, "a.txt", "one\ntwo\n")
	writeTestFile(t, sub, "new.txt", "n\n")

	statusURL := "/v1/workspaces/" + h.workspace.ID + "/git/status"
	code, status := getWorkspaceJSON[proto.GitStatus](t, h, statusURL)
	require.Equal(t, 200, code)
	require.True(t, status.Exists)
	require.False(t, status.IsRepo, "the folder itself is not a repository")
	require.True(t, status.GitInstalled)
	require.Equal(t, []string{"pi"}, status.NestedRepos)
	byPath := map[string]proto.GitStatusEntry{}
	for _, entry := range status.Entries {
		byPath[entry.Path] = entry
	}
	require.Equal(t, "M", byPath["pi/a.txt"].Worktree)
	require.True(t, byPath["pi/new.txt"].Untracked)

	code, diff := getWorkspaceJSON[proto.GitDiff](t, h, "/v1/workspaces/"+h.workspace.ID+"/git/diff?path="+url.QueryEscape("pi/a.txt"))
	require.Equal(t, 200, code)
	require.Contains(t, diff.Diff, "+two")

	code, untracked := getWorkspaceJSON[proto.GitDiff](t, h, "/v1/workspaces/"+h.workspace.ID+"/git/diff?path="+url.QueryEscape("pi/new.txt"))
	require.Equal(t, 200, code)
	require.True(t, untracked.Untracked)

	// A file outside every repository stays unsupported.
	writeTestFile(t, root, "loose.txt", "x\n")
	code, _ = getWorkspaceJSON[proto.GitDiff](t, h, "/v1/workspaces/"+h.workspace.ID+"/git/diff?path=loose.txt")
	require.Equal(t, 400, code)
}

func TestWorkspaceGitNotARepo(t *testing.T) {
	requireGit(t)
	h := newE2EHarness(t)
	writeTestFile(t, h.workspace.Path, "a.txt", "a\n")
	code, status := getWorkspaceJSON[proto.GitStatus](t, h, "/v1/workspaces/"+h.workspace.ID+"/git/status")
	require.Equal(t, 200, code)
	require.True(t, status.Exists)
	require.False(t, status.IsRepo)
	require.Empty(t, status.Entries)

	code, diff := getWorkspaceJSON[proto.GitDiff](t, h, "/v1/workspaces/"+h.workspace.ID+"/git/diff?path=a.txt")
	require.Equal(t, 400, code)
	require.Equal(t, "", diff.Diff)
}

func TestWorkspaceGitCommandsCatalog(t *testing.T) {
	h := newE2EHarness(t)
	code, catalog := getWorkspaceJSON[proto.GitCommandList](t, h, "/v1/workspaces/"+h.workspace.ID+"/git/commands")
	require.Equal(t, 200, code)

	wantIDs := []string{
		"status", "log", "show_head", "show_commit", "commit_file_diff", "commit_detail", "branch_list", "remote_list", "tag_list",
		"diff_stat", "stash_list", "fetch", "pull", "push", "add_all", "add_file",
		"unstage_file", "unstage_all", "commit", "stash_push", "stash_pop",
		"switch_branch", "branch_create", "merge", "restore_file", "branch_delete",
		"reset_soft", "reset_hard", "clean_dry_run", "clean_force",
	}
	byID := map[string]proto.GitCommand{}
	for _, cmd := range catalog.Commands {
		byID[cmd.ID] = cmd
	}
	for _, id := range wantIDs {
		_, ok := byID[id]
		require.True(t, ok, "catalog missing %s", id)
	}
	require.Equal(t, "read", byID["status"].Group)
	require.Equal(t, "none", byID["status"].Confirm)
	require.False(t, byID["status"].Mutates)
	require.Equal(t, "strong", byID["reset_hard"].Confirm)
	require.Equal(t, "danger", byID["reset_hard"].Risk)
	require.True(t, byID["reset_hard"].Mutates)
	require.Equal(t, 120, byID["fetch"].TimeoutSec)
	require.True(t, byID["fetch"].Network)
	require.Len(t, byID["commit"].Params, 1)
	require.Equal(t, "message", byID["commit"].Params[0].Name)
	require.Equal(t, "read", byID["show_commit"].Group)
	require.False(t, byID["show_commit"].Mutates)
	require.Equal(t, "none", byID["show_commit"].Confirm)
	require.Len(t, byID["commit_file_diff"].Params, 2)
	require.Equal(t, "rev", byID["commit_file_diff"].Params[0].Name)
	require.Equal(t, "path", byID["commit_file_diff"].Params[1].Name)
	require.Equal(t, "read", byID["commit_detail"].Group)
	require.False(t, byID["commit_detail"].Mutates)
	require.Len(t, byID["commit_detail"].Params, 1)
	require.Equal(t, "rev", byID["commit_detail"].Params[0].Name)
}

func TestWorkspaceGitExecHTTP(t *testing.T) {
	requireGit(t)
	h := newE2EHarness(t)
	root := h.workspace.Path
	initGitRepo(t, root)
	writeTestFile(t, root, "a.txt", "a\n")
	commitAll(t, root, "init")

	writeTestFile(t, root, "a.txt", "a\nb\n")

	// Read-only command needs no ack and does not mutate.
	code, result, raw := postGitExec(t, h, proto.GitExecRequest{ID: "status"})
	require.Equal(t, 200, code, raw)
	require.Equal(t, 0, result.ExitCode)
	require.Contains(t, result.Stdout, "a.txt")

	// Commit without ack is rejected.
	code, _, _ = postGitExec(t, h, proto.GitExecRequest{ID: "commit", Params: map[string]string{"message": "m"}})
	require.Equal(t, 400, code)

	// Unknown ids and smuggled parameters are rejected.
	code, _, _ = postGitExec(t, h, proto.GitExecRequest{ID: "rm -rf"})
	require.Equal(t, 400, code)
	code, _, _ = postGitExec(t, h, proto.GitExecRequest{ID: "status", Params: map[string]string{"extra": "1"}})
	require.Equal(t, 400, code)

	// Stage and commit with confirmation.
	code, _, raw = postGitExec(t, h, proto.GitExecRequest{ID: "add_file", Params: map[string]string{"path": "a.txt"}})
	require.Equal(t, 200, code, raw)
	code, result, raw = postGitExec(t, h, proto.GitExecRequest{ID: "commit", Params: map[string]string{"message": "second"}, Ack: "normal"})
	require.Equal(t, 200, code, raw)
	require.Equal(t, 0, result.ExitCode, result.Stderr)
	require.Contains(t, result.Display, `git commit -m second`)

	// A strong command with the wrong ack is rejected, with the right one it
	// runs (and returns 200 even when git itself refuses).
	code, _, _ = postGitExec(t, h, proto.GitExecRequest{ID: "reset_hard", Params: map[string]string{"rev": "HEAD"}, Ack: "normal"})
	require.Equal(t, 400, code)
	code, result, raw = postGitExec(t, h, proto.GitExecRequest{ID: "reset_hard", Params: map[string]string{"rev": "HEAD"}, Ack: "strong"})
	require.Equal(t, 200, code, raw)
	require.Equal(t, 0, result.ExitCode, result.Stderr)

	// Path parameters cannot escape the workspace.
	code, _, _ = postGitExec(t, h, proto.GitExecRequest{ID: "add_file", Params: map[string]string{"path": "../escape.txt"}})
	require.Equal(t, 403, code)
}

func TestWorkspaceGitExecBusy(t *testing.T) {
	requireGit(t)
	h := newE2EHarness(t)
	root := h.workspace.Path
	initGitRepo(t, root)
	writeTestFile(t, root, "a.txt", "a\n")
	commitAll(t, root, "init")

	// Hold the workspace write lock directly, then a mutating command must
	// report 409 instead of queueing behind it.
	lock := backend.GitCommandLockForTest(h.backend, h.workspace.ID)
	lock.Lock()
	defer lock.Unlock()
	code, _, raw := postGitExec(t, h, proto.GitExecRequest{ID: "add_all"})
	require.Equal(t, 409, code, raw)
	// Read-only commands are not blocked.
	code, result, raw := postGitExec(t, h, proto.GitExecRequest{ID: "status"})
	require.Equal(t, 200, code, raw)
	require.Equal(t, 0, result.ExitCode)
}

func TestParsePorcelainStatus(t *testing.T) {
	raw := "R  sub/new.txt\x00sub/old.txt\x00 M sub/deep/a.txt\x00?? sub/c.txt\x00 M other/x.txt\x00!! sub/ignored.bin\x00"
	entries, truncated := parsePorcelainStatus(raw, "sub/", 10)
	require.False(t, truncated)
	require.Len(t, entries, 4)
	require.Equal(t, "c.txt", entries[0].Path)
	require.True(t, entries[0].Untracked)
	require.Equal(t, "deep/a.txt", entries[1].Path)
	require.Equal(t, "M", entries[1].Worktree)
	require.Equal(t, "ignored.bin", entries[2].Path)
	require.True(t, entries[2].Ignored)
	require.Equal(t, "new.txt", entries[3].Path)
	require.Equal(t, "old.txt", entries[3].OrigPath)
	require.Equal(t, "R", entries[3].Index)

	entries, truncated = parsePorcelainStatus(" M a\x00 M b\x00 M c\x00", "", 2)
	require.True(t, truncated)
	require.Len(t, entries, 2)
}

func TestVersionCapabilitiesIncludeWorkspaceAPIs(t *testing.T) {
	h := newE2EHarness(t)
	caps := h.backend.VersionInfo().Capabilities
	for _, want := range []string{"workspace_files", "workspace_git", "workspace_git_exec"} {
		found := false
		for _, c := range caps {
			if c == want {
				found = true
				break
			}
		}
		require.True(t, found, "capability %s missing from %v", want, caps)
	}
}
