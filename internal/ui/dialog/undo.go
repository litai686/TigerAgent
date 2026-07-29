package dialog

import (
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/admAgent/admAgent/internal/i18n"
	"github.com/admAgent/admAgent/internal/ui/common"
	uv "github.com/charmbracelet/ultraviolet"
)

// UndoID is the identifier for the undo confirmation dialog.
const UndoID = "undo"

// Undo represents a confirmation dialog for rolling back the previous agent
// turn. It mirrors the Quit confirmation dialog but asks before discarding the
// last user message and the assistant's response.
type Undo struct {
	com        *common.Common
	sessionID  string
	selectedNo bool // true if "Keep" button is selected
	keyMap     struct {
		LeftRight,
		EnterSpace,
		Yes,
		No,
		Tab,
		Close key.Binding
	}
}

var _ Dialog = (*Undo)(nil)

// NewUndo creates a new undo confirmation dialog for the given session.
func NewUndo(com *common.Common, sessionID string) *Undo {
	u := &Undo{
		com:        com,
		sessionID:  sessionID,
		selectedNo: true, // default to "Keep" to avoid accidental data loss
	}
	u.keyMap.LeftRight = key.NewBinding(
		key.WithKeys("left", "right"),
		key.WithHelp("←/→", i18n.S("switch options")),
	)
	u.keyMap.EnterSpace = key.NewBinding(
		key.WithKeys("enter", " "),
		key.WithHelp("enter/space", i18n.S("confirm")),
	)
	u.keyMap.Yes = key.NewBinding(
		key.WithKeys("y", "Y"),
		key.WithHelp("y/Y", i18n.S("Undo")),
	)
	u.keyMap.No = key.NewBinding(
		key.WithKeys("n", "N"),
		key.WithHelp("n/N", i18n.S("Keep")),
	)
	u.keyMap.Tab = key.NewBinding(
		key.WithKeys("tab"),
		key.WithHelp("tab", i18n.S("switch options")),
	)
	u.keyMap.Close = CloseKey
	return u
}

// ID implements [Model].
func (*Undo) ID() string {
	return UndoID
}

// HandleMsg implements [Model].
func (u *Undo) HandleMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, u.keyMap.Close):
			return ActionClose{}
		case key.Matches(msg, u.keyMap.LeftRight, u.keyMap.Tab):
			u.selectedNo = !u.selectedNo
		case key.Matches(msg, u.keyMap.EnterSpace):
			if !u.selectedNo {
				return ActionUndo{SessionID: u.sessionID}
			}
			return ActionClose{}
		case key.Matches(msg, u.keyMap.Yes):
			return ActionUndo{SessionID: u.sessionID}
		case key.Matches(msg, u.keyMap.No):
			return ActionClose{}
		}
	}

	return nil
}

// Draw implements [Dialog].
func (u *Undo) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	question := i18n.S("Undo the last turn?")
	detail := i18n.S("This will restore the working tree to the state before your last message: the assistant's file changes AND any manual edits you made since then will be discarded, along with the turn's messages and tool calls.")
	baseStyle := u.com.Styles.Dialog.Quit.Content
	buttonOpts := []common.ButtonOpts{
		{Text: i18n.S("Undo"), Selected: !u.selectedNo, Padding: 3},
		{Text: i18n.S("Keep"), Selected: u.selectedNo, Padding: 3},
	}
	buttons := common.ButtonGroup(u.com.Styles, buttonOpts, " ")
	content := baseStyle.Render(
		lipgloss.JoinVertical(
			lipgloss.Center,
			question,
			"",
			baseStyle.Render(detail),
			"",
			buttons,
		),
	)

	view := u.com.Styles.Dialog.Quit.Frame.Render(content)
	DrawCenter(scr, area, view)
	return nil
}

// ShortHelp implements [help.KeyMap].
func (u *Undo) ShortHelp() []key.Binding {
	return []key.Binding{
		u.keyMap.LeftRight,
		u.keyMap.EnterSpace,
	}
}

// FullHelp implements [help.KeyMap].
func (u *Undo) FullHelp() [][]key.Binding {
	return [][]key.Binding{
		{u.keyMap.LeftRight, u.keyMap.EnterSpace, u.keyMap.Yes, u.keyMap.No},
		{u.keyMap.Tab, u.keyMap.Close},
	}
}
