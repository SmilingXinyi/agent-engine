package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
	"github.com/knz/bubbline"
)

type chatTurns struct {
	mode        protocol.LoopMode
	promptState promptState
	model       string
	models      []string
	pickModel   bool
	queue       []string
	unapplied   []string
	paused      bool
	output      io.Writer
}

type promptSource uint8

const (
	typedPrompt promptSource = iota
	queuedPrompt
	retriedSteering
)

type turnPrompt struct {
	text   string
	source promptSource
}

func takePrompt(prompts *[]string) string {
	text := (*prompts)[0]
	(*prompts)[0] = ""
	*prompts = (*prompts)[1:]
	return text
}

func (turns *chatTurns) loopCommand(prompt string) bool {
	switch prompt {
	case "/loop single":
		turns.mode = protocol.LoopSingle
	case "/loop dual":
		turns.mode = protocol.LoopDual
	case "/loop":
	default:
		return false
	}
	fmt.Fprintf(turns.output, "[loop] next turn: %s\n", turns.mode)
	return true
}

func (turns *chatTurns) modelCommand(command string) bool {
	if strings.ContainsAny(command, "\r\n") {
		return false
	}
	fields := strings.Fields(command)
	if len(fields) == 0 || fields[0] != "/model" {
		return false
	}
	if len(fields) == 1 {
		turns.pickModel = true
	} else if len(fields) != 2 || !turns.selectModel(fields[1]) {
		fmt.Fprintln(turns.output, "[model] choose an available model with /model")
	}
	return true
}

func (turns *chatTurns) selectModel(model string) bool {
	if !slices.Contains(turns.models, model) {
		return false
	}
	turns.model = model
	turns.pickModel = false
	fmt.Fprintf(turns.output, "[model] next turn: %s\n", terminalText(model, 120, false))
	return true
}

func (turns *chatTurns) chooseModel(ctx context.Context, prompts *chatInput, signals <-chan os.Signal) error {
	fmt.Fprintln(turns.output, "Models on the current service:")
	for index, model := range turns.models {
		current := ""
		if model == turns.model {
			current = " (current)"
		}
		fmt.Fprintf(turns.output, "  %d. %s%s\n", index+1, terminalText(model, 120, false), current)
	}
	for {
		answer, err := readIdle(ctx, prompts, signals, "Model (number or ID, Enter to keep current): ", false, promptQuestion)
		if err != nil {
			return err
		}
		answer = strings.TrimSpace(answer)
		if answer == "" {
			return nil
		}
		if number, err := strconv.Atoi(answer); err == nil && number >= 1 && number <= len(turns.models) {
			answer = turns.models[number-1]
		}
		if turns.selectModel(answer) {
			return nil
		}
		fmt.Fprintln(turns.output, "Enter a model number or ID from the list.")
	}
}

func (turns *chatTurns) showQueue() {
	if turns.paused {
		fmt.Fprintf(turns.output, "[queue] %d pending (paused)\n", len(turns.queue))
		return
	}
	fmt.Fprintf(turns.output, "[queue] %d pending\n", len(turns.queue))
}

func (turns *chatTurns) nextQueued() (turnPrompt, bool) {
	if turns.paused || len(turns.queue) == 0 {
		return turnPrompt{}, false
	}
	return turnPrompt{text: takePrompt(&turns.queue), source: queuedPrompt}, true
}

func (turns *chatTurns) afterTurn(prompt turnPrompt, completion turnCompletion) {
	turns.promptState = promptReady
	if completion.completedNormally() {
		return
	}
	cancelled := completion.interrupted || errors.Is(completion.err, context.Canceled) || errors.Is(completion.err, bubbline.ErrInterrupted)
	if !cancelled && completion.result.StopReason != loopprot.StopWithdrawn {
		turns.promptState = promptError
	}
	if completion.result.RunID == "" {
		switch prompt.source {
		case queuedPrompt:
			turns.queue = append([]string{prompt.text}, turns.queue...)
		case retriedSteering:
			turns.unapplied = append([]string{prompt.text}, turns.unapplied...)
		}
	}
	if len(turns.queue) > 0 && !turns.paused {
		turns.paused = true
		fmt.Fprintln(turns.output, "[queue] paused · /queue resume to continue")
	}
}

type turnCompletion struct {
	result      loopprot.Result
	err         error
	inputErr    error
	exiting     bool
	interrupted bool
}

func (completion turnCompletion) completedNormally() bool {
	if completion.err != nil || completion.interrupted || completion.result.StopReason != loopprot.StopNatural {
		return false
	}
	switch completion.result.LastResponse.FinishReason {
	case aiprot.FinishLength, aiprot.FinishContentFilter, aiprot.FinishError:
		return false
	default:
		return true
	}
}

