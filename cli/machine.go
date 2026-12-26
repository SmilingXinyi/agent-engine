package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode/utf8"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loop "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	tools "github.com/SmilingXinyi/agent-engine/ai-tools/protocol"
	wire "github.com/SmilingXinyi/agent-engine/cli/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

const maxInputBytes = 8 << 20

func runMachine(parent context.Context, command, directory string, jsonOutput bool, options wire.Options) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	closeInput := sync.OnceFunc(func() { _ = options.Input.Close() })
	defer closeInput()
	go func() {
		select {
		case <-options.Signals:
			cancel()
		case <-ctx.Done():
		}
	}()
	if command == "rpc" {
		return serveRPC(ctx, directory, options.Input, options.Output)
	}
	stop := context.AfterFunc(ctx, closeInput)
	content, err := io.ReadAll(io.LimitReader(options.Input, maxInputBytes+1))
	stop()
	if err != nil {
		return err
	}
	if len(content) > maxInputBytes || !utf8.Valid(content) || strings.TrimSpace(string(content)) == "" {
		return errors.New("exec expects a nonempty UTF-8 prompt of at most 8 MiB on stdin")
	}
	instance, err := workspace.Open(ctx, directory, machineOptions())
	if err != nil {
		return err
	}
	result := executePrompt(ctx, instance, wire.RunParams{Prompt: string(content)})
	closeErr := instance.Close()
	if jsonOutput {
		err = json.NewEncoder(options.Output).Encode(result)
	} else {
		_, err = fmt.Fprintln(options.Output, result.Text)
	}
	if result.StopReason != "natural" {
		err = errors.Join(err, fmt.Errorf("turn stopped: %s", strings.TrimSpace(result.StopReason+" "+result.Error)))
	}
	return errors.Join(err, closeErr)
}

func machineOptions() protocol.OpenOptions {
	return protocol.OpenOptions{
		DisableTurnTrace:    true,
		RequireShellPurpose: true,
		AskUser: func(context.Context, tools.UserQuestion) (string, error) {
			return "", errors.New("host does not support user questions")
		},
	}
}

// Wait for workspace journaling and checkpoints before reporting completion.
func executePrompt(ctx context.Context, instance *workspace.Workspace, params wire.RunParams) wire.TurnResult {
	result, err := instance.ExecuteTurn(ctx, params.Prompt, protocol.TurnOptions{Model: params.Model})
	out := wire.TurnResult{
		RunID: result.RunID, StopReason: string(result.StopReason), Text: result.LastResponse.Message.Text(),
		Usage: wire.TokenUsage{InputTokens: result.Usage.InputTokens, OutputTokens: result.Usage.OutputTokens, TotalTokens: result.Usage.TotalTokens},
		Tools: make([]wire.ToolStatus, 0, len(result.ToolCalls)),
	}
	if usage, contextErr := instance.ContextUsage(params.Model); contextErr == nil {
		out.Context = &usage
	}
	for _, tool := range result.ToolCalls {
		out.Tools = append(out.Tools, toolStatus(tool.Call, tool.Confirmation, tool.Result.IsError || tool.Error != ""))
	}
	// Raw provider errors can include headers, request bodies or model output.
	if err != nil {
		out.StopReason = "error"
		var providerErr *aiprot.Error
		switch {
		case errors.Is(err, context.Canceled):
			out.Error = "cancelled"
		case errors.Is(err, context.DeadlineExceeded):
			out.Error = "timeout"
		case errors.As(err, &providerErr):
			out.Error = "model_" + string(providerErr.Code)
		default:
			out.Error = "execution_failed"
		}
	}
	return out
}

func toolStatus(call aiprot.ToolCall, decision *loop.ToolConfirmationDecision, failed bool) wire.ToolStatus {
	status := "completed"
	if decision != nil && !decision.Approved {
		status = "denied"
	} else if failed {
		status = "failed"
	}
	return wire.ToolStatus{ID: call.ID, Name: call.Name, Status: status}
}
