// Package aitoolloop runs sequential model/tool calls through ai-sdk.
package aitoolloop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	ai "github.com/SmilingXinyi/agent-engine/ai-sdk"
	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	"github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	"github.com/SmilingXinyi/agent-engine/compression"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
)

type Loop struct{ client *ai.Client }

func New(client *ai.Client) *Loop { return &Loop{client: client} }

// Run owns one execution. StopMaxSteps is a normal bounded stop with nil error;
// runtime failures return StopError and all available partial records.
func (loop *Loop) Run(ctx context.Context, request protocol.Request) (result protocol.Result, err error) {
	result.StopReason = protocol.StopError
	steering := request.Options.Steering
	if steering != nil {
		if err := steering.Begin(); err != nil {
			return result, err
		}
		defer steering.Seal(false)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if loop == nil || loop.client == nil {
		return result, errors.New("ai-tool-loop client is required")
	}
	if strings.TrimSpace(request.Model) == "" || len(request.Messages) == 0 {
		return result, errors.New("model and at least one message are required")
	}
	if request.Options.MaxSteps < 0 {
		return result, errors.New("max steps must not be negative")
	}
	if request.Options.MaxHistoryRounds < 0 {
		return result, errors.New("max history rounds must not be negative")
	}
	switch request.Options.ToolDenialPolicy {
	case "", protocol.ToolDenialContinue, protocol.ToolDenialStop:
	default:
		return result, fmt.Errorf("invalid tool denial policy %q", request.Options.ToolDenialPolicy)
	}
	request = request.Clone()
	var compressor *compression.Compressor
	if config := request.Options.Compression; config != nil {
		compressor, err = compression.New(*config, func(ctx context.Context, summary aiprot.ModelRequest) (aiprot.ModelResponse, error) {
			requestID, err := newID("req")
			if err != nil {
				return aiprot.ModelResponse{}, err
			}
			summary.Metadata[aiprot.RequestIDMetadataKey] = requestID
			return loop.client.Generate(ctx, summary)
		})
		if err != nil {
			return result, err
		}
	}
	tools, err := prepareTools(request.Tools)
	if err != nil {
		return result, err
	}
	for index, tool := range request.Tools {
		request.Tools[index] = tools[strings.TrimSpace(tool.Definition.Name)]
	}
	if request.Options.MaxSteps == 0 {
		request.Options.MaxSteps = protocol.DefaultMaxSteps
	}
	if request.Options.MaxHistoryRounds == 0 {
		request.Options.MaxHistoryRounds = protocol.DefaultMaxHistoryRounds
	}
	if request.Options.ToolDenialPolicy == "" {
		request.Options.ToolDenialPolicy = protocol.ToolDenialContinue
	}
	result.RunID, err = newID("run")
	if err != nil {
		return result, err
	}
	// Elements remain read-only inside the run; a separate slice keeps appends
	// from changing the initial request observed by run hooks.
	result.Messages = slices.Clone(request.Messages)
	contextMessages := result.Messages
	startedAt := time.Now()
	defer func() {
		if steering != nil {
			steering.Seal(false)
		}
		if compressor != nil {
			result.ContextMessages = slices.Clone(contextMessages)
			for index := range result.ContextMessages {
				result.ContextMessages[index] = result.ContextMessages[index].Clone()
			}
		}
		if err != nil {
			result.StopReason = protocol.StopError
		}
		finishedAt := time.Now()
		endErr := notify(ctx, "run end", request.Options.Hooks.OnRunEnd, protocol.RunEndInfo{
			RunID: result.RunID, Request: request, Result: result, Error: err,
			StartedAt: startedAt, FinishedAt: finishedAt, Duration: finishedAt.Sub(startedAt),
		})
		err = withContextError(ctx, errors.Join(err, endErr))
		if err != nil && result.StopReason != protocol.StopWithdrawn {
			result.StopReason = protocol.StopError
		}
	}()
	if err = notify(ctx, "run start", request.Options.Hooks.OnRunStart, protocol.RunStartInfo{
		RunID: result.RunID, Request: request, StartedAt: startedAt,
	}); err != nil {
		return result, err
	}
	contextMessages, err = loop.runSteps(ctx, request, tools, compressor, &result)
	return result, err
}

func (loop *Loop) runSteps(ctx context.Context, request protocol.Request, tools map[string]protocol.Tool, compressor *compression.Compressor, result *protocol.Result) ([]aiprot.Message, error) {
	contextMessages := result.Messages
	reservedTokens := 0
	if compressor != nil {
		definitions := make([]aiprot.ToolDefinition, len(request.Tools))
		for index, tool := range request.Tools {
			definitions[index] = tool.Definition
		}
		reservedTokens = compression.MeasureRequest(aiprot.ModelRequest{Tools: definitions})
		if request.MaxOutputTokens != nil {
			reservedTokens += *request.MaxOutputTokens
		}
	}
	steering := request.Options.Steering
	activeStart := len(result.Messages)
	if steering != nil {
		for index := activeStart - 1; index >= 0; index-- {
			if result.Messages[index].Role == aiprot.RoleUser {
				activeStart = index
				break
			}
		}
	}
	for step := 1; step <= request.Options.MaxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return contextMessages, err
		}
		stepMessages := contextMessages
		var updates []aiprot.Message
		protectedTail := 0
		if steering != nil {
			for _, text := range steering.Unapplied() {
				updates = append(updates, aiprot.TextMessage(aiprot.RoleUser, text))
			}
			if len(updates) > 0 {
				stepMessages = append(slices.Clone(stepMessages), updates...)
			}
			protectedTail = len(result.Messages) - activeStart + len(updates)
		}
		if compressor != nil {
			report, compactErr := compressor.Compact(ctx, compressionprot.Request{
				Model: request.Model, Messages: stepMessages, MaxHistoryRounds: request.Options.MaxHistoryRounds,
				ProtectActiveTurn: true, ProviderOptions: request.ProviderOptions,
				ProtectedTail: protectedTail, ReservedTokens: reservedTokens,
				ConfirmToolResultCompression: request.Options.ConfirmToolResultCompression,
			})
			result.Usage.Add(report.SummaryUsage)
			if compactErr != nil {
				var withdrawal *protocol.WithdrawTurnError
				if errors.As(compactErr, &withdrawal) {
					result.StopReason = protocol.StopWithdrawn
					// Restore the original context, even if an earlier step in
					// this turn already compacted it or delivered steering.
					previous := request.Messages
					if previous[len(previous)-1].Role == aiprot.RoleUser {
						previous = previous[:len(previous)-1]
					}
					return previous, nil
				}
				return contextMessages, compactErr
			}
			if report.SummarizedRounds > 0 || report.TrimmedToolResults > 0 {
				before := request.ModelCallWithProtectedTail(stepMessages, result.RunID, "", step, protectedTail)
				after := request.ModelCallWithProtectedTail(report.Messages, result.RunID, "", step, protectedTail)
				info := protocol.CompressionInfo{RunID: result.RunID, Step: step,
					BeforeTokens: compression.MeasureRequest(before), AfterTokens: compression.MeasureRequest(after),
					SummarizedRounds: report.SummarizedRounds, TrimmedToolResults: report.TrimmedToolResults}
				if hookErr := notify(ctx, "compression", request.Options.Hooks.OnCompression, info); hookErr != nil {
					return contextMessages, hookErr
				}
			}
			stepMessages = report.Messages
		}
		messageStart := len(result.Messages)
		delivered := 0
		stop, stepErr := loop.step(ctx, request, stepMessages, tools, result, step, protectedTail, func(requestID string) error {
			for _, message := range updates {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := notify(ctx, "steering", request.Options.Hooks.OnSteering, protocol.SteeringInfo{
					RunID: result.RunID, Step: step, RequestID: requestID, Message: message,
				}); err != nil {
					return err
				}
				result.Messages = append(result.Messages, message)
				steering.Acknowledge()
				delivered++
			}
			return nil
		})
		if compressor == nil {
			contextMessages = result.Messages
		} else {
			contextMessages = stepMessages[:len(stepMessages)-len(updates)+delivered]
			if stepErr == nil && result.StopReason != protocol.StopMaxSteps {
				contextMessages = append(contextMessages, result.Messages[messageStart+delivered:]...)
			} else {
				result.IncompleteTail = len(result.Messages) - messageStart - delivered
			}
		}
		if stepErr != nil {
			return contextMessages, stepErr
		}
		if stop {
			if steering == nil || result.StopReason != protocol.StopNatural || steering.Seal(true) {
				return contextMessages, nil
			}
			// Accepted steering keeps the current turn alive within its step budget.
			result.StopReason = protocol.StopError
		}
	}
	result.StopReason = protocol.StopMaxSteps
	return contextMessages, nil
}

