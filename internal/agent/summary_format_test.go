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

type scriptedSummaryRunner struct {
	requests  []*llm.Request
	responses []string
	idx       int
}

func (r *scriptedSummaryRunner) Stream(_ context.Context, req *llm.Request, h llm.Handlers) error {
	r.requests = append(r.requests, req)
	resp := ""
	if r.idx < len(r.responses) {
		resp = r.responses[r.idx]
	}
	r.idx++
	if h.TextDelta != nil {
		return h.TextDelta("", resp)
	}
	return nil
}

func TestTierPromptsEmitSixSectionDigestOnce(t *testing.T) {
	sys, user := ancientTierPrompts(true, nil)
	require.Contains(t, sys, "## 早期历史要点（已强压缩）")
	require.NotContains(t, sys, "## 1. 目标")
	require.Contains(t, user, "## 早期历史要点（已强压缩）")
	require.NotContains(t, user, "## 1. 目标")

	sysOnly, userOnly := ancientTierPrompts(false, nil)
	require.Contains(t, sysOnly, "## 1. 目标")
	require.Contains(t, userOnly, "6 个小节")
	require.NotContains(t, sysOnly, "## 早期历史要点（已强压缩）")

	recentSys, recentUser := recentTierPrompts(nil)
	require.Contains(t, recentSys, "## 1. 目标")
	require.Contains(t, recentUser, "6 个小节")
	require.NotContains(t, recentSys, "## 早期历史要点（已强压缩）")
}

func TestCarryForwardSummariesWrapsAndDemotesHeadings(t *testing.T) {
	prev := message.Message{
		Role:             message.Assistant,
		IsSummaryMessage: true,
		Parts:            []message.ContentPart{message.TextContent{Text: "## 早期历史要点（已强压缩）\n- old\n\n---\n\n## 1. 目标\n旧目标\n## 6. 下一步\n旧下一步"}},
	}
	got := carryForwardSummaries([]message.Message{prev}, 10000)
	require.True(t, strings.HasPrefix(got, carriedSummaryHeading+"\n\n"))
	require.Contains(t, got, "### 早期历史要点（已强压缩）")
	require.Contains(t, got, "### 1. 目标")
	require.NotContains(t, got, "\n## 1. 目标")
	require.Contains(t, got, "旧目标")

	trimmed := carryForwardSummaries([]message.Message{prev}, 1)
	require.True(t, strings.HasPrefix(trimmed, carriedSummaryHeading+"\n\n"))
}

func TestSummarizeWritesSingleSixSectionDigest(t *testing.T) {
	env := testEnv(t)
	runner := &scriptedSummaryRunner{responses: []string{
		"## 早期历史要点（已强压缩）\n- 早期约束",
		"## 1. 目标\n目标\n## 2. 已确认\n- 确认\n## 3. 改动\n无\n## 4. 检查\n无\n## 5. 死路\n无\n## 6. 下一步\n下一步",
	}}
	sa := testSessionAgent(env, runner, runner, "sys").(*sessionAgent)
	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "summary format")
	require.NoError(t, err)
	create := func(role message.MessageRole, text string) {
		_, cErr := env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
			Role:  role,
			Parts: []message.ContentPart{message.TextContent{Text: text}},
		})
		require.NoError(t, cErr)
	}
	create(message.User, "实现功能")
	for i := 0; i < 30; i++ {
		create(message.Assistant, fmt.Sprintf("step %d", i))
	}

	require.NoError(t, sa.Summarize(ctx, sess.ID, fantasy.ProviderOptions{}))
	require.Len(t, runner.requests, 2)
	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)
	var summary *message.Message
	for i := range msgs {
		if msgs[i].IsSummaryMessage {
			summary = &msgs[i]
			break
		}
	}
	require.NotNil(t, summary)
	text := summary.Content().Text
	require.Equal(t, 1, strings.Count(text, "## 1. 目标"), "summary=%q", text)
	require.Equal(t, 1, strings.Count(text, "## 早期历史要点（已强压缩）"), "summary=%q", text)
}
