package context

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSharedIndexesReuseOneHydration(t *testing.T) {
	dir := t.TempDir()
	store, err := NewSQLiteStore(dir)
	require.NoError(t, err)
	defer store.Close()
	store.Save(Entry{ID: "e1", SessionID: "s1", Text: "rail three archive entry", Turn: 0}, nil)

	key := "shared-test-key"
	m1 := NewManagerWithStoreKey(store, key)
	require.Equal(t, 1, sharedIndexRefs(key))

	m2 := NewManagerWithStoreKey(store, key)
	require.Equal(t, 2, sharedIndexRefs(key))
	require.True(t, m1.Index == m2.Index, "same data dir must share one index")
	require.True(t, m1.EntityIndex == m2.EntityIndex)

	// Hydration is lazy: construction alone must leave the indexes empty.
	require.Empty(t, m1.Index.Search("s1", "archive entry", 10))

	// First recall hydrates from the store and both managers see the entry.
	found := m2.Recall("s1", "archive entry", 10)
	require.Len(t, found, 1)
	require.Equal(t, "e1", found[0].ID)

	// Entries added through one manager are visible through the other.
	m1.Index.Add(Entry{ID: "e2", SessionID: "s2", Text: "second archived entry"})
	found = m2.Recall("s2", "second archived", 10)
	require.Len(t, found, 1)
	require.Equal(t, "e2", found[0].ID)

	require.NoError(t, m1.Close())
	require.NoError(t, m1.Close())
	require.Equal(t, 1, sharedIndexRefs(key))

	require.NoError(t, m2.Close())
	require.Equal(t, 0, sharedIndexRefs(key))
}

func TestPrivateIndexesAreNotShared(t *testing.T) {
	dir := t.TempDir()
	store, err := NewSQLiteStore(dir)
	require.NoError(t, err)
	defer store.Close()

	m := NewManagerWithStore(store)
	defer m.Close()
	require.Equal(t, 0, sharedIndexRefs(""))

	m.Index.Add(Entry{ID: "x", SessionID: "s", Text: "private"})
	require.Empty(t, NewManagerWithStore(store).Recall("s", "private", 10))
}

// gatedStore blocks LoadAllErr until the test releases it and counts
// hydrations.
type gatedStore struct {
	loads   atomic.Int32
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *gatedStore) LoadAll(string) []StoredEntry { return nil }

func (s *gatedStore) LoadAllErr(string) ([]StoredEntry, error) {
	s.loads.Add(1)
	s.once.Do(func() { close(s.started) })
	<-s.release
	return nil, nil
}

func (s *gatedStore) Save(Entry, []float32)                   {}
func (s *gatedStore) LoadByTurns(string, []int) []StoredEntry { return nil }
func (s *gatedStore) Delete(string) error                     { return nil }
func (s *gatedStore) PruneOrphans([]string) (int64, error)    { return 0, nil }
func (s *gatedStore) Close() error                            { return nil }

// flakyStore fails the first LoadAllErr and succeeds afterwards.
type flakyStore struct {
	calls   atomic.Int32
	entries []StoredEntry
}

func (s *flakyStore) LoadAll(sessionID string) []StoredEntry {
	entries, _ := s.LoadAllErr(sessionID)
	return entries
}

func (s *flakyStore) LoadAllErr(string) ([]StoredEntry, error) {
	if s.calls.Add(1) == 1 {
		return nil, errors.New("transient read failure")
	}
	return s.entries, nil
}

func (s *flakyStore) Save(Entry, []float32)                   {}
func (s *flakyStore) LoadByTurns(string, []int) []StoredEntry { return nil }
func (s *flakyStore) Delete(string) error                     { return nil }
func (s *flakyStore) PruneOrphans([]string) (int64, error)    { return 0, nil }
func (s *flakyStore) Close() error                            { return nil }

// TestSharedIndexesRetryAfterLoadFailure: a transient hydration failure must
// not mark the shared index as loaded — the next recall retries instead of
// silently losing the whole archive for the workspace's lifetime.
func TestSharedIndexesRetryAfterLoadFailure(t *testing.T) {
	store := &flakyStore{entries: []StoredEntry{{
		Entry: Entry{ID: "e1", SessionID: "s", Text: "retry hydration"},
	}}}
	key := "retry-key"
	m := NewManagerWithStoreKey(store, key)
	defer m.Close()

	require.Empty(t, m.Recall("s", "retry hydration", 10))
	require.Len(t, m.Recall("s", "retry hydration", 10), 1)
	require.EqualValues(t, 2, store.calls.Load())
}

// TestSharedIndexesRetryDoesNotDuplicateAdd pins the failure path this shared
// set must survive: an entry added while the archive read was failing is
// replayed by the retried hydration. Both indexes must replace it by ID, not
// append a second copy.
func TestSharedIndexesRetryDoesNotDuplicateAdd(t *testing.T) {
	entry := Entry{ID: "e1", SessionID: "s", Text: "retry hydration TraceID"}
	store := &flakyStore{entries: []StoredEntry{{Entry: entry}}}
	key := "retry-dup-key"
	m := NewManagerWithStoreKey(store, key)
	defer m.Close()

	// First hydration fails; the entry is indexed in memory and saved by the
	// caller (a no-op on flakyStore, exactly what the retry replay simulates).
	m.addIndexed(entry)
	require.EqualValues(t, 1, store.calls.Load())

	// Retry hydration from the store.
	m.Recall("s", "retry hydration", 10)
	require.EqualValues(t, 2, store.calls.Load())

	ix := m.EntityIndex.(*EntityNgramIndex)
	require.Len(t, ix.docs, 1, "retry must not duplicate the entity document")
	ranked := ix.RankedSearch("s", "TraceID", 10)
	require.Len(t, ranked, 1)
}

// TestSharedIndexesHydrateOnceUnderConcurrency pins the lazy dual path: two
// managers that recall at the same time hydrate the archive exactly once.
func TestSharedIndexesHydrateOnceUnderConcurrency(t *testing.T) {
	store := &gatedStore{started: make(chan struct{}), release: make(chan struct{})}
	key := "concurrent-key"

	m1 := NewManagerWithStoreKey(store, key)
	m2 := NewManagerWithStoreKey(store, key)
	require.EqualValues(t, 0, store.loads.Load(), "construction must not hydrate")

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		m1.ensureIndexesLoaded()
	}()
	go func() {
		defer wg.Done()
		m2.ensureIndexesLoaded()
	}()

	<-store.started
	close(store.release)
	wg.Wait()

	require.EqualValues(t, 1, store.loads.Load())
	require.Equal(t, 2, sharedIndexRefs(key))
	require.True(t, m1.Index == m2.Index)
	require.True(t, m1.EntityIndex == m2.EntityIndex)

	require.NoError(t, m1.Close())
	require.NoError(t, m2.Close())
	require.Equal(t, 0, sharedIndexRefs(key))
}
