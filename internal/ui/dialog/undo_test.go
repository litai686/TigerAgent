package dialog

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/admAgent/admAgent/internal/ui/common"
	"github.com/admAgent/admAgent/internal/ui/styles"
	"github.com/stretchr/testify/require"
)

func newTestUndo(sessionID string) *Undo {
	s := styles.CharmtonePantera()
	com := &common.Common{Styles: &s}
	return NewUndo(com, sessionID)
}

// TestUndo_YesTriggersUndo verifies that confirming the dialog dispatches
// ActionUndo carrying the session ID, so the undo actually runs.
func TestUndo_YesTriggersUndo(t *testing.T) {
	t.Parallel()

	d := newTestUndo("sess-123")

	// Default selection is "Keep" (safe), so enter/space must NOT undo yet.
	require.IsType(t, ActionClose{}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))

	// Move selection to "Undo" via arrows, then confirm with enter.
	d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyLeft})
	action := d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	undo, ok := action.(ActionUndo)
	require.True(t, ok, "enter on Undo selection must produce ActionUndo")
	require.Equal(t, "sess-123", undo.SessionID)

	// 'y' shortcut also triggers undo regardless of current selection.
	d2 := newTestUndo("sess-456")
	action = d2.HandleMsg(keyMsg('y'))
	undo, ok = action.(ActionUndo)
	require.True(t, ok, "y must produce ActionUndo")
	require.Equal(t, "sess-456", undo.SessionID)
}

// TestUndo_NoKeepsTurn verifies that declining the dialog closes it without
// undoing, so a mis-press never discards the user's last turn.
func TestUndo_NoKeepsTurn(t *testing.T) {
	t.Parallel()

	d := newTestUndo("sess-789")

	// Default selection is "Keep", so enter closes without undo.
	require.IsType(t, ActionClose{}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))

	// Escape and 'n' also close.
	require.IsType(t, ActionClose{}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape}))
	require.IsType(t, ActionClose{}, d.HandleMsg(keyMsg('n')))
}
