package backend

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/proto"
)

func testGitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	runGitTest(t, dir, "init")
	runGitTest(t, dir, "config", "user.email", "test@example.com")
	runGitTest(t, dir, "config", "user.name", "Tiger Test")
	runGitTest(t, dir, "config", "commit.gpgsign", "false")
	return dir
}

func runGitTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), string(out))
}

func newGitCommandTestBackend(t *testing.T, workspacePath string) (*Backend, *Workspace) {
	t.Helper()
	b := New(context.Background(), nil, nil)
	ws := &Workspace{ID: uuid.New().String(), Path: workspacePath}
	SetWorkspaceShutdownFnForTest(ws, func() {})
	InsertWorkspaceForTest(b, ws)
	return b, ws
}

func TestGitCommandCatalogContract(t *testing.T) {
	catalog := GitCommandCatalog()
	require.Len(t, catalog.Commands, len(gitCommandSpecs))
	for _, cmd := range catalog.Commands {
		spec, ok := gitCommandByID(cmd.ID)
		require.True(t, ok)
		require.Equal(t, spec.Group, cmd.Group)
		require.Equal(t, spec.Risk, cmd.Risk)
		require.Equal(t, spec.Confirm, cmd.Confirm)
		require.Equal(t, spec.Network, cmd.Network)
		require.Equal(t, spec.Mutates, cmd.Mutates)
		require.Equal(t, int(spec.Timeout.Seconds()), cmd.TimeoutSec)
		require.NotEmpty(t, cmd.Preview)
		require.LessOrEqual(t, cmd.TimeoutSec, 150, "desktop proxy times out at 180s")
		if cmd.Confirm != "none" {
			require.Contains(t, []string{"normal", "strong"}, cmd.Confirm, cmd.ID)
		}
		// Every declared parameter must be usable by Build.
		values := map[string]string{}
		for _, p := range cmd.Params {
			switch p.Type {
			case "int":
				values[p.Name] = "20"
			case "bool":
				values[p.Name] = "false"
			case "branch":
				values[p.Name] = "feature/x"
			case "rev":
				values[p.Name] = "HEAD"
			case "path":
				values[p.Name] = "src/main.go"
			default:
				values[p.Name] = "hello"
			}
		}
		_, err := spec.Build(values)
		require.NoError(t, err, cmd.ID)
	}
}

func TestGitCommandBuildArgv(t *testing.T) {
	cases := []struct {
		id     string
		params map[string]string
		want   []string
	}{
		{"status", nil, []string{"status", "--short", "--branch"}},
		{"log", map[string]string{"limit": "50"}, []string{"log", "--oneline", "--graph", "--decorate", "-n", "50"}},
		{"diff_stat", map[string]string{"staged": "true"}, []string{"diff", "--stat", "--cached"}},
		{"show_commit", map[string]string{"rev": "3f9c1ab"}, []string{"show", "--name-status", "--format=", "--relative", "-z", "--find-renames", "3f9c1ab"}},
		{"commit_file_diff", map[string]string{"rev": "HEAD", "path": "src/a.txt"}, []string{"show", "--format=", "--no-ext-diff", "--no-textconv", "--unified=3", "--relative", "HEAD", "--", "src/a.txt"}},
		{"commit_detail", map[string]string{"rev": "HEAD"}, []string{"show", "--numstat", "--format=%H%x00%an%x00%ae%x00%aI%x00%s%x00%b%x00", "HEAD"}},
		{"add_all", nil, []string{"add", "-A", "--", "."}},
		{"add_file", map[string]string{"path": "a b.txt"}, []string{"add", "--", "a b.txt"}},
		{"unstage_file", map[string]string{"path": "a.txt"}, []string{"reset", "--", "a.txt"}},
		{"unstage_all", nil, []string{"reset", "--", "."}},
		{"commit", map[string]string{"message": "fix: x"}, []string{"commit", "-m", "fix: x"}},
		{"stash_push", nil, []string{"stash", "push", "--", "."}},
		{"stash_push", map[string]string{"message": "wip"}, []string{"stash", "push", "-m", "wip", "--", "."}},
		{"switch_branch", map[string]string{"branch": "dev"}, []string{"switch", "dev"}},
		{"branch_create", map[string]string{"branch": "dev"}, []string{"switch", "-c", "dev"}},
		{"merge", map[string]string{"branch": "dev"}, []string{"merge", "--no-edit", "dev"}},
		{"restore_file", map[string]string{"path": "a.txt"}, []string{"restore", "--worktree", "--", "a.txt"}},
		{"branch_delete", map[string]string{"branch": "dev"}, []string{"branch", "-d", "dev"}},
		{"reset_soft", map[string]string{"rev": "HEAD~1"}, []string{"reset", "--soft", "HEAD~1"}},
		{"reset_hard", map[string]string{"rev": "HEAD"}, []string{"reset", "--hard", "HEAD"}},
		{"clean_dry_run", nil, []string{"clean", "-nd"}},
		{"clean_force", nil, []string{"clean", "-fd"}},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			spec, ok := gitCommandByID(tc.id)
			if !ok {
				require.Nil(t, tc.want, "unexpected id")
				return
			}
			values := map[string]string{}
			for _, p := range spec.Params {
				if tc.params != nil {
					if v, ok := tc.params[p.Name]; ok {
						values[p.Name] = v
						continue
					}
				}
				values[p.Name] = p.Default
				if p.Required && values[p.Name] == "" {
					values[p.Name] = "x"
				}
			}
			argv, err := spec.Build(values)
			require.NoError(t, err)
			require.Equal(t, tc.want, argv)
		})
	}
}

