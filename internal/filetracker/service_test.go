package filetracker

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/db"
)

type testEnv struct {
	ctx  context.Context
	conn *sql.DB
	q    *db.Queries
	svc  Service
}

func setupTest(t *testing.T) *testEnv {
	t.Helper()

	conn, err := db.Connect(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	q := db.New(conn)
	return &testEnv{
		ctx:  t.Context(),
		conn: conn,
		q:    q,
		svc:  NewService(q),
	}
}

func (e *testEnv) createSession(t *testing.T, sessionID string) {
	t.Helper()
	_, err := e.q.CreateSession(e.ctx, db.CreateSessionParams{
		ID:    sessionID,
		Title: "Test Session",
	})
	require.NoError(t, err)
}

func TestService_RecordRead(t *testing.T) {
	env := setupTest(t)

	sessionID := "test-session-1"
	path := "/path/to/file.go"
	env.createSession(t, sessionID)

	env.svc.RecordRead(env.ctx, sessionID, path)

	lastRead := env.svc.LastReadTime(env.ctx, sessionID, path)
	require.False(t, lastRead.IsZero(), "expected non-zero time after recording read")
	require.WithinDuration(t, time.Now(), lastRead, 2*time.Second)
}

func TestService_LastReadTime_NotFound(t *testing.T) {
	env := setupTest(t)

	lastRead := env.svc.LastReadTime(env.ctx, "nonexistent-session", "/nonexistent/path")
	require.True(t, lastRead.IsZero(), "expected zero time for unread file")
}

func TestService_RecordRead_UpdatesTimestamp(t *testing.T) {
	env := setupTest(t)

	sessionID := "test-session-2"
	path := "/path/to/file.go"
	env.createSession(t, sessionID)

	env.svc.RecordRead(env.ctx, sessionID, path)
	firstRead := env.svc.LastReadTime(env.ctx, sessionID, path)
	require.False(t, firstRead.IsZero())

	synctest.Test(t, func(t *testing.T) {
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		env.svc.RecordRead(env.ctx, sessionID, path)
		secondRead := env.svc.LastReadTime(env.ctx, sessionID, path)

		require.False(t, secondRead.Before(firstRead), "second read time should not be before first")
	})
}

func TestService_RecordRead_DifferentSessions(t *testing.T) {
	env := setupTest(t)

	path := "/shared/file.go"
	session1, session2 := "session-1", "session-2"
	env.createSession(t, session1)
	env.createSession(t, session2)

	env.svc.RecordRead(env.ctx, session1, path)

	lastRead1 := env.svc.LastReadTime(env.ctx, session1, path)
	require.False(t, lastRead1.IsZero())

	lastRead2 := env.svc.LastReadTime(env.ctx, session2, path)
	require.True(t, lastRead2.IsZero(), "session 2 should not see session 1's read")
}

func TestService_RecordRead_DifferentPaths(t *testing.T) {
	env := setupTest(t)

	sessionID := "test-session-3"
	path1, path2 := "/path/to/file1.go", "/path/to/file2.go"
	env.createSession(t, sessionID)

	env.svc.RecordRead(env.ctx, sessionID, path1)

	lastRead1 := env.svc.LastReadTime(env.ctx, sessionID, path1)
	require.False(t, lastRead1.IsZero())

	lastRead2 := env.svc.LastReadTime(env.ctx, sessionID, path2)
	require.True(t, lastRead2.IsZero(), "path2 should not be recorded")
}

func TestService_KeyStableAcrossCwd(t *testing.T) {
	env := setupTest(t)

	sessionID := "test-session-cwd"
	env.createSession(t, sessionID)

	// The read key used to be the path relative to the server process working
	// directory. That directory differs between launch modes (the binary
	// directory on Windows, the --cwd workspace after os.Chdir, another
	// instance's directory), so a file read under one of them was invisible
	// from another and edit/multiedit rejected files the agent had already
	// viewed.
	file := filepath.Join(t.TempDir(), "file.go")
	require.NoError(t, os.WriteFile(file, []byte("package main\n"), 0o644))

	t.Chdir(t.TempDir())
	env.svc.RecordRead(env.ctx, sessionID, file)

	t.Chdir(t.TempDir())
	lastRead := env.svc.LastReadTime(env.ctx, sessionID, file)
	require.False(t, lastRead.IsZero(), "a read must be found regardless of the process working directory")
}

// TestFilesystemIgnoresCase_MatchesFilesystem pins the probe to reality: the
// answer decides whether two spellings of one path share a read key, so folding
// a case-sensitive volume would let a read of one file cover another.
func TestFilesystemIgnoresCase_MatchesFilesystem(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file.go")
	require.NoError(t, os.WriteFile(file, []byte("package main\n"), 0o644))

	require.Equal(t, fsIgnoresCase(t, file), filesystemIgnoresCase(file))
}

func TestReadKeyRespectsFilesystemCase(t *testing.T) {
	file := filepath.Join(t.TempDir(), "Case.go")
	require.NoError(t, os.WriteFile(file, []byte("package main\n"), 0o644))

	sameKey := readKey(file) == readKey(strings.ToUpper(file))
	require.Equal(t, fsIgnoresCase(t, file), sameKey,
		"case is only folded when the volume ignores it")
}

func TestService_CaseInsensitiveLookup(t *testing.T) {
	env := setupTest(t)

	sessionID := "test-session-case"
	env.createSession(t, sessionID)

	file := filepath.Join(t.TempDir(), "sub", "file.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
	require.NoError(t, os.WriteFile(file, []byte("package sub\n"), 0o644))
	if !fsIgnoresCase(t, file) {
		t.Skip("volume is case sensitive, so differently cased paths are different files")
	}

	env.svc.RecordRead(env.ctx, sessionID, strings.ToUpper(file))
	require.False(t, env.svc.LastReadTime(env.ctx, sessionID, file).IsZero(),
		"paths that differ only in case must share one key")
}

// fsIgnoresCase reports how the volume holding path really behaves, by asking
// the file system for a case-flipped spelling of a directory this helper creates
// next to it (t.TempDir's own leaf name has no letter to flip on Windows).
func fsIgnoresCase(t *testing.T, path string) bool {
	t.Helper()

	probe := filepath.Join(filepath.Dir(path), "CaseProbe")
	require.NoError(t, os.MkdirAll(probe, 0o755))

	probeInfo, err := os.Stat(probe)
	require.NoError(t, err)
	flippedInfo, err := os.Stat(flipLastLetterCase(probe))
	if err != nil {
		return false
	}
	return os.SameFile(probeInfo, flippedInfo)
}

func TestVolumeRoot(t *testing.T) {
	sep := string(filepath.Separator)
	cases := []struct {
		in   string
		want string
	}{
		{filepath.Join(sep, "Users", "x", "proj", "f.go"), sep + "Users"},
		{filepath.Join(sep, "Volumes", "Ext", "proj", "f.go"), sep + filepath.Join("Volumes", "Ext")},
		{filepath.Join(sep, "System", "Volumes", "Data", "Users", "x", "f.go"), sep + filepath.Join("System", "Volumes", "Data")},
		{filepath.Join(sep, "private", "var", "tmp", "f.go"), sep + "private"},
		{sep, sep},
	}

	for _, tc := range cases {
		require.Equal(t, tc.want, volumeRoot(tc.in), "input %q", tc.in)
		require.True(t, strings.HasPrefix(tc.in, tc.want), "root must be a prefix of %q", tc.in)
	}
}

func TestService_ListReadFiles_AbsolutePaths(t *testing.T) {
	env := setupTest(t)

	sessionID := "test-session-list"
	env.createSession(t, sessionID)

	file := filepath.Join(t.TempDir(), "listed.go")
	require.NoError(t, os.WriteFile(file, []byte("package main\n"), 0o644))
	env.svc.RecordRead(env.ctx, sessionID, file)

	paths, err := env.svc.ListReadFiles(env.ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Clean(file)}, paths)
}

// TestService_ListReadFiles_SkipsKeylessLegacyRows keeps the displayed list in
// sync with the reads the guard honours: rows without a key are invisible to
// LastReadTime, so listing them would show one file twice.
func TestService_ListReadFiles_SkipsKeylessLegacyRows(t *testing.T) {
	env := setupTest(t)

	sessionID := "test-session-legacy-list"
	env.createSession(t, sessionID)

	env.insertKeylessRead(t, sessionID, filepath.Join("..", "..", "src", "legacy.go"), time.Now().Unix())

	paths, err := env.svc.ListReadFiles(env.ctx, sessionID)
	require.NoError(t, err)
	require.Empty(t, paths, "key-less rows are not reads the guard can honour")
}

// TestService_AdoptsKeylessLegacyRow covers the compatibility contract with
// older binaries and pre-existing databases: a row without a path_key (the
// column is new) must not break the new keyed lookup, and the next read of that
// file replaces it instead of leaving a duplicate behind.
func TestService_AdoptsKeylessLegacyRow(t *testing.T) {
	env := setupTest(t)

	sessionID := "test-session-legacy"
	env.createSession(t, sessionID)

	file := filepath.Join(t.TempDir(), "legacy.go")
	require.NoError(t, os.WriteFile(file, []byte("package main\n"), 0o644))

	env.insertKeylessRead(t, sessionID, canonicalPath(file), time.Now().Unix()-60)
	require.True(t, env.svc.LastReadTime(env.ctx, sessionID, file).IsZero(),
		"a key-less row is invisible to the keyed lookup")

	env.svc.RecordRead(env.ctx, sessionID, file)
	require.False(t, env.svc.LastReadTime(env.ctx, sessionID, file).IsZero())

	paths, err := env.svc.ListReadFiles(env.ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Clean(file)}, paths,
		"the key-less row must be replaced rather than duplicated")
}

