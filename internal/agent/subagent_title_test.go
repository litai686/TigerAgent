package agent

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/llm"
)

type countingTextModel struct {
	calls atomic.Int64
}

func (m *countingTextModel) Stream(_ context.Context, _ *llm.Request, h llm.Handlers) error {
	m.calls.Add(1)
	if h.TextDelta != nil {
		if err := h.TextDelta("", "done"); err != nil {
			return err
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonStop})
	}
	return nil
}

func TestSubAgentRunSkipsTitleGeneration(t *testing.T) {
	env := testEnv(t)
	model := &countingTextModel{}
	sa := NewSessionAgent(SessionAgentOptions{
		Model:                     Model{Client: model, ModelInfo: config.ModelInfo{ContextWindow: 200000, DefaultMaxTokens: 10000}},
		SystemPrompt:              "system",
		IsSubAgent:                true,
		IsYolo:                    true,
		Sessions:                  env.sessions,
		Messages:                  env.messages,
		DisableNarrativeStopRetry: true,
	})
	sess, err := env.sessions.Create(t.Context(), "New Agent Session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:      sess.ID,
		Prompt:         "child task",
		NonInteractive: true,
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), model.calls.Load())

	updated, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "New Agent Session", updated.Title)
}
