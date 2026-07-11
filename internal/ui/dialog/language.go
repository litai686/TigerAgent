package dialog

import (
	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/admAgent/admAgent/internal/i18n"
	"github.com/admAgent/admAgent/internal/ui/common"
	"github.com/admAgent/admAgent/internal/ui/list"
	"github.com/admAgent/admAgent/internal/ui/styles"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/sahilm/fuzzy"
)

const (
	// LanguageID is the identifier for the UI language picker dialog.
	LanguageID              = "language"
	languageDialogMaxWidth  = 50
	languageDialogMaxHeight = 12
)

// LanguageOption represents a UI language option.
type LanguageOption struct {
	ID          string
	Name        string // Native display name (not translated).
	Description string // English source string, localized via i18n at render time.
}

// AllLanguages lists all supported UI languages in display order.
var AllLanguages = []LanguageOption{
	{ID: "en", Name: "English", Description: "English"},
	{ID: "zh-CN", Name: "简体中文", Description: "Simplified Chinese"},
}

// LanguageName returns the native display name for a language ID.
func LanguageName(l i18n.Language) string {
	for _, o := range AllLanguages {
		if i18n.Language(o.ID) == l {
			return o.Name
		}
	}
	return "English"
}

// Language represents a dialog for selecting the UI language.
type Language struct {
	com   *common.Common
	help  help.Model
	list  *list.FilterableList
	input textinput.Model

	keyMap struct {
		Select   key.Binding
		Next     key.Binding
		Previous key.Binding
		UpDown   key.Binding
		Close    key.Binding
	}
}

// LanguageItem represents a language list item.
type LanguageItem struct {
	*list.Versioned
	option    LanguageOption
	isCurrent bool
	t         *styles.Styles
	m         fuzzy.Match
	cache     map[int]string
	focused   bool
}

// Finished implements list.Item.
func (n *LanguageItem) Finished() bool {
	return true
}

var (
	_ Dialog   = (*Language)(nil)
	_ ListItem = (*LanguageItem)(nil)
)

// NewLanguage creates a new UI language picker dialog.
func NewLanguage(com *common.Common) *Language {
	n := &Language{com: com}

	h := help.New()
	h.Styles = com.Styles.DialogHelpStyles()
	n.help = h

	n.list = list.NewFilterableList()
	n.list.Focus()

	n.input = textinput.New()
	n.input.SetVirtualCursor(false)
	n.input.Placeholder = i18n.S("Type to filter")
	n.input.SetStyles(com.Styles.TextInput)
	n.input.Focus()

	n.keyMap.Select = key.NewBinding(
		key.WithKeys("enter", "ctrl+y"),
		key.WithHelp("enter", i18n.S("confirm")),
	)
	n.keyMap.Next = key.NewBinding(
		key.WithKeys("down", "ctrl+n"),
		key.WithHelp("↓", i18n.S("next item")),
	)
	n.keyMap.Previous = key.NewBinding(
		key.WithKeys("up", "ctrl+p"),
		key.WithHelp("↑", i18n.S("previous item")),
	)
	n.keyMap.UpDown = key.NewBinding(
		key.WithKeys("up", "down"),
		key.WithHelp("↑/↓", i18n.S("choose")),
	)
	n.keyMap.Close = CloseKey

	n.setItems()
	return n
}

// ID implements Dialog.
func (n *Language) ID() string {
	return LanguageID
}

// HandleMsg implements [Dialog].
func (n *Language) HandleMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, n.keyMap.Close):
			return ActionClose{}
		case key.Matches(msg, n.keyMap.Previous):
			n.list.Focus()
			if n.list.IsSelectedFirst() {
				n.list.SelectLast()
				n.list.ScrollToBottom()
				break
			}
			n.list.SelectPrev()
			n.list.ScrollToSelected()
		case key.Matches(msg, n.keyMap.Next):
			n.list.Focus()
			if n.list.IsSelectedLast() {
				n.list.SelectFirst()
				n.list.ScrollToTop()
				break
			}
			n.list.SelectNext()
			n.list.ScrollToSelected()
		case key.Matches(msg, n.keyMap.Select):
			selectedItem := n.list.SelectedItem()
			if selectedItem == nil {
				break
			}
			langItem, ok := selectedItem.(*LanguageItem)
			if !ok {
				break
			}
			return ActionSelectLanguage{Lang: langItem.option.ID}
		default:
			var cmd tea.Cmd
			n.input, cmd = n.input.Update(msg)
			value := n.input.Value()
			n.list.SetFilter(value)
			n.list.ScrollToTop()
			n.list.SetSelected(0)
			return ActionCmd{cmd}
		}
	}
	return nil
}

