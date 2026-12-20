package tools

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/shell"
)

func startJobShell(t *testing.T, command string) *shell.BackgroundShell {
	t.Helper()
	bgShell, err := shell.GetBackgroundShellManager().Start(context.Background(), "test-session", t.TempDir(), nil, command, "test job")
	require.NoError(t, err)
	t.Cleanup(func() { _ = shell.GetBackgroundShellManager().Kill(bgShell.ID) })
	return bgShell
}

func TestJobOutputWaitTimeout(t *testing.T) {
	t.Parallel()

	require.Equal(t, 120*time.Second, jobOutputWaitTimeout(0), "unset means default")
	require.Equal(t, 120*time.Second, jobOutputWaitTimeout(-5), "negative means default")
	require.Equal(t, 30*time.Second, jobOutputWaitTimeout(30))
	require.Equal(t, 300*time.Second, jobOutputWaitTimeout(300), "cap is inclusive")
	require.Equal(t, 300*time.Second, jobOutputWaitTimeout(9999), "above the cap is clamped")
}

func TestJobOutputStillRunningHint(t *testing.T) {
	t.Parallel()

	hint := jobOutputStillRunningHint(120*time.Second, 30*time.Second, false)
	require.Contains(t, hint, "still running after 2m0s")
	require.Contains(t, hint, "wait=true again")

	// A single long wait must not label a healthy build a dev server: age
	// before the wait (false) wins over the age the wait itself added.
	longWait := jobOutputStillRunningHint(300*time.Second, 6*time.Minute, false)
	require.Contains(t, longWait, "still running after 5m0s")
	require.NotContains(t, longWait, "long-running process")

	long := jobOutputStillRunningHint(120*time.Second, 6*time.Minute, true)
	require.Contains(t, long, "long-running process")
	require.Contains(t, long, "wait=false")
	require.Contains(t, long, "job_kill")
}

func TestJobOutputWaitReturnsOnCompletion(t *testing.T) {
	t.Parallel()

	bgShell := startJobShell(t, "echo done")

	start := time.Now()
	resp := runTool(t, NewJobOutputTool(), context.Background(), JobOutputToolName, JobOutputParams{
		ShellID:        bgShell.ID,
		Wait:           true,
		TimeoutSeconds: 300,
	})
	elapsed := time.Since(start)

	// The completion must end the wait immediately, not after the 300s budget.
	require.Less(t, elapsed, 10*time.Second, "a finished job must return as soon as it completes")
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "Status: completed")
	require.Contains(t, resp.Content, "done")

	var meta JobOutputResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.True(t, meta.Done)
	require.GreaterOrEqual(t, meta.RunningSeconds, int64(0))
}

func TestJobOutputWaitTimedOut(t *testing.T) {
	t.Parallel()

	bgShell := startJobShell(t, "sleep 10")

	start := time.Now()
	resp := runTool(t, NewJobOutputTool(), context.Background(), JobOutputToolName, JobOutputParams{
		ShellID:        bgShell.ID,
		Wait:           true,
		TimeoutSeconds: 1,
	})
	elapsed := time.Since(start)

	require.GreaterOrEqual(t, elapsed, time.Second, "the wait must honor timeout_seconds")
	require.Less(t, elapsed, 8*time.Second)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "Status: running")
	require.Contains(t, resp.Content, "still running after 1s")

	var meta JobOutputResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.False(t, meta.Done)
	require.GreaterOrEqual(t, meta.RunningSeconds, int64(1))
}

func TestJobOutputLongRunningHint(t *testing.T) {
	t.Parallel()

	bgShell := startJobShell(t, "sleep 10")
	// Pretend the job has been alive for six minutes before this wait starts.
	bgShell.StartedAt = time.Now().Add(-6 * time.Minute)

	resp := runTool(t, NewJobOutputTool(), context.Background(), JobOutputToolName, JobOutputParams{
		ShellID:        bgShell.ID,
		Wait:           true,
		TimeoutSeconds: 1,
	})
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "Status: running")
	require.Contains(t, resp.Content, "job has been running for")
	require.Contains(t, resp.Content, "long-running process")
}

func TestJobOutputWaitCanceled(t *testing.T) {
	t.Parallel()

	bgShell := startJobShell(t, "sleep 10")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()

	resp := runTool(t, NewJobOutputTool(), ctx, JobOutputToolName, JobOutputParams{
		ShellID:        bgShell.ID,
		Wait:           true,
		TimeoutSeconds: 30,
	})
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "job_output cancelled")
}

func TestJobOutputUnknownShell(t *testing.T) {
	t.Parallel()

	resp := runTool(t, NewJobOutputTool(), context.Background(), JobOutputToolName, JobOutputParams{
		ShellID: "does-not-exist",
	})
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "background shell not found")
}
