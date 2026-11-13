package undo

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

// fakeMessages is a minimal message.Service that only answers
// ListUserMessages. Other interface methods panic if called, which is fine
// because the snapshotter only touches ListUserMessages.
type fakeMessages struct {
	message.Service
	users []message.Message
}

func (f *fakeMessages) ListUserMessages(_ context.Context, _ string) ([]message.Message, error) {
	return f.users, nil
}

// runGit runs a git command in dir with author identity pinned.
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(
		os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func newGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@test")
	runGit(t, dir, "config", "user.name", "test")
	// Disable line-ending translation so the test can compare exact bytes
	// regardless of the host's global core.autocrlf setting.
	runGit(t, dir, "config", "core.autocrlf", "false")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("original\n"), 0o644))
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-qm", "initial")
	return dir
}

func TestNonGitRepoSkips(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := NewSnapshotter(dir, t.TempDir(), &fakeMessages{users: []message.Message{{ID: "u1", CreatedAt: 1}}}, 0)
	s.MaybeSnapshot(context.Background())
	rec, err := s.Latest("session-x")
	require.NoError(t, err)
	require.Nil(t, rec)
	require.ErrorIs(t, s.Restore(context.Background(), "session-x", "u1"), ErrNotGit)
}

func TestSnapshotRestoreRoundTrip(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	workingDir := newGitRepo(t)
	indexDir := t.TempDir()
	sessionID := "sess-1"
	anchor := "user-1"
	msgs := &fakeMessages{users: []message.Message{{ID: anchor, CreatedAt: time.Now().Unix()}}}
	s := NewSnapshotter(workingDir, indexDir, msgs, 0)

	// First mutation triggers a snapshot.
	ctx := tools.WithSessionID(context.Background(), sessionID)
	s.MaybeSnapshot(ctx)

	rec, err := s.Latest(sessionID)
	require.NoError(t, err)
	require.NotNil(t, rec)
	require.Equal(t, anchor, rec.Anchor)

	// A second call in the same turn must not create a second checkpoint.
	s.MaybeSnapshot(ctx)
	recs, err := s.Latest(sessionID)
	require.NoError(t, err)
	require.NotNil(t, recs)

	// Mutate the working tree: edit a tracked file and create a new one.
	require.NoError(t, os.WriteFile(filepath.Join(workingDir, "keep.txt"), []byte("changed\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workingDir, "new.txt"), []byte("new\n"), 0o644))

	// Undo restores the tree.
	require.NoError(t, s.Restore(context.Background(), sessionID, anchor))

	got, err := os.ReadFile(filepath.Join(workingDir, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "original\n", string(got), "tracked file should be reverted")

	_, err = os.Stat(filepath.Join(workingDir, "new.txt"))
	require.True(t, os.IsNotExist(err), "file created during the turn should be removed")

	// The checkpoint is consumed.
	s.Remove(sessionID, anchor)
	rec, err = s.Latest(sessionID)
	require.NoError(t, err)
	require.Nil(t, rec)
}

func TestUnbornHeadSnapshot(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	// A freshly `git init`'d repository with NO commits (unborn HEAD) is a
	// common real-world case. Undo must still capture a checkpoint and
	// revert file changes even though there is no HEAD to rewind to.
	workingDir := t.TempDir()
	runGit(t, workingDir, "init", "-q")
	runGit(t, workingDir, "config", "user.email", "test@test")
	runGit(t, workingDir, "config", "user.name", "test")
	runGit(t, workingDir, "config", "core.autocrlf", "false")
	// Intentionally no initial commit.

	indexDir := t.TempDir()
	sessionID := "sess-unborn"
	anchor := "user-unborn"
	msgs := &fakeMessages{users: []message.Message{{ID: anchor, CreatedAt: time.Now().Unix()}}}
	s := NewSnapshotter(workingDir, indexDir, msgs, 0)

	ctx := tools.WithSessionID(context.Background(), sessionID)
	s.MaybeSnapshot(ctx)

	rec, err := s.Latest(sessionID)
	require.NoError(t, err)
	require.NotNil(t, rec, "checkpoint should be created even on an unborn HEAD")
	require.Equal(t, "", rec.PreHead, "unborn HEAD has no preHead to rewind to")

	// Mutate the working tree: create a new file during the turn.
	require.NoError(t, os.WriteFile(filepath.Join(workingDir, "new.txt"), []byte("new\n"), 0o644))

	require.NoError(t, s.Restore(context.Background(), sessionID, anchor))

	_, err = os.Stat(filepath.Join(workingDir, "new.txt"))
	require.True(t, os.IsNotExist(err), "file created during the turn should be removed")
}

func TestSanitize(t *testing.T) {
	t.Parallel()
	require.Equal(t, "abc_123", sanitize("abc:123"))
	require.Equal(t, "session", sanitize(""))
}

// gitOut runs a git command in dir and returns its stdout.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	require.NoError(t, err, "git %v", args)
	return string(out)
}

// gitErrOut runs a git command in dir and returns its stderr, ignoring the exit
// status (used to capture the "broken ref" warning).
func gitErrOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	var stderr bytes.Buffer
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stderr = &stderr
	_ = cmd.Run()
	return stderr.String()
}

// writeRefFile writes a loose ref file verbatim (bypassing git), so a test can
// place a value git would never write itself.
func writeRefFile(t *testing.T, repo, ref, value string) string {
	t.Helper()
	p := filepath.Join(repo, ".git", filepath.FromSlash(ref))
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(value), 0o644))
	return p
}

