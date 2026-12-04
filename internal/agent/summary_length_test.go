package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

// TestSummaryLengthHintScalesWithTierBudget pins the fix for the fixed 600-token
// cap: a large window must be allowed to spend its tier budget, while a small
// tier keeps the brevity floor that prevents mid-section truncation.
func TestSummaryLengthHintScalesWithTierBudget(t *testing.T) {
	cases := []struct {
		target      int64
		wantBudget  int64
		wantMaxItem int
	}{
		{512, 600, 6},
		{1200, 960, 6},
		{3000, 2400, 9},
		{6144, 4915, 12},
	}
	for _, tc := range cases {
		hint := summaryLengthHint(tc.target)
		require.Contains(t, hint, fmt.Sprintf("约 %d tokens", tc.wantBudget), "target=%d", tc.target)
		require.Contains(t, hint, fmt.Sprintf("最多 %d 条", tc.wantMaxItem), "target=%d", tc.target)
	}

	// A 600k window uses the large cap, so its summary is not limited to the
	// small-window brevity floor.
	require.Equal(t, summaryMaxTokensCapLarge, deriveSummaryMaxTokens(600_000))
	require.Contains(t, summaryLengthHint(int64(deriveSummaryMaxTokens(600_000))), "约 4915 tokens")
}

type captureSummaryRunner struct {
	last *llm.Request
}

func (c *captureSummaryRunner) Stream(_ context.Context, req *llm.Request, _ llm.Handlers) error {
	cp := *req
	cp.Messages = append([]llm.Message(nil), req.Messages...)
	c.last = &cp
	return nil
}

// TestSummarizeIntoCarriesDynamicLengthHint pins that every tier request ends
// with the per-tier budget derived from its own summaryTarget, and that the
// summarizer keeps reasoning disabled.
func TestSummarizeIntoCarriesDynamicLengthHint(t *testing.T) {
	env := testEnv(t)
	runner := &captureSummaryRunner{}
	agent := testSessionAgent(env, runner, runner, "system prompt").(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "summary hint")
	require.NoError(t, err)
	summaryMsg, err := env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
		Role:             message.Assistant,
		IsSummaryMessage: true,
	})
	require.NoError(t, err)

	subset := []message.Message{{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: strings.Repeat("history ", 200)}},
	}}
	var usage fantasy.Usage
	require.NoError(t, agent.summarizeInto(t.Context(), &summaryMsg, subset, 10.0, 3000, "总结上面的对话", &usage))
	require.NotNil(t, runner.last)
	require.Equal(t, "none", runner.last.ReasoningEffort)
	last := runner.last.Messages[len(runner.last.Messages)-1]
	require.Equal(t, llm.RoleUser, last.Role)
	require.Contains(t, last.RawText, "总结上面的对话")
	require.Contains(t, last.RawText, "约 2400 tokens")
	require.Contains(t, last.RawText, "最多 9 条")
}
