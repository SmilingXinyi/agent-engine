package cli

import (
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/bubbles/key"
	legacytea "github.com/charmbracelet/bubbletea"
	"github.com/knz/bubbline"
	"github.com/knz/bubbline/editline"
)

// Bubbline receives this v1 event only after the CLI recognizes Shift+Enter.
const editorNewlineKey = legacytea.KeyCtrlO

type promptState uint8

const (
	promptReady promptState = iota
	promptWorking
	promptThinking
	promptApproval
	promptQuestion
	promptError
)

func (state promptState) appearance() (title, color string) {
	switch state {
	case promptWorking:
		return "Working", "\x1b[94m"
	case promptThinking:
		return "Thinking", "\x1b[94m"
	case promptApproval:
		return "Awaiting approval", "\x1b[93m"
	case promptQuestion:
		return "Awaiting answer", "\x1b[93m"
	case promptError:
		return "Error", "\x1b[91m"
	default:
		return "Ready", "\x1b[92m"
	}
}

func newEditor(multiline bool) *bubbline.Editor {
	editor := bubbline.New()
	editor.NextPrompt = "· "
	editor.KeyMap.AlwaysComplete.Unbind()
	if multiline {
		editor.KeyMap.AlwaysNewline = key.NewBinding(
			key.WithKeys(editorNewlineKey.String()),
			key.WithHelp("Shift+Enter", "newline"),
		)
	} else {
		editor.KeyMap.AlwaysNewline.Unbind()
	}
	// Only the CLI owns the terminal lifecycle and process control.
	editor.KeyMap.SignalQuit.Unbind()
	editor.KeyMap.SignalTTYStop.Unbind()
	return editor
}

// Bubble Tea v2 owns the terminal. Bubbline remains a v1 editor widget.
type promptModel struct {
	*bubbline.Editor
	state        promptState
	width        int
	height       int
	confirmation bool
	active       bool
	completed    bool
	dismissed    bool
	queued       bool
	printed      chan struct{}
}

type promptPrint struct {
	text    string
	printed chan struct{}
}

type dismissPrompt struct{}

func filterPromptMessage(model tea.Model, message tea.Msg) tea.Msg {
	if request, ok := message.(promptPrint); ok {
		model.(*promptModel).printed = request.printed
		return tea.Println(request.text)()
	}
	return message
}

func (model *promptModel) Init() tea.Cmd { return nil }

func (model *promptModel) View() tea.View {
	content := "Ctrl+C cancels the turn"
	if model.Editor != nil {
		content = model.Editor.View()
	} else if model.width > 0 && model.width < len(content) {
		content = "Ctrl+C"
		if model.width < len(content) {
			content = ""
		}
	}
	if model.dismissed {
		content = ""
	} else if !model.completed && model.width >= 3 && model.height >= 4 {
		title, color := model.state.appearance()
		title = title[:min(len(title), model.width-3)]
		header := "─ " + title + " " + strings.Repeat("─", model.width-len(title)-3)
		footer := strings.Repeat("─", model.width)
		const reset = "\x1b[0m"
		content = color + header + reset + "\n" + content + "\n" + color + footer + reset
	}
	view := tea.NewView(content)
	view.DisableBracketedPasteMode = model.Editor == nil
	return view
}

