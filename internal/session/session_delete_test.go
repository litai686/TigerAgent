package session

import (
	"testing"

	"github.com/admAgent/admAgent/internal/db"
	"github.com/stretchr/testify/require"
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
	}))

	rows, err := q.ListSessionReadFiles(t.Context(), created.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1, "precondition: one read_files row exists")

	require.NoError(t, sessions.Delete(t.Context(), created.ID))

	rows, err = q.ListSessionReadFiles(t.Context(), created.ID)
	require.NoError(t, err)
	require.Empty(t, rows, "read_files must be purged when the session is deleted")
}
