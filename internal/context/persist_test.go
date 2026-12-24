package context

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func saveEntry(t *testing.T, s *SQLiteStore, sessionID, id string) {
	t.Helper()
	s.Save(Entry{ID: id, SessionID: sessionID, Text: "archived " + id, Turn: 0, CreatedAt: 0}, nil)
}

func TestSQLiteStore_Delete(t *testing.T) {
	store, err := NewSQLiteStore(t.TempDir())
	require.NoError(t, err)
	defer store.Close()

	saveEntry(t, store, "a", "1")
	saveEntry(t, store, "a", "2")
	saveEntry(t, store, "b", "3")

	require.NoError(t, store.Delete("a"))

	require.Empty(t, store.LoadAll("a"))
	require.Len(t, store.LoadAll("b"), 1)
	require.Len(t, store.LoadAll(""), 1)
}

func TestSQLiteStore_PruneOrphans(t *testing.T) {
	store, err := NewSQLiteStore(t.TempDir())
	require.NoError(t, err)
	defer store.Close()

	saveEntry(t, store, "a", "1")
	saveEntry(t, store, "b", "2")
	saveEntry(t, store, "c", "3")

	n, err := store.PruneOrphans([]string{"a", "b"})
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	require.Len(t, store.LoadAll("a"), 1)
	require.Len(t, store.LoadAll("b"), 1)
	require.Empty(t, store.LoadAll("c"))
	require.Len(t, store.LoadAll(""), 2)
}

func TestSQLiteStore_PruneOrphans_EmptyKeepsAll(t *testing.T) {
	store, err := NewSQLiteStore(t.TempDir())
	require.NoError(t, err)
	defer store.Close()

	saveEntry(t, store, "a", "1")
	saveEntry(t, store, "b", "2")

	n, err := store.PruneOrphans(nil)
	require.NoError(t, err)
	require.Equal(t, int64(0), n)
	require.Len(t, store.LoadAll(""), 2)
}

func TestPurgeSessionArchive(t *testing.T) {
	dir := t.TempDir()
	store, err := NewSQLiteStore(dir)
	require.NoError(t, err)
	saveEntry(t, store, "a", "1")
	saveEntry(t, store, "b", "2")
	require.NoError(t, store.Close())

	require.NoError(t, PurgeSessionArchive(dir, "a"))

	reopened, err := NewSQLiteStore(dir)
	require.NoError(t, err)
	defer reopened.Close()
	require.Empty(t, reopened.LoadAll("a"))
	require.Len(t, reopened.LoadAll("b"), 1)
}

func TestPurgeSessionArchive_EmptyDirIsNoop(t *testing.T) {
	require.NoError(t, PurgeSessionArchive("", "whatever"))
}
