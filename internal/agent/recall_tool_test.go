package agent

import (
	"strings"
	"testing"

	stdctx "context"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/agent/tools"
	railctx "github.com/tigerAgent/tigerAgent/internal/context"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/message"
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

	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: `{}`})
	require.NoError(t, err)
	require.True(t, resp.IsError)

	resp, err = tool.Run(ctx, fantasy.ToolCall{Input: `{"query":"rail 0 anchor layer"}`})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "Rail 0 anchor layer")
	require.Contains(t, resp.Content, "[archived · turn")
	require.Contains(t, resp.Content, "may be outdated")

	resp, err = tool.Run(ctx, fantasy.ToolCall{Input: `{"query":"zzzz qqqq"}`})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "no archived history matched")

	resp, err = tool.Run(stdctx.Background(), fantasy.ToolCall{Input: `{"query":"rail"}`})
	require.NoError(t, err)
	require.True(t, resp.IsError)
}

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

func recallToolIndexedManager() *railctx.Manager {
	m := railctx.NewManager()
	m.CompactWithBudget("s", []message.Message{
		{
			ID:    "m0",
			Role:  message.User,
			Parts: []message.ContentPart{message.TextContent{Text: "first decision about caching"}},
		},
		{
			ID:    "m1",
			Role:  message.Assistant,
			Parts: []message.ContentPart{message.TextContent{Text: "second note about caching"}},
		},
		{
			ID:    "m2",
			Role:  message.User,
			Parts: []message.ContentPart{message.TextContent{Text: "third note about caching"}},
		},
	}, 0, map[string]int{"m0": 0, "m1": 1, "m2": 2})
	return m
}

func TestRecallToolRange(t *testing.T) {
	tool := newRecallTool(recallToolIndexedManager())
	ctx := tools.WithSessionID(stdctx.Background(), "s")

	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: `{"range":[1,2]}`})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "#1")
	require.Contains(t, resp.Content, "second note about caching")
	require.Contains(t, resp.Content, "#2")
	require.NotContains(t, resp.Content, "first decision about caching")

	resp, err = tool.Run(ctx, fantasy.ToolCall{Input: `{"range":[1,2],"page":2}`})
	require.NoError(t, err)
	require.Contains(t, resp.Content, "Page 2 is outside #1..#2")

	resp, err = tool.Run(ctx, fantasy.ToolCall{Input: `{"range":[90,99]}`})
	require.NoError(t, err)
	require.Contains(t, resp.Content, "No archived entries in #90..#99")
}

func TestRecallToolExpand(t *testing.T) {
	tool := newRecallTool(recallToolIndexedManager())
	ctx := tools.WithSessionID(stdctx.Background(), "s")

	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: `{"expand":[2,99]}`})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "third note about caching")
	require.Contains(t, resp.Content, "No archived entry for #99")

	resp, err = tool.Run(ctx, fantasy.ToolCall{Input: `{"expand":[1],"query":"caching"}`})
	require.NoError(t, err)
	require.Contains(t, resp.Content, "Ignored: query")
	require.Contains(t, resp.Content, "second note about caching")

	resp, err = tool.Run(ctx, fantasy.ToolCall{Input: `{"expand":[0,1,2,3,4,5]}`})
	require.NoError(t, err)
	require.Contains(t, resp.Content, "at most 5")
}

func TestRecallToolRequiresAnAction(t *testing.T) {
	tool := newRecallTool(recallToolIndexedManager())
	ctx := tools.WithSessionID(stdctx.Background(), "s")

	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: `{}`})
	require.NoError(t, err)
	require.True(t, resp.IsError)
}

func TestPinnedSummaryPrefix(t *testing.T) {
	require.Equal(t, "---\nA\n\nF\n---\n", pinnedSummaryPrefix("A", "F"))
	require.Equal(t, "---\nA\n---\n", pinnedSummaryPrefix("A", ""))
	require.Equal(t, "---\nF\n---\n", pinnedSummaryPrefix("", "F"))
}

func TestRecallToolNamesBudgetClippedEntries(t *testing.T) {
	m := railctx.NewManager()
	long := strings.Repeat("alpha beta gamma delta ", 400)
	m.CompactWithBudget("s", []message.Message{
		{
			ID:    "m0",
			Role:  message.User,
			Parts: []message.ContentPart{message.TextContent{Text: "start the task"}},
		},
		{
			ID:    "m1",
			Role:  message.Assistant,
			Parts: []message.ContentPart{message.TextContent{Text: long}},
		},
		{
			ID:    "m2",
			Role:  message.Assistant,
			Parts: []message.ContentPart{message.TextContent{Text: long}},
		},
	}, 0, map[string]int{"m0": 0, "m1": 1, "m2": 2})

	tool := newRecallTool(m)
	ctx := tools.WithSessionID(stdctx.Background(), "s")

	resp, err := tool.Run(ctx, fantasy.ToolCall{Input: `{"range":[1,2]}`})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "token budget")
	require.Contains(t, resp.Content, "#2", "the entry the budget cut off must be named")
	require.Contains(t, resp.Content, "capped at", "a shortened entry must say its text is partial")
}
