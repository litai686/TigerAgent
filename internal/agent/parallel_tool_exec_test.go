package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// twoCallStepModel emits the given tool calls in its first agent step, then
// ends the turn with plain text.
type twoCallStepModel struct {
	names []string
	step  int
}

func (m *twoCallStepModel) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	if len(req.Tools) == 0 {
		return finishWithText(h, "plain answer")
	}
	if m.step > 0 {
		return finishWithText(h, "done")
	}
	m.step++
	for i, name := range m.names {
		input, err := json.Marshal(map[string]string{"file_path": "x.txt"})
		if err != nil {
			return err
		}
		if err := h.ToolCall(llm.ToolCallContent{
			ToolCallID: fmt.Sprintf("call-%d", i+1),
			ToolName:   name,
			Input:      input,
		}); err != nil {
			return err
		}
	}
	return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonToolCalls})
}

// TestReadOnlyCallsInOneStepRunConcurrently drives the real loop with a step
// that asks for two read-only tools whose bodies only complete once the
// other call is also running. Serial execution trips the timeout and
// surfaces the error response; overlapping execution lets both finish.
func TestReadOnlyCallsInOneStepRunConcurrently(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	model := &twoCallStepModel{names: []string{tools.ViewToolName, tools.GrepToolName}}
	viewStarted := make(chan struct{})
	grepStarted := make(chan struct{})

	waitForPeer := func(self, peer chan struct{}) fantasy.ToolResponse {
		close(self)
		select {
		case <-peer:
			return fantasy.NewTextResponse("overlap ok")
		case <-time.After(5 * time.Second):
			return fantasy.NewTextErrorResponse("peer call never started: execution was serial")
		}
	}

	view := fantasy.NewAgentTool(
		tools.ViewToolName,
		"test view",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return waitForPeer(viewStarted, grepStarted), nil
		},
	)
	grep := fantasy.NewAgentTool(
		tools.GrepToolName,
		"test grep",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return waitForPeer(grepStarted, viewStarted), nil
		},
	)
	sa := testSessionAgent(env, model, model, "system", view, grep).(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "run both",
		MaxOutputTokens: 1000,
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	for _, msg := range msgs {
		for _, tr := range msg.ToolResults() {
			require.False(t, tr.IsError,
				"read-only calls in one step must overlap, got: %s", tr.Content)
		}
	}
}

// TestMutatingCallBlocksLaterCallsInSameStep pins the other half of the
// segment contract: a mutating call must complete before a later call in
// the same step starts, so a view emitted after an edit still sees
// post-edit content.
func TestMutatingCallBlocksLaterCallsInSameStep(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	model := &twoCallStepModel{names: []string{tools.EditToolName, tools.ViewToolName}}
	editDone := make(chan struct{})

	edit := fantasy.NewAgentTool(
		tools.EditToolName,
		"test edit",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			time.Sleep(200 * time.Millisecond)
			close(editDone)
			return fantasy.NewTextResponse("edited"), nil
		},
	)
	view := fantasy.NewAgentTool(
		tools.ViewToolName,
		"test view",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			select {
			case <-editDone:
				return fantasy.NewTextResponse("serial ok"), nil
			default:
				return fantasy.NewTextErrorResponse("view started before the preceding edit finished"), nil
			}
		},
	)
	sa := testSessionAgent(env, model, model, "system", edit, view).(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "edit then view",
		MaxOutputTokens: 1000,
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	for _, msg := range msgs {
		for _, tr := range msg.ToolResults() {
			require.False(t, tr.IsError,
				"a mutating call must block later calls in the same step, got: %s", tr.Content)
		}
	}
}
