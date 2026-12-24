package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

type costStepModel struct {
	step int
}

func (m *costStepModel) Stream(_ context.Context, _ *llm.Request, h llm.Handlers) error {
	usage := llm.Usage{PromptTokens: 1000}
	if m.step == 0 {
		m.step++
		if err := h.ToolCall(llm.ToolCallContent{
			ToolCallID: "call-1",
			ToolName:   AgentToolName,
			Input:      json.RawMessage(`{"prompt":"child task"}`),
		}); err != nil {
			return err
		}
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonToolCalls, Usage: usage})
	}
	m.step++
	if h.TextDelta != nil {
		if err := h.TextDelta("", "done"); err != nil {
			return err
		}
	}
	return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonStop, Usage: usage})
}

func TestParentTurnCostKeepsPreToolUsageAndChildCost(t *testing.T) {
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "Cost")
	require.NoError(t, err)
	_, err = env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "earlier"}},
	})
	require.NoError(t, err)

	tool := fantasy.NewAgentTool(
		AgentToolName,
		"test agent",
		func(ctx context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			child, err := env.sessions.CreateTaskSession(ctx, "msg-1$$call-1", sess.ID, "Child")
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			child.Cost = 0.5
			if _, err := env.sessions.Save(ctx, child); err != nil {
				return fantasy.ToolResponse{}, err
			}
			coord := &coordinator{sessions: env.sessions}
			if err := coord.updateParentSessionCost(ctx, child.ID, sess.ID); err != nil {
				return fantasy.ToolResponse{}, err
			}
			return fantasy.NewTextResponse("child done"), nil
		},
	)

	model := Model{
		Client: &costStepModel{},
		ModelInfo: config.ModelInfo{
			ID:               "test",
			ContextWindow:    200000,
			DefaultMaxTokens: 10000,
			CostPer1MIn:      1000,
		},
	}
	sa := NewSessionAgent(SessionAgentOptions{
		Model:                     model,
		SystemPrompt:              "system",
		IsYolo:                    true,
		Sessions:                  env.sessions,
		Messages:                  env.messages,
		Tools:                     []fantasy.AgentTool{tool},
		DisableNarrativeStopRetry: true,
	})

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "run child",
	})
	require.NoError(t, err)

	updated, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.InDelta(t, 2.5, updated.Cost, 1e-9)
	require.Equal(t, int64(2000), updated.PromptTokens)
}

func TestParentTurnCostStartsFromPriorTotal(t *testing.T) {
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "Cost")
	require.NoError(t, err)
	_, err = env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "earlier"}},
	})
	require.NoError(t, err)
	sess.Cost = 5
	_, err = env.sessions.Save(t.Context(), sess)
	require.NoError(t, err)

	model := Model{
		Client: &costStepModel{},
		ModelInfo: config.ModelInfo{
			ID:               "test",
			ContextWindow:    200000,
			DefaultMaxTokens: 10000,
			CostPer1MIn:      1000,
		},
	}
	sa := NewSessionAgent(SessionAgentOptions{
		Model:                     model,
		SystemPrompt:              "system",
		IsYolo:                    true,
		Sessions:                  env.sessions,
		Messages:                  env.messages,
		DisableNarrativeStopRetry: true,
	})
	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "hello",
	})
	require.NoError(t, err)
	updated, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.InDelta(t, 7.0, updated.Cost, 1e-9)
	require.Equal(t, int64(2000), updated.PromptTokens)
}
