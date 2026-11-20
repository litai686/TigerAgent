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
	for _, want := range []string{"workspace_files", "workspace_git"} {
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
