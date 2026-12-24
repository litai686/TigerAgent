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

// toolScriptModel is an llm.ModelRunner that asks for the next tool name in its
// script on every agent step and records each such request. Recording requests
// is what makes the loop's synthetic nudges observable: they are appended to the
// wire request only and never persisted to the session.
//
// An empty script entry ends the turn with a plain text stop. Requests without a
// tool catalogue are not agent steps (session-title generation shares this
// runner), so they are answered with plain text and leave the script untouched.
type toolScriptModel struct {
	mu       sync.Mutex
	script   []string
	step     int
	requests []llm.Request
}

func (m *toolScriptModel) Stream(ctx context.Context, req *llm.Request, h llm.Handlers) error {
	if len(req.Tools) == 0 {
		return finishWithText(h, "plain answer")
	}

	m.mu.Lock()
	m.requests = append(m.requests, *req)
	name := ""
	if m.step < len(m.script) {
		name = m.script[m.step]
	}
	step := m.step
	m.step++
	m.mu.Unlock()

	if name == "" {
		return finishWithText(h, "done")
	}

	if h.ToolCall != nil {
		input, err := json.Marshal(map[string]string{"file_path": "x.txt"})
		if err != nil {
			return err
		}
		if err := h.ToolCall(llm.ToolCallContent{
			ToolCallID: fmt.Sprintf("call-%d", step+1),
			ToolName:   name,
			Input:      input,
		}); err != nil {
			return err
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonToolCalls})
	}
	return nil
}

func finishWithText(h llm.Handlers, text string) error {
	if h.TextDelta != nil {
		if err := h.TextDelta("", text); err != nil {
			return err
		}
	}
	if h.StepFinish != nil {
		return h.StepFinish(llm.StepResult{FinishReason: llm.FinishReasonStop})
	}
	return nil
}

func requestTexts(req llm.Request) []string {
	texts := make([]string, 0, len(req.Messages))
	for _, msg := range req.Messages {
		if msg.RawText != "" {
			texts = append(texts, msg.RawText)
		}
	}
	return texts
}

func (m *toolScriptModel) sentText() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var bodies []string
	for _, req := range m.requests {
		bodies = append(bodies, requestTexts(req)...)
	}
	return strings.Join(bodies, "\n")
}

func TestAliasedToolFailuresAreCountedOnTheRealTool(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	model := &toolScriptModel{script: []string{"read_file", "read_file", "read_file", ""}}
	var executions atomic.Int32
	view := fantasy.NewAgentTool(
		tools.ViewToolName,
		"test view",
		func(_ context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			executions.Add(1)
			return fantasy.NewTextErrorResponse("view exploded"), nil
		},
	)
	sa := testSessionAgent(env, model, model, "system", view).(*sessionAgent)

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	_, err = sa.Run(t.Context(), SessionAgentCall{
		SessionID:       sess.ID,
		Prompt:          "read x.txt",
		MaxOutputTokens: 1000,
	})
	require.NoError(t, err)

	require.Equal(t, int32(3), executions.Load(),
		"every aliased read_file call must run the canonical view tool")

	sent := model.sentText()
	require.Contains(t, sent, "The tool 'view' has failed 3 times in a row",
		"the failure warning must name the tool that ran, not the alias the model invented")
	require.NotContains(t, sent, "The tool 'read_file' has failed",
		"an aliased call must never be reported under the name the model invented")
}
