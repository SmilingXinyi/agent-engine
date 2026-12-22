package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	toolsprot "github.com/SmilingXinyi/agent-engine/ai-tools/protocol"
	"github.com/charmbracelet/x/term"
	"github.com/knz/bubbline"
)

type inputLine struct {
	text   string
	err    error
	queued bool
}

type terminalInteraction struct {
	state   *promptState
	ready   chan struct{}
	done    chan struct{}
	text    string
	printed chan error
}

// The chat loop grants stdin to a modal prompt after its composer exits.
// The callback stays synchronous with the tool loop and releases stdin on return.
type terminalInteractions chan terminalInteraction

func (interactions terminalInteractions) acquire(ctx context.Context) (func(), error) {
	interaction := terminalInteraction{ready: make(chan struct{}), done: make(chan struct{})}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case interactions <- interaction:
	}
	select {
	case <-ctx.Done():
		close(interaction.done)
		return nil, ctx.Err()
	case <-interaction.ready:
		if err := ctx.Err(); err != nil {
			close(interaction.done)
			return nil, err
		}
		return func() { close(interaction.done) }, nil
	}
}

func (interactions terminalInteractions) print(ctx context.Context, text string) error {
	request := terminalInteraction{text: text, printed: make(chan error, 1)}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case interactions <- request:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-request.printed:
		return err
	}
}

// chatInput owns stdin. Only the active prompt reads from the terminal; a
// plain input stream keeps its single cancellable channel consumer.
type chatInput struct {
	reader         io.ReadCloser
	output         io.Writer
	lines          <-chan inputLine
	done           chan struct{}
	closeOnce      sync.Once
	editor         *bubbline.Editor
	keepDraft      bool
	terminalOutput *os.File
}

func newChatInput(reader io.ReadCloser, output io.Writer) *chatInput {
	input := &chatInput{reader: reader, output: output, done: make(chan struct{})}
	if stdout := interactiveOutput(reader, output); stdout != nil {
		input.editor = newEditor(true)
		input.terminalOutput = stdout
	} else {
		input.lines = readLines(reader, input.done)
	}
	return input
}

func interactiveOutput(reader io.ReadCloser, output io.Writer) *os.File {
	stdin, isFile := reader.(*os.File)
	stdout := outputFile(output)
	if isFile && stdout != nil && term.IsTerminal(stdin.Fd()) && term.IsTerminal(stdout.Fd()) && os.Getenv("TERM") != "dumb" {
		return stdout
	}
	return nil
}

func outputFile(output io.Writer) *os.File {
	switch writer := output.(type) {
	case *os.File:
		return writer
	case *lockedWriter:
		return outputFile(writer.writer)
	default:
		return nil
	}
}

// Keep Bubble Tea's TTY size detection while serializing renderer output with
// the CLI's progress/error messages. Bubble Tea does not own this file.
type terminalWriter struct {
	*os.File
	writer io.Writer
}

func (writer terminalWriter) Write(content []byte) (int, error) { return writer.writer.Write(content) }

func (input *chatInput) SetHistory(messages []aiprot.Message) {
	if input.editor == nil {
		return
	}
	var prompts []string
	for _, message := range messages {
		if message.Role == aiprot.RoleUser && strings.TrimSpace(message.Text()) != "" {
			prompts = append(prompts, message.Text())
		}
	}
	input.editor.SetHistory(prompts)
}

func (input *chatInput) Read(ctx context.Context, prompt string, multiline bool, state promptState) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if input.editor == nil {
		if _, err := fmt.Fprint(input.output, prompt); err != nil {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case line, ok := <-input.lines:
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if !ok {
				return "", io.EOF
			}
			return line.text, line.err
		}
	}
	line := <-input.startTerminal(ctx, prompt, multiline, false, state).result
	return line.text, line.err
}

type terminalPrompt struct {
	program *tea.Program
	result  chan inputLine
	done    chan struct{}
}

// print reports whether the active renderer accepted the line. If the prompt
// has already exited, the caller can print after joining it instead.
func (prompt *terminalPrompt) print(text string) bool {
	printed := make(chan struct{})
	prompt.program.Send(promptPrint{text: text, printed: printed})
	select {
	case <-printed:
		return true
	case <-prompt.done:
		select {
		case <-printed:
			return true
		default:
			return false
		}
	}
}

func (input *chatInput) startTerminal(ctx context.Context, prompt string, multiline, active bool, state promptState) *terminalPrompt {
	editor := input.editor
	if !multiline {
		// Approval input has no history and must not inherit a draft or a
		// previously typed "yes" from the conversation editor.
		editor = newEditor(false)
	}
	editor.Prompt = prompt
	if multiline && input.keepDraft {
		editor.Err = nil
		editor.Focus()
	} else {
		editor.Reset()
	}
	model := &promptModel{Editor: editor, state: state, confirmation: !multiline, active: active}
	return input.startPrompt(ctx, model, input.reader)
}

// A single-loop turn displays its state without consuming stdin. Modal
// questions can still take ownership of the terminal when the turn needs input.
func (input *chatInput) startWorking(ctx context.Context, state promptState) *terminalPrompt {
	return input.startPrompt(ctx, &promptModel{state: state}, nil)
}

