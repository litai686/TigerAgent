package shell

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBackgroundShellManager_Start(t *testing.T) {
	t.Skip("Skipping this until I figure out why its flaky")
	t.Parallel()

	ctx := t.Context()
	workingDir := t.TempDir()
	manager := newBackgroundShellManager()

	bgShell, err := manager.Start(ctx, "test-session", workingDir, nil, "echo 'hello world'", "")
	if err != nil {
		t.Fatalf("failed to start background shell: %v", err)
	}

	if bgShell.ID == "" {
		t.Error("expected shell ID to be non-empty")
	}

	// Wait for the command to complete
	bgShell.Wait()

	stdout, stderr, done, err := bgShell.GetOutput()
	if !done {
		t.Error("expected shell to be done")
	}

	if err != nil {
		t.Errorf("expected no error, got: %v", err)
	}

	if !strings.Contains(stdout, "hello world") {
		t.Errorf("expected stdout to contain 'hello world', got: %s", stdout)
	}

	if stderr != "" {
		t.Errorf("expected empty stderr, got: %s", stderr)
	}
}

func TestBackgroundShellManager_Get(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	workingDir := t.TempDir()
	manager := newBackgroundShellManager()

	bgShell, err := manager.Start(ctx, "test-session", workingDir, nil, "echo 'test'", "")
	if err != nil {
		t.Fatalf("failed to start background shell: %v", err)
	}

	// Retrieve the shell
	retrieved, ok := manager.Get(bgShell.ID)
	if !ok {
		t.Error("expected to find the background shell")
	}

	if retrieved.ID != bgShell.ID {
		t.Errorf("expected shell ID %s, got %s", bgShell.ID, retrieved.ID)
	}

	// Clean up
	manager.Kill(bgShell.ID)
}

func TestBackgroundShellManager_Kill(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	workingDir := t.TempDir()
	manager := newBackgroundShellManager()

	// Start a long-running command
	bgShell, err := manager.Start(ctx, "test-session", workingDir, nil, "sleep 10", "")
	if err != nil {
		t.Fatalf("failed to start background shell: %v", err)
	}

	// Kill it
	err = manager.Kill(bgShell.ID)
	if err != nil {
		t.Errorf("failed to kill background shell: %v", err)
	}

	// Verify it's no longer in the manager
	_, ok := manager.Get(bgShell.ID)
	if ok {
		t.Error("expected shell to be removed after kill")
	}

	// Verify the shell is done
	if !bgShell.IsDone() {
		t.Error("expected shell to be done after kill")
	}
}

func TestBackgroundShellManager_KillNonExistent(t *testing.T) {
	t.Parallel()

	manager := newBackgroundShellManager()

	err := manager.Kill("non-existent-id")
	if err == nil {
		t.Error("expected error when killing non-existent shell")
	}
}

func TestBackgroundShell_IsDone(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	workingDir := t.TempDir()
	manager := newBackgroundShellManager()

	bgShell, err := manager.Start(ctx, "test-session", workingDir, nil, "echo 'quick'", "")
	if err != nil {
		t.Fatalf("failed to start background shell: %v", err)
	}

	// Wait for the command to complete (Windows is slower to spin up).
	require.Eventually(t, bgShell.IsDone, 5*time.Second, 50*time.Millisecond, "expected shell to be done")

	// Clean up
	manager.Kill(bgShell.ID)
}

func TestBackgroundShell_WithBlockFuncs(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	workingDir := t.TempDir()
	manager := newBackgroundShellManager()

	blockFuncs := []BlockFunc{
		CommandsBlocker([]string{"curl", "wget"}),
	}

	bgShell, err := manager.Start(ctx, "test-session", workingDir, blockFuncs, "curl example.com", "")
	if err != nil {
		t.Fatalf("failed to start background shell: %v", err)
	}

	// Wait for the command to complete
	bgShell.Wait()

	stdout, stderr, done, execErr := bgShell.GetOutput()
	if !done {
		t.Error("expected shell to be done")
	}

	// The command should have been blocked
	output := stdout + stderr
	if !strings.Contains(output, "not allowed") && execErr == nil {
		t.Errorf("expected command to be blocked, got stdout: %s, stderr: %s, err: %v", stdout, stderr, execErr)
	}

	// Clean up
	manager.Kill(bgShell.ID)
}

