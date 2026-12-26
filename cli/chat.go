package cli

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	agentskill "github.com/SmilingXinyi/agent-engine/agent-skill"
	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	toolsprot "github.com/SmilingXinyi/agent-engine/ai-tools/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
	"github.com/knz/bubbline"
)

//go:embed skills/agent-engine-config/SKILL.md
var configSkillSource string

func chat(ctx context.Context, directory string, options protocol.OpenOptions, input io.ReadCloser, output io.Writer, signals <-chan os.Signal, settings ...chatDisplayOptions) (err error) {
	prompts := newChatInput(input, output)
	defer prompts.Close()
	configSkill, err := agentskill.Parse(configSkillSource)
	if err != nil {
		return fmt.Errorf("parse built-in configuration skill: %w", err)
	}
	options.BuiltinSkills = append(options.BuiltinSkills, configSkill)
	var settingsValue chatDisplayOptions
	if len(settings) > 0 {
		settingsValue = settings[0]
	}
	interactions := make(terminalInteractions)
	display := &runDisplay{output: output, verbose: settingsValue.verbose}
	if prompts.editor != nil {
		display.interactions = interactions
	}
	display.attach(&options)
	confirmation := terminalConfirmation(prompts, output)
	options.ConfirmTool = func(ctx context.Context, info loopprot.ToolConfirmationInfo) (loopprot.ToolConfirmationDecision, error) {
		started := time.Now()
		defer func() { display.userWait += time.Since(started) }()
		release, err := interactions.acquire(ctx)
		if err != nil {
			return loopprot.ToolConfirmationDecision{}, err
		}
		defer release()
		return confirmation(ctx, info)
	}
	question := terminalQuestion(prompts, output, display)
	options.AskUser = func(ctx context.Context, info toolsprot.UserQuestion) (string, error) {
		release, err := interactions.acquire(ctx)
		if err != nil {
			return "", err
		}
		defer release()
		return question(ctx, info)
	}
	options.RequireShellPurpose = true
	lifetime, cancelLifetime := context.WithCancel(ctx)
	defer cancelLifetime()
	type opened struct {
		workspace *workspace.Workspace
		err       error
	}
	opening := make(chan opened, 1)
	go func() {
		instance, openErr := workspace.Open(lifetime, directory, options)
		opening <- opened{instance, openErr}
	}()
	var instance *workspace.Workspace
	select {
	case result := <-opening:
		instance, err = result.workspace, result.err
	case <-signals:
		cancelLifetime()
		result := <-opening
		if result.workspace != nil {
			_ = result.workspace.Close()
		}
		return nil
	case <-ctx.Done():
		cancelLifetime()
		result := <-opening
		if result.workspace != nil {
			_ = result.workspace.Close()
		}
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, instance.Close()) }()
	fmt.Fprintln(output, "Workspace ready. /help for commands. History: .agents/state/history.ndjson")
	if settingsValue.resume {
		replayHistory(output, instance.History())
	}
	if prompts.editor != nil {
		fmt.Fprintln(output, "Enter: send | Shift+Enter: newline | Up/Down / Ctrl+R: history")
	}
	state := chatTurns{mode: instance.LoopMode(), model: instance.Model(), models: instance.AvailableModels(), output: output}
	for {
		prompt, err := state.readPrompt(ctx, instance, prompts, signals)
		if errors.Is(err, io.EOF) || errors.Is(err, bubbline.ErrInterrupted) {
			return nil
		}
		if err != nil {
			return err
		}
		display.reset()
		started := time.Now()
		result := state.run(lifetime, instance, prompts, interactions, signals, prompt.text)
		display.finish(result.result, result.err, time.Since(started))
		if usage, usageErr := instance.ContextUsage(state.model); usageErr == nil {
			printContext(output, usage, false)
		}
		if result.exiting {
			return errors.Join(ctx.Err(), result.inputErr)
		}
		state.afterTurn(prompt, result)
	}
}

