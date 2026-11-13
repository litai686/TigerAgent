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

	// Nothing archived yet -> no injection.
	require.Equal(t, "",
		a.recallContextForStep(stdctx.Background(), "s", []llm.Message{{Role: llm.RoleUser, RawText: "x"}}, model, 0))

	// Archive a relevant fact via the Salience Gate / Rail 3 path.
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

// TestRecallContextForStepStrictEmpty: with only a single common word shared
// with the archive, the strict path injects NOTHING instead of the
// least-irrelevant entry.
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

// TestRecallQuerySourcesComposite verifies the composite query follows the
// current subtask: user request first, then assistant focus and tool calls.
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
	a := &sessionAgent{} // ctxMgr nil
	model := recallTestModel()
	require.Equal(t, "",
		a.recallContextForStep(stdctx.Background(), "s", []llm.Message{{Role: llm.RoleUser, RawText: "x"}}, model, 0))
}

// TestRecallContextForStepBudgetCap verifies the recall caps the
// recalled history at the 70% context limit, even
// when far more archived history is relevant.
func TestRecallContextForStepBudgetCap(t *testing.T) {
	a := &sessionAgent{ctxMgr: context.NewManager()}
	model := recallTestModel()

	// Build a large body of archived history sharing a theme so it all matches
	// the query. Each entry carries a unique "item-N" marker so we can count
	// how many entries were actually recalled (not substring occurrences).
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

	// Push committedTokens high so the 70% context limit leaves room for only
	// ~2 entries; the recall must respect that cap instead of dumping all 60.
	committed := int64(0.70*200_000) - 300
	got := a.recallContextForStep(stdctx.Background(), "s",
		[]llm.Message{{Role: llm.RoleUser, RawText: "anchor layer safety design"}}, model, committed)
	require.NotEmpty(t, got)

	// Each recalled entry contains exactly one "item-" marker.
	count := strings.Count(got, "item-")
	require.Greater(t, count, 0, "at least one entry should always be recalled when something matches")
	require.LessOrEqual(t, count, 3, "recalled entries must respect the 70%% target cap")
}

func messageIDFor(i int) string {
	return "m" + string(rune('a'+i%26)) + string(rune('0'+i/26))
}