func TestBackgroundShellManager_List(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping flacky test on windows")
	}

	t.Parallel()

	ctx := t.Context()
	workingDir := t.TempDir()
	manager := newBackgroundShellManager()

	// Start two shells
	bgShell1, err := manager.Start(ctx, "test-session", workingDir, nil, "sleep 1", "")
	if err != nil {
		t.Fatalf("failed to start first background shell: %v", err)
	}

	bgShell2, err := manager.Start(ctx, "test-session", workingDir, nil, "sleep 1", "")
	if err != nil {
		t.Fatalf("failed to start second background shell: %v", err)
	}

	ids := manager.List()

	// Check that both shells are in the list
	found1 := false
	found2 := false
	for _, id := range ids {
		if id == bgShell1.ID {
			found1 = true
		}
		if id == bgShell2.ID {
			found2 = true
		}
	}

	if !found1 {
		t.Errorf("expected to find shell %s in list", bgShell1.ID)
	}
	if !found2 {
		t.Errorf("expected to find shell %s in list", bgShell2.ID)
	}

	// Clean up
	manager.Kill(bgShell1.ID)
	manager.Kill(bgShell2.ID)
}

func TestBackgroundShellManager_KillAll(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	workingDir := t.TempDir()
	manager := newBackgroundShellManager()

	// Start multiple long-running shells
	shell1, err := manager.Start(ctx, "test-session", workingDir, nil, "sleep 10", "")
	if err != nil {
		t.Fatalf("failed to start shell 1: %v", err)
	}

	shell2, err := manager.Start(ctx, "test-session", workingDir, nil, "sleep 10", "")
	if err != nil {
		t.Fatalf("failed to start shell 2: %v", err)
	}

	shell3, err := manager.Start(ctx, "test-session", workingDir, nil, "sleep 10", "")
	if err != nil {
		t.Fatalf("failed to start shell 3: %v", err)
	}

	// Verify shells are running
	if shell1.IsDone() || shell2.IsDone() || shell3.IsDone() {
		t.Error("shells should not be done yet")
	}

	// Kill all shells
	manager.KillAll(t.Context())

	// Verify all shells are done
	if !shell1.IsDone() {
		t.Error("shell1 should be done after KillAll")
	}
	if !shell2.IsDone() {
		t.Error("shell2 should be done after KillAll")
	}
	if !shell3.IsDone() {
		t.Error("shell3 should be done after KillAll")
	}

	// Verify they're removed from the manager
	if _, ok := manager.Get(shell1.ID); ok {
		t.Error("shell1 should be removed from manager")
	}
	if _, ok := manager.Get(shell2.ID); ok {
		t.Error("shell2 should be removed from manager")
	}
	if _, ok := manager.Get(shell3.ID); ok {
		t.Error("shell3 should be removed from manager")
	}

	// Verify list is empty (or doesn't contain our shells)
	ids := manager.List()
	for _, id := range ids {
		if id == shell1.ID || id == shell2.ID || id == shell3.ID {
			t.Errorf("shell %s should not be in list after KillAll", id)
		}
	}
}

func TestBackgroundShellManager_KillAll_Timeout(t *testing.T) {
	t.Parallel()

	// XXX: can't use synctest here - causes --race to trip.

	workingDir := t.TempDir()
	manager := newBackgroundShellManager()

	// Start a shell that traps signals and ignores cancellation.
	_, err := manager.Start(t.Context(), "test-session", workingDir, nil, "trap '' TERM INT; sleep 60", "")
	require.NoError(t, err)

	// Short timeout to test the timeout path.
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	t.Cleanup(cancel)

	start := time.Now()
	manager.KillAll(ctx)

	elapsed := time.Since(start)

	// Must return promptly after timeout, not hang for 60 seconds.
	require.Less(t, elapsed, 2*time.Second)
}

