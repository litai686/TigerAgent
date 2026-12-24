package tools

import (
	"sync"

	"github.com/tigerAgent/tigerAgent/internal/filetracker"
)

type fileWriteLockRegistry struct {
	mu    sync.Mutex
	locks map[string]*fileWriteLockEntry
}

type fileWriteLockEntry struct {
	mu   sync.Mutex
	refs int
}

var pathWriteLocks = &fileWriteLockRegistry{locks: map[string]*fileWriteLockEntry{}}

func lockFileWrite(path string) func() {
	key := filetracker.ReadKey(path)

	pathWriteLocks.mu.Lock()
	entry, ok := pathWriteLocks.locks[key]
	if !ok {
		entry = &fileWriteLockEntry{}
		pathWriteLocks.locks[key] = entry
	}
	entry.refs++
	pathWriteLocks.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		pathWriteLocks.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(pathWriteLocks.locks, key)
		}
		pathWriteLocks.mu.Unlock()
	}
}
