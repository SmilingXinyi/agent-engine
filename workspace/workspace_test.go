package workspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	ai "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loop "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	compression "github.com/SmilingXinyi/agent-engine/compression/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

type provider func(ai.ModelRequest) (ai.ModelResponse, error)

func (provider) Name() string { return "fake" }
func (generate provider) Generate(_ context.Context, r ai.ModelRequest) (ai.ModelResponse, error) {
	return generate(r)
}
func answer(text string) ai.ModelResponse {
	return ai.ModelResponse{Message: ai.TextMessage(ai.RoleAssistant, text), Complete: true, FinishReason: ai.FinishStop}
}
func runtime(t *testing.T, options protocol.Options) *workspace.Workspace {
	t.Helper()
	instance, err := workspace.New(options)
	if err != nil {
		t.Fatal(err)
	}
	return instance
}
func roundTrip(t *testing.T, state protocol.State) protocol.State {
	t.Helper()
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "secret") {
		t.Fatal("leaked configuration")
	}
	var restored protocol.State
	if err := protocol.DecodeJSON(data, &restored); err != nil {
		t.Fatal(err)
	}
	return restored
}

func TestNoAmbientConfig(t *testing.T) {
	t.Setenv("AGENT_MODEL", "wrong")
	fake := provider(func(ai.ModelRequest) (ai.ModelResponse, error) { return answer("ok"), nil })
	if _, err := workspace.New(protocol.Options{Provider: fake}); err == nil {
		t.Fatal("model from environment")
	}
	if _, err := workspace.New(protocol.Options{Config: protocol.Config{Model: "model"}}); err == nil {
		t.Fatal("missing provider")
	}
	for _, invalid := range []string{`null`, `{"apiKeyEnv":"SECRET"}`, `{} {}`, `{"tools":[]}`} {
		if protocol.DecodeJSON([]byte(invalid), new(protocol.Config)) == nil {
			t.Fatal(invalid)
		}
	}
}

func TestStateRoundTrip(t *testing.T) {
	var config protocol.Config
	if err := protocol.DecodeJSON([]byte(`{"model":"test","systemPrompt":"secret","maxHistoryRounds":2,"disableCompression":true}`), &config); err != nil {
		t.Fatal(err)
	}
	var state protocol.State
	for _, prompt := range []string{"one", "two", "three"} {
		options := protocol.Options{Config: config, Provider: provider(func(request ai.ModelRequest) (ai.ModelResponse, error) {
			if request.Messages[0].Text() != "secret" || request.Messages[len(request.Messages)-1].Text() != prompt {
				t.Fatal(request.Messages)
			}
			if prompt == "two" && request.Messages[1].Text() != "one" {
				t.Fatal("missing history")
			}
			return answer("ok"), nil
		})}
		result, err := runtime(t, options).Execute(t.Context(), protocol.Request{Prompt: prompt, State: state})
		if err != nil {
			t.Fatal(err)
		}
		state = roundTrip(t, result.State)
	}
	if len(state.Messages) != 4 || state.Messages[0].Text() != "two" {
		t.Fatal(state)
	}
}

func TestCompressedState(t *testing.T) {
	options := protocol.Options{Config: protocol.Config{Model: "test", SystemPrompt: "secret"}, Provider: provider(func(request ai.ModelRequest) (ai.ModelResponse, error) {
		if request.Metadata[compression.MetadataPurpose] != "" {
			return answer(`{"user_goal":"goal","decisions":"","key_facts":"","open_items":"","agreements":"","keep_recent_rounds":0}`), nil
		}
		if request.Messages[len(request.Messages)-1].Text() == "again" && !compression.IsSummary(request.Messages[1]) {
			t.Fatal(request.Messages)
		}
		return answer("ok"), nil
	})}
	instance := runtime(t, options)
	result, err := instance.Execute(t.Context(), protocol.Request{Prompt: "first"})
	if err != nil {
		t.Fatal(err)
	}
	state, report, err := instance.Compress(t.Context(), result.State)
	if err != nil || report.SummarizedRounds != 1 {
		t.Fatalf("%v %v", report, err)
	}
	if _, err := runtime(t, options).Execute(t.Context(), protocol.Request{Prompt: "again", State: roundTrip(t, state)}); err != nil {
		t.Fatal(err)
	}
}

