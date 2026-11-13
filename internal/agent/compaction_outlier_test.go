package agent

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

// TestMessageTokenCountIncludesToolResults pins the fix that made tool output
// visible to the tail budget, the clamp and the post-compaction guard.
func TestMessageTokenCountIncludesToolResults(t *testing.T) {
	withTool := message.Message{
		Role: message.Tool,
		Parts: []message.ContentPart{
			message.ToolResult{ToolCallID: "c1", Name: "bash", Content: "0123456789abcdef"},
		},
	}
	require.Equal(t, int64(4), messageTokenCount(withTool),
		"tool result text must count toward the message's request size")

	plain := message.Message{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "0123456789abcdef"}},
	}
	require.Equal(t, int64(4), messageTokenCount(plain))

	// Tool-call arguments are on the wire too (ToAIMessage sends ToolCallPart).
	withCall := message.Message{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: "c1", Name: "write", Input: strings.Repeat("x", 400)},
		},
	}
	require.GreaterOrEqual(t, messageTokenCount(withCall), int64(100),
		"tool-call input must count toward the request size")

	// Inlined text attachments are sent with the prompt as well.
	withAttachment := message.Message{
		Role: message.User,
		Parts: []message.ContentPart{
			message.BinaryContent{MIMEType: "text/markdown", Data: []byte(strings.Repeat("y", 400))},
		},
	}
	require.GreaterOrEqual(t, messageTokenCount(withAttachment), int64(100),
		"a text attachment must count toward the request size")
}

// TestClipMiddleToTokensTinyBudget verifies a 1-token budget clips instead of
// returning the whole text twice (half used to round down to zero, which means
// "no limit" to tokencount.Truncate).
func TestClipMiddleToTokensTinyBudget(t *testing.T) {
	text := "0123456789abcdefghij"
	got := clipMiddleToTokens(text, 1)
	require.NotContains(t, got, text, "a clipped text must not contain the full text")
	require.Less(t, len(got), 2*len(text))
}

// TestOutlierMessageTokensFloorsAboveToolCap keeps the in-place truncation
// threshold above the tool-result cap, so a normal (already compressed) result
// is never rewritten and only genuine outliers are touched.
func TestOutlierMessageTokensFloorsAboveToolCap(t *testing.T) {
	const cw = 65536
	// A large fixed overhead (tool schemas + system prompt) shrinks the usable
	// budget so the target/4 term falls below the floor.
	got := outlierMessageTokens(cw, 25_000)
	require.Equal(t, int64(deriveToolResultMaxTokens(cw))*2, got)

	// A large window with the same overhead must not lower the floor.
	require.GreaterOrEqual(t, outlierMessageTokens(128_000, 20_000), int64(deriveToolResultMaxTokens(128_000))*2)
}