// TestCleanupBrokenRefsRemovesUnreadableRef reproduces the failure users hit
// after an abrupt kill left a zero-filled ref behind: git reports the ref as
// broken and every `git fetch` / `git pull` in the repository fails with
// "did not send all necessary objects". The startup sweep must remove it while
// leaving healthy refs (and their session directory) untouched.
func TestCleanupBrokenRefsRemovesUnreadableRef(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := newGitRepo(t)
	head := strings.TrimSpace(gitOut(t, dir, "rev-parse", "HEAD"))

	brokenRef := RefNamespace + "/session-1/anchor-1"
	broken := writeRefFile(t, dir, brokenRef, strings.Repeat("\x00", 40)+"\n")
	goodRef := RefNamespace + "/session-1/anchor-2"
	good := writeRefFile(t, dir, goodRef, head+"\n")

	// Fixture check: git does report the broken ref, which is what breaks fetch.
	require.Contains(t, gitErrOut(t, dir, "for-each-ref", RefNamespace), "broken ref")

	_ = NewSnapshotter(dir, t.TempDir(), &fakeMessages{}, 0)

	require.NoFileExists(t, broken)
	require.FileExists(t, good)
	require.Contains(t, gitOut(t, dir, "rev-parse", "--verify", goodRef), head)
	require.Empty(t, gitErrOut(t, dir, "for-each-ref", RefNamespace),
		"no broken ref may remain: git fetch/pull fails while one exists")
}

// TestDropBrokenRefRemovesLooseFile covers the per-ref repair run right after a
// snapshot ref is written: git refuses `update-ref -d` on a broken ref, so the
// loose file has to be deleted directly.
func TestDropBrokenRefRemovesLooseFile(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := newGitRepo(t)
	s := NewSnapshotter(dir, t.TempDir(), &fakeMessages{}, 0)

	ref := RefNamespace + "/session-2/anchor-1"
	p := writeRefFile(t, dir, ref, strings.Repeat("\x00", 40)+"\n")
	s.dropBrokenRef(ref)

	require.NoFileExists(t, p)
	require.NoDirExists(t, filepath.Join(dir, ".git", "refs", "tigerAgent", "undo", "session-2"),
		"the emptied session directory should be pruned")
	require.DirExists(t, filepath.Join(dir, ".git", "refs", "tigerAgent", "undo"))
}

// updateRefErr runs `git update-ref <ref> <sha>` and returns its error, so a
// test can assert whether that ref is currently writable.
func updateRefErr(t *testing.T, dir, ref, sha string) error {
	t.Helper()
	cmd := exec.Command("git", "update-ref", ref, sha)
	cmd.Dir = dir
	return cmd.Run()
}

// TestCleanupBrokenRefsRemovesDanglingRef covers the other half of the repair: a
// ref holding a well-formed object id whose object is gone (pruned object,
// half-copied .git, interrupted repack). git reports it as a bad object and
// aborts fetch/pull the same way. Note the check cannot be `rev-parse --verify`,
// which exits 0 for exactly this case.
func TestCleanupBrokenRefsRemovesDanglingRef(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := newGitRepo(t)
	head := strings.TrimSpace(gitOut(t, dir, "rev-parse", "HEAD"))

	missing := "0123456789012345678901234567890123456789"
	danglingRef := RefNamespace + "/session-3/anchor-1"
	dangling := writeRefFile(t, dir, danglingRef, missing+"\n")
	goodRef := RefNamespace + "/session-3/anchor-2"
	good := writeRefFile(t, dir, goodRef, head+"\n")

	// Fixture check: git aborts on the dangling ref, while `rev-parse --verify`
	// happily reports it as valid — the reason the repair must not use it.
	require.Contains(t, gitErrOut(t, dir, "for-each-ref", RefNamespace), "missing object")
	require.Equal(t, missing, strings.TrimSpace(gitOut(t, dir, "rev-parse", "--verify", danglingRef)))

	_ = NewSnapshotter(dir, t.TempDir(), &fakeMessages{}, 0)

	require.NoFileExists(t, dangling)
	require.FileExists(t, good)
	require.Contains(t, gitOut(t, dir, "rev-parse", "--verify", goodRef), head)
	require.Empty(t, gitErrOut(t, dir, "for-each-ref", RefNamespace))
}

// TestCleanupStaleLocksRemovesOnlyOldLocks: a lock left behind by a crashed git
// write blocks every later write to that ref ("Unable to create '...lock': File
// exists"), so the sweep has to drop it — but only once it is old enough that no
// live git process can still own it.
func TestCleanupStaleLocksRemovesOnlyOldLocks(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := newGitRepo(t)
	head := strings.TrimSpace(gitOut(t, dir, "rev-parse", "HEAD"))

	oldRef := RefNamespace + "/session-4/anchor-1"
	writeRefFile(t, dir, oldRef, head+"\n")
	oldLock := writeRefFile(t, dir, oldRef+".lock", head+"\n")
	past := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(oldLock, past, past))

	freshRef := RefNamespace + "/session-5/anchor-1"
	writeRefFile(t, dir, freshRef, head+"\n")
	freshLock := writeRefFile(t, dir, freshRef+".lock", head+"\n")

	// Fixture check: the stale lock makes that ref unwritable.
	require.Error(t, updateRefErr(t, dir, oldRef, head))

	_ = NewSnapshotter(dir, t.TempDir(), &fakeMessages{}, 0)

	require.NoFileExists(t, oldLock)
	require.FileExists(t, freshLock, "a lock young enough to belong to a live git process must stay")
	require.NoError(t, updateRefErr(t, dir, oldRef, head), "the ref must be writable again after the sweep")
}

func TestIsSingleRefComponent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		id   string
		want bool
	}{
		{"0f3c1a2e-1111-2222-3333-444455556666", true},
		{"session_1", true},
		{"", false},
		{".", false},
		{"..", false},
		{"../../heads", false},
		{"a/b", false},
		{`a\b`, false},
	}

	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isSingleRefComponent(tt.id))
		})
	}
}