func TestGitCommandParamValidation(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "src", "a.txt"), []byte("a"), 0o644))
	ctx := context.Background()

	validate := func(id string, params map[string]string, ack string) error {
		spec, ok := gitCommandByID(id)
		require.True(t, ok)
		if spec.Confirm != "none" && ack != spec.Confirm {
			return ErrGitCommandParam
		}
		_, err := validateGitCommandParams(ctx, spec, params, root)
		return err
	}

	require.ErrorIs(t, validate("commit", map[string]string{}, "normal"), ErrGitCommandParam)
	require.ErrorIs(t, validate("commit", map[string]string{"message": " ok "}, "normal"), nil)
	require.ErrorIs(t, validate("commit", map[string]string{"message": "m", "extra": "1"}, "normal"), ErrGitCommandParam)
	require.ErrorIs(t, validate("commit", map[string]string{"message": strings.Repeat("x", 2001)}, "normal"), ErrGitCommandParam)
	// The limit counts characters, not bytes: a 2000-character CJK message is
	// 6000 bytes but must still be accepted (the desktop UI counts chars too).
	require.NoError(t, validate("commit", map[string]string{"message": strings.Repeat("中", 2000)}, "normal"))
	require.ErrorIs(t, validate("log", map[string]string{"limit": "0"}, ""), ErrGitCommandParam)
	require.ErrorIs(t, validate("log", map[string]string{"limit": "201"}, ""), ErrGitCommandParam)
	require.ErrorIs(t, validate("log", map[string]string{"limit": "abc"}, ""), ErrGitCommandParam)
	require.ErrorIs(t, validate("diff_stat", map[string]string{"staged": "yes"}, ""), ErrGitCommandParam)
	require.ErrorIs(t, validate("switch_branch", map[string]string{"branch": "-x"}, "normal"), ErrGitCommandParam)
	require.ErrorIs(t, validate("switch_branch", map[string]string{"branch": "bad name"}, "normal"), ErrGitCommandParam)
	require.ErrorIs(t, validate("switch_branch", map[string]string{"branch": "a..b"}, "normal"), ErrGitCommandParam)
	require.ErrorIs(t, validate("reset_soft", map[string]string{"rev": "-x"}, "normal"), ErrGitCommandParam)
	require.ErrorIs(t, validate("reset_soft", map[string]string{"rev": "HEAD:foo"}, "normal"), ErrGitCommandParam)
	require.ErrorIs(t, validate("add_file", map[string]string{"path": ".git/config"}, ""), ErrPathOutsideWorkspace)
	require.ErrorIs(t, validate("add_file", map[string]string{"path": "../x"}, ""), ErrPathOutsideWorkspace)
	require.ErrorIs(t, validate("add_file", map[string]string{"path": "-rf"}, ""), ErrGitCommandParam)
	require.NoError(t, validate("add_file", map[string]string{"path": "src/./a.txt"}, ""))
}

func TestCleanWorkspaceRel(t *testing.T) {
	clean, err := CleanWorkspaceRel("")
	require.NoError(t, err)
	require.Equal(t, "", clean)

	clean, err = CleanWorkspaceRel("src/views/a.js")
	require.NoError(t, err)
	require.Equal(t, "src/views/a.js", clean)

	bad := []string{"..", "../a", "a/../../b", ".git", "a/.git/b", "\x00x"}
	if runtime.GOOS == "windows" {
		// Windows resolves these spellings to the real .git directory.
		bad = append(bad, ".GIT", ".git.", "a/.GiT/b")
	}
	for _, bad := range bad {
		_, err := CleanWorkspaceRel(bad)
		require.ErrorIs(t, err, ErrPathOutsideWorkspace, bad)
	}
}

func TestResolveWorkspacePathSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("s"), 0o644))
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	_, err := ResolveWorkspacePath(root, "escape/secret.txt")
	require.ErrorIs(t, err, ErrPathOutsideWorkspace)
	// Missing files inside the workspace resolve to their joined path.
	got, err := ResolveWorkspacePath(root, "not-yet.txt")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "not-yet.txt"), got)
}