func (turns *chatTurns) run(ctx context.Context, instance *workspace.Workspace, prompts *chatInput, interactions terminalInteractions, signals <-chan os.Signal, text string) turnCompletion {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	options := protocol.TurnOptions{Mode: turns.mode, Model: turns.model}
	if options.Mode == protocol.LoopDual && prompts.editor != nil {
		options.Steering = new(loopprot.Steering)
	}
	completion := make(chan turnCompletion, 1)
	go func() {
		result, err := instance.ExecuteTurn(runCtx, text, options)
		completion <- turnCompletion{result: result, err: err}
	}()

	var composer <-chan inputLine
	var activePrompt *terminalPrompt
	var cancelComposer context.CancelFunc
	var modal <-chan struct{}
	var lateSteering []string
	var inputErr error
	var interrupted, exiting bool
	state := promptWorking
	startComposer := func() {
		if prompts.editor == nil || interrupted || composer != nil || modal != nil {
			return
		}
		readCtx, stop := context.WithCancel(runCtx)
		if options.Steering != nil {
			activePrompt = prompts.startTerminal(readCtx, "Enter steers · Tab queues > ", true, true, state)
		} else {
			activePrompt = prompts.startWorking(readCtx, state)
		}
		cancelComposer, composer = stop, activePrompt.result
	}
	interrupt := func(exit bool) {
		exiting = exiting || exit || interrupted
		interrupted = true
		cancel()
		fmt.Fprintln(turns.output, "\nCancelling current execution...")
	}
	handleLine := func(line inputLine) {
		switch {
		case errors.Is(line.err, context.Canceled), errors.Is(line.err, context.DeadlineExceeded):
			return
		case errors.Is(line.err, bubbline.ErrInterrupted):
			interrupt(false)
		case errors.Is(line.err, io.EOF):
			interrupt(true)
		case line.err != nil:
			inputErr = line.err
			interrupt(true)
		default:
			if options.Steering != nil {
				turns.activeInput(options.Steering, line, &lateSteering, func() { interrupt(true) })
			}
		}
	}
	stopComposer := func() {
		if composer != nil {
			activePrompt.program.Send(dismissPrompt{})
			line := <-composer
			cancelComposer()
			composer, activePrompt = nil, nil
			handleLine(line)
		}
	}

	for {
		startComposer()
		select {
		case result := <-completion:
			stopComposer()
			if options.Steering != nil {
				unapplied := append(options.Steering.Unapplied(), lateSteering...)
				if len(unapplied) > 0 && !exiting {
					turns.unapplied = append(turns.unapplied, unapplied...)
					fmt.Fprintf(turns.output, "[steer] %d unapplied · /steer retry to resend\n", len(turns.unapplied))
				}
			}
			result.exiting, result.interrupted, result.inputErr = exiting, interrupted, inputErr
			return result
		case line := <-composer:
			cancelComposer()
			composer, activePrompt = nil, nil
			handleLine(line)
		case interaction := <-interactions:
			if interaction.state != nil {
				state = *interaction.state
				if activePrompt != nil {
					activePrompt.program.Send(state)
				}
				continue
			}
			if interaction.printed != nil {
				// Print above a live editor without releasing the terminal or
				// disturbing its draft. If it just completed, join before writing.
				if activePrompt != nil && activePrompt.print(interaction.text) {
					interaction.printed <- nil
				} else {
					stopComposer()
					_, err := fmt.Fprintln(turns.output, interaction.text)
					interaction.printed <- err
				}
				continue
			}
			stopComposer()
			modal = interaction.done
			close(interaction.ready)
		case <-modal:
			modal = nil
		case signal := <-signals:
			stopComposer()
			interrupt(signal == syscall.SIGTERM)
		case <-ctx.Done():
			cancel()
			stopComposer()
			result := <-completion
			result.exiting = true
			return result
		}
	}
}

func (turns *chatTurns) activeInput(steering *loopprot.Steering, line inputLine, late *[]string, exit func()) {
	prompt := strings.TrimSpace(line.text)
	if prompt == "" {
		return
	}
	if turns.modelCommand(prompt) {
		if prompt == "/model" {
			fmt.Fprintln(turns.output, "[model] selection opens after this turn.")
		}
		return
	}
	if line.queued {
		turns.queue = append(turns.queue, line.text)
		turns.showQueue()
		return
	}
	if turns.loopCommand(prompt) {
		return
	}
	switch prompt {
	case "/exit":
		exit()
	case "/queue":
		turns.showQueue()
	case "/steer retry":
		if len(turns.unapplied) == 0 {
			fmt.Fprintln(turns.output, "[steer] no unapplied messages")
		} else if steering.Submit(turns.unapplied[0]) == nil {
			takePrompt(&turns.unapplied)
			fmt.Fprintln(turns.output, "[steer] accepted for this turn")
		} else {
			fmt.Fprintln(turns.output, "[steer] turn ended · /steer retry to resend")
		}
	case "/queue resume", "/reset", "/history", "/help", "/compress", "/context":
		fmt.Fprintln(turns.output, "Command available after the turn ends.")
	default:
		if steering.Submit(line.text) == nil {
			fmt.Fprintln(turns.output, "[steer] accepted for this turn")
		} else {
			*late = append(*late, line.text)
		}
	}
}
