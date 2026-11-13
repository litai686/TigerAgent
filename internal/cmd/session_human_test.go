package cmd

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/stretchr/testify/require"
	"github.com/tigerAgent/tigerAgent/internal/message"
)

// TestWriteSessionPart pins the plain-text rendering of `tigerAgent session
// show` (the human output path). Every content part must stay visible now
// that the TUI renderer is gone.
func TestWriteSessionPart(t *testing.T) {
	t.Parallel()

	value := true
	bodyStyle := lipgloss.NewStyle().Width(80)
	metaStyle := lipgloss.NewStyle()
	thinkingStyle := lipgloss.NewStyle()

	render := func(part sessionShowPart) string {
		var buf strings.Builder
		writeSessionPart(&buf, bodyStyle, metaStyle, thinkingStyle, part, 80)
		return buf.String()
	}

	require.Contains(t, render(sessionShowPart{Type: "text", Text: "hello world"}), "hello world")
	require.Contains(t, render(sessionShowPart{Type: "reasoning", Thinking: "thinking hard"}), "thinking hard")
	require.Contains(t, render(sessionShowPart{Type: "tool_call", Name: "bash", Input: "go test\n./..."}), "bash go test ./...")
	require.Contains(t, render(sessionShowPart{Type: "tool_result", Name: "view", Content: "file body"}), "file body")
	require.Contains(t, render(sessionShowPart{Type: "tool_result", Name: "bash", Content: "boom", IsError: true}), "error")
	require.Contains(t, render(sessionShowPart{
		Type:     "decision",
		Decision: &message.DecisionContent{Kind: "bool", Mode: "auto", Value: &value},
	}), "true")
	require.Contains(t, render(sessionShowPart{Type: "binary", MIMEType: "image/png", Size: 42}), "image/png")
	require.Contains(t, render(sessionShowPart{Type: "image_url", URL: "https://example.com/a.png"}), "https://example.com/a.png")
	require.Empty(t, render(sessionShowPart{Type: "finish", Reason: "end_turn"}))
}
