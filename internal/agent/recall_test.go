package agent

import (
	"strings"
	"testing"

	"github.com/admAgent/admAgent/internal/context"
	"github.com/admAgent/admAgent/internal/llm"
	"github.com/admAgent/admAgent/internal/message"
	"github.com/stretchr/testify/require"
)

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

	// Nothing archived yet -> no injection.
	require.Equal(t, "", a.recallContextForStep("s", []llm.Message{{Role: llm.RoleUser, RawText: "x"}}))

	// Archive a relevant fact via the Salience Gate / Rail 3 path.
	a.ctxMgr.Compact("s", []message.Message{{
		ID:   "u1",
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "We decided to keep the Rail 0 anchor layer for safety"},
		},
	}})

	got := a.recallContextForStep("s", []llm.Message{{Role: llm.RoleUser, RawText: "rail 0 anchor safety"}})
	require.True(t, strings.Contains(got, "Recalled archived history"),
		"recall should inject a labeled system block")
	require.Contains(t, got, "Rail 0 anchor layer")

	// Disabled -> empty again even with archived content.
	a.disableContextRecall = true
	require.Equal(t, "", a.recallContextForStep("s", []llm.Message{{Role: llm.RoleUser, RawText: "rail 0 anchor safety"}}))
}

func TestRecallContextForStepNilManager(t *testing.T) {
	a := &sessionAgent{} // ctxMgr nil
	require.Equal(t, "", a.recallContextForStep("s", []llm.Message{{Role: llm.RoleUser, RawText: "x"}}))
}
