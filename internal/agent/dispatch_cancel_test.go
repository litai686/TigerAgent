package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/notify"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	"github.com/tigerAgent/tigerAgent/internal/message"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
)

// finishStreamModel is a minimal llm.ModelRunner that streams a single text
// part followed by a normal (FinishReasonStop) finish. It is enough to drive
// sessionAgent.Run through PrepareStep and a clean completion without a live
// HTTP transport.
type finishStreamModel struct {
	text string
}

func (m *finishStreamModel) Stream(ctx context.Context, req *llm.Request, h llm.Handlers) error {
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

func newStreamTestAgent(t *testing.T) (*sessionAgent, fakeEnv) {
	t.Helper()
	env := testEnv(t)
	model := &finishStreamModel{text: "done"}
	sa := testSessionAgent(env, model, model, "system").(*sessionAgent)
	return sa, env
}

func TestCancel_ActiveAndAcceptedFiresBothBranches(t *testing.T) {
	t.Parallel()
	sa, _ := newCancelTestAgent(t)

	const sid = "sid"
	var activeCanceled atomic.Bool
	sa.activeRequests.Set(sid, func() { activeCanceled.Store(true) })

	accept := sa.BeginAccepted(sid)
	defer accept.Close()

	sa.Cancel(sid)

	require.True(t, activeCanceled.Load(), "active cancel func must fire")
	require.True(t, sa.hasPendingCancel(sid), "accepted follow-up must record a pending cancel")
}

func TestRun_BusyWithPendingCancelTakesCancelOnEntry(t *testing.T) {
	t.Parallel()
	sa, env := newCancelTestAgent(t)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	sa.activeRequests.Set(sess.ID, func() {})

	accept := sa.BeginAccepted(sess.ID)
	sa.Cancel(sess.ID)
	require.True(t, sa.hasPendingCancel(sess.ID))

	result, err := sa.Run(t.Context(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "follow-up",
		Accepted:  accept,
	})
	require.NoError(t, err)
	require.Nil(t, result)

	require.Equal(t, 0, sa.QueuedPrompts(sess.ID),
		"cancel-on-entry must not enqueue the follow-up behind the active run")
	require.False(t, sa.hasPendingCancel(sess.ID), "pending cancel must be consumed")
	require.Equal(t, 0, sa.acceptedCount(sess.ID), "accept reservation must be released")

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, message.User, msgs[0].Role)
	assert.Equal(t, message.Assistant, msgs[1].Role)
	assert.Equal(t, message.FinishReasonCanceled, msgs[1].FinishReason())
}

func TestRun_PrepareStepDrainSkipsQueuedOnPendingCancel(t *testing.T) {
	t.Parallel()
	sa, env := newStreamTestAgent(t)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "queued-followup"})
	sa.cancelMark.Set(sess.ID, 1)

	result, err := sa.Run(t.Context(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "main",
	})
	require.NoError(t, err)
	require.NotNil(t, result)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var userMsgs []message.Message
	for _, m := range msgs {
		if m.Role == message.User {
			userMsgs = append(userMsgs, m)
		}
	}
	require.Len(t, userMsgs, 1, "queued follow-up must not create a user message")
	assert.Equal(t, "main", userMsgs[0].Content().String())

	require.Equal(t, 0, sa.QueuedPrompts(sess.ID))
	require.False(t, sa.hasPendingCancel(sess.ID))
}

func TestRun_NormalCompletionClearsStalePendingCancel(t *testing.T) {
	t.Parallel()
	sa, env := newStreamTestAgent(t)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	sa.cancelMark.Set(sess.ID, 1)

	result, err := sa.Run(t.Context(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "main",
	})
	require.NoError(t, err)
	require.NotNil(t, result)

	require.False(t, sa.hasPendingCancel(sess.ID),
		"normal completion must clear the stale pending cancel")

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, message.Assistant, msgs[1].Role)
	assert.Equal(t, message.FinishReasonEndTurn, msgs[1].FinishReason())
}

func newCancelTestAgentWithRunComplete(t *testing.T) (*sessionAgent, fakeEnv, *pubsub.Broker[notify.RunComplete]) {
	t.Helper()
	env := testEnv(t)
	broker := pubsub.NewBroker[notify.RunComplete]()
	t.Cleanup(broker.Shutdown)
	sa := NewSessionAgent(SessionAgentOptions{
		Sessions:    env.sessions,
		Messages:    env.messages,
		RunComplete: broker,
	}).(*sessionAgent)
	return sa, env, broker
}

func TestRun_CancelOnEntryPublishesRunComplete(t *testing.T) {
	t.Parallel()
	sa, env, broker := newCancelTestAgentWithRunComplete(t)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ch := broker.Subscribe(ctx)

	accept := sa.BeginAccepted(sess.ID)
	sa.Cancel(sess.ID)
	require.True(t, sa.hasPendingCancel(sess.ID))

	result, err := sa.Run(t.Context(), SessionAgentCall{
		SessionID: sess.ID,
		RunID:     "run-cancel-on-entry",
		Prompt:    "hello",
		Accepted:  accept,
	})
	require.NoError(t, err)
	require.Nil(t, result)

	select {
	case got := <-ch:
		assert.Equal(t, "run-cancel-on-entry", got.Payload.RunID,
			"RunComplete must echo the originating RunID")
		assert.Equal(t, sess.ID, got.Payload.SessionID)
		assert.True(t, got.Payload.Cancelled,
			"cancel-on-entry RunComplete must be marked cancelled")
	case <-time.After(2 * time.Second):
		t.Fatal("cancel-on-entry must publish RunComplete; a RunID caller would hang otherwise")
	}
}

