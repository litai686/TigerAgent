package chat

import (
	"strings"
	"testing"

	"github.com/admAgent/admAgent/internal/message"
	"github.com/admAgent/admAgent/internal/ui/styles"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

// compressedUserMsg builds a minimal user message for tests.
func compressedUserMsg(id, text string) *message.Message {
	return &message.Message{
		ID:    id,
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: text}},
	}
}

// TestCompressedHistoryItemCollapsedByDefault verifies a fresh item folds its
// run into a single header line and does not leak verbatim content.
func TestCompressedHistoryItemCollapsedByDefault(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	a := compressedUserMsg("a1", "first compressed user turn")
	b := compressedUserMsg("a2", "second compressed user turn")
	a.IsCompressed = true
	b.IsCompressed = true

	item := NewCompressedHistoryItem(&sty, []*message.Message{a, b}, nil).(*CompressedHistoryItem)

	require.False(t, item.expanded, "new item must start collapsed")
	out := ansi.Strip(item.RawRender(80))
	// Collapsed: single header, no verbatim body.
	require.NotContains(t, out, "first compressed user turn")
	require.NotContains(t, out, "second compressed user turn")
	require.Contains(t, out, "2", "header must report the run length")
}

// TestCompressedHistoryItemExpandRevealsContent verifies toggling expansion
// (the same path the keyboard/mouse wiring uses) reveals the original content
// and reports the correct state.
func TestCompressedHistoryItemExpandRevealsContent(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	a := compressedUserMsg("b1", "secret first turn")
	b := compressedUserMsg("b2", "secret second turn")
	a.IsCompressed = true
	b.IsCompressed = true

	item := NewCompressedHistoryItem(&sty, []*message.Message{a, b}, nil).(*CompressedHistoryItem)
	exp, ok := any(item).(Expandable)
	require.True(t, ok, "CompressedHistoryItem must satisfy Expandable")

	require.True(t, exp.ToggleExpanded(), "first toggle must report expanded")
	require.True(t, item.expanded)
	out := ansi.Strip(item.RawRender(80))
	require.Contains(t, out, "secret first turn")
	require.Contains(t, out, "secret second turn")

	require.False(t, exp.ToggleExpanded(), "second toggle must report collapsed")
	require.False(t, item.expanded)
	collapsed := ansi.Strip(item.RawRender(80))
	require.NotContains(t, collapsed, "secret first turn")
}

// TestCompressedHistoryItemIDStable verifies the id is derived from the first
// message so the list memo stays stable across re-renders of the same run.
func TestCompressedHistoryItemIDStable(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	a := compressedUserMsg("c1", "x")
	a.IsCompressed = true
	item := NewCompressedHistoryItem(&sty, []*message.Message{a}, nil)
	require.True(t, strings.HasPrefix(item.ID(), "compressed-history:c1"))
}
