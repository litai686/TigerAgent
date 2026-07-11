package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/admAgent/admAgent/internal/agent/notify"
	"github.com/admAgent/admAgent/internal/config"
	"github.com/admAgent/admAgent/internal/llm"
	"github.com/admAgent/admAgent/internal/message"
	"github.com/admAgent/admAgent/internal/pubsub"
	"github.com/stretchr/testify/require"
)

// gatedStreamModel streams a single text part followed by a clean finish,
// but blocks the very first Stream call until its gate is released. That
// lets a test hold a run "active" (past PrepareStep, inside Stream) just
// long enough to enqueue a follow-up prompt behind the busy session.
// Subsequent Stream calls (e.g. the recursive run draining the queue)
// proceed immediately.
type gatedStreamModel struct {
	text    string
	gate    chan struct{}
	entered chan struct{}
	calls   atomic.Int64
}

func (m *gatedStreamModel) Stream(ctx context.Context, req *llm.Request, h llm.Handlers) error {
	if m.calls.Add(1) == 1 {
		close(m.entered)
		select {
		case <-m.gate:
		case <-ctx.Done():
		}
	}
	if h.TextDelta != nil {
		if e := h.TextDelta("", m.text); e != nil {
			return e
		}
	}
	if h.StepFinish != nil {
		if e := h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonStop}); e != nil {
			return e
		}
	}
	return nil
}

// TestRun_QueuedRunIDPromptRunsRecursivelyAndPublishesRunComplete is the
// end-to-end proof of fix 2: a prompt carrying a RunID that is queued
// behind a busy session must NOT be silently folded into the active turn.
// It runs as its own turn via the recursive run path and publishes its
// own terminal RunComplete, so a `admAgent run` caller blocking on that
// RunID does not hang. The active turn keeps its own RunComplete too.
func TestRun_QueuedRunIDPromptRunsRecursivelyAndPublishesRunComplete(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	broker := pubsub.NewBroker[notify.RunComplete]()
	t.Cleanup(broker.Shutdown)

	large := &gatedStreamModel{
		text:    "done",
		gate:    make(chan struct{}),
		entered: make(chan struct{}),
	}
	small := &finishStreamModel{text: "title"}

	sa := NewSessionAgent(SessionAgentOptions{
		LargeModel:                Model{Client: large, ModelInfo: config.ModelInfo{ContextWindow: 200000, DefaultMaxTokens: 10000}},
		SmallModel:                Model{Client: small, ModelInfo: config.ModelInfo{ContextWindow: 200000, DefaultMaxTokens: 10000}},
		IsYolo:                    true,
		Sessions:                  env.sessions,
		Messages:                  env.messages,
		RunComplete:               broker,
		DisableNarrativeStopRetry: true,
	}).(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	subCtx, subCancel := context.WithCancel(t.Context())
	defer subCancel()
	ch := broker.Subscribe(subCtx)

	// Start the main turn; it blocks inside Stream once active.
	mainDone := make(chan error, 1)
	go func() {
		_, runErr := sa.Run(t.Context(), SessionAgentCall{
			SessionID: sess.ID,
			RunID:     "run-main",
			Prompt:    "main",
		})
		mainDone <- runErr
	}()

	// Wait until the main turn is active (inside Stream).
	select {
	case <-large.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("main run never entered Stream")
	}
	require.True(t, sa.IsSessionBusy(sess.ID), "main run must be active before enqueueing the follow-up")

	// Enqueue a RunID-bearing follow-up behind the busy session.
	res, err := sa.Run(t.Context(), SessionAgentCall{
		SessionID: sess.ID,
		RunID:     "run-follow",
		Prompt:    "follow",
	})
	require.NoError(t, err)
	require.Nil(t, res, "a busy-session follow-up must enqueue and return (nil, nil)")
	require.Equal(t, 1, sa.QueuedPrompts(sess.ID), "the follow-up must be queued, not folded")

	// Release the main turn so it completes and hands off to the queue.
	close(large.gate)
	require.NoError(t, <-mainDone)

	// Both turns must publish their own terminal RunComplete.
	got := map[string]notify.RunComplete{}
	deadline := time.After(5 * time.Second)
	for len(got) < 2 {
		select {
		case ev := <-ch:
			got[ev.Payload.RunID] = ev.Payload
		case <-deadline:
			t.Fatalf("timed out waiting for both RunCompletes; got %v", got)
		}
	}

	main, ok := got["run-main"]
	require.True(t, ok, "the active turn must publish its own RunComplete")
	require.Empty(t, main.Error)
	require.False(t, main.Cancelled)

	follow, ok := got["run-follow"]
	require.True(t, ok,
		"the queued RunID prompt must publish its own RunComplete instead of being folded silently")
	require.Empty(t, follow.Error)
	require.False(t, follow.Cancelled)
	require.Equal(t, "done", follow.Text, "the queued prompt ran as its own turn")

	// Two distinct assistant turns prove the follow-up was not folded.
	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var assistants, follows int
	for _, m := range msgs {
		switch m.Role {
		case message.Assistant:
			assistants++
		case message.User:
			if m.Content().String() == "follow" {
				follows++
			}
		}
	}
	require.Equal(t, 2, assistants, "the active turn and the recursive turn each produce one assistant message")
	require.Equal(t, 1, follows, "the follow-up prompt is its own user turn")
}