func (loop *Loop) step(ctx context.Context, request protocol.Request, messages []aiprot.Message, tools map[string]protocol.Tool, result *protocol.Result, step, protectedTail int, deliver func(string) error) (stop bool, err error) {
	requestID, err := newID("req")
	if err != nil {
		return true, err
	}
	modelRequest := request.ModelCallWithProtectedTail(messages, result.RunID, requestID, step, protectedTail)
	index := len(result.Steps)
	result.Steps = append(result.Steps, protocol.StepResult{Step: step, RequestID: requestID, StartedAt: time.Now()})
	toolStart := len(result.ToolCalls)
	defer func() {
		if err != nil {
			result.StopReason = protocol.StopError
		}
		result.Steps[index].FinishedAt = time.Now()
		current := result.Steps[index]
		endErr := notify(ctx, "step end", request.Options.Hooks.OnStepEnd, protocol.StepEndInfo{
			RunID: result.RunID, Step: step, RequestID: requestID, Request: modelRequest,
			Result: current, ToolCalls: result.ToolCalls[toolStart:], Error: err,
			StartedAt: current.StartedAt, FinishedAt: current.FinishedAt, Duration: current.FinishedAt.Sub(current.StartedAt),
		})
		err = withContextError(ctx, errors.Join(err, endErr))
	}()
	if err = notify(ctx, "step start", request.Options.Hooks.OnStepStart, protocol.StepStartInfo{
		RunID: result.RunID, Step: step, RequestID: requestID, Request: modelRequest, StartedAt: result.Steps[index].StartedAt,
	}); err != nil {
		return true, err
	}
	if err = ctx.Err(); err != nil {
		return true, err
	}
	if err = deliver(requestID); err != nil {
		return true, err
	}
	// Client.Generate snapshots its input before invoking the provider.
	response, callErr := loop.client.Generate(ctx, modelRequest)
	if response.Message.Role == "" {
		response.Message.Role = aiprot.RoleAssistant
	}
	result.LastResponse = response.Clone()
	result.Steps[index].Response = response.Clone()
	result.Usage.Add(response.Usage)
	if len(response.Message.Parts) > 0 {
		result.Messages = append(result.Messages, response.Message.Clone())
	}
	if callErr != nil || ctx.Err() != nil {
		return true, errors.Join(callErr, ctx.Err())
	}
	calls, err := toolCalls(response.Message)
	if err != nil {
		return true, fmt.Errorf("validate tool calls: step=%d request=%s finish_reason=%s: %w", step, requestID, response.FinishReason, err)
	}
	// A complete HTTP response can still contain a truncated or filtered answer.
	// Even syntactically valid tool arguments must not run after an abnormal stop.
	switch response.FinishReason {
	case "", aiprot.FinishStop, aiprot.FinishToolCalls:
		// Keep compatibility with providers that omit the finish reason.
	default:
		return true, &protocol.ModelFinishError{Reason: response.FinishReason, Step: step, RequestID: requestID}
	}
	if len(response.Message.Parts) == 0 {
		return true, errors.New("model response has no content parts")
	}
	if len(calls) == 0 {
		result.StopReason = protocol.StopNatural
		return true, nil
	}
	if step == request.Options.MaxSteps {
		result.StopReason = protocol.StopMaxSteps
		return true, nil
	}
	for _, call := range calls {
		if err = ctx.Err(); err != nil {
			return true, err
		}
		record, toolErr := executeTool(ctx, request.Options, result.RunID, requestID, step, tools, call)
		// executeTool returns an owned record; callbacks have separate snapshots.
		result.ToolCalls = append(result.ToolCalls, record)
		toolResult := record.Result.Clone()
		result.Messages = append(result.Messages, aiprot.Message{Role: aiprot.RoleTool, Parts: []aiprot.ContentPart{{Type: aiprot.ContentToolResult, ToolResult: &toolResult}}})
		if toolErr != nil {
			return true, toolErr
		}
	}
	return false, nil
}

func withContextError(ctx context.Context, err error) error {
	if ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
		return errors.Join(err, ctx.Err())
	}
	return err
}
