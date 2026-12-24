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

	withCall := message.Message{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{ID: "c1", Name: "write", Input: strings.Repeat("x", 400)},
		},
	}
	require.GreaterOrEqual(t, messageTokenCount(withCall), int64(100),
		"tool-call input must count toward the request size")

	withAttachment := message.Message{
		Role: message.User,
		Parts: []message.ContentPart{
			message.BinaryContent{MIMEType: "text/markdown", Data: []byte(strings.Repeat("y", 400))},
		},
	}
	require.GreaterOrEqual(t, messageTokenCount(withAttachment), int64(100),
		"a text attachment must count toward the request size")
}

func TestClipMiddleToTokensTinyBudget(t *testing.T) {
	text := "0123456789abcdefghij"
	got := clipMiddleToTokens(text, 1)
	require.NotContains(t, got, text, "a clipped text must not contain the full text")
	require.Less(t, len(got), 2*len(text))
}

func TestOutlierMessageTokensFloorsAboveToolCap(t *testing.T) {
	const cw = 65536
	got := outlierMessageTokens(cw, 25_000)
	require.Equal(t, int64(deriveToolResultMaxTokens(cw))*2, got)

	require.GreaterOrEqual(t, outlierMessageTokens(128_000, 20_000), int64(deriveToolResultMaxTokens(128_000))*2)
}
