package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestReasoningWithToolCallsWireFormat verifies that an assistant message with
// both Reasoning and ToolCalls serializes the reasoning_content field correctly
// for DeepSeek-style thinking-mode providers that require it to be passed back
// verbatim when tool calls are present.
func TestReasoningWithToolCallsWireFormat(t *testing.T) {
	req := &Request{
		Model: "test",
		Messages: []Message{
			{Role: RoleUser, RawText: "hi"},
			{
				Role:      RoleAssistant,
				RawText:   "let me check",
				Reasoning: "the user wants me to check something",
				ToolCalls: []ToolCall{
					{ID: "call_1", Name: "read_file", Input: json.RawMessage(`{"path":"foo"}`)},
				},
			},
		},
	}
	c := New("http://x", "")
	w := c.toWire(req)
	if len(w.Messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(w.Messages))
	}
	asst := w.Messages[1]
	if asst.Role != "assistant" {
		t.Errorf("role = %q, want assistant", asst.Role)
	}
	if asst.Reasoning == nil || *asst.Reasoning != "the user wants me to check something" {
		t.Errorf("reasoning_content = %v, want pointer to %q (DeepSeek 400001)", asst.Reasoning, "the user wants me to check something")
	}
	if len(asst.ToolCalls) != 1 {
		t.Errorf("tool_calls = %d, want 1", len(asst.ToolCalls))
	}

	// Also verify via raw JSON marshalling (the wire payload).
	b, _ := json.Marshal(w)
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("unmarshal wire: %v", err)
	}
	msgs, _ := raw["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("wire messages count = %d, want 2", len(msgs))
	}
	m1, _ := msgs[1].(map[string]any)
	if _, ok := m1["reasoning_content"]; !ok {
		t.Errorf("wire payload missing reasoning_content: %v", m1)
	}
	if r, _ := m1["reasoning_content"].(string); r != "the user wants me to check something" {
		t.Errorf("wire reasoning_content = %q, want full reasoning text", r)
	}
}

// TestAssistantToolCallAlwaysEmitsReasoningContent is the regression test for
// DeepSeek's HTTP 400 / code 400001 error
// ("If thinking mode and tool calls, 'reasoning_content' must be passed back to
// the API."): when an assistant message carries tool_calls, the wire payload
// MUST include reasoning_content, even when the model's turn produced no
// reasoning text. The pointer-to-string trick lets us emit an explicit "" while
// keeping omitempty for assistant messages without tool calls and for every
// non-assistant role.
func TestAssistantToolCallAlwaysEmitsReasoningContent(t *testing.T) {
	c := New("http://x", "")
	w := c.toWire(&Request{
		Model: "test",
		Messages: []Message{
			{Role: RoleUser, RawText: "hi"},
			// Assistant message with a tool call but ZERO reasoning text — the
			// exact case DeepSeek rejected before this fix.
			{
				Role:    RoleAssistant,
				RawText: "",
				ToolCalls: []ToolCall{
					{ID: "call_1", Name: "multiedit", Input: json.RawMessage(`{"path":"foo"}`)},
				},
			},
		},
	})
	if len(w.Messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(w.Messages))
	}
	asst := w.Messages[1]
	if asst.Reasoning == nil {
		t.Fatal("wire reasoning_content pointer is nil; DeepSeek-style gateway will reject this request (400001)")
	}
	if *asst.Reasoning != "" {
		t.Errorf("wire reasoning_content = %q, want empty string for reasoning-less assistant turn", *asst.Reasoning)
	}

	// And the field must show up in the actual JSON payload.
	b, _ := json.Marshal(w)
	if !strings.Contains(string(b), `"reasoning_content":""`) {
		t.Errorf("wire payload missing reasoning_content field; raw=%s", string(b))
	}
}

// TestNonAssistantOrToolLessOmitsReasoningContent verifies we don't spam
// reasoning_content on messages that don't need it: user messages, tool
// results, and assistant turns that finished without tool calls must still
// omit the field when there's no reasoning text (no surprise unknown fields
// for non-thinking providers like vanilla OpenAI /chat/completions).
func TestNonAssistantOrToolLessOmitsReasoningContent(t *testing.T) {
	c := New("http://x", "")
	w := c.toWire(&Request{
		Model: "test",
		Messages: []Message{
			{Role: RoleUser, RawText: "hi"},
			{Role: RoleAssistant, RawText: "answer without tools"},
			{Role: RoleTool, ToolCallID: "x", RawText: "ok"},
		},
	})
	b, _ := json.Marshal(w)
	if strings.Contains(string(b), "reasoning_content") {
		t.Errorf("reasoning_content should be omitted when not in thinking-mode-with-tools; raw=%s", string(b))
	}
}
