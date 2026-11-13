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

// TestAlignTailBoundaryMovesBackToUserTurn pins fix 4: when the tail would
// start on an assistant/tool message whose user request is being compressed,
// the boundary moves back so the verbatim tail begins at that user turn.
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
	// Tail would be [assistant, tool]: it starts mid-turn.
	require.Equal(t, 4, alignTailBoundary(msgs, 1, 5))
}

// TestAlignTailBoundaryKeepsUserTurnStart verifies a tail that already starts
// on a user message (or a summary) is left untouched.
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

// TestAlignTailBoundaryNeverEmptiesCompressionRange verifies the boundary is
// never moved onto startCompress: that would leave oldMsgs empty and turn
// compaction into a no-op.
func TestAlignTailBoundaryNeverEmptiesCompressionRange(t *testing.T) {
	msgs := []message.Message{
		tailMsg(message.User, "goal"),
		tailMsg(message.Assistant, "tool call"),
		tailMsg(message.Tool, "tool result"),
	}
	// startCompress == 1 and the tail starts at 1: no room to move back.
	require.Equal(t, 1, alignTailBoundary(msgs, 1, 1))
	// Same when the search window cannot reach a user turn.
	require.Equal(t, 2, alignTailBoundary(msgs, 1, 2))
}

// TestIsBareAcknowledgement pins the false-finish detector used after a
// compaction resume.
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

// TestEstimateScaleLearnsUndercount verifies the learned correction only tracks
// undercounts and stays inside its bounds.
func TestEstimateScaleLearnsUndercount(t *testing.T) {
	a := &sessionAgent{}
	require.Equal(t, 1.0, a.estimateScaleFor("s"), "no measurement yet")

	// Over-estimates are ignored: they are safe for the guard.
	a.recordEstimateScale("s", 1000, 900)
	require.Equal(t, 1.0, a.estimateScaleFor("s"))

	a.recordEstimateScale("s", 1000, 1180)
	require.InDelta(t, 1.18, a.estimateScaleFor("s"), 1e-9)

	// A second measurement is averaged with the previous one.
	a.recordEstimateScale("s", 1000, 1400)
	require.InDelta(t, 1.29, a.estimateScaleFor("s"), 1e-9)

	// Extreme outliers clamp, so one bad session cannot double every estimate.
	a.recordEstimateScale("other", 10, 100)
	require.InDelta(t, maxEstimateScale, a.estimateScaleFor("other"), 1e-9)
}

// TestEstimateScaleAppliedToPostSummarizeEstimate verifies the correction is
// actually applied to the post-compaction counter.
func TestEstimateScaleAppliedToPostSummarizeEstimate(t *testing.T) {
	a := &sessionAgent{
		systemPrompt:       csync.NewValue("sys"),
		systemPromptPrefix: csync.NewValue("prefix"),
	}
	a.recordEstimateScale("s", 100, 125) // ratio 1.25
	got := a.estimatePostSummarizePromptTokens("s", 1000, 200)
	base := int64(1000 + 200 + approxTokenCount("sys") + approxTokenCount("prefix"))
	require.Equal(t, int64(float64(base)*1.25), got)
	require.Equal(t, base, a.estimatePostSummarizePromptTokens("unmeasured", 1000, 200))
}

// TestCompressionReduces verifies an abstraction that does not shrink the
// payload is rejected instead of being tagged "compressed".
func TestCompressionReduces(t *testing.T) {
	orig := strings.Repeat("A", 12000)
	require.True(t, compressionReduces(orig, strings.Repeat("A", 1000)))
	require.False(t, compressionReduces(orig, orig), "no reduction must not count as compressed")
	require.False(t, compressionReduces(orig, ""))
	// A 5% shave is not worth an extra model call either.
	require.False(t, compressionReduces(strings.Repeat("B", 1000), strings.Repeat("B", 960)))
}