func TestApprovalAndInterruptedBatch(t *testing.T) {
	for _, scenario := range []string{"no policy", "denied", "hook error", "cancel", "step limit", "allowed"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			executed := 0
			options := protocol.Options{Config: protocol.Config{Model: "test"}, Provider: provider(func(request ai.ModelRequest) (ai.ModelResponse, error) {
				if len(request.Messages) > 1 {
					return answer("done"), nil
				}
				msg := ai.Message{Role: ai.RoleAssistant}
				for _, id := range []string{"a", "b"} {
					msg.Parts = append(msg.Parts, ai.ContentPart{Type: ai.ContentToolCall, ToolCall: &ai.ToolCall{ID: id, Name: "read_file", Arguments: json.RawMessage("{}")}})
				}
				return ai.ModelResponse{Message: msg, FinishReason: ai.FinishToolCalls}, nil
			}), Tools: []loop.Tool{{Definition: ai.ToolDefinition{Name: "read_file"}, Execute: func(context.Context, json.RawMessage) (ai.ToolResult, error) {
				executed++
				if scenario == "cancel" {
					cancel()
					return ai.ToolResult{}, context.Canceled
				}
				return ai.TextToolResult("ok"), nil
			}}}}
			if scenario != "no policy" {
				options.ConfirmTool = func(context.Context, loop.ToolConfirmationInfo) (loop.ToolConfirmationDecision, error) {
					return loop.ToolConfirmationDecision{Approved: scenario != "denied"}, nil
				}
			}
			if scenario == "hook error" {
				options.Hooks.OnToolStart = func(context.Context, loop.ToolStartInfo) error { return errors.New("record failed") }
			}
			if scenario == "step limit" {
				options.Config.MaxSteps = 1
			}
			result, err := runtime(t, options).Execute(ctx, protocol.Request{Prompt: "call"})
			if (err != nil) != (scenario == "hook error" || scenario == "cancel") {
				t.Fatal(err)
			}
			if scenario == "cancel" {
				if !strings.Contains(result.State.Messages[2].ToolResults()[0].Text(), "unknown") || !strings.Contains(result.State.Messages[3].ToolResults()[0].Text(), "not executed") {
					t.Fatal(result.State)
				}
			}
			if _, err := runtime(t, options).Execute(t.Context(), protocol.Request{Prompt: "next", State: roundTrip(t, result.State)}); err != nil {
				t.Fatal(err)
			}
			if executed != map[string]int{"cancel": 1, "allowed": 2}[scenario] {
				t.Fatalf("executed %d", executed)
			}
		})
	}
}

func TestCancelAfterCompaction(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	keep := 1
	options := protocol.Options{
		Config: protocol.Config{Model: "test", MaxHistoryRounds: 2, Compression: &compression.Config{KeepRecentRounds: &keep, MaxRecentRounds: 1}},
		Provider: provider(func(req ai.ModelRequest) (ai.ModelResponse, error) {
			if req.Metadata[compression.MetadataPurpose] != "" {
				return answer(`{"user_goal":"goal","decisions":"","key_facts":"","open_items":"","agreements":"","keep_recent_rounds":1}`), nil
			}
			partial := answer("partial")
			partial.Message.Parts = append(partial.Message.Parts, ai.ContentPart{Type: ai.ContentToolCall, ToolCall: &ai.ToolCall{ID: "x", Name: "incomplete", Arguments: json.RawMessage(`{"key":`)}})
			cancel()
			return partial, ctx.Err()
		})}
	state := protocol.State{Messages: []ai.Message{ai.TextMessage(ai.RoleUser, "old"), answer("one").Message, ai.TextMessage(ai.RoleUser, "recent"), answer("two").Message}}
	result, err := runtime(t, options).Execute(ctx, protocol.Request{State: state, Prompt: "interrupt"})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	history := roundTrip(t, result.State).Messages
	if !compression.IsSummary(history[0]) || history[len(history)-1].Text() != "partial" || len(history[len(history)-1].ToolCalls()) != 0 {
		t.Fatal(history)
	}
}

func TestWithdrawAndReset(t *testing.T) {
	state := protocol.State{Messages: []ai.Message{ai.TextMessage(ai.RoleUser, "before"), answer("saved").Message}}
	options := protocol.Options{
		Config: protocol.Config{Model: "test", Compression: &compression.Config{ContextWindow: 2048}},
		Provider: provider(func(req ai.ModelRequest) (ai.ModelResponse, error) {
			if req.Messages[len(req.Messages)-1].Text() == "fresh" {
				if len(req.Messages) != 1 {
					t.Fatal("state retained after reset")
				}
				return answer("ok"), nil
			}
			call := ai.ToolCall{ID: "x", Name: "large", Arguments: json.RawMessage("{}")}
			return ai.ModelResponse{Message: ai.Message{Role: ai.RoleAssistant, Parts: []ai.ContentPart{{Type: ai.ContentToolCall, ToolCall: &call}}}, FinishReason: ai.FinishToolCalls}, nil
		}),
		Tools: []loop.Tool{{Definition: ai.ToolDefinition{Name: "large"}, Execute: func(context.Context, json.RawMessage) (ai.ToolResult, error) {
			return ai.TextToolResult(strings.Repeat("oversized output ", 1000)), nil
		}}},
		ConfirmTool: func(context.Context, loop.ToolConfirmationInfo) (loop.ToolConfirmationDecision, error) {
			return loop.ToolConfirmationDecision{Approved: true}, nil
		},
		ConfirmToolResultCompression: func(context.Context, compression.ToolResultCompressionInfo) (bool, error) {
			return false, &loop.WithdrawTurnError{}
		},
	}
	instance := runtime(t, options)
	result, err := instance.Execute(t.Context(), protocol.Request{Prompt: "large", State: state})
	if err != nil || result.Run.StopReason != loop.StopWithdrawn || len(result.State.Messages) != 2 || result.State.Messages[1].Text() != "saved" {
		t.Fatalf("%v %v", err, result.Run.StopReason)
	}
	if _, err := instance.Execute(t.Context(), protocol.Request{Prompt: "fresh"}); err != nil {
		t.Fatal(err)
	}
}
