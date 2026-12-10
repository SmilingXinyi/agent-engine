package aitoolloop_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	ai "github.com/SmilingXinyi/agent-engine/ai-sdk"
	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loop "github.com/SmilingXinyi/agent-engine/ai-tool-loop"
	"github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
)

func TestSteeringFollowsCompleteToolBatchAndPreservesActiveTurn(t *testing.T) {
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprint("compression=", compact), func(t *testing.T) {
			input := new(protocol.Steering)
			request := initialRequest()
			request.Messages = append([]aiprot.Message{
				aiprot.TextMessage(aiprot.RoleUser, "old question"),
				aiprot.TextMessage(aiprot.RoleAssistant, "old answer"),
			}, request.Messages...)
			request.Options = protocol.RunOptions{Steering: input, MaxHistoryRounds: 1}
			if compact {
				keep := 1
				request.Options.Compression = &compressionprot.Config{KeepRecentRounds: &keep, MaxRecentRounds: 1}
			}
			var lifecycle []string
			for _, name := range []string{"first", "second"} {
				request.Tools = append(request.Tools, protocol.Tool{
					Definition: aiprot.ToolDefinition{Name: name},
					Execute: func(context.Context, json.RawMessage) (aiprot.ToolResult, error) {
						lifecycle = append(lifecycle, name)
						return aiprot.TextToolResult(name), input.Submit(" steer " + name + " ")
					},
				})
			}
			var runID string
			request.Options.Hooks.OnSteering = func(_ context.Context, info protocol.SteeringInfo) error {
				lifecycle = append(lifecycle, info.Message.Text())
				if info.RunID != runID || info.Step != 2 || info.RequestID == "" {
					return fmt.Errorf("wrong steering identifiers: %+v", info)
				}
				info.Message.Parts[0].Text = "mutated hook snapshot"
				return nil
			}
			provider := scriptedProvider{generate: func(_ context.Context, modelRequest aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				if modelRequest.Metadata[compressionprot.MetadataPurpose] == compressionprot.PurposeSummary {
					return textResponse(`{"user_goal":"old question","decisions":"","key_facts":"","open_items":"","agreements":"","keep_recent_rounds":1}`), nil
				}
				lifecycle = append(lifecycle, "model")
				if runID == "" {
					runID = modelRequest.Metadata[protocol.MetadataRunID]
					return toolResponse(call("first"), call("second")), nil
				}
				messages := modelRequest.Messages[len(modelRequest.Messages)-6:]
				if messages[0].Text() != "hello" || len(messages[1].ToolCalls()) != 2 ||
					messages[2].ToolResults()[0].Text() != "first" || messages[3].ToolResults()[0].Text() != "second" ||
					messages[4].Text() != " steer first " || messages[5].Text() != " steer second " {
					t.Fatalf("unexpected conversation: %+v", messages)
				}
				return textResponse("final"), nil
			}}
			result, err := loop.New(ai.NewClient(provider, aiprot.Hooks{})).Run(t.Context(), request)
			want := []string{"model", "first", "second", " steer first ", " steer second ", "model"}
			if err != nil || result.RunID != runID || result.StopReason != protocol.StopNatural || !slices.Equal(lifecycle, want) || len(input.Unapplied()) != 0 {
				t.Fatalf("result=%+v lifecycle=%v err=%v", result, lifecycle, err)
			}
		})
	}
}

func TestSteeringKeepsNaturalReplyOpenAndRespectsLimits(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		max      int
		cancel   bool
		want     protocol.StopReason
		requests int
	}{
		{"continuation", 2, false, protocol.StopNatural, 2},
		{"step limit", 1, false, protocol.StopMaxSteps, 1},
		{"cancelled", 2, true, protocol.StopError, 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			request := initialRequest()
			input := new(protocol.Steering)
			request.Options = protocol.RunOptions{Steering: input, MaxSteps: scenario.max}
			requests := 0
			provider := scriptedProvider{generate: func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				requests++
				if requests == 1 {
					if err := input.Submit("correction"); err != nil {
						return aiprot.ModelResponse{}, err
					}
					if scenario.cancel {
						cancel()
					}
					return textResponse("candidate"), nil
				}
				if last := request.Messages[len(request.Messages)-1]; last.Role != aiprot.RoleUser || last.Text() != "correction" {
					t.Fatalf("last model input = %+v", last)
				}
				return textResponse("finished"), nil
			}}
			result, err := loop.New(ai.NewClient(provider, aiprot.Hooks{})).Run(ctx, request)
			if result.StopReason != scenario.want || requests != scenario.requests || (scenario.cancel && !errors.Is(err, context.Canceled)) || (!scenario.cancel && err != nil) {
				t.Fatalf("stop=%s requests=%d err=%v", result.StopReason, requests, err)
			}
			var unapplied []string
			if scenario.requests == 1 {
				unapplied = []string{"correction"}
			}
			if !slices.Equal(input.Unapplied(), unapplied) || input.Submit("late") == nil {
				t.Fatalf("unapplied = %v", input.Unapplied())
			}
		})
	}
}

func TestSteeringConcurrentSubmissionAtCompletion(t *testing.T) {
	input := new(protocol.Steering)
	request := initialRequest()
	request.Options.Steering = input
	finishing := make(chan struct{})
	provider := scriptedProvider{generate: func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		if request.Metadata[protocol.MetadataStep] == "1" {
			close(finishing)
		}
		return textResponse("answer"), nil
	}}
	const count = 32
	accepted := make(chan string, count)
	var senders sync.WaitGroup
	for index := range count {
		senders.Go(func() {
			<-finishing
			text := fmt.Sprint(index)
			if input.Submit(text) == nil {
				accepted <- text
			}
		})
	}
	result, err := loop.New(ai.NewClient(provider, aiprot.Hooks{})).Run(t.Context(), request)
	senders.Wait()
	close(accepted)
	var got, want []string
	for text := range accepted {
		want = append(want, text)
	}
	for _, message := range result.Messages[1:] {
		if message.Role == aiprot.RoleUser {
			got = append(got, message.Text())
		}
	}
	got = append(got, input.Unapplied()...)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) || err != nil {
		t.Fatalf("submitted=%v accounted for=%v err=%v", want, got, err)
	}
}
