package agent

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// TestSummarizeSkipsWithinCooldownReturnsSentinel pins the F3 contract: a
// compaction inside the cooldown is a SKIP, not a failure, so Run can wait it
// out instead of counting it as an unproductive compaction and ending the turn.
func TestSummarizeSkipsWithinCooldownReturnsSentinel(t *testing.T) {
	env := testEnv(t)
	sa := testSessionAgent(env, nil, nil, "").(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "cooldown")
	require.NoError(t, err)

	sa.lastSummarizeMu.Lock()
	sa.lastSummarizeAt[sess.ID] = time.Now()
	sa.lastSummarizeMu.Unlock()

	err = sa.Summarize(t.Context(), sess.ID, fantasy.ProviderOptions{})
	require.ErrorIs(t, err, errSummarizeSkipped)
}

// TestWaitSummarizeCooldownElapsed verifies the wait returns immediately once
// the window has passed, so a retry can run a real compaction.
func TestWaitSummarizeCooldownElapsed(t *testing.T) {
	sa := &sessionAgent{lastSummarizeAt: map[string]time.Time{
		"s": time.Now().Add(-summarizeCooldown - time.Second),
	}}
	require.NoError(t, sa.waitSummarizeCooldown(context.Background(), "s"))
}

// TestWaitSummarizeCooldownHonorsCancel keeps a cancelled turn from sleeping
// through the cooldown before it stops.
func TestWaitSummarizeCooldownHonorsCancel(t *testing.T) {
	sa := &sessionAgent{lastSummarizeAt: map[string]time.Time{"s": time.Now()}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, sa.waitSummarizeCooldown(ctx, "s"), context.Canceled)
}
