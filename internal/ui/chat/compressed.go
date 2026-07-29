package chat

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/admAgent/admAgent/internal/i18n"
	"github.com/admAgent/admAgent/internal/message"
	"github.com/admAgent/admAgent/internal/ui/list"
	"github.com/admAgent/admAgent/internal/ui/styles"
)

// CompressedHistoryItem collapses a contiguous run of messages that were
// marked compressed by the agent's summarizer into a single expandable row.
//
// The agent no longer deletes compressed history from the store (see the
// is_compressed column), so the full transcript is preserved. Rendering all
// of it inline would make long sessions unreadable, so we fold each run of
// compressed messages behind a one-line header that the user can expand to
// read the original verbatim content.
type CompressedHistoryItem struct {
	*list.Versioned
	*highlightableMessageItem
	*cachedMessageItem
	*focusableMessageItem

	sty         *styles.Styles
	msgs        []*message.Message
	toolResults map[string]message.ToolResult
	expanded    bool
}

var (
	_ MessageItem         = (*CompressedHistoryItem)(nil)
	_ Expandable          = (*CompressedHistoryItem)(nil)
	_ list.MouseClickable = (*CompressedHistoryItem)(nil)
)

// NewCompressedHistoryItem creates a collapsible item for a run of compressed
// messages. msgs must be non-empty and in chronological order. toolResults is
// the session-wide tool result map used to link tool calls to their results
// when the item is expanded.
func NewCompressedHistoryItem(sty *styles.Styles, msgs []*message.Message, toolResults map[string]message.ToolResult) MessageItem {
	v := list.NewVersioned()
	return &CompressedHistoryItem{
		Versioned:                v,
		highlightableMessageItem: defaultHighlighter(sty, v),
		cachedMessageItem:        &cachedMessageItem{},
		focusableMessageItem:     newFocusableMessageItem(v),
		sty:                      sty,
		msgs:                     msgs,
		toolResults:              toolResults,
	}
}

// ID implements MessageItem. A stable id derived from the first message in the
// run keeps the list memo happy across re-renders.
func (c *CompressedHistoryItem) ID() string {
	if len(c.msgs) == 0 {
		return "compressed-history:empty"
	}
	return "compressed-history:" + c.msgs[0].ID
}

// Finished implements list.Item. The item is immutable once built; toggling
// expansion bumps the version, which the list treats as an unfreeze.
func (c *CompressedHistoryItem) Finished() bool {
	return true
}

// ToggleExpanded implements Expandable. Returns the new expanded state.
func (c *CompressedHistoryItem) ToggleExpanded() bool {
	c.expanded = !c.expanded
	c.clearCache()
	c.Bump()
	return c.expanded
}

// HandleMouseClick implements list.MouseClickable. Any left click on the row
// toggles expansion.
func (c *CompressedHistoryItem) HandleMouseClick(btn ansi.MouseButton, x, y int) bool {
	return btn == ansi.MouseLeft
}

// RawRender implements MessageItem.
func (c *CompressedHistoryItem) RawRender(width int) string {
	cappedWidth := cappedMessageWidth(width)
	if cached, _, ok := c.getCachedRender(cappedWidth); ok {
		return cached
	}
	var content string
	if c.expanded {
		content = c.renderExpanded(width)
	} else {
		content = c.renderCollapsed(cappedWidth)
	}
	c.setCachedRender(content, cappedWidth, lipgloss.Height(content))
	return content
}

// renderCollapsed renders the single-line summary shown when the run is
// folded.
func (c *CompressedHistoryItem) renderCollapsed(width int) string {
	arrow := "▸"
	label := i18n.S("compressed history messages")
	hint := i18n.S("press space to expand")
	text := fmt.Sprintf("%s %d %s · %s", arrow, len(c.msgs), label, hint)
	return c.sty.Messages.SectionHeader.Render(text)
}

// renderExpanded reconstructs the verbatim messages inside the run.
func (c *CompressedHistoryItem) renderExpanded(width int) string {
	var sb strings.Builder
	for i, msg := range c.msgs {
		if i > 0 {
			sb.WriteString("\n\n")
		}
		for _, item := range ExtractMessageItems(c.sty, msg, c.toolResults) {
			if rr, ok := item.(list.RawRenderable); ok {
				sb.WriteString(rr.RawRender(width))
			} else if r, ok := item.(list.Item); ok {
				sb.WriteString(r.Render(width))
			}
		}
	}
	return sb.String()
}

// Render implements MessageItem. Mirrors AssistantMessageItem: apply the
// focused/blurred prefix to every line so a collapsed or expanded row reads
// like any other message in the list.
func (c *CompressedHistoryItem) Render(width int) string {
	useCache := !c.isHighlighted()
	key := c.prefixCacheKey(width)
	if useCache {
		if cached, ok := c.getCachedPrefixedRender(width, key); ok {
			return cached
		}
	}

	focused := c.sty.Messages.AssistantFocused.Render()
	blurred := c.sty.Messages.AssistantBlurred.Render()
	rendered := c.RawRender(width)
	lines := strings.Split(rendered, "\n")
	for i, line := range lines {
		if c.focused {
			lines[i] = focused + line
		} else {
			lines[i] = blurred + line
		}
	}
	out := strings.Join(lines, "\n")

	if useCache {
		c.setCachedPrefixedRender(out, width, key)
	}
	return out
}

// prefixCacheKey derives the cache key for the per-line prefixed render. Content
// changes (expansion toggle) clear the prefixed cache via clearCache, so the
// key only needs to encode the visual state that survives steady-state: width
// and focus.
func (c *CompressedHistoryItem) prefixCacheKey(width int) uint64 {
	k := uint64(width) << 1
	if c.focused {
		k |= 1
	}
	return k
}
