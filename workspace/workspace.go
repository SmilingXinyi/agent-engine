// Package workspace runs agent turns with explicit, host-owned conversation state.
package workspace

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/SmilingXinyi/agent-engine/agent"
	agentprot "github.com/SmilingXinyi/agent-engine/agent/protocol"
	ai "github.com/SmilingXinyi/agent-engine/ai-sdk"
	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	"github.com/SmilingXinyi/agent-engine/ai-sdk/utils"
	loop "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	"github.com/SmilingXinyi/agent-engine/compression"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

// Workspace retains no conversation. Concurrent use requires concurrency-safe
// host dependencies and a separate State and Steering for each conversation.
type Workspace struct {
	config  protocol.Config
	agent   *agent.Agent
	client  *ai.Client
	tools   []loop.Tool
	options loop.RunOptions
}

// New snapshots configuration and tool definitions. It performs no model calls.
func New(options protocol.Options) (*Workspace, error) {
	if options.Provider == nil {
		return nil, errors.New("provider is required")
	}
	if err := options.Config.Validate(); err != nil {
		return nil, err
	}
	config := options.Config.WithDefaults()
	config.ProviderOptions = utils.CloneJSONMap(config.ProviderOptions)
	client := ai.NewClient(options.Provider, options.ModelHooks)
	confirm := options.ConfirmTool
	if confirm == nil {
		confirm = func(context.Context, loop.ToolConfirmationInfo) (loop.ToolConfirmationDecision, error) {
			return loop.ToolConfirmationDecision{Reason: "no approval callback supplied"}, nil
		}
	}
	return &Workspace{
		config: config,
		client: client,
		agent:  agent.New(client),
		tools:  (loop.Request{Tools: options.Tools}).Clone().Tools,
		options: loop.RunOptions{
			MaxSteps:                     config.MaxSteps,
			MaxHistoryRounds:             config.MaxHistoryRounds,
			Compression:                  config.Compression,
			ConfirmTool:                  confirm,
			Hooks:                        options.Hooks,
			ConfirmToolResultCompression: options.ConfirmToolResultCompression,
		},
	}, nil
}

// Execute returns the state to keep even on cancellation. Withdrawal leaves
// the input state intact and cannot undo external tool effects.
func (w *Workspace) Execute(ctx context.Context, request protocol.Request) (protocol.Result, error) {
	if request.Steering != nil {
		defer request.Steering.Abandon()
	}
	result := protocol.Result{State: request.State}
	if strings.TrimSpace(request.Prompt) == "" {
		return result, errors.New("user prompt is required")
	}
	options := w.options
	if w.config.LoopMode == protocol.LoopDual {
		options.Steering = request.Steering
		if options.Steering == nil {
			options.Steering = new(loop.Steering)
		}
	} else if request.Steering != nil {
		return result, errors.New("steering requires dual loop mode")
	}
	if seconds := w.config.TurnTimeoutSeconds; seconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
		defer cancel()
	}
	run, err := w.agent.Execute(ctx, agentprot.Request{
		Model:           w.config.Model,
		SystemPrompt:    w.config.SystemPrompt,
		History:         request.State.Messages,
		UserPrompt:      request.Prompt,
		Reasoning:       w.config.Reasoning(),
		ProviderOptions: w.config.ProviderOptions,
		MaxOutputTokens: w.config.MaxOutputTokens,
		Tools:           w.tools, Options: options,
	})
	result.Run = run
	if run.RunID != "" && run.StopReason != loop.StopWithdrawn {
		messages := run.ContextMessages
		if w.config.Compression == nil {
			messages = run.Messages
		} else if run.IncompleteTail > 0 {
			// Retain the compacted prefix and repair just the interrupted batch.
			messages = slices.Concat(messages, run.Messages[len(run.Messages)-run.IncompleteTail:])
		}
		result.State = w.state(messages)
		if err != nil || run.StopReason == loop.StopMaxSteps {
			result.State.Messages = completeBatch(result.State.Messages, run)
		}
	}
	return result, err
}

func (w *Workspace) state(messages []aiprot.Message) protocol.State {
	if w.config.SystemPrompt != "" && len(messages) > 0 && messages[0].Role == aiprot.RoleSystem {
		messages = messages[1:]
	}
	if w.config.Compression == nil {
		messages = loop.RecentRounds(messages, w.config.MaxHistoryRounds, 0)
	}
	state := protocol.State{Messages: make([]aiprot.Message, len(messages))}
	for index, message := range messages {
		state.Messages[index] = message.Clone()
	}
	return state
}

// Compress explicitly summarizes completed rounds without modifying the input.
func (w *Workspace) Compress(ctx context.Context, state protocol.State) (protocol.State, compressionprot.Result, error) {
	var report compressionprot.Result
	if w.config.Compression == nil {
		return state, report, errors.New("context compression is disabled")
	}
	if len(state.Messages) == 0 {
		return state, report, nil
	}
	request := agentprot.Request{Model: w.config.Model, SystemPrompt: w.config.SystemPrompt, History: state.Messages}
	if err := request.Validate(); err != nil {
		return state, report, err
	}
	config := w.config.Compression.Clone()
	keep := 0
	config.KeepRecentRounds, config.MaxRecentRounds = &keep, 0
	compressor, err := compression.New(config, w.client.Generate)
	if err != nil {
		return state, report, err
	}
	report, err = compressor.Compact(ctx, compressionprot.Request{
		Model: w.config.Model, Messages: request.LoopRequest().Messages, ForceSummary: true, ProviderOptions: w.config.ProviderOptions,
	})
	if err != nil || report.SummarizedRounds == 0 {
		return state, report, err
	}
	return w.state(report.Messages), report, nil
}
