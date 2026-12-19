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
	confirmation bool
	active       bool
	completed    bool
	queued       bool
	printed      chan struct{}
}

type promptPrint struct {
	text    string
	printed chan struct{}
}

func filterPromptMessage(model tea.Model, message tea.Msg) tea.Msg {
	if request, ok := message.(promptPrint); ok {
		model.(*promptModel).printed = request.printed
		return tea.Println(request.text)()
	}
	return message
}

func (model *promptModel) Init() tea.Cmd { return nil }

func (model *promptModel) View() tea.View { return tea.NewView(model.Editor.View()) }

func (model *promptModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	// The renderer has processed the print message before calling Update.
	if model.printed != nil {
		close(model.printed)
		model.printed = nil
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
		editorMessage = legacytea.WindowSizeMsg{Width: message.Width, Height: message.Height}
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
