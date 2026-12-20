//go:build stress

package shell

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestStress_TenSessions drives ten concurrent "sessions" through the
// background shell manager the way parallel agent sessions do, and checks the
// updated quota/lifecycle behavior end to end. It is tag-gated because it
// spawns >100 shells and is meant to be run manually:
//
//	go test -tags stress ./internal/shell/ -run TestStress_TenSessions -race -count=1 -v
func TestStress_TenSessions(t *testing.T) {
	const sessions = 10

	manager := GetBackgroundShellManager()
	workingDir := t.TempDir()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		manager.KillAll(ctx)
	})

	// Phase 1: each session runs 10 quick jobs sequentially. That leaves 100
	// finished jobs behind, which used to exhaust the 50-slot registry.
	t.Run("100 finished jobs do not block new work", func(t *testing.T) {
		errs := make(chan error, sessions*10)
		var wg sync.WaitGroup
		for s := range sessions {
			wg.Go(func() {
				sessionID := fmt.Sprintf("stress-session-%d", s)
				for i := range 10 {
					bs, err := manager.Start(t.Context(), sessionID, workingDir, nil, "echo ok", "")
					if err != nil {
						errs <- fmt.Errorf("session %d job %d: %w", s, i, err)
						return
					}
					bs.Wait()
					if _, ok := manager.Get(bs.ID); !ok {
						errs <- fmt.Errorf("session %d job %d (%s) disappeared after completion", s, i, bs.ID)
						return
					}
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		require.Equal(t, 0, manager.RunningCount())
		require.LessOrEqual(t, manager.finished.Len(), MaxFinishedJobs)
	})

	// Phase 2: ten sessions run 4 long jobs each (40 running, under the cap),
	// then we fill to exactly MaxBackgroundJobs and verify the cap still
	// rejects the 51st job and frees a slot after kill.
	t.Run("cap counts running jobs only", func(t *testing.T) {
		errs := make(chan error, 64)
		var started atomic.Int64
		var wg sync.WaitGroup
		for s := range sessions {
			wg.Go(func() {
				sessionID := fmt.Sprintf("stress-sleep-%d", s)
				for range 4 {
					if _, err := manager.Start(t.Context(), sessionID, workingDir, nil, "sleep 30", ""); err != nil {
						errs <- err
						return
					}
					started.Add(1)
				}
			})
		}
		require.Eventually(t, func() bool { return started.Load() == sessions*4 }, 10*time.Second, 10*time.Millisecond,
			"all ten sessions must be able to start their long jobs")

		// Fill to the cap while the sessions above are already running.
		var fillers []string
		for manager.RunningCount() < MaxBackgroundJobs {
			bs, err := manager.Start(t.Context(), "stress-filler", workingDir, nil, "sleep 30", "")
			require.NoError(t, err)
			fillers = append(fillers, bs.ID)
		}

		_, err := manager.Start(t.Context(), "stress-filler", workingDir, nil, "echo blocked", "")
		require.Error(t, err, "cap must reject the job that exceeds MaxBackgroundJobs")
		require.Contains(t, err.Error(), "maximum number of background jobs")

		require.NotEmpty(t, fillers)
		require.NoError(t, manager.Kill(fillers[0]))

		bs, err := manager.Start(t.Context(), "stress-filler", workingDir, nil, "echo after-kill", "")
		require.NoError(t, err, "killing a running job must free a slot")
		bs.Wait()

		for _, id := range fillers[1:] {
			require.NoError(t, manager.Kill(id))
		}
		for s := range sessions {
			manager.KillSession(t.Context(), fmt.Sprintf("stress-sleep-%d", s))
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		require.Equal(t, 0, manager.RunningCount())
	})

	// Phase 3: hammer Get while jobs complete; the running→finished transfer
	// must never expose a missing job.
	t.Run("Get never misses a completing job", func(t *testing.T) {
		var misses atomic.Int64
		var wg sync.WaitGroup
		for s := range sessions {
			wg.Go(func() {
				sessionID := fmt.Sprintf("stress-get-%d", s)
				for range 5 {
					bs, err := manager.Start(t.Context(), sessionID, workingDir, nil, "echo done", "")
					if err != nil {
						t.Errorf("start: %v", err)
						return
					}
					stop := make(chan struct{})
					var watchers sync.WaitGroup
					watchers.Go(func() {
						for {
							select {
							case <-stop:
								return
							default:
								if _, ok := manager.Get(bs.ID); !ok {
									misses.Add(1)
									return
								}
							}
						}
					})
					bs.Wait()
					close(stop)
					watchers.Wait()
				}
			})
		}
		wg.Wait()
		require.Zero(t, misses.Load(), "Get observed a gap between running and finished")
	})

	// Phase 4: deleting one session kills only its jobs.
	t.Run("KillSession is scoped", func(t *testing.T) {
		var a, b []*BackgroundShell
		for i := range 3 {
			sa, err := manager.Start(t.Context(), "stress-del-a", workingDir, nil, "sleep 30", fmt.Sprintf("a-%d", i))
			require.NoError(t, err)
			a = append(a, sa)
			sb, err := manager.Start(t.Context(), "stress-del-b", workingDir, nil, "sleep 30", fmt.Sprintf("b-%d", i))
			require.NoError(t, err)
			b = append(b, sb)
		}

		require.Equal(t, len(a), manager.KillSession(t.Context(), "stress-del-a"))
		for _, bs := range a {
			_, ok := manager.Get(bs.ID)
			require.False(t, ok, "deleted session job %s must be removed", bs.ID)
		}
		for _, bs := range b {
			_, ok := manager.Get(bs.ID)
			require.True(t, ok, "other session job %s must survive", bs.ID)
		}
		for _, bs := range b {
			require.NoError(t, manager.Kill(bs.ID))
		}
	})

	// The error message must point at this session's killable IDs.
	t.Run("limit error lists session job IDs", func(t *testing.T) {
		var ids []string
		for manager.RunningCount() < MaxBackgroundJobs {
			bs, err := manager.Start(t.Context(), "stress-msg", workingDir, nil, "sleep 30", "")
			require.NoError(t, err)
			ids = append(ids, bs.ID)
		}
		_, err := manager.Start(t.Context(), "stress-msg", workingDir, nil, "echo blocked", "")
		require.Error(t, err)
		require.True(t, strings.Contains(err.Error(), ids[0]), "error should mention %s: %v", ids[0], err)
		for _, id := range ids {
			require.NoError(t, manager.Kill(id))
		}
	})
}
