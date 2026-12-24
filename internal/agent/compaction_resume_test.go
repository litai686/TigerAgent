package agent

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/csync"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

func tailMsg(role message.MessageRole, text string) message.Message {
	return message.Message{Role: role, Parts: []message.ContentPart{message.TextContent{Text: text}}}
}

func TestAlignTailBoundaryMovesBackToUserTurn(t *testing.T) {
	msgs := []message.Message{
		tailMsg(message.User, "goal"),
		tailMsg(message.User, "turn one"),
		tailMsg(message.Assistant, "tool call"),
		tailMsg(message.Tool, "tool result"),
		tailMsg(message.User, "turn two"),
		tailMsg(message.Assistant, "tool call two"),
		tailMsg(message.Tool, "tool result two"),
	}
	require.Equal(t, 4, alignTailBoundary(msgs, 1, 5))
}

func TestAlignTailBoundaryKeepsUserTurnStart(t *testing.T) {
	msgs := []message.Message{
		tailMsg(message.User, "goal"),
		tailMsg(message.User, "turn one"),
		tailMsg(message.Assistant, "tool call"),
		tailMsg(message.User, "turn two"),
	}
	require.Equal(t, 3, alignTailBoundary(msgs, 1, 3))

	summary := tailMsg(message.Assistant, "summary")
	summary.IsSummaryMessage = true
	msgs[1] = summary
	require.Equal(t, 1, alignTailBoundary(msgs, 1, 1+0))
}

func TestAlignTailBoundaryNeverEmptiesCompressionRange(t *testing.T) {
	msgs := []message.Message{
		tailMsg(message.User, "goal"),
		tailMsg(message.Assistant, "tool call"),
		tailMsg(message.Tool, "tool result"),
	}
	require.Equal(t, 1, alignTailBoundary(msgs, 1, 1))
	require.Equal(t, len(msgs), alignTailBoundary(msgs, 1, 2))
}

func TestAlignTailBoundaryKeepsToolCallGroupTogether(t *testing.T) {
	callGroup := message.Message{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: "call_1", Name: "view", Input: `{}`},
			message.ToolCall{ID: "call_2", Name: "view", Input: `{}`},
			message.ToolCall{ID: "call_3", Name: "view", Input: `{}`},
			message.ToolCall{ID: "call_4", Name: "view", Input: `{}`},
		},
	}
	msgs := []message.Message{
		tailMsg(message.User, "goal"),
		tailMsg(message.Assistant, "old"),
		tailMsg(message.Tool, "old result"),
		callGroup,
		{Role: message.Tool, Parts: []message.ContentPart{message.ToolResult{ToolCallID: "call_1", Name: "view", Content: "r1"}}},
		{Role: message.Tool, Parts: []message.ContentPart{message.ToolResult{ToolCallID: "call_2", Name: "view", Content: "r2"}}},
		{Role: message.Tool, Parts: []message.ContentPart{message.ToolResult{ToolCallID: "call_3", Name: "view", Content: "r3"}}},
		{Role: message.Tool, Parts: []message.ContentPart{message.ToolResult{ToolCallID: "call_4", Name: "view", Content: "r4"}}},
		tailMsg(message.Assistant, "after"),
	}
	require.Equal(t, 3, alignTailBoundary(msgs, 1, 6))
}

func TestAlignTailBoundaryKeepsTrailingToolGroup(t *testing.T) {
	callGroup := message.Message{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: "call_1", Name: "view", Input: `{}`},
			message.ToolCall{ID: "call_2", Name: "view", Input: `{}`},
		},
	}
	msgs := []message.Message{
		tailMsg(message.User, "goal"),
		callGroup,
		{Role: message.Tool, Parts: []message.ContentPart{message.ToolResult{ToolCallID: "call_1", Name: "view", Content: "r1"}}},
		{Role: message.Tool, Parts: []message.ContentPart{message.ToolResult{ToolCallID: "call_2", Name: "view", Content: "r2"}}},
	}
	require.Equal(t, len(msgs), alignTailBoundary(msgs, 1, 2))

	withAfter := append(append([]message.Message{}, msgs...), tailMsg(message.Assistant, "after"))
	require.Equal(t, 4, alignTailBoundary(withAfter, 1, 2))
}

func TestMessageGroupEndCoversToolResults(t *testing.T) {
	callGroup := message.Message{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: "call_1", Name: "view", Input: `{}`},
			message.ToolCall{ID: "call_2", Name: "view", Input: `{}`},
		},
	}
	msgs := []message.Message{
		tailMsg(message.User, "goal"),
		callGroup,
		{Role: message.Tool, Parts: []message.ContentPart{message.ToolResult{ToolCallID: "call_1", Name: "view", Content: "r1"}}},
		{Role: message.Tool, Parts: []message.ContentPart{message.ToolResult{ToolCallID: "call_2", Name: "view", Content: "r2"}}},
		tailMsg(message.Assistant, "after"),
	}
	require.Equal(t, 3, messageGroupEnd(msgs, 1))
	require.Equal(t, 0, messageGroupEnd(msgs, 0))
	require.Equal(t, 4, messageGroupEnd(msgs, 4))
}

func TestIsBareAcknowledgement(t *testing.T) {
	for _, text := range []string{"OK", "ok.", "Done", "已完成"} {
		require.True(t, isBareAcknowledgement(text), text)
	}
	for _, text := range []string{
		"",
		"Implemented the retry logic and verified it with the full test suite, all green.",
		"OK\n\nNext: run the tests.",
		strings.Repeat("x", 61),
	} {
		require.False(t, isBareAcknowledgement(text), text)
	}
}

func TestEstimateScaleLearnsUndercount(t *testing.T) {
	a := &sessionAgent{}
	require.Equal(t, 1.0, a.estimateScaleFor("s"), "no measurement yet")

	a.recordEstimateScale("s", 1000, 900)
	require.Equal(t, 1.0, a.estimateScaleFor("s"))

	a.recordEstimateScale("s", 1000, 1180)
	require.InDelta(t, 1.18, a.estimateScaleFor("s"), 1e-9)

	a.recordEstimateScale("s", 1000, 1400)
	require.InDelta(t, 1.29, a.estimateScaleFor("s"), 1e-9)

	a.recordEstimateScale("other", 10, 100)
	require.InDelta(t, maxEstimateScale, a.estimateScaleFor("other"), 1e-9)
}

func TestEstimateScaleAppliedToPostSummarizeEstimate(t *testing.T) {
	a := &sessionAgent{
		systemPrompt:       csync.NewValue("sys"),
		systemPromptPrefix: csync.NewValue("prefix"),
	}
	a.recordEstimateScale("s", 100, 125)
	got := a.estimatePostSummarizePromptTokens("s", 1000, 200)
	base := int64(1000 + 200 + approxTokenCount("sys") + approxTokenCount("prefix"))
	require.Equal(t, int64(float64(base)*1.25), got)
	require.Equal(t, base, a.estimatePostSummarizePromptTokens("unmeasured", 1000, 200))
}

func TestCompressionReduces(t *testing.T) {
	orig := strings.Repeat("A", 12000)
	require.True(t, compressionReduces(orig, strings.Repeat("A", 1000)))
	require.False(t, compressionReduces(orig, orig), "no reduction must not count as compressed")
	require.False(t, compressionReduces(orig, ""))
	require.False(t, compressionReduces(strings.Repeat("B", 1000), strings.Repeat("B", 960)))
}
