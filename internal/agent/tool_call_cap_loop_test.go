package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

type overflowToolBatchModel struct {
	mu       sync.Mutex
	steps    int
	requests []llm.Request
}

func (m *overflowToolBatchModel) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	if len(req.Tools) == 0 {
		return finishWithText(h, "plain answer")
	}
	m.mu.Lock()
	step := m.steps
	m.steps++
	m.requests = append(m.requests, *req)
	m.mu.Unlock()
	if step > 0 {
		return finishWithText(h, "done")
	}
	if h.ToolCall != nil {
		for i := 0; i < maxToolCallsPerStepDefault+1; i++ {
			input := json.RawMessage(fmt.Sprintf(`{"file_path":"file-%02d.txt"}`, i))
			if err := h.ToolCall(llm.ToolCallContent{
				ToolCallID: fmt.Sprintf("call-%02d", i),
				ToolName:   tools.ViewToolName,
				Input:      input,
			}); err != nil {
				return err
			}
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonToolCalls})
	}
	return nil
}

func TestOverflowToolCallsAreAnnouncedToModel(t *testing.T) {
	env := testEnv(t)
	var executions atomic.Int32
	view := fantasy.NewAgentTool(
		tools.ViewToolName,
		"test view",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			executions.Add(1)
			return fantasy.NewTextResponse("file content"), nil
		},
	)
	model := &overflowToolBatchModel{}
	sa := testSessionAgent(env, model, model, "system", view).(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "view the files",
		MaxOutputTokens: 1000,
	})
	require.NoError(t, err)
	require.Equal(t, int32(maxToolCallsPerStepDefault), executions.Load(),
		"only the capped prefix may run")

	model.mu.Lock()
	requests := append([]llm.Request(nil), model.requests...)
	model.mu.Unlock()
	require.Len(t, requests, 2)

	first := strings.Join(requestTexts(requests[0]), "\n")
	require.NotContains(t, first, "per-step cap")

	second := strings.Join(requestTexts(requests[1]), "\n")
	require.Contains(t, second, "per-step cap")
	require.Contains(t, second, "NOT executed")
	require.Contains(t, second, "file-08.txt")
}
