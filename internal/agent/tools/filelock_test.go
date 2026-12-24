package tools

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/filetracker"
)

func TestFileWriteLockSerializesSamePath(t *testing.T) {
	t.Parallel()

	var inside atomic.Int32
	var maxInside atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := lockFileWrite("dir/file.txt")
			defer unlock()

			n := inside.Add(1)
			for {
				cur := maxInside.Load()
				if n <= cur || maxInside.CompareAndSwap(cur, n) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			inside.Add(-1)
		}()
	}
	wg.Wait()

	if got := maxInside.Load(); got != 1 {
		t.Fatalf("same-path writers overlapped: max concurrent holders = %d, want 1", got)
	}
}

func TestFileWriteLockDifferentPathsRunConcurrently(t *testing.T) {
	t.Parallel()

	acquired := make(chan string, 2)
	release := make(chan struct{})
	var wg sync.WaitGroup
	for _, path := range []string{"dir/a.txt", "dir/b.txt"} {
		wg.Add(1)
		go func(p string) {
			defer wg.Done()
			unlock := lockFileWrite(p)
			defer unlock()
			acquired <- p
			<-release
		}(path)
	}

	for i := 0; i < 2; i++ {
		select {
		case <-acquired:
		case <-time.After(5 * time.Second):
			close(release)
			wg.Wait()
			t.Fatalf("different paths blocked each other: only %d of 2 locks acquired", i)
		}
	}
	close(release)
	wg.Wait()
}

func TestFileWriteLockDropsEntryOnRelease(t *testing.T) {
	t.Parallel()

	key := filetracker.ReadKey("dir/cleanup.txt")

	unlock := lockFileWrite("dir/cleanup.txt")
	pathWriteLocks.mu.Lock()
	_, held := pathWriteLocks.locks[key]
	pathWriteLocks.mu.Unlock()
	if !held {
		t.Fatal("expected a registry entry while the lock is held")
	}

	unlock()
	pathWriteLocks.mu.Lock()
	_, stillThere := pathWriteLocks.locks[key]
	pathWriteLocks.mu.Unlock()
	if stillThere {
		t.Fatal("registry entry should be dropped once the last holder released it")
	}
}

func TestFileWriteLockKeysByTrackerIdentity(t *testing.T) {
	t.Parallel()

	const path = "dir/Mixed.Case.txt"
	unlock := lockFileWrite(path)
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()

	pathWriteLocks.mu.Lock()
	_, tracked := pathWriteLocks.locks[filetracker.ReadKey(path)]
	pathWriteLocks.mu.Unlock()
	if !tracked {
		t.Fatal("the lock must be registered under filetracker.ReadKey(path)")
	}

	const other = "DIR/MIXED.CASE.TXT"
	if filetracker.ReadKey(other) != filetracker.ReadKey(path) {
		t.Skip("case-sensitive filesystem: differently-cased spellings are distinct files")
	}

	acquired := make(chan struct{})
	go func() {
		release := lockFileWrite(other)
		close(acquired)
		release()
	}()

	select {
	case <-acquired:
		t.Fatal("a differently-cased spelling of a held path acquired the lock concurrently")
	case <-time.After(100 * time.Millisecond):
	}

	unlock()
	released = true
	select {
	case <-acquired:
	case <-time.After(5 * time.Second):
		t.Fatal("the second holder never acquired the lock after release")
	}
}