func (input *chatInput) startPrompt(ctx context.Context, model *promptModel, reader io.Reader) *terminalPrompt {
	model.width, model.height, _ = term.GetSize(input.terminalOutput.Fd())
	program := tea.NewProgram(model,
		tea.WithContext(ctx),
		tea.WithInput(reader),
		tea.WithOutput(terminalWriter{File: input.terminalOutput, writer: input.output}),
		tea.WithoutSignalHandler(),
		tea.WithFilter(filterPromptMessage),
	)
	terminal := &terminalPrompt{program: program, result: make(chan inputLine, 1), done: make(chan struct{})}
	go func() {
		defer close(terminal.done)
		terminal.result <- input.runTerminal(ctx, program, model)
	}()
	return terminal
}

func (input *chatInput) runTerminal(ctx context.Context, program *tea.Program, model *promptModel) inputLine {
	_, err := program.Run()
	editor := model.Editor
	if editor != nil && !model.confirmation {
		input.keepDraft = model.dismissed || (ctx.Err() != nil && !model.completed) || (model.active && editor.Err == bubbline.ErrInterrupted)
	}
	if model.dismissed {
		return inputLine{err: context.Canceled}
	}
	if ctx.Err() != nil && (!model.active || !model.completed) {
		return inputLine{err: ctx.Err()}
	}
	if err != nil && !model.completed {
		return inputLine{err: err}
	}
	if editor == nil {
		return inputLine{}
	}
	return inputLine{text: editor.Value(), err: editor.Err, queued: model.queued}
}

func (input *chatInput) Close() {
	input.closeOnce.Do(func() {
		close(input.done)
		_ = input.reader.Close()
	})
}

// readIdle cancels and joins the active editor before returning on an external
// signal, so the next phase never competes for stdin or leaves raw mode active.
func readIdle(ctx context.Context, input *chatInput, signals <-chan os.Signal, prompt string, multiline bool, state promptState) (string, error) {
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan inputLine, 1)
	go func() {
		text, err := input.Read(readCtx, prompt, multiline, state)
		result <- inputLine{text: text, err: err}
	}()
	select {
	case line := <-result:
		return line.text, line.err
	case <-ctx.Done():
		cancel()
		<-result
		return "", ctx.Err()
	case <-signals:
		cancel()
		<-result
		return "", io.EOF
	}
}

func terminalConfirmation(input *chatInput, output io.Writer) func(context.Context, loopprot.ToolConfirmationInfo) (loopprot.ToolConfirmationDecision, error) {
	return func(ctx context.Context, info loopprot.ToolConfirmationInfo) (loopprot.ToolConfirmationDecision, error) {
		if err := ctx.Err(); err != nil {
			return loopprot.ToolConfirmationDecision{}, err
		}
		purpose, command := shellCallDetails(info.Call)
		var writeErr error
		if purpose != "" {
			_, writeErr = fmt.Fprintf(output, "Execute shell · %s\nCommand: %s\n", purpose, terminalText(strconv.Quote(command), 0, false))
		} else {
			_, writeErr = fmt.Fprintf(output, "Execute %s %s?\n", terminalText(info.Call.Name, 80, false), terminalText(string(info.Call.Arguments), 0, true))
		}
		if writeErr != nil {
			return loopprot.ToolConfirmationDecision{}, writeErr
		}
		text, err := input.Read(ctx, "Approve [y/N]: ", false, promptApproval)
		if err != nil {
			return loopprot.ToolConfirmationDecision{}, err
		}
		if err := ctx.Err(); err != nil {
			return loopprot.ToolConfirmationDecision{}, err
		}
		return loopprot.ToolConfirmationDecision{Approved: affirmative(text), Reason: "terminal approval decision"}, nil
	}
}

func affirmative(text string) bool {
	answer := strings.TrimSpace(text)
	return strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
}

func terminalQuestion(input *chatInput, output io.Writer, display *runDisplay) toolsprot.AskUserFunc {
	return func(ctx context.Context, question toolsprot.UserQuestion) (string, error) {
		if input.editor == nil {
			return "", fmt.Errorf("ask_user requires an interactive terminal")
		}
		started := time.Now()
		defer func() { display.userWait += time.Since(started) }()
		if _, err := fmt.Fprintln(output, terminalText(question.Question, 1000, false)); err != nil {
			return "", err
		}
		for index, choice := range question.Choices {
			if _, err := fmt.Fprintf(output, "  %d. %s\n", index+1, terminalText(choice, 160, false)); err != nil {
				return "", err
			}
		}
		prompt := "Answer: "
		if len(question.Choices) > 0 {
			prompt = "Answer (number or text): "
		}
		for {
			answer, err := input.Read(ctx, prompt, false, promptQuestion)
			if err != nil {
				return "", err
			}
			answer = strings.TrimSpace(answer)
			if index, err := strconv.Atoi(answer); err == nil && index >= 1 && index <= len(question.Choices) {
				return question.Choices[index-1], nil
			}
			if answer != "" {
				return answer, nil
			}
			if _, err := fmt.Fprintln(output, "Enter a nonempty answer."); err != nil {
				return "", err
			}
		}
	}
}

// One reader owns plain input, including confirmations. No plain reader is
// started for a TTY because Bubble Tea must be its only reader.
func readLines(input io.Reader, done <-chan struct{}) <-chan inputLine {
	lines := make(chan inputLine)
	go func() {
		defer close(lines)
		reader := bufio.NewReader(input)
		for {
			line, err := reader.ReadString('\n')
			if len(line) > 0 {
				select {
				case lines <- inputLine{text: strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")}:
				case <-done:
					return
				}
			}
			if err != nil {
				select {
				case lines <- inputLine{err: err}:
				case <-done:
				}
				return
			}
		}
	}()
	return lines
}