func TestRunGitCommand(t *testing.T) {
	dir := testGitRepo(t)
	b, ws := newGitCommandTestBackend(t, dir)
	ctx := context.Background()

	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644))
	res, err := b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "add_all"})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode)
	require.Equal(t, "git add -A -- .", res.Display)

	res, err = b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "commit", Params: map[string]string{"message": "first"}, Ack: "normal"})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode, res.Stderr)
	require.Contains(t, res.Stdout, "first")

	res, err = b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "status"})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode)
	require.NotContains(t, res.Stdout, "a.txt")

	// A git-level failure is a successful response carrying the exit code.
	res, err = b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "commit", Params: map[string]string{"message": "empty"}, Ack: "normal"})
	require.NoError(t, err)
	require.NotEqual(t, 0, res.ExitCode)
	require.False(t, res.TimedOut)
	require.NotEmpty(t, res.Stdout+res.Stderr)

	// Unknown ids and missing confirmations are errors.
	_, err = b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "nope"})
	require.ErrorIs(t, err, ErrGitCommandUnknown)
	_, err = b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "reset_hard", Params: map[string]string{"rev": "HEAD"}})
	require.ErrorIs(t, err, ErrGitCommandParam)

	// Write commands take the workspace lock.
	lock := GitCommandLockForTest(b, ws.ID)
	lock.Lock()
	_, err = b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "add_all"})
	require.ErrorIs(t, err, ErrGitCommandBusy)
	lock.Unlock()
}

func TestGitCommandLockSharedByWorkspacePath(t *testing.T) {
	dir := testGitRepo(t)
	b, ws := newGitCommandTestBackend(t, dir)
	// A second workspace pointing at the same directory (e.g. one re-created
	// after teardown) must share the write lock, otherwise two mutating git
	// commands could run concurrently in the same repository.
	ws2 := &Workspace{ID: uuid.New().String(), Path: dir}
	SetWorkspaceShutdownFnForTest(ws2, func() {})
	InsertWorkspaceForTest(b, ws2)

	lock := GitCommandLockForTest(b, ws.ID)
	require.Same(t, lock, GitCommandLockForTest(b, ws2.ID))

	lock.Lock()
	_, err := b.RunGitCommand(context.Background(), ws2.ID, proto.GitExecRequest{ID: "add_all"})
	lock.Unlock()
	require.ErrorIs(t, err, ErrGitCommandBusy)
}

func TestRunGitCommandCommitHistory(t *testing.T) {
	dir := testGitRepo(t)
	b, ws := newGitCommandTestBackend(t, dir)
	ctx := context.Background()

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "gone"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gone", "x.txt"), []byte("x\n"), 0o644))
	res, err := b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "add_all"})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode)
	res, err = b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "commit", Params: map[string]string{"message": "add gone"}, Ack: "normal"})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode, res.Stderr)

	res, err = b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "show_commit", Params: map[string]string{"rev": "HEAD"}})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode, res.Stderr)
	require.Contains(t, res.Stdout, "gone/x.txt")

	res, err = b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "commit_detail", Params: map[string]string{"rev": "HEAD"}})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode, res.Stderr)
	parts := strings.SplitN(res.Stdout, "\x00", 7)
	require.Len(t, parts, 7)
	require.Equal(t, "add gone", parts[4])
	require.Contains(t, parts[6], "1\t0\tgone/x.txt")

	res, err = b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "commit_file_diff", Params: map[string]string{"rev": "HEAD", "path": "gone/x.txt"}})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode, res.Stderr)
	require.Contains(t, res.Stdout, "+x")

	// 工作区删除该文件（连同目录）后，仍能查看历史提交里的差异：path 参数不做存在性校验。
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "gone")))
	res, err = b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "add_all"})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode)
	res, err = b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "commit", Params: map[string]string{"message": "remove gone"}, Ack: "normal"})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode, res.Stderr)

	res, err = b.RunGitCommand(ctx, ws.ID, proto.GitExecRequest{ID: "commit_file_diff", Params: map[string]string{"rev": "HEAD~1", "path": "gone/x.txt"}})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode, res.Stderr)
	require.Contains(t, res.Stdout, "+x")
}

func TestQuoteArgs(t *testing.T) {
	require.Equal(t, `commit -m "fix: x"`, quoteArgs([]string{"commit", "-m", "fix: x"}))
	require.Equal(t, `commit -m "a \"b\"\n"`, quoteArgs([]string{"commit", "-m", "a \"b\"\n"}))
	require.Equal(t, `""`, quoteArgs([]string{""}))
}
