package agent

import (
	"testing"

	stdctx "context"

	"github.com/admAgent/admAgent/internal/agent/tools"
	railctx "github.com/admAgent/admAgent/internal/context"
	fantasy "github.com/admAgent/admAgent/internal/llm/agent"
	"github.com/admAgent/admAgent/internal/message"
	"github.com/stretchr/testify/require"
)

func recallToolTestManager() *railctx.Manager {
	m := railctx.NewManager()
	m.Compact("s", []message.Message{{
		ID:   "u1",
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "We decided to keep the Rail 0 anchor layer for safety"},
		},
	}})
	return m
}

func TestRecallToolRun(t *testing.T) {
	tool := newRecallTool(recallToolTestManager())
	ctx := tools.WithSessionID(stdctx.Background(), "s")

	// Missing query -> error response, not a hard error.
	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: `{}`})
	require.NoError(t, err)
	require.True(t, resp.IsError)

	// Matching query -> archived text with a freshness stamp.
	resp, err = tool.Run(ctx, fantasy.ToolCall{Input: `{"query":"rail 0 anchor layer"}`})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "Rail 0 anchor layer")
	require.Contains(t, resp.Content, "[archived · turn")
	require.Contains(t, resp.Content, "may be outdated")

	// Nothing matches -> explicit no-match text (lenient path still needs at
	// least SOME token overlap to consider anything a match).
	resp, err = tool.Run(ctx, fantasy.ToolCall{Input: `{"query":"zzzz qqqq"}`})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "no archived history matched")

	// Missing session in context -> error response.
	resp, err = tool.Run(stdctx.Background(), fantasy.ToolCall{Input: `{"query":"rail"}`})
	require.NoError(t, err)
	require.True(t, resp.IsError)
}

// TestRecallToolInjection verifies the sessionAgent owns the recall tool:
// present after construction, re-injected after every SetTools, and never
// duplicated.
func TestRecallToolInjection(t *testing.T) {
	sa := NewSessionAgent(SessionAgentOptions{}).(*sessionAgent)

	countRecall := func() int {
		n := 0
		for _, tl := range sa.tools.Copy() {
			if tl.Info().Name == RecallToolName {
				n++
			}
		}
		return n
	}
	require.Equal(t, 1, countRecall(), "recall tool must be injected on construction")

	sa.SetTools(nil)
	require.Equal(t, 1, countRecall(), "SetTools must re-inject the recall tool")

	sa.SetTools(sa.tools.Copy())
	require.Equal(t, 1, countRecall(), "recall tool must never be duplicated")
}
