package agent

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/llm"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
)

// assertNoBareAssistant fails if any assistant message in the wire request
// carries neither content nor tool calls. Strict OpenAI-compatible upstreams
// reject that shape outright ("Invalid assistant message: content or
// tool_calls must be set"), which fails every later request in the session
// once such a message lands in history.
func assertNoBareAssistant(t *testing.T, msgs []llm.Message) {
	t.Helper()
	for i, m := range msgs {
		if m.Role != llm.RoleAssistant {
			continue
		}
		hasContent := m.RawText != "" || len(m.Content) > 0
		assert.True(t, hasContent || len(m.ToolCalls) > 0,
			"assistant message %d has neither content nor tool calls: %+v", i, m)
	}
}

func TestIsReasoningOnlyAssistant(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		msg  llm.Message
		want bool
	}{
		{"reasoning only", llm.Message{Role: llm.RoleAssistant, Reasoning: "thinking"}, true},
		{"reasoning with text", llm.Message{Role: llm.RoleAssistant, RawText: "answer", Reasoning: "thinking"}, false},
		{"reasoning with tool calls", llm.Message{Role: llm.RoleAssistant, Reasoning: "thinking", ToolCalls: []llm.ToolCall{{ID: "c1"}}}, false},
		{"reasoning with content parts", llm.Message{Role: llm.RoleAssistant, Reasoning: "thinking", Content: []llm.ContentPart{{Type: llm.PartText, Text: "answer"}}}, false},
		{"text only", llm.Message{Role: llm.RoleAssistant, RawText: "answer"}, false},
		{"tool calls only", llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1"}}}, false},
		{"fully empty", llm.Message{Role: llm.RoleAssistant}, false},
		{"user with reasoning", llm.Message{Role: llm.RoleUser, Reasoning: "thinking"}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, isReasoningOnlyAssistant(tc.msg))
		})
	}
}

// A turn canceled while the model is still thinking persists with reasoning as
// its only part. Sending it would produce a message with neither content nor
// tool calls, locking the session on strict upstreams.
func TestNormalizeMessagesForWireDropsReasoningOnlyAssistant(t *testing.T) {
	t.Parallel()

	msgs := []llm.Message{
		{Role: llm.RoleUser, RawText: "check the date"},
		{Role: llm.RoleAssistant, Reasoning: "I should call get_date."},
		{Role: llm.RoleUser, RawText: "are you there?"},
	}

	got := normalizeMessagesForWire(msgs)

	require.Len(t, got, 2, "the reasoning-only turn must be dropped")
	for _, m := range got {
		assert.Equal(t, llm.RoleUser, m.Role, "only user messages may remain")
	}
	assertNoBareAssistant(t, got)
}

// Regression guard for the DeepSeek/Kimi replay contract: a completed turn
// that carries BOTH reasoning and tool calls must keep its reasoning_content,
// while a canceled thinking turn in the same conversation is dropped.
func TestNormalizeMessagesForWireDropsCanceledThinkingTurnOnly(t *testing.T) {
	t.Parallel()

	msgs := []llm.Message{
		{Role: llm.RoleUser, RawText: "check the date"},
		{
			Role:      llm.RoleAssistant,
			Reasoning: "I should call get_date.",
			ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "get_date", Input: json.RawMessage(`{}`)}},
		},
		{Role: llm.RoleTool, ToolCallID: "call_1", RawText: "2026-09-12"},
		{Role: llm.RoleUser, RawText: "and the weather?"},
		// Canceled mid-thought.
		{Role: llm.RoleAssistant, Reasoning: "Thinking about weather…"},
		{Role: llm.RoleUser, RawText: "are you there?"},
	}

	got := normalizeMessagesForWire(msgs)

	// user, assistant(tool call), tool, user, user — the canceled turn is gone.
	require.Len(t, got, 5)

	asst := got[1]
	require.Equal(t, llm.RoleAssistant, asst.Role)
	require.Len(t, asst.ToolCalls, 1)
	assert.Equal(t, "I should call get_date.", asst.Reasoning,
		"completed tool-call turns keep reasoning_content for DeepSeek/Kimi replay")
	assertNoBareAssistant(t, got)
}

// Empty assistant turns produced by a degenerate empty-stop response are
// deliberately kept in the running conversation (the model should still see
// them as history). Only turns whose sole payload is reasoning are dropped.
func TestNormalizeMessagesForWireKeepsFullyEmptyAssistantTurn(t *testing.T) {
	t.Parallel()

	msgs := []llm.Message{
		{Role: llm.RoleUser, RawText: "hi"},
		{Role: llm.RoleAssistant},
		{Role: llm.RoleUser, RawText: "please continue"},
	}

	got := normalizeMessagesForWire(msgs)

	require.Len(t, got, 3)
	assert.Equal(t, llm.RoleAssistant, got[1].Role)
}

// fantasyMessagesToLLM is the other entry point that builds a request body
// (the summarizer calls it directly, without normalizeMessagesForWire), so it
// must drop reasoning-only turns as well.
func TestFantasyMessagesToLLMDropsReasoningOnlyAssistant(t *testing.T) {
	t.Parallel()

	history := []fantasy.Message{
		{Role: fantasy.MessageRoleUser, Content: []fantasy.MessagePart{
			fantasy.TextPart{Text: "check the date"},
		}},
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{
			fantasy.ReasoningPart{Text: "I should call get_date."},
			fantasy.ToolCallPart{ToolCallID: "call_1", ToolName: "get_date", Input: "{}"},
		}},
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{
			fantasy.ToolResultPart{
				ToolCallID: "call_1",
				Output:     fantasy.ToolResultOutputContentText{Text: "2026-09-12"},
			},
		}},
		{Role: fantasy.MessageRoleUser, Content: []fantasy.MessagePart{
			fantasy.TextPart{Text: "and the weather?"},
		}},
		// Canceled while thinking: persisted with reasoning as its only part.
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{
			fantasy.ReasoningPart{Text: "Thinking about weather…"},
		}},
		{Role: fantasy.MessageRoleUser, Content: []fantasy.MessagePart{
			fantasy.TextPart{Text: "are you there?"},
		}},
	}

	got := fantasyMessagesToLLM(history, false)

	require.Len(t, got, 5, "the reasoning-only turn must be dropped")

	asst := got[1]
	require.Equal(t, llm.RoleAssistant, asst.Role)
	require.Len(t, asst.ToolCalls, 1)
	assert.Equal(t, "I should call get_date.", asst.Reasoning,
		"a turn with tool calls keeps its reasoning_content")
	assertNoBareAssistant(t, got)
}
