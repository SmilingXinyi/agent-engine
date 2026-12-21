//go:build darwin || linux

package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	toolsprot "github.com/SmilingXinyi/agent-engine/ai-tools/protocol"
	cliprot "github.com/SmilingXinyi/agent-engine/cli/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
	"github.com/charmbracelet/x/term"
	"github.com/creack/pty"
	"github.com/knz/bubbline"
)

type terminalTranscript struct {
	mu      sync.Mutex
	content bytes.Buffer
	changed chan struct{}
}

func (transcript *terminalTranscript) Write(content []byte) (int, error) {
	transcript.mu.Lock()
	count, err := transcript.content.Write(content)
	transcript.mu.Unlock()
	select {
	case transcript.changed <- struct{}{}:
	default:
	}
	return count, err
}

func (transcript *terminalTranscript) wait(t *testing.T, text string) {
	transcript.waitAfter(t, 0, text)
}

func (transcript *terminalTranscript) mark() int {
	transcript.mu.Lock()
	defer transcript.mu.Unlock()
	return transcript.content.Len()
}

func (transcript *terminalTranscript) waitAfter(t *testing.T, offset int, text string) int {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		transcript.mu.Lock()
		found := strings.Index(transcript.content.String()[offset:], text)
		transcript.mu.Unlock()
		if found >= 0 {
			return offset + found + len(text)
		}
		select {
		case <-transcript.changed:
		case <-timer.C:
			transcript.mu.Lock()
			content := transcript.content.String()
			transcript.mu.Unlock()
			t.Fatalf("terminal did not display %q; output: %q", text, content)
			return 0
		}
	}
}

func terminalPair(t *testing.T) (*os.File, *os.File, *terminalTranscript) {
	t.Helper()
	t.Setenv("TERM", "xterm-256color")
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatalf("PTY is required on supported platforms: %v", err)
	}
	if err := pty.Setsize(master, &pty.Winsize{Rows: 24, Cols: 80}); err != nil {
		t.Fatal(err)
	}
	transcript := &terminalTranscript{changed: make(chan struct{}, 1)}
	stopped := make(chan struct{})
	go func() { _, _ = io.Copy(transcript, master); close(stopped) }()
	t.Cleanup(func() {
		_ = slave.Close()
		_ = master.Close()
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Error("PTY output reader leaked")
		}
	})
	return master, slave, transcript
}

func terminalRead(t *testing.T, input *chatInput, ctx context.Context, prompt string, multiline bool) <-chan inputLine {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	result := make(chan inputLine, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		text, err := input.Read(ctx, prompt, multiline, promptReady)
		result <- inputLine{text: text, err: err}
	}()
	t.Cleanup(func() {
		cancel()
		waitForTerminalExit(t, done)
	})
	return result
}

func startTTYChat(t *testing.T, root string, options protocol.OpenOptions, slave *os.File) <-chan error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	finished, done := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(done)
		finished <- chat(ctx, root, options, slave, &lockedWriter{writer: slave}, nil)
	}()
	t.Cleanup(func() {
		cancel()
		waitForTerminalExit(t, done)
	})
	return finished
}

func waitForTerminalExit(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("terminal goroutine did not exit before cleanup")
	}
}

func readResult(t *testing.T, result <-chan inputLine) inputLine {
	t.Helper()
	select {
	case line := <-result:
		return line
	case <-time.After(5 * time.Second):
		t.Fatal("terminal input did not finish")
		return inputLine{}
	}
}

func typeKeys(t *testing.T, master *os.File, text string) {
	t.Helper()
	if _, err := io.WriteString(master, text); err != nil {
		t.Fatal(err)
	}
}

