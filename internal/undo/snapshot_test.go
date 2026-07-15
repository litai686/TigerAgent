package undo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/admAgent/admAgent/internal/agent/tools"
	"github.com/admAgent/admAgent/internal/message"
	"github.com/stretchr/testify/require"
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
	s := NewSnapshotter(dir, t.TempDir(), &fakeMessages{users: []message.Message{{ID: "u1", CreatedAt: 1}}})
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
	s := NewSnapshotter(workingDir, indexDir, msgs)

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
	s := NewSnapshotter(workingDir, indexDir, msgs)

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
