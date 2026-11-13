package tools

import (
	"sync"

	"github.com/tigerAgent/tigerAgent/internal/filetracker"
)

// File-mutating tools (edit / multiedit / write) serialize their whole
// read-check-write sequence on a per-path lock, process-wide.
//
// Why: several sessions can run against the same working directory at the same
// time — the desktop client's parallel-sessions mode, and any tool sub-agent,
// which runs in its own session under the same directory. Each tool re-checks
// the file's mtime against its own session's last read before writing, but that
// check and the write itself were not atomic: two sessions could both pass the
// check and then write, so the slower one silently overwrote the faster one
// (and the guard reported nothing, because each session's own view was fresh
// when it looked). Holding the lock across check+write closes that window.
//
// The lock is only contended when two sessions actually touch the same file,
// so single-session work pays nothing beyond one uncontended mutex.
//
// Keys come from filetracker.ReadKey — absolute, cleaned, and folded to lower
// case on volumes that ignore case — i.e. the very identity the read-after-write
// guard uses. A raw absolute path would treat "C:\ws\A.go" and "c:\ws\a.go" as
// two files on Windows and hand out two different locks, reopening the window
// this file exists to close. Separate workspaces therefore share a lock only
// when one working directory is nested inside another (where serializing is
// correct anyway).
//
// Scope: only the tools below take it. bash (sed -i, redirects, rm, git
// checkout), download and MCP tools write without any bookkeeping at all and
// are out of reach here; cross-session conflicts are reduced to those cases by
// the mtime guard plus this lock.
type fileWriteLockRegistry struct {
	mu    sync.Mutex
	locks map[string]*fileWriteLockEntry
}

type fileWriteLockEntry struct {
	// mu is the actual per-path lock; held while a tool rewrites the file.
	mu sync.Mutex
	// refs counts holders + waiters so the entry can be dropped once the path
	// goes quiet again (otherwise long sessions would accumulate one entry per
	// file ever touched).
	refs int
}

var pathWriteLocks = &fileWriteLockRegistry{locks: map[string]*fileWriteLockEntry{}}

// lockFileWrite acquires the write lock for path and returns the release func.
// Callers must call it (defer is fine) — the lock is held across the tool's
// read-check-write sequence, including any permission prompt.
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
