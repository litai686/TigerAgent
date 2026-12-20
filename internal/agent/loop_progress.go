package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/executil"
)

// workspaceFingerprintTimeout bounds the two git probes. They run only after a
// non-write mutating tool (bash/download) during an active no-write streak, so
// a slow huge repository can never make them a per-step cost.
const workspaceFingerprintTimeout = 250 * time.Millisecond

// workspaceFingerprint returns a cheap hash of the workspace's dirty state, or
// ok=false when the directory is not a git repository / git is unavailable.
//
// Why git: bash is intentionally not treated as a write by the loop guard
// (its input is not inspected), yet a bash command can be the actual code
// change (git apply, sed -i, code generation, lockfile updates). Comparing
// `git status` plus `git diff --stat` before/after such a step is evidence
// that the workspace changed, so the no-write streak can reset instead of
// killing a legitimate edit-verify-fix flow.
//
// The fingerprint deliberately ignores untracked-file CONTENT (git status only
// reports the path), matching git's own view of "dirty". A brand-new untracked
// file changes the status output; further edits to an already-untracked file do
// not, which is an acceptable false negative for this fallback.
func workspaceFingerprint(ctx context.Context, dir string) (string, bool) {
	if dir == "" || ctx.Err() != nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, workspaceFingerprintTimeout)
	defer cancel()

	status, err := gitOutput(ctx, dir, "status", "--porcelain=v1", "-z", "--untracked-files=normal")
	if err != nil {
		return "", false
	}
	diff, err := gitOutput(ctx, dir, "diff", "--stat", "--no-color")
	if err != nil {
		return "", false
	}
	h := sha256.New()
	_, _ = h.Write(status)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(diff)
	return hex.EncodeToString(h.Sum(nil)), true
}

func gitOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	// --no-optional-locks keeps status/diff from refreshing and locking the
	// index, so this background probe cannot fight the undo snapshotter or a
	// git command running in a parallel session on the same workspace.
	cmd := executil.CommandContext(ctx, "git", append([]string{"--no-optional-locks"}, args...)...)
	cmd.Dir = dir
	return cmd.Output()
}
