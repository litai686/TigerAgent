package session

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/db"
)

// TestDeleteCascadesReadFiles verifies that deleting a session also removes
// its read_files rows. Previously read_files was never purged on session
// delete, leaking rows forever (see the deletion-path gap investigation).
func TestDeleteCascadesReadFiles(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)
	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)

	// Record a file read for this session directly via the DB layer.
	q := db.New(conn)
	require.NoError(t, q.RecordFileRead(t.Context(), db.RecordFileReadParams{
		SessionID: created.ID,
		Path:      "/tmp/leak.go",
		PathKey:   "/tmp/leak.go",
	}))
	rows, err := q.ListSessionReadFiles(t.Context(), created.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1, "precondition: one read_files row exists")

	require.NoError(t, sessions.Delete(t.Context(), created.ID))

	rows, err = q.ListSessionReadFiles(t.Context(), created.ID)
	require.NoError(t, err)
	require.Empty(t, rows, "read_files must be purged when the session is deleted")
}

// TestDeleteReadFilesFromKeepsOlderReads covers the rollback path: only the
// reads written by the undone turn are dropped. Wiping every row made edits
// fail with "you must read the file before editing it" for files whose view was
// still part of the messages that survive the rollback.
func TestDeleteReadFilesFromKeepsOlderReads(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)
	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)

	// Insert rows with explicit timestamps: the read_at column only has second
	// resolution, so letting the clock decide would not separate the two rows.
	insertRead := func(path string, readAt int64) {
		t.Helper()
		_, execErr := conn.ExecContext(t.Context(),
			"INSERT INTO read_files (session_id, path, path_key, read_at) VALUES (?, ?, ?, ?)",
			created.ID, path, path, readAt)
		require.NoError(t, execErr)
	}

	kept, undone := "/tmp/kept.go", "/tmp/undone.go"
	cutoff := time.Now().Unix()
	insertRead(kept, cutoff-10)
	insertRead(undone, cutoff)

	require.NoError(t, sessions.DeleteReadFilesFrom(t.Context(), created.ID, cutoff))

	q := db.New(conn)
	rows, err := q.ListSessionReadFiles(t.Context(), created.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1, "only reads written before the cut-off survive a rollback")
	require.Equal(t, kept, rows[0].Path)
}
