package agent

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

type toolCallWithoutStepFinishModel struct {
	calls atomic.Int32
}

func (m *toolCallWithoutStepFinishModel) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	if isTitleRequest(req) {
		if h.TextDelta != nil {
			if err := h.TextDelta("", "title"); err != nil {
				return err
			}
		}
		if h.StepFinish != nil {
			return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonStop})
		}
		return nil
	}
	if m.calls.Add(1) == 1 {
		if h.ToolCall != nil {
			return h.ToolCall(llm.ToolCallContent{
				ToolCallID: "call-1",
				ToolName:   "probe",
				Input:      []byte(`{"value":"ok"}`),
			})
		}
		return nil
	}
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

func TestMissingStepFinishExecutesCompleteToolCalls(t *testing.T) {
	env := testEnv(t)
	model := &toolCallWithoutStepFinishModel{}
	var executions atomic.Int32
	probe := fantasy.NewAgentTool(
		"probe",
		"test probe",
		func(_ context.Context, input struct {
			Value string `json:"value"`
		}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			executions.Add(1)
			require.Equal(t, "ok", input.Value)
			return fantasy.NewTextResponse("probe executed"), nil
		},
	)
	sa := NewSessionAgent(SessionAgentOptions{
		Model: Model{
			Client: model,
			ModelInfo: config.ModelInfo{
				ID:               "test-model",
				ContextWindow:    200000,
				DefaultMaxTokens: 10000,
			},
		},
		Sessions:                  env.sessions,
		Messages:                  env.messages,
		Tools:                     []fantasy.AgentTool{probe},
		DisableNarrativeStopRetry: true,
	}).(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	result, err := sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "run the probe",
		MaxOutputTokens: 1000,
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, int32(1), executions.Load())
	require.Contains(t, result.Response.Content.Text(), "done")

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var foundResult bool
	for _, msg := range msgs {
		if msg.Role != message.Tool {
			continue
		}
		for _, tr := range msg.ToolResults() {
			if tr.ToolCallID == "call-1" && tr.Content == "probe executed" {
				foundResult = true
			}
		}
	}
	require.True(t, foundResult, "complete streamed tool call must be executed and persisted")
}