// insertKeylessRead writes a row the way an older binary does: no path_key.
func (e *testEnv) insertKeylessRead(t *testing.T, sessionID, path string, readAt int64) {
	t.Helper()

	_, err := e.conn.ExecContext(e.ctx,
		"INSERT INTO read_files (session_id, path, read_at) VALUES (?, ?, ?)",
		sessionID, path, readAt)
	require.NoError(t, err)
}

// TestService_RecordWrite covers the tracker used by the parallel-sessions
// hint: a write by one session must be visible to another session looking up
// the same file, while each session's own write is not an "other session".
func TestService_RecordWrite(t *testing.T) {
	env := setupTest(t)
	file := filepath.Join(t.TempDir(), "shared.go")
	require.NoError(t, os.WriteFile(file, []byte("package main\n"), 0o644))

	// Unknown path: nothing recorded yet.
	_, _, ok := env.svc.LastWriteBy(file)
	require.False(t, ok)

	env.svc.RecordWrite("session-1", file)
	other, at, ok := env.svc.LastWriteBy(file)
	require.True(t, ok)
	require.Equal(t, "session-1", other)
	require.False(t, at.IsZero())

	// A later write by another session replaces the mark.
	env.svc.RecordWrite("session-2", file)
	other, _, ok = env.svc.LastWriteBy(file)
	require.True(t, ok)
	require.Equal(t, "session-2", other)

	// Paths are matched by the same identity as reads (absolute, cleaned), so a
	// relative spelling of the same file sees the mark.
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(filepath.Dir(file)))
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	_, _, ok = env.svc.LastWriteBy(filepath.Base(file))
	require.True(t, ok, "relative spelling must resolve to the same write mark")
}

// TestService_LastWriteByExpires verifies old marks stop being reported, so a
// stale write from earlier in the session never triggers a misleading hint.
func TestService_LastWriteByExpires(t *testing.T) {
	env := setupTest(t)
	file := filepath.Join(t.TempDir(), "old.go")

	synctest.Test(t, func(t *testing.T) {
		env.svc.RecordWrite("session-1", file)
		_, _, ok := env.svc.LastWriteBy(file)
		require.True(t, ok)

		time.Sleep(writeMarkTTL + time.Minute)
		synctest.Wait()

		_, _, ok = env.svc.LastWriteBy(file)
		require.False(t, ok, "marks older than the TTL must not be reported")
	})
}

// TestService_RecordWriteIgnoresEmptyInput keeps the tracker clean when the
// session or path is unknown (tool call without a session context).
func TestService_RecordWriteIgnoresEmptyInput(t *testing.T) {
	env := setupTest(t)
	file := filepath.Join(t.TempDir(), "empty-input.go")

	env.svc.RecordWrite("", file)
	env.svc.RecordWrite("session-1", "")

	_, _, ok := env.svc.LastWriteBy(file)
	require.False(t, ok)
}