func (model *promptModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	// The renderer has processed the print message before calling Update.
	if model.printed != nil {
		close(model.printed)
		model.printed = nil
		return model, nil
	}
	if _, ok := message.(dismissPrompt); ok {
		if !model.completed {
			model.dismissed = true
		}
		return model, tea.Quit
	}
	if model.dismissed {
		return model, nil
	}
	if state, ok := message.(promptState); ok {
		model.state = state
		return model, nil
	}
	if size, ok := message.(tea.WindowSizeMsg); ok {
		model.width, model.height = size.Width, size.Height
	}
	if model.Editor == nil {
		return model, nil
	}
	var editorMessage legacytea.Msg
	switch message := message.(type) {
	case tea.KeyPressMsg:
		switch message.Keystroke() {
		case "shift+enter":
			if model.confirmation {
				return model, nil
			}
			editorMessage = legacytea.KeyMsg{Type: editorNewlineKey}
		case "ctrl+j", "ctrl+o", "alt+enter":
			return model, nil
		case "tab", "ctrl+i":
			if model.active {
				if strings.TrimSpace(model.Value()) == "" {
					return model, nil
				}
				model.completed, model.queued = true, true
				return model, tea.Quit
			}
		case "ctrl+c":
			if model.confirmation || model.active {
				model.Err = bubbline.ErrInterrupted
				model.completed = true
				return model, tea.Quit
			}
		}
		if editorMessage == nil {
			editorMessage = editorKey(message.Key())
		}
	case tea.PasteMsg:
		editorMessage = legacytea.KeyMsg{Type: legacytea.KeyRunes, Runes: []rune(message.Content), Paste: true}
	case tea.WindowSizeMsg:
		height := message.Height
		if message.Width >= 3 && height >= 4 {
			height -= 2
		}
		editorMessage = legacytea.WindowSizeMsg{Width: message.Width, Height: height}
	case editorEvent:
		editorMessage = message.message
		if _, ok := editorMessage.(editline.InputCompleteMsg); ok {
			model.completed = true
		}
	}
	if editorMessage == nil {
		return model, nil
	}
	_, command := model.Editor.Update(editorMessage)
	return model, editorCommand(command)
}

// Look up the v1 special keys by keystroke name. Text is passed as runes,
// including multiple runes from a single input method event.
var editorKeyTypes = func() map[string]legacytea.KeyType {
	keyTypes := map[string]legacytea.KeyType{
		"space": legacytea.KeySpace, "backspace": legacytea.KeyBackspace,
		"ctrl+space": legacytea.KeyNull, "ctrl+i": legacytea.KeyTab,
		"ctrl+m": legacytea.KeyEnter, "ctrl+[": legacytea.KeyEsc,
		"ctrl+?": legacytea.KeyBackspace,
	}
	for keyType := legacytea.KeyCtrlAt; keyType <= legacytea.KeyCtrlUnderscore; keyType++ {
		keyTypes[keyType.String()] = keyType
	}
	for keyType := legacytea.KeyUp; keyType >= legacytea.KeyF20; keyType-- {
		keyTypes[keyType.String()] = keyType
	}
	return keyTypes
}()

func editorKey(pressed tea.Key) legacytea.Msg {
	alt := pressed.Mod.Contains(tea.ModAlt)
	pressed.Mod &^= tea.ModAlt | tea.ModCapsLock | tea.ModNumLock
	if pressed.Text != "" && pressed.Code != tea.KeySpace {
		return legacytea.KeyMsg{Type: legacytea.KeyRunes, Runes: []rune(pressed.Text), Alt: alt}
	}
	if keyType, ok := editorKeyTypes[pressed.Keystroke()]; ok {
		message := legacytea.KeyMsg{Type: keyType, Alt: alt}
		if keyType == legacytea.KeySpace {
			message.Runes = []rune{' '}
		}
		return message
	}
	if pressed.Text != "" {
		return legacytea.KeyMsg{Type: legacytea.KeyRunes, Runes: []rune(pressed.Text), Alt: alt}
	}
	if alt && pressed.Mod == tea.ModShift {
		if pressed.ShiftedCode != 0 {
			pressed.Code = pressed.ShiftedCode
		} else {
			pressed.Code = unicode.ToUpper(pressed.Code)
		}
		pressed.Mod &^= tea.ModShift
	}
	if alt && pressed.Mod == 0 && unicode.IsPrint(pressed.Code) {
		return legacytea.KeyMsg{Type: legacytea.KeyRunes, Runes: []rune{pressed.Code}, Alt: true}
	}
	return nil
}

type editorEvent struct{ message legacytea.Msg }

func editorCommand(command legacytea.Cmd) tea.Cmd {
	if command == nil {
		return nil
	}
	return func() tea.Msg {
		switch message := command().(type) {
		case nil:
			return nil
		case legacytea.QuitMsg:
			return tea.Quit()
		case legacytea.BatchMsg:
			commands := make(tea.BatchMsg, 0, len(message))
			for _, child := range message {
				commands = append(commands, editorCommand(child))
			}
			return commands
		default:
			if message == legacytea.ClearScreen() {
				return tea.ClearScreen()
			}
			return editorEvent{message}
		}
	}
}
