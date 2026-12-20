package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %v: %s", args, out)
}

func TestWorkspaceFingerprintTracksGitChanges(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	runGit(t, dir, "init")
	tracked := filepath.Join(dir, "tracked.txt")
	require.NoError(t, os.WriteFile(tracked, []byte("one"), 0o644))
	runGit(t, dir, "add", "tracked.txt")
	runGit(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "init")

	fp1, ok := workspaceFingerprint(context.Background(), dir)
	require.True(t, ok)
	fp2, ok := workspaceFingerprint(context.Background(), dir)
	require.True(t, ok)
	require.Equal(t, fp1, fp2, "a clean workspace fingerprint must be stable")

	require.NoError(t, os.WriteFile(tracked, []byte("two"), 0o644))
	fp3, ok := workspaceFingerprint(context.Background(), dir)
	require.True(t, ok)
	require.NotEqual(t, fp1, fp3, "tracked-file changes must change the fingerprint")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new"), 0o644))
	fp4, ok := workspaceFingerprint(context.Background(), dir)
	require.True(t, ok)
	require.NotEqual(t, fp3, fp4, "new untracked files must change the fingerprint")
}

func TestWorkspaceFingerprintUnavailableOutsideGit(t *testing.T) {
	_, ok := workspaceFingerprint(context.Background(), t.TempDir())
	require.False(t, ok, "a non-git directory must report no fingerprint evidence")
}

func TestResolveNoWriteGuardLimits(t *testing.T) {
	defaults := resolveNoWriteGuardLimits(0, 0, 0, 0)
	require.Equal(t, defaultNoWriteNudgeAfter, defaults.nudgeAfter)
	require.Equal(t, defaultNoWriteNudge2After, defaults.nudge2After)
	require.Equal(t, defaultNoWriteHardStopAfter, defaults.hardStopAfter)
	require.Equal(t, defaultNoWriteTimeBudget, defaults.timeBudget)

	// Out-of-order custom values are clamped into a meaningful ladder instead
	// of disabling the guard or making the nudge fire after the hard stop.
	custom := resolveNoWriteGuardLimits(20, 10, 5, time.Minute)
	require.Equal(t, 20, custom.nudgeAfter)
	require.Greater(t, custom.nudge2After, custom.nudgeAfter)
	require.Greater(t, custom.hardStopAfter, custom.nudge2After)
	require.Equal(t, time.Minute, custom.timeBudget)

	// A negative budget is the explicit "disabled" sentinel and must survive
	// resolution; the loop only compares against a positive budget.
	disabled := resolveNoWriteGuardLimits(0, 0, 0, -time.Second)
	require.Equal(t, -time.Second, disabled.timeBudget)
}