// readPrompt dispatches idle commands and returns the next message to execute.
func (turns *chatTurns) readPrompt(ctx context.Context, instance *workspace.Workspace, prompts *chatInput, signals <-chan os.Signal) (turnPrompt, error) {
	for {
		prompts.SetHistory(instance.History())
		if turns.pickModel {
			turns.pickModel = false
			err := turns.chooseModel(ctx, prompts, signals)
			if err != nil && !errors.Is(err, bubbline.ErrInterrupted) {
				return turnPrompt{}, err
			}
		}
		if queued, ok := turns.nextQueued(); ok {
			return queued, nil
		}
		text, err := readIdle(ctx, prompts, signals, "> ", true, turns.promptState)
		if err != nil {
			return turnPrompt{}, err
		}
		command := strings.TrimSpace(text)
		if turns.modelCommand(command) || turns.loopCommand(command) {
			continue
		}
		switch command {
		case "":
			continue
		case "/exit":
			return turnPrompt{}, io.EOF
		case "/help":
			fmt.Fprintln(turns.output, "/help show commands · /context show usage · /history show JSON · /compress summarize context · /reset clear context · /exit close workspace")
			fmt.Fprintln(turns.output, "/model [model-id] select the model for subsequent turns")
			fmt.Fprintln(turns.output, "Ask in chat to configure this workspace, add an MCP server, or install a skill. Reopen to load changes.")
			fmt.Fprintln(turns.output, "/loop [single|dual] set next turn mode · /queue show queue · /queue resume continue queue · /steer retry resend unapplied steering")
			if prompts.editor != nil {
				fmt.Fprintln(turns.output, "Enter: send | Shift+Enter: newline on supported terminals | Up/Down: edit/history | Ctrl+R: history search | Ctrl+C: clear draft or exit when empty | Ctrl+D: EOF on an empty line")
				fmt.Fprintln(turns.output, "During a dual turn: Enter steers · Tab queues a follow-up · Ctrl+C cancels the turn")
			}
		case "/queue":
			turns.showQueue()
		case "/queue resume":
			turns.paused = false
			turns.showQueue()
		case "/steer retry":
			if len(turns.unapplied) == 0 {
				fmt.Fprintln(turns.output, "[steer] no unapplied messages")
				continue
			}
			return turnPrompt{text: takePrompt(&turns.unapplied), source: retriedSteering}, nil
		case "/history":
			content, err := json.MarshalIndent(instance.History(), "", "  ")
			if err != nil {
				return turnPrompt{}, err
			}
			fmt.Fprintln(turns.output, string(content))
		case "/context":
			usage, err := instance.ContextUsage(turns.model)
			if err != nil {
				fmt.Fprintf(turns.output, "Context unavailable: %v\n", err)
			} else {
				printContext(turns.output, usage, true)
			}
		case "/compress":
			fmt.Fprintln(turns.output, "Compressing context…")
			before, beforeErr := instance.ContextUsage(turns.model)
			report, err := instance.Compress(ctx, turns.model)
			if err != nil {
				fmt.Fprintf(turns.output, "Context compression failed: %v\n", err)
			} else if report.SummarizedRounds == 0 {
				fmt.Fprintln(turns.output, "No context rounds to compress.")
			} else {
				after, afterErr := instance.ContextUsage(turns.model)
				if beforeErr == nil && afterErr == nil {
					fmt.Fprintf(turns.output, "Context compressed · %d rounds · ~%d → ~%d tokens\n", report.SummarizedRounds, before.Total, after.Total)
					printContext(turns.output, after, false)
				} else {
					fmt.Fprintf(turns.output, "Context compressed · %d rounds\n", report.SummarizedRounds)
				}
			}
		case "/reset":
			fmt.Fprintln(turns.output, "Reset current context (audit history is retained)?")
			reply, err := readIdle(ctx, prompts, signals, "Reset [y/N]: ", false, promptApproval)
			if errors.Is(err, bubbline.ErrInterrupted) {
				continue
			}
			if err != nil {
				return turnPrompt{}, err
			}
			if affirmative(reply) {
				if err := instance.Reset(ctx); err != nil {
					return turnPrompt{}, err
				}
				fmt.Fprintln(turns.output, "Context reset.")
			}
		default:
			if strings.HasPrefix(command, "/") && !strings.ContainsAny(command, "\r\n") {
				fmt.Fprintln(turns.output, "Unknown command. /help for commands.")
				continue
			}
			return turnPrompt{text: text, source: typedPrompt}, nil
		}
	}
}

func replayHistory(output io.Writer, messages []aiprot.Message) {
	if len(messages) == 0 {
		fmt.Fprintln(output, "No saved messages.")
		return
	}
	fmt.Fprintln(output, "Saved conversation")
	for _, message := range messages {
		if message.Role == aiprot.RoleAssistant {
			if block := thinkingBlock(message); block != "" {
				fmt.Fprintln(output, block)
			}
		}
		if text := message.Text(); text != "" && message.Role != aiprot.RoleTool {
			if width := markdownWidth(output); message.Role == aiprot.RoleAssistant && width > 0 {
				fmt.Fprintf(output, "[%s]\n%s\n", message.Role, assistantMarkdown(text, width))
			} else {
				fmt.Fprintf(output, "[%s] %s\n", message.Role, terminalText(text, 0, true))
			}
		}
		for _, call := range message.ToolCalls() {
			fmt.Fprintf(output, "[tool] %s\n", toolLabel(call))
		}
		for _, result := range message.ToolResults() {
			fmt.Fprintf(output, "[tool] %s · %s\n", terminalText(result.ToolName, 80, false), resultStatus(result))
		}
	}
}
