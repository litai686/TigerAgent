package context

import (
	"log/slog"
	"sync"
)

type sharedIndexSet struct {
	kw     Index
	ent    Index
	refs   int
	loadMu sync.Mutex
	loaded bool
}

var (
	sharedIndexMu sync.Mutex
	sharedIndexes = map[string]*sharedIndexSet{}
)

func newIndexSet() *sharedIndexSet {
	return &sharedIndexSet{kw: NewNgramIndex(), ent: NewEntityNgramIndex()}
}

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

func (s *sharedIndexSet) release(key string) {
	sharedIndexMu.Lock()
	defer sharedIndexMu.Unlock()
	s.refs--
	if s.refs <= 0 && sharedIndexes[key] == s {
		delete(sharedIndexes, key)
	}
}

func sharedIndexRefs(key string) int {
	sharedIndexMu.Lock()
	defer sharedIndexMu.Unlock()
	if set, ok := sharedIndexes[key]; ok {
		return set.refs
	}
	return 0
}