func TestInteractiveInitSelectsBuiltinTools(t *testing.T) {
	root := t.TempDir()
	master, slave, transcript := terminalPair(t)
	result := make(chan inputLine, 1)
	go func() {
		result <- inputLine{err: Run(t.Context(), []string{"init", root}, cliprot.Options{Input: slave, Output: slave})}
	}()
	transcript.wait(t, "File operations")
	transcript.wait(t, "Command execution")
	transcript.wait(t, "5. [x] shell")
	transcript.wait(t, "User interaction")
	transcript.wait(t, "6. [ ] ask_user")
	position := transcript.waitAfter(t, 0, "Toggle tools:")
	typeKeys(t, master, "1 99\r")
	position = transcript.waitAfter(t, position, "Enter tool numbers from 1 to 6")
	position = transcript.waitAfter(t, position, "Toggle tools:")
	typeKeys(t, master, "5 6\r")
	position = transcript.waitAfter(t, position, "5. [ ] shell")
	position = transcript.waitAfter(t, position, "6. [x] ask_user")
	transcript.waitAfter(t, position, "Toggle tools:")
	typeKeys(t, master, "\r")
	if line := readResult(t, result); line.err != nil {
		t.Fatal(line.err)
	}
	transcript.wait(t, "Workspace initialized.")
	content, err := os.ReadFile(filepath.Join(root, ".agents", "tools.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var config toolsprot.Config
	if err := protocol.DecodeYAML(content, &config); err != nil {
		t.Fatal(err)
	}
	want := []string{toolsprot.ApplyPatch, toolsprot.AskUser, toolsprot.ListDirectory, toolsprot.ReadFile, toolsprot.WriteFile}
	if got := config.EnabledNames(); !reflect.DeepEqual(got, want) {
		t.Fatalf("enabled tools = %v, want %v", got, want)
	}
}

func TestInteractiveInitCancellationWritesNoConfig(t *testing.T) {
	root := t.TempDir()
	master, slave, transcript := terminalPair(t)
	result := make(chan inputLine, 1)
	go func() {
		result <- inputLine{err: Run(t.Context(), []string{"init", root}, cliprot.Options{Input: slave, Output: slave})}
	}()
	transcript.wait(t, "Toggle tools:")
	typeKeys(t, master, "\x03")
	if line := readResult(t, result); line.err == nil || !strings.Contains(line.err.Error(), "initialization canceled") {
		t.Fatalf("expected cancellation, got %v", line.err)
	}
	for _, name := range []string{"workspace.yaml", "tools.yaml", "mcp.json", "prompt.md"} {
		if _, err := os.Stat(filepath.Join(root, ".agents", name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected %s after cancellation: %v", name, err)
		}
	}
}

func TestTerminalQuestionAnswers(t *testing.T) {
	choices := []string{"YAML", "JSON"}
	for _, test := range []struct {
		name    string
		choices []string
		answer  string
		want    string
	}{
		{"number", choices, "2", "JSON"},
		{"alternative", choices, "TOML", "TOML"},
		{"unlisted number", choices, "42", "42"},
		{"no choices", nil, "2", "2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			master, slave, transcript := terminalPair(t)
			input := newChatInput(slave, slave)
			t.Cleanup(input.Close)
			ask := terminalQuestion(input, slave, &runDisplay{})
			result := make(chan inputLine, 1)
			go func() {
				text, err := ask(t.Context(), toolsprot.UserQuestion{Question: "Format?", Choices: test.choices})
				result <- inputLine{text: text, err: err}
			}()
			transcript.wait(t, "Answer")
			typeKeys(t, master, test.answer+"\r")
			line := readResult(t, result)
			if line.err != nil || line.text != test.want {
				t.Fatalf("answer=%q err=%v, want %q", line.text, line.err, test.want)
			}
		})
	}
}

func TestTerminalMultilineHistoryAndStateRestore(t *testing.T) {
	master, slave, transcript := terminalPair(t)
	initial, err := term.GetState(slave.Fd())
	if err != nil {
		t.Fatal(err)
	}
	input := newChatInput(slave, &lockedWriter{writer: slave})
	t.Cleanup(input.Close)
	if input.editor == nil {
		t.Fatal("real TTY did not select Bubbline")
	}
	first := terminalRead(t, input, t.Context(), "first> ", true)
	transcript.wait(t, "first>")
	// Ctrl+J, Ctrl+O and Alt+Enter must have no effect before Shift+Enter.
	typeKeys(t, master, "第一行\x0a\x0f\x1b\r\x1b[13;2u第二行\x1b[13;2uthird\x1b[13;2ufourth\r")
	line := readResult(t, first)
	want := "第一行\n第二行\nthird\nfourth"
	if line.err != nil || line.text != want {
		t.Fatalf("input=%q err=%v", line.text, line.err)
	}
	restored, err := term.GetState(slave.Fd())
	if err != nil || !reflect.DeepEqual(initial, restored) {
		t.Fatalf("terminal was not restored: %v", err)
	}
	input.SetHistory([]aiprot.Message{
		aiprot.TextMessage(aiprot.RoleUser, want),
		aiprot.TextMessage(aiprot.RoleAssistant, "must not appear in input history"),
	})
	history := terminalRead(t, input, t.Context(), "history> ", true)
	transcript.wait(t, "history>")
	typeKeys(t, master, "\x1b[A\r")
	line = readResult(t, history)
	if line.err != nil || line.text != want {
		t.Fatalf("history=%q err=%v", line.text, line.err)
	}
	search := terminalRead(t, input, t.Context(), "search> ", true)
	transcript.wait(t, "search>")
	typeKeys(t, master, "\x12fourth\r\r")
	line = readResult(t, search)
	if line.err != nil || line.text != want {
		t.Fatalf("history search=%q err=%v", line.text, line.err)
	}
	input.SetHistory(nil)
	empty := terminalRead(t, input, t.Context(), "reset> ", true)
	transcript.wait(t, "reset>")
	typeKeys(t, master, "\x1b[A\r")
	line = readResult(t, empty)
	if line.err != nil || line.text != "" {
		t.Fatalf("reset recalled input: %+v", line)
	}
}

func TestTerminalCancellationDoesNotConsumeNextPrompt(t *testing.T) {
	master, slave, transcript := terminalPair(t)
	initial, err := term.GetState(slave.Fd())
	if err != nil {
		t.Fatal(err)
	}
	input := newChatInput(slave, slave)
	t.Cleanup(input.Close)
	ctx, cancel := context.WithCancel(t.Context())
	first := terminalRead(t, input, ctx, "cancel> ", true)
	transcript.wait(t, "cancel>")
	cancel()
	if line := readResult(t, first); !errors.Is(line.err, context.Canceled) {
		t.Fatal(line.err)
	}
	restored, err := term.GetState(slave.Fd())
	if err != nil || !reflect.DeepEqual(initial, restored) {
		t.Fatal("cancel left the terminal in raw mode", err)
	}
	next := terminalRead(t, input, t.Context(), "next> ", true)
	transcript.wait(t, "next>")
	typeKeys(t, master, "next prompt\r")
	if line := readResult(t, next); line.err != nil || line.text != "next prompt" {
		t.Fatalf("next=%+v", line)
	}
}

func TestTerminalBracketedPasteWaitsForSubmission(t *testing.T) {
	master, slave, transcript := terminalPair(t)
	input := newChatInput(slave, slave)
	t.Cleanup(input.Close)
	result := terminalRead(t, input, t.Context(), "paste> ", true)
	transcript.wait(t, "paste>")
	typeKeys(t, master, "\x1b[200~first\n/exit\nlast pasted line\x1b[201~")
	transcript.wait(t, "last pasted line")
	select {
	case line := <-result:
		t.Fatalf("paste was submitted before Enter: %+v", line)
	default:
	}
	typeKeys(t, master, "\r")
	if line := readResult(t, result); line.err != nil || line.text != "first\n/exit\nlast pasted line" {
		t.Fatalf("paste=%+v", line)
	}
}

func TestTerminalMultilinePasteKeepsAllLinesAndAllowsNewline(t *testing.T) {
	master, slave, transcript := terminalPair(t)
	input := newChatInput(slave, slave)
	t.Cleanup(input.Close)
	result := terminalRead(t, input, t.Context(), "paste JSON> ", true)
	transcript.wait(t, "paste JSON>")

	json := "[\n" + strings.Repeat("  0,\n", 28) + "  \"" + strings.Repeat("x", 1024) + "\"\n]"
	const shiftEnter = "\x1b[13;2u"
	typeKeys(t, master, "Inspect this JSON:"+shiftEnter+shiftEnter+"```"+shiftEnter+
		"\x1b[200~"+json+"\x1b[201~"+shiftEnter+"```"+shiftEnter+"Done.\r")
	want := "Inspect this JSON:\n\n```\n" + json + "\n```\nDone."
	if line := readResult(t, result); line.err != nil || line.text != want {
		t.Fatalf("paste=%q err=%v; want %q", line.text, line.err, want)
	}
}

func TestTerminalPrintKeepsActiveDraft(t *testing.T) {
	master, slave, transcript := terminalPair(t)
	input := newChatInput(slave, slave)
	t.Cleanup(input.Close)
	ctx, cancel := context.WithCancel(t.Context())
	prompt := input.startTerminal(ctx, "running> ", true, true, promptWorking)
	t.Cleanup(func() {
		cancel()
		waitForTerminalExit(t, prompt.done)
	})
	transcript.wait(t, "running>")
	typeKeys(t, master, "draft")
	transcript.wait(t, "draft")
	if !prompt.print("[tool] finished") {
		t.Fatal("active prompt did not accept transcript output")
	}
	transcript.wait(t, "[tool] finished")
	typeKeys(t, master, "\x1b[13;2ucontinued\r")
	if line := readResult(t, prompt.result); line.err != nil || line.text != "draft\ncontinued" {
		t.Fatalf("draft=%q err=%v", line.text, line.err)
	}
	waitForTerminalExit(t, prompt.done)
	if prompt.print("after exit") {
		t.Fatal("closed prompt accepted transcript output")
	}
}

func TestTerminalConfirmationHasNoHistoryAndInterruptsPartialAnswer(t *testing.T) {
	master, slave, transcript := terminalPair(t)
	input := newChatInput(slave, slave)
	t.Cleanup(input.Close)
	input.SetHistory([]aiprot.Message{aiprot.TextMessage(aiprot.RoleUser, "yes")})
	result := make(chan error, 1)
	confirmed := false
	go func() {
		decision, err := terminalConfirmation(input, slave)(t.Context(), loopprot.ToolConfirmationInfo{Call: aiprot.ToolCall{Name: "write_file", Arguments: []byte("{}")}})
		confirmed = decision.Approved
		result <- err
	}()
	transcript.wait(t, "Approve [y/N]:")
	typeKeys(t, master, "\x1b[A\r")
	select {
	case err := <-result:
		if err != nil || confirmed {
			t.Fatalf("history approved a tool: %t %v", confirmed, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("confirmation stuck")
	}
	next := terminalRead(t, input, t.Context(), "partial> ", false)
	transcript.wait(t, "partial>")
	typeKeys(t, master, "y\x1b[13;2u\x03")
	if line := readResult(t, next); !errors.Is(line.err, bubbline.ErrInterrupted) {
		t.Fatalf("partial answer was not cancelled: %+v", line)
	}
}

func TestTerminalDraftInterruptAndEOF(t *testing.T) {
	master, slave, transcript := terminalPair(t)
	input := newChatInput(slave, slave)
	t.Cleanup(input.Close)
	draft := terminalRead(t, input, t.Context(), "draft> ", true)
	transcript.wait(t, "draft>")
	typeKeys(t, master, "discard this\x03kept\r")
	if line := readResult(t, draft); line.err != nil || line.text != "kept" {
		t.Fatalf("draft=%+v", line)
	}
	exit := terminalRead(t, input, t.Context(), "exit> ", true)
	transcript.wait(t, "exit>")
	typeKeys(t, master, "\x03")
	if line := readResult(t, exit); !errors.Is(line.err, bubbline.ErrInterrupted) {
		t.Fatal(line.err)
	}
	eof := terminalRead(t, input, t.Context(), "eof> ", true)
	transcript.wait(t, "eof>")
	typeKeys(t, master, "\x04")
	if line := readResult(t, eof); !errors.Is(line.err, io.EOF) {
		t.Fatal(line.err)
	}
}

func TestTTYChatPreservesMultilineThroughAgentAndReopen(t *testing.T) {
	root := project(t)
	master, slave, transcript := terminalPair(t)
	initial, err := term.GetState(slave.Fd())
	if err != nil {
		t.Fatal(err)
	}
	var received string
	options := protocol.OpenOptions{Provider: cliProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		received = request.Messages[len(request.Messages)-1].Text()
		return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, "received")}, nil
	})}
	finished := startTTYChat(t, root, options, slave)
	transcript.wait(t, "\x1b[>1u")
	transcript.wait(t, ">\r\n")
	typeKeys(t, master, "/a/project/file\x1b[13;2uplease inspect\r")
	transcript.wait(t, "[run] model reply ended")
	// Wait for the next editor to enter raw mode before sending /exit.
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, err := term.GetState(slave.Fd())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(initial, state) {
			break
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatal("next prompt did not enter raw mode")
		}
	}
	typeKeys(t, master, "/exit\r")
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("chat did not exit")
	}
	if received != "/a/project/file\nplease inspect" {
		t.Fatalf("model received %q", received)
	}
	reopened, err := workspace.Open(t.Context(), root, options)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	history := reopened.History()
	if len(history) != 2 || history[0].Text() != received {
		t.Fatalf("persisted multiline history=%+v", history)
	}
}
