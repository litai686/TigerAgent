package model

import (
	"testing"

	"github.com/admAgent/admAgent/internal/agent/tools"
	"github.com/admAgent/admAgent/internal/message"
	"github.com/admAgent/admAgent/internal/ui/chat"
	"github.com/stretchr/testify/require"
)

// TestChatRemoveMessageWithInfo is the regression test for the leftover
// divider and tool-call records seen after undoing a turn. An assistant
// end-of-turn message renders several related list items:
//
//   - the assistant message itself (keyed by msgID)
//   - the model/provider/duration footer (keyed by chat.AssistantInfoID(msgID))
//   - each tool call the assistant made (keyed by toolCall.ID, but storing
//     the parent msgID in MessageID())
//
// The DeletedEvent handler used to call RemoveMessage(msgID) only, which
// removed the assistant message but orphaned the footer and every tool item —
// leaving dangling "Local Model via ..." dividers and "Bash curl ..." records
// on screen after an undo.
func TestChatRemoveMessageWithInfo(t *testing.T) {
	t.Parallel()

	u := newTestUI()

	msgItem := testMessageItem{id: "m1", text: "the answer"}
	divider := testMessageItem{
		id:   chat.AssistantInfoID("m1"),
		text: "── Local Model via Local Model · 3s ──",
	}
	tc := message.ToolCall{
		ID:       "tc1",
		Name:     tools.BashToolName,
		Input:    `{"command":"curl -s example.com"}`,
		Finished: true,
	}
	toolItem := chat.NewToolMessageItem(u.com.Styles, "m1", tc, nil, false)

	u.chat.SetMessages(msgItem, toolItem, divider)
	require.NotNil(t, u.chat.MessageItem("m1"))
	require.NotNil(t, u.chat.MessageItem(chat.AssistantInfoID("m1")))
	require.NotNil(t, u.chat.MessageItem("tc1"))

	// Removing only the message orphans the divider and tool item — the pre-fix bug.
	u.chat.SetMessages(msgItem, toolItem, divider)
	u.chat.RemoveMessage("m1")
	require.Nil(t, u.chat.MessageItem("m1"))
	require.NotNil(t, u.chat.MessageItem(chat.AssistantInfoID("m1")),
		"RemoveMessage alone must leave the divider (documents the bug)")
	require.NotNil(t, u.chat.MessageItem("tc1"),
		"RemoveMessage alone must leave the tool item (documents the bug)")

	// The combined removal clears message, footer, and all child tool items.
	u.chat.SetMessages(msgItem, toolItem, divider)
	u.chat.RemoveMessageWithInfo("m1")
	require.Nil(t, u.chat.MessageItem("m1"))
	require.Nil(t, u.chat.MessageItem(chat.AssistantInfoID("m1")),
		"RemoveMessageWithInfo must also remove the assistant-info divider")
	require.Nil(t, u.chat.MessageItem("tc1"),
		"RemoveMessageWithInfo must also remove child tool items")

	// It is a no-op for a plain message with no footer or tools (e.g. a user
	// message): removing the message must not panic or affect siblings.
	other := testMessageItem{id: "m2", text: "kept"}
	u.chat.SetMessages(other, msgItem)
	u.chat.RemoveMessageWithInfo("m1")
	require.NotNil(t, u.chat.MessageItem("m2"), "sibling must survive")
	require.Nil(t, u.chat.MessageItem("m1"))
}