func TestBackgroundShell_WaitContext_Completed(t *testing.T) {
	t.Parallel()

	done := make(chan struct{})
	close(done)

	bgShell := &BackgroundShell{done: done}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	t.Cleanup(cancel)

	require.True(t, bgShell.WaitContext(ctx))
}

func TestBackgroundShell_WaitContext_Canceled(t *testing.T) {
	t.Parallel()

	bgShell := &BackgroundShell{done: make(chan struct{})}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.False(t, bgShell.WaitContext(ctx))
}

func TestSyncBuffer_TailAndLen(t *testing.T) {
	t.Parallel()

	var sb syncBuffer
	_, err := sb.WriteString("ab\xffcd")
	require.NoError(t, err)

	got, truncated := sb.Tail(3)
	require.True(t, truncated)
	require.Equal(t, "\uFFFDcd", got)

	got, truncated = sb.Tail(10)
	require.False(t, truncated)
	require.Equal(t, "ab\uFFFDcd", got)

	require.Equal(t, 5, sb.Len())
}

// A finished job must not occupy a running slot: filling the finished history
// (even beyond MaxBackgroundJobs) must still allow new commands to start.
func TestBackgroundShellManager_FinishedJobsDoNotCountTowardLimit(t *testing.T) {
	t.Parallel()

	manager := newBackgroundShellManager()
	for i := range MaxFinishedJobs {
		bs := &BackgroundShell{ID: fmt.Sprintf("F%03d", i), SessionID: "s1"}
		bs.completedAt.Store(time.Now().UnixMilli())
		manager.finished.Set(bs.ID, bs)
	}

	bgShell, err := manager.Start(t.Context(), "s1", t.TempDir(), nil, "echo still-works", "")
	require.NoError(t, err, "finished jobs must not consume MaxBackgroundJobs slots")
	bgShell.Wait()

	stdout, _, done, _ := bgShell.GetOutput()
	require.True(t, done)
	require.Contains(t, stdout, "still-works")
}

func TestBackgroundShellManager_RunningLimitRejects(t *testing.T) {
	t.Parallel()

	manager := newBackgroundShellManager()
	for i := range MaxBackgroundJobs {
		id := fmt.Sprintf("R%03d", i)
		manager.running.Set(id, &BackgroundShell{ID: id, SessionID: "s1", done: make(chan struct{})})
	}

	_, err := manager.Start(t.Context(), "s1", t.TempDir(), nil, "echo hi", "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "maximum number of background jobs")
	require.Contains(t, err.Error(), "R000", "error should list this session's killable job IDs")

	// Another session must not be told about this session's job IDs.
	_, err = manager.Start(t.Context(), "s2", t.TempDir(), nil, "echo hi", "")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "R000")
}

func TestBackgroundShellManager_CompletionMovesToFinished(t *testing.T) {
	t.Parallel()

	manager := newBackgroundShellManager()
	bgShell, err := manager.Start(t.Context(), "s1", t.TempDir(), nil, "echo done", "")
	require.NoError(t, err)

	bgShell.Wait()
	require.Eventually(t, func() bool { return manager.RunningCount() == 0 }, time.Second, 10*time.Millisecond,
		"completed jobs must leave the running set immediately")

	retrieved, ok := manager.Get(bgShell.ID)
	require.True(t, ok, "completed jobs stay readable for job_output")
	require.True(t, retrieved.IsDone())
}

func TestBackgroundShellManager_CleanupExpiredFinished(t *testing.T) {
	t.Parallel()

	manager := newBackgroundShellManager()

	old := &BackgroundShell{ID: "OLD"}
	old.completedAt.Store(time.Now().Add(-time.Duration(CompletedJobRetentionMinutes+1) * time.Minute).UnixMilli())
	fresh := &BackgroundShell{ID: "NEW"}
	fresh.completedAt.Store(time.Now().UnixMilli())
	manager.finished.Set(old.ID, old)
	manager.finished.Set(fresh.ID, fresh)

	require.Equal(t, 1, manager.Cleanup())
	_, ok := manager.Get("OLD")
	require.False(t, ok, "expired finished job should be evicted")
	_, ok = manager.Get("NEW")
	require.True(t, ok, "recent finished job should be kept")
}