// Cursor returns the cursor position relative to the dialog.
func (n *Language) Cursor() *tea.Cursor {
	return InputCursor(n.com.Styles, n.input.Cursor())
}

// Draw implements [Dialog].
func (n *Language) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	t := n.com.Styles
	width := max(0, min(languageDialogMaxWidth, area.Dx()))
	height := max(0, min(languageDialogMaxHeight, area.Dy()))
	innerWidth := width - t.Dialog.View.GetHorizontalFrameSize()
	heightOffset := t.Dialog.Title.GetVerticalFrameSize() + titleContentHeight +
		t.Dialog.InputPrompt.GetVerticalFrameSize() + inputContentHeight +
		t.Dialog.HelpView.GetVerticalFrameSize() +
		t.Dialog.View.GetVerticalFrameSize()

	n.input.SetWidth(innerWidth - t.Dialog.InputPrompt.GetHorizontalFrameSize() - 1)
	n.list.SetSize(innerWidth, height-heightOffset)
	n.help.SetWidth(innerWidth)

	rc := NewRenderContext(t, width)
	rc.Title = i18n.S("Language")
	inputView := t.Dialog.InputPrompt.Render(n.input.View())
	rc.AddPart(inputView)

	visibleCount := len(n.list.FilteredItems())
	if n.list.Height() >= visibleCount {
		n.list.ScrollToTop()
	} else {
		n.list.ScrollToSelected()
	}

	listView := t.Dialog.List.Height(n.list.Height()).Render(n.list.Render())
	rc.AddPart(listView)
	rc.Help = n.help.View(n)

	view := rc.Render()

	cur := n.Cursor()
	DrawCenterCursor(scr, area, view, cur)
	return cur
}

// ShortHelp implements [help.KeyMap].
func (n *Language) ShortHelp() []key.Binding {
	return []key.Binding{
		n.keyMap.UpDown,
		n.keyMap.Select,
		n.keyMap.Close,
	}
}

// FullHelp implements [help.KeyMap].
func (n *Language) FullHelp() [][]key.Binding {
	m := [][]key.Binding{}
	slice := []key.Binding{
		n.keyMap.Select,
		n.keyMap.Next,
		n.keyMap.Previous,
		n.keyMap.Close,
	}
	for i := 0; i < len(slice); i += 4 {
		end := min(i+4, len(slice))
		m = append(m, slice[i:end])
	}
	return m
}

func (n *Language) setItems() {
	currentLang := string(i18n.Get())

	items := make([]list.FilterableItem, 0, len(AllLanguages))
	selectedIndex := 0
	for i, option := range AllLanguages {
		item := &LanguageItem{
			Versioned: list.NewVersioned(),
			option:    option,
			isCurrent: option.ID == currentLang,
			t:         n.com.Styles,
		}
		items = append(items, item)
		if option.ID == currentLang {
			selectedIndex = i
		}
	}

	n.list.SetItems(items...)
	n.list.SetSelected(selectedIndex)
	n.list.ScrollToSelected()
}

// Filter returns the filter value for the language item.
func (n *LanguageItem) Filter() string {
	return n.option.Name + " " + i18n.S(n.option.Description)
}

// ID returns the unique identifier for the language option.
func (n *LanguageItem) ID() string {
	return n.option.ID
}

// SetFocused sets the focus state of the language item.
func (n *LanguageItem) SetFocused(focused bool) {
	if n.focused == focused {
		return
	}
	n.cache = nil
	n.focused = focused
	if n.Versioned != nil {
		n.Bump()
	}
}

// SetMatch sets the fuzzy match for the language item.
func (n *LanguageItem) SetMatch(m fuzzy.Match) {
	if sameFuzzyMatch(n.m, m) {
		return
	}
	n.cache = nil
	n.m = m
	if n.Versioned != nil {
		n.Bump()
	}
}

// Render returns the string representation of the language item.
func (n *LanguageItem) Render(width int) string {
	info := ""
	if n.isCurrent {
		info = i18n.S("current")
	}
	title := n.option.Name + " — " + i18n.S(n.option.Description)
	st := ListItemStyles{
		ItemBlurred:     n.t.Dialog.NormalItem,
		ItemFocused:     n.t.Dialog.SelectedItem,
		InfoTextBlurred: n.t.Dialog.ListItem.InfoBlurred,
		InfoTextFocused: n.t.Dialog.ListItem.InfoFocused,
	}
	return renderItem(st, title, info, n.focused, width, n.cache, &n.m)
}
