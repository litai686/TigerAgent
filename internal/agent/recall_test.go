package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	stdctx "context"

	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/context"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

// recallTestModel is a large-context model used to exercise the token-budgeted
// recall assembly without the budget collapsing to zero.
func recallTestModel() Model {
	return Model{ModelInfo: config.ModelInfo{ContextWindow: 200_000, DefaultMaxTokens: 8_000}}
}

func TestLatestUserQueryPicksLastUser(t *testing.T) {
	msgs := []llm.Message{
		{Role: llm.RoleUser, RawText: "first question"},
		{Role: llm.RoleAssistant, RawText: "thinking out loud"},
		{Role: llm.RoleTool, ToolCallID: "t", RawText: "tool result"},
		{Role: llm.RoleUser, RawText: "actual question"},
	}
	require.Equal(t, "actual question", latestUserQuery(msgs))
}

func TestLatestUserQueryEmptyWhenNoUser(t *testing.T) {
	msgs := []llm.Message{
		{Role: llm.RoleAssistant, RawText: "hi"},
		{Role: llm.RoleTool, ToolCallID: "t", RawText: "r"},
	}
	require.Equal(t, "", latestUserQuery(msgs))
}

func TestRecallContextForStep(t *testing.T) {
	a := &sessionAgent{ctxMgr: context.NewManager()}
	model := recallTestModel()

	require.Equal(t, "",
		a.recallContextForStep(stdctx.Background(), "s", []llm.Message{{Role: llm.RoleUser, RawText: "x"}}, model, 0))

	a.ctxMgr.Compact("s", []message.Message{{
		ID:   "u1",
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "We decided to keep the Rail 0 anchor layer for safety"},
		},
	}})

	got := a.recallContextForStep(stdctx.Background(), "s",
		[]llm.Message{{Role: llm.RoleUser, RawText: "rail 0 anchor safety"}}, model, 0)
	require.True(t, strings.Contains(got, "Recalled archived history"),
		"recall should inject a labeled block")
	require.Contains(t, got, "Rail 0 anchor layer")
	require.Contains(t, got, "[archived · turn",
		"recalled entries must carry a freshness stamp")
	require.Contains(t, got, "may be outdated",
		"the preamble must mark recall as possibly stale")
}

func TestRecallContextForStepStrictEmpty(t *testing.T) {
	a := &sessionAgent{ctxMgr: context.NewManager()}
	model := recallTestModel()
	a.ctxMgr.Compact("s", []message.Message{{
		ID:   "u1",
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "We decided to keep the Rail 0 anchor layer for safety"},
		},
	}})
	got := a.recallContextForStep(stdctx.Background(), "s",
		[]llm.Message{{Role: llm.RoleUser, RawText: "the weather report"}}, model, 0)
	require.Equal(t, "", got, "strict recall must prefer empty over irrelevant")
}

func TestRecallQuerySourcesComposite(t *testing.T) {
	msgs := []llm.Message{
		{Role: llm.RoleUser, RawText: "fix the login bug"},
		{Role: llm.RoleAssistant, RawText: "I will inspect the auth middleware now"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "t1", Name: "grep", Input: json.RawMessage(`{"pattern":"AuthMiddleware"}`)},
		}},
	}
	got := recallQuerySources(msgs)
	require.Len(t, got, 3)
	require.Equal(t, "fix the login bug", got[0])
	require.Contains(t, got[1], "auth middleware")
	require.Contains(t, got[2], "grep")
	require.Contains(t, got[2], "AuthMiddleware")
}

func TestRecallContextForStepNilManager(t *testing.T) {
	a := &sessionAgent{}
	model := recallTestModel()
	require.Equal(t, "",
		a.recallContextForStep(stdctx.Background(), "s", []llm.Message{{Role: llm.RoleUser, RawText: "x"}}, model, 0))
}

func TestRecallContextForStepBudgetCap(t *testing.T) {
	a := &sessionAgent{ctxMgr: context.NewManager()}
	model := recallTestModel()

	const n = 60
	for i := 0; i < n; i++ {
		a.ctxMgr.Compact("s", []message.Message{{
			ID:   messageIDFor(i),
			Role: message.User,
			Parts: []message.ContentPart{
				message.TextContent{Text: fmt.Sprintf(
					"anchor layer safety design token budget item-%d ", i,
				) +
					strings.Repeat("padding padding ", 30)},
			},
		}})
	}

	committed := int64(0.70*200_000) - 300
	got := a.recallContextForStep(stdctx.Background(), "s",
		[]llm.Message{{Role: llm.RoleUser, RawText: "anchor layer safety design"}}, model, committed)
	require.NotEmpty(t, got)

	count := strings.Count(got, "item-")
	require.Greater(t, count, 0, "at least one entry should always be recalled when something matches")
	require.LessOrEqual(t, count, 3, "recalled entries must respect the 70%% target cap")
}

func messageIDFor(i int) string {
	return "m" + string(rune('a'+i%26)) + string(rune('0'+i/26))
}