func TestBackgroundShellManager_EvictsOldestFinishedOverflow(t *testing.T) {
	t.Parallel()

	manager := newBackgroundShellManager()
	total := MaxFinishedJobs + 10
	now := time.Now().UnixMilli()
	for i := range total {
		bs := &BackgroundShell{ID: fmt.Sprintf("J%03d", i)}
		bs.completedAt.Store(now - int64(total-i)*1000)
		manager.finished.Set(bs.ID, bs)
	}

	manager.Cleanup()
	require.Equal(t, MaxFinishedJobs, manager.finished.Len())
	_, ok := manager.Get("J000")
	require.False(t, ok, "oldest finished jobs should be evicted first")
	_, ok = manager.Get(fmt.Sprintf("J%03d", total-1))
	require.True(t, ok, "newest finished job must survive")
}

func TestBackgroundShellManager_KillSession(t *testing.T) {
	t.Parallel()

	manager := newBackgroundShellManager()
	workingDir := t.TempDir()

	s1, err := manager.Start(t.Context(), "session-1", workingDir, nil, "sleep 30", "")
	require.NoError(t, err)
	s2, err := manager.Start(t.Context(), "session-2", workingDir, nil, "sleep 30", "")
	require.NoError(t, err)

	killed := manager.KillSession(t.Context(), "session-1")
	require.Equal(t, 1, killed)

	_, ok := manager.Get(s1.ID)
	require.False(t, ok, "session-1 job should be gone")
	_, ok = manager.Get(s2.ID)
	require.True(t, ok, "other sessions' jobs must not be touched")

	require.NoError(t, manager.Kill(s2.ID))
}

func TestSyncBuffer_TruncatesTail(t *testing.T) {
	t.Parallel()

	sb := newSyncBuffer(16)
	_, err := sb.Write([]byte("0123456789"))
	require.NoError(t, err)
	_, err = sb.Write([]byte("abcdefghij"))
	require.NoError(t, err)

	require.Equal(t, truncatedOutputNotice+"456789abcdefghij", sb.String())
	require.True(t, sb.truncated)
}

func TestSyncBuffer_KeepsRuneBoundary(t *testing.T) {
	t.Parallel()

	sb := newSyncBuffer(8)
	_, err := sb.Write([]byte("你好世界abc"))
	require.NoError(t, err)

	got := strings.TrimPrefix(sb.String(), truncatedOutputNotice)
	require.True(t, strings.HasPrefix(got, "界"), "tail must start at a rune boundary, got %q", got)
	require.Contains(t, got, "abc")
}

func TestSyncBuffer_GrowsLazily(t *testing.T) {
	t.Parallel()

	sb := newSyncBuffer(MaxBackgroundOutputBytes)
	_, err := sb.Write([]byte("hello"))
	require.NoError(t, err)

	require.Less(t, len(sb.buf), MaxBackgroundOutputBytes, "small writes must not reserve the full limit")
	require.Equal(t, "hello", sb.String())

	// Growing past the initial chunk must preserve order across the ring wrap.
	big := strings.Repeat("x", syncBufferInitialCapacity+10)
	_, err = sb.WriteString(big)
	require.NoError(t, err)
	require.Equal(t, "hello"+big, sb.String())
}

func TestSyncBuffer_EmptyWriteDoesNotAllocate(t *testing.T) {
	t.Parallel()

	sb := newSyncBuffer(16)
	_, err := sb.Write(nil)
	require.NoError(t, err)
	require.Zero(t, len(sb.buf))
	require.Empty(t, sb.String())
}

func TestBackgroundShellManager_GetNeverMissesCompletingJob(t *testing.T) {
	t.Parallel()

	manager := newBackgroundShellManager()
	bgShell, err := manager.Start(t.Context(), "s1", t.TempDir(), nil, "echo done", "")
	require.NoError(t, err)

	var missed atomic.Bool
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			default:
				if _, ok := manager.Get(bgShell.ID); !ok {
					missed.Store(true)
					return
				}
			}
		}
	}()

	bgShell.Wait()
	close(done)
	require.False(t, missed.Load(), "Get must not observe a gap between running and finished")
}
