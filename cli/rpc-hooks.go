package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	loop "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	tools "github.com/SmilingXinyi/agent-engine/ai-tools/protocol"
	wire "github.com/SmilingXinyi/agent-engine/cli/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

func (s *rpcSession) progressHooks() loop.Hooks {
	event := func(ctx context.Context, runID string, step int, kind string, tool *wire.ToolStatus) error {
		params := wire.TurnEvent{RequestID: s.activeID, RunID: runID, Step: step, Type: kind, Tool: tool}
		select {
		case s.outgoing <- rpcUpdate{method: "turn/event", params: params}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return loop.Hooks{
		OnStepStart: func(ctx context.Context, info loop.StepStartInfo) error {
			return event(ctx, info.RunID, info.Step, "step.started", nil)
		},
		OnStepEnd: func(ctx context.Context, info loop.StepEndInfo) error {
			return event(ctx, info.RunID, info.Step, "step.ended", nil)
		},
		OnToolStart: func(ctx context.Context, info loop.ToolStartInfo) error {
			return event(ctx, info.RunID, info.Step, "tool.requested", &wire.ToolStatus{ID: info.Call.ID, Name: info.Call.Name, Status: "requested"})
		},
		OnToolEnd: func(ctx context.Context, info loop.ToolEndInfo) error {
			tool := toolStatus(info.Call, info.Confirmation, info.Result.IsError || info.Error != nil)
			return event(ctx, info.RunID, info.Step, "tool.ended", &tool)
		},
	}
}

func (s *rpcSession) requestHost(ctx context.Context, method string, params any, result any) error {
	reply := make(chan json.RawMessage, 1)
	select {
	case s.outgoing <- rpcUpdate{method: method, params: params, reply: reply}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case response := <-reply:
		if protocol.DecodeJSON(response, result) != nil {
			return errors.New("invalid host response")
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *rpcSession) confirm(ctx context.Context, info loop.ToolConfirmationInfo) (loop.ToolConfirmationDecision, error) {
	var decision loop.ToolConfirmationDecision
	err := s.requestHost(ctx, "tool/confirm", map[string]any{
		"requestId": s.activeID, "runId": info.RunID, "step": info.Step, "id": info.Call.ID,
		"name": info.Call.Name, "arguments": info.Call.Arguments,
	}, &decision)
	return decision, err
}

func (s *rpcSession) ask(ctx context.Context, question tools.UserQuestion) (string, error) {
	var result struct {
		Answer string `json:"answer"`
	}
	err := s.requestHost(ctx, "user/ask", map[string]any{
		"requestId": s.activeID, "question": question.Question, "choices": question.Choices,
	}, &result)
	if err == nil && strings.TrimSpace(result.Answer) == "" {
		err = errors.New("host returned an empty answer")
	}
	return result.Answer, err
}