func TestCancel_TwoAcceptedBothObserveCancellation(t *testing.T) {
	t.Parallel()
	sa, env := newCancelTestAgent(t)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	accept1 := sa.BeginAccepted(sess.ID)
	accept2 := sa.BeginAccepted(sess.ID)
	require.Equal(t, 2, sa.acceptedCount(sess.ID))

	sa.Cancel(sess.ID)
	require.Equal(t, accept2.seq, sa.pendingCancelMark(sess.ID),
		"one cancel must mark every currently-accepted prompt as canceled")
	require.GreaterOrEqual(t, sa.pendingCancelMark(sess.ID), accept1.seq,
		"the mark must cover the earlier accepted prompt too")

	r1, err := sa.Run(t.Context(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "first",
		Accepted:  accept1,
	})
	require.NoError(t, err)
	require.Nil(t, r1)

	r2, err := sa.Run(t.Context(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "second",
		Accepted:  accept2,
	})
	require.NoError(t, err)
	require.Nil(t, r2)

	require.False(t, sa.hasPendingCancel(sess.ID),
		"both reserved units must be consumed")
	require.Equal(t, 0, sa.acceptedCount(sess.ID),
		"both accept reservations must be released")

	require.Equal(t, 0, sa.QueuedPrompts(sess.ID),
		"neither accepted prompt may be enqueued to run normally")
	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 4, "two canceled turns produce two user + two assistant messages")
	var canceled int
	for _, m := range msgs {
		if m.Role == message.Assistant {
			assert.Equal(t, message.FinishReasonCanceled, m.FinishReason())
			canceled++
		}
	}
	require.Equal(t, 2, canceled, "both turns must finish canceled")
}

func TestRun_IdleCancelDoesNotPoisonNextPrompt(t *testing.T) {
	t.Parallel()
	sa, env := newStreamTestAgent(t)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	sa.Cancel(sess.ID)
	require.False(t, sa.hasPendingCancel(sess.ID),
		"idle cancel must not record a pending cancel")

	accept := sa.BeginAccepted(sess.ID)
	result, err := sa.Run(t.Context(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "next",
		Accepted:  accept,
	})
	require.NoError(t, err)
	require.NotNil(t, result, "next prompt must run normally after an idle cancel")

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, message.User, msgs[0].Role)
	assert.Equal(t, message.Assistant, msgs[1].Role)
	assert.Equal(t, message.FinishReasonEndTurn, msgs[1].FinishReason(),
		"the prompt must finish normally, not canceled")
}

func TestCancel_AcceptedAfterCancelIsNotPoisoned(t *testing.T) {
	t.Parallel()
	sa, env := newStreamTestAgent(t)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	acceptA := sa.BeginAccepted(sess.ID)
	acceptB := sa.BeginAccepted(sess.ID)

	sa.Cancel(sess.ID)
	require.True(t, sa.hasPendingCancel(sess.ID))
	require.Equal(t, acceptB.seq, sa.pendingCancelMark(sess.ID),
		"the mark must cover every prompt accepted before the cancel")

	acceptC := sa.BeginAccepted(sess.ID)
	require.Greater(t, acceptC.seq, sa.pendingCancelMark(sess.ID),
		"a prompt accepted after the cancel must not be covered by the mark")

	rc, err := sa.Run(t.Context(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "C",
		Accepted:  acceptC,
	})
	require.NoError(t, err)
	require.NotNil(t, rc, "C was accepted after the cancel and must run normally")
	require.True(t, sa.hasPendingCancel(sess.ID),
		"running C must not drain the cancellation reserved for A and B")

	ra, err := sa.Run(t.Context(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "A",
		Accepted:  acceptA,
	})
	require.NoError(t, err)
	require.Nil(t, ra, "A must cancel on entry, not run")

	rb, err := sa.Run(t.Context(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "B",
		Accepted:  acceptB,
	})
	require.NoError(t, err)
	require.Nil(t, rb, "B must cancel on entry, not run")

	require.False(t, sa.hasPendingCancel(sess.ID),
		"the mark clears once all covered handles are resolved")
	require.Equal(t, 0, sa.acceptedCount(sess.ID))
	require.Equal(t, 0, sa.QueuedPrompts(sess.ID),
		"neither A nor B may be enqueued to run normally")

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 6, "C normal + A canceled + B canceled = 3 user + 3 assistant")

	var normal, canceled int
	for _, m := range msgs {
		if m.Role != message.Assistant {
			continue
		}
		switch m.FinishReason() {
		case message.FinishReasonEndTurn:
			normal++
		case message.FinishReasonCanceled:
			canceled++
		}
	}
	require.Equal(t, 1, normal, "only C finished normally")
	require.Equal(t, 2, canceled, "both A and B finished canceled")
}
