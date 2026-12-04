package context

import (
	"log/slog"
	"sync"
)

// sharedIndexSet is the Rail 3 retrieval state for one data directory.
//
// Every SessionAgent built for a directory recalls from the same rail3.db
// archive, and each hydrated index costs tens of megabytes for an archive of
// only a few megabytes of text (the token maps dwarf the text). A copy per
// agent — the coder agent plus the task sub-agent, which is rebuilt on every
// config revision — therefore multiplied that cost for the lifetime of the
// process. Sharing keeps exactly one copy per directory; it also makes entries
// archived by one agent immediately visible to recall in the others, which
// per-agent copies never did.
//
// Hydration itself is lazy (see ensureLoaded): constructing an agent for an
// idle workspace must not pay for its whole archive. The cost moves to the
// first recall or compaction that actually needs the index.
type sharedIndexSet struct {
	kw   Index
	ent  Index
	refs int
	// loaded marks a SUCCESSFUL hydration. Guarded by loadMu (not a
	// sync.Once): a failed LoadAll must stay retryable, otherwise one
	// transient read error would leave this directory's shared recall empty
	// for the rest of the process.
	loadMu sync.Mutex
	loaded bool
}

var (
	sharedIndexMu sync.Mutex
	sharedIndexes = map[string]*sharedIndexSet{}
)

// newIndexSet returns an unregistered set with empty indexes.
func newIndexSet() *sharedIndexSet {
	return &sharedIndexSet{kw: NewNgramIndex(), ent: NewEntityNgramIndex()}
}

// acquireSharedIndexes returns the process-wide set for key, registering an
// empty one on first use. It never hydrates.
func acquireSharedIndexes(key string) *sharedIndexSet {
	sharedIndexMu.Lock()
	defer sharedIndexMu.Unlock()
	if set, ok := sharedIndexes[key]; ok {
		set.refs++
		return set
	}
	set := newIndexSet()
	set.refs = 1
	sharedIndexes[key] = set
	return set
}

// ensureLoaded hydrates the indexes from store on first use. A load failure is
// logged and left retryable: the next recall or compaction tries again instead
// of treating the archive as permanently empty. store nil (in-memory mode)
// leaves the set to whatever Add calls put in it.
func (s *sharedIndexSet) ensureLoaded(store EntryStore) {
	if store == nil {
		return
	}
	s.loadMu.Lock()
	defer s.loadMu.Unlock()
	if s.loaded {
		return
	}
	entries, err := store.LoadAllErr("")
	if err != nil {
		slog.Warn("rail3: shared index hydration failed; will retry on next use", "error", err)
		return
	}
	for _, se := range entries {
		s.kw.AddPrecomputed(se.Entry, se.Vec)
		s.ent.AddPrecomputed(se.Entry, se.Vec)
	}
	s.loaded = true
}

// release drops one reference; the set is unregistered when it reaches zero.
func (s *sharedIndexSet) release(key string) {
	sharedIndexMu.Lock()
	defer sharedIndexMu.Unlock()
	s.refs--
	if s.refs <= 0 && sharedIndexes[key] == s {
		delete(sharedIndexes, key)
	}
}

// sharedIndexRefs reports how many managers share the indexes for key. Test
// and diagnostics hook.
func sharedIndexRefs(key string) int {
	sharedIndexMu.Lock()
	defer sharedIndexMu.Unlock()
	if set, ok := sharedIndexes[key]; ok {
		return set.refs
	}
	return 0
}
