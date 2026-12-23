package compression_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	"github.com/SmilingXinyi/agent-engine/compression"
	"github.com/SmilingXinyi/agent-engine/compression/protocol"
)

func toolMessages(id, output string) []aiprot.Message {
	call := &aiprot.ToolCall{ID: id, Name: "shell", Arguments: json.RawMessage(`{"command":"test"}`)}
	result := aiprot.TextToolResult(output)
	result.ToolCallID, result.ToolName, result.IsError = id, "shell", true
	return []aiprot.Message{
		{Role: aiprot.RoleAssistant, Parts: []aiprot.ContentPart{{Type: aiprot.ContentToolCall, ToolCall: call}}},
		{Role: aiprot.RoleTool, Parts: []aiprot.ContentPart{{Type: aiprot.ContentToolResult, ToolResult: &result}}},
	}
}

func summaryResponse(keep int) aiprot.ModelResponse {
	answer := fmt.Sprintf(`{"user_goal":"Finish the migration","decisions":"Keep the ID","key_facts":"exit code 17","open_items":"Run tests","agreements":"Preserve the schema","keep_recent_rounds":%d}`, keep)
	return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, answer), Complete: true, Usage: aiprot.Usage{TotalTokens: 10}}
}

func TestToolResultSummaryRequiresApprovalAndPreservesOriginal(t *testing.T) {
	full := `{"stdout":"` + strings.Repeat("很长的日志", 200) + `","exit_code":17,"stderr":"permission denied","path":"src/main.go"}`
	messages := toolMessages("call-1", full)
	const window = 360
	approved, modelCalls := false, 0
	compressor, err := compression.New(protocol.Config{ToolResultTokens: 48, ContextWindow: window}, func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		modelCalls++
		input := request.Messages[1].Text()
		if !approved || request.Metadata[protocol.MetadataPurpose] != protocol.PurposeToolResultSummary ||
			request.Reasoning != nil || !reflect.DeepEqual(request.ProviderOptions["thinking"], map[string]any{"type": "disabled"}) ||
			request.ProviderOptions["store"] != false || len(request.Tools) != 0 || *request.MaxOutputTokens > 48 ||
			compression.MeasureRequest(request)+*request.MaxOutputTokens > window || !strings.Contains(input, "permission denied") ||
			!strings.Contains(input, "exit_code: 17") || !strings.Contains(input, "src/main.go") || !utf8.ValidString(input) {
			t.Fatalf("unexpected tool-result summary request: %+v", request)
		}
		return aiprot.ModelResponse{
			Message: aiprot.TextMessage(aiprot.RoleAssistant, "exit_code: 17, permission denied, src/main.go"),
			Usage:   aiprot.Usage{TotalTokens: 123},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	request := protocol.Request{
		Model: "test-model", Messages: messages, ProviderOptions: map[string]any{"store": false},
		ConfirmToolResultCompression: func(_ context.Context, info protocol.ToolResultCompressionInfo) (bool, error) {
			if info.ToolName != "shell" || info.ToolCallID != "call-1" || info.ContextTokens <= info.ContextWindow || !info.SummarizesExcerptOnly {
				t.Fatalf("unexpected confirmation: %+v", info)
			}
			approved = true
			return true, nil
		},
	}
	report, err := compressor.Compact(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	result := report.Messages[1].ToolResults()[0]
	if modelCalls != 1 || report.SummaryUsage.TotalTokens != 123 || report.TrimmedToolResults != 1 || report.SummarizedRounds != 0 ||
		result.ToolCallID != "call-1" || !result.IsError || !protocol.IsCompactedMessage(report.Messages[1]) ||
		!reflect.DeepEqual(report.Messages[0], messages[0]) {
		t.Fatalf("unexpected tool compaction: %+v", report)
	}
	for _, fact := range []string{"exit_code: 17", "permission denied", "src/main.go"} {
		if !strings.Contains(result.Text(), fact) {
			t.Errorf("missing %q in %q", fact, result.Text())
		}
	}
	if len(report.ToolArchives) != 1 {
		t.Fatalf("archives=%+v", report.ToolArchives)
	}
	archive := report.ToolArchives[0]
	if archive.MessageIndex != 1 || archive.PartIndex != 0 || archive.Result.Text() != full ||
		report.Before.Percent <= 100 || report.After.Tokens >= report.Before.Tokens ||
		report.After.Percent != float64(report.After.Tokens)/window*100 {
		t.Fatal("archive, token reduction, or reported percentage is incorrect")
	}
	payload, err := json.Marshal(aiprot.ModelRequest{Messages: report.Messages})
	if err != nil || strings.Contains(string(payload), "original_content") || strings.Contains(string(payload), strings.Repeat("很长的日志", 50)) {
		t.Fatal("model request contains the local archive")
	}
	archive.Result.Content[0].Text = "changed clone"
	request.Messages = report.Messages
	again, err := compressor.Compact(t.Context(), request)
	if err != nil || again.TrimmedToolResults != 0 || len(again.ToolArchives) != 0 ||
		messages[1].ToolResults()[0].Text() != full || again.Messages[1].ToolResults()[0].Text() != result.Text() || modelCalls != 1 {
		t.Fatal("tool compression mutated the input or repeated compaction changed the summary")
	}
}

func TestToolResultIsUnchangedWithoutBudgetPressureOrApproval(t *testing.T) {
	full := strings.Repeat("tool text ", 880)
	messages := toolMessages("call-1", full)
	for _, scenario := range []struct {
		name       string
		window     int
		confirm    bool
		wantPrompt bool
		wantError  string
	}{
		{name: "fits window", window: 4000, confirm: true},
		{name: "no window configured", confirm: true},
		{name: "user declined", window: 800, confirm: true, wantPrompt: true, wantError: "declined"},
		{name: "no confirmation available", window: 800, wantError: "requires user approval"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			compressor, err := compression.New(protocol.Config{ContextWindow: scenario.window}, func(context.Context, aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				t.Fatal("unexpected model call")
				return aiprot.ModelResponse{}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			asked := false
			request := protocol.Request{Model: "test-model", Messages: messages}
			if scenario.confirm {
				request.ConfirmToolResultCompression = func(context.Context, protocol.ToolResultCompressionInfo) (bool, error) {
					asked = true
					return false, nil
				}
			}
			report, err := compressor.Compact(t.Context(), request)
			if (err == nil) != (scenario.wantError == "") || err != nil && !strings.Contains(err.Error(), scenario.wantError) {
				t.Fatalf("error = %v, want %q", err, scenario.wantError)
			}
			if asked != scenario.wantPrompt || report.TrimmedToolResults != 0 || !reflect.DeepEqual(report.Messages, messages) {
				t.Fatalf("asked=%v, result was changed=%v", asked, !reflect.DeepEqual(report.Messages, messages))
			}
		})
	}
}

func TestToolResultSummaryReceivesFullTextWhenItFitsTheSeparateRequest(t *testing.T) {
	original := strings.Repeat("ordinary output ", 129) + "\nIMPORTANT: status is pending"
	messages := toolMessages("call-1", original)
	for _, finish := range []aiprot.FinishReason{aiprot.FinishStop, aiprot.FinishLength} {
		t.Run(string(finish), func(t *testing.T) {
			questions, calls := 0, 0
			compressor, err := compression.New(protocol.Config{ContextWindow: 1000, ToolResultTokens: 60}, func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				calls++
				if questions != 1 || !strings.HasSuffix(request.Messages[1].Text(), original) {
					t.Fatal("summary did not receive the full original output after approval")
				}
				return aiprot.ModelResponse{
					FinishReason: finish,
					Message:      aiprot.TextMessage(aiprot.RoleAssistant, "status is pending"),
				}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			report, err := compressor.Compact(t.Context(), protocol.Request{
				Model: "test-model", Messages: messages, ReservedTokens: 600,
				ConfirmToolResultCompression: func(_ context.Context, info protocol.ToolResultCompressionInfo) (bool, error) {
					questions++
					if info.SummarizesExcerptOnly {
						t.Fatal("approval incorrectly described the original output as too large for the summary model")
					}
					return true, nil
				},
			})
			if calls != 1 || questions != 1 || err != nil {
				t.Fatalf("called model %d times, asked %d times, error=%v", calls, questions, err)
			}
			if finish == aiprot.FinishLength && !strings.Contains(report.Messages[1].Text()+report.Messages[1].ToolResults()[0].Text(), "Summary may be incomplete") {
				t.Fatal("partial summary was not marked as incomplete")
			}
		})
	}
}

func TestToolSummaryHasNoDefaultOutputLimit(t *testing.T) {
	messages := toolMessages("call-1", strings.Repeat("log output ", 400))
	compressor, err := compression.New(protocol.Config{ContextWindow: 1000}, func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		if request.MaxOutputTokens != nil {
			t.Fatalf("unexpected output limit: %d", *request.MaxOutputTokens)
		}
		return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, "important result"), FinishReason: aiprot.FinishStop}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	report, err := compressor.Compact(t.Context(), protocol.Request{
		Model: "test-model", Messages: messages,
		ConfirmToolResultCompression: func(context.Context, protocol.ToolResultCompressionInfo) (bool, error) { return true, nil },
	})
	if err != nil || report.TrimmedToolResults != 1 {
		t.Fatalf("report=%+v error=%v", report, err)
	}
}

func TestSummaryKeepsRelevantSuffixAndActivePrompt(t *testing.T) {
	messages := []aiprot.Message{
		aiprot.TextMessage(aiprot.RoleSystem, "system instruction"),
		aiprot.TextMessage(aiprot.RoleUser, "old user request"),
		aiprot.TextMessage(aiprot.RoleAssistant, "old decision"),
		aiprot.TextMessage(aiprot.RoleDeveloper, "developer instruction"),
		aiprot.TextMessage(aiprot.RoleUser, "active prompt"),
	}
	for _, id := range []string{"first", "second", "third"} {
		messages = append(messages, toolMessages(id, "output-"+id)...)
	}
	minKeep := 1
	compressor, err := compression.New(protocol.Config{KeepRecentRounds: &minKeep, MaxRecentRounds: 3, SummaryModel: "summary-model"}, func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		prompt := request.Messages[1].Text()
		if request.Model != "summary-model" || len(request.Tools) != 0 || request.Metadata[protocol.MetadataPurpose] != protocol.PurposeSummary {
			t.Fatal("invalid summary model request")
		}
		for _, expected := range []string{"old decision", "active prompt", "output-first", "output-second", "Retain 1 to 3"} {
			if !strings.Contains(prompt, expected) {
				t.Errorf("summary prompt missing %q", expected)
			}
		}
		return summaryResponse(2), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	report, err := compressor.Compact(context.Background(), protocol.Request{Model: "current-model", Messages: messages, MaxHistoryRounds: 3, ProtectActiveTurn: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.SummarizedRounds != 2 || report.SummaryUsage.TotalTokens != 10 || len(report.Messages) != 8 {
		t.Fatalf("unexpected summary report: %+v", report)
	}
	if !strings.HasPrefix(report.Messages[1].Text(), protocol.SummaryMarker) || !reflect.DeepEqual(report.Messages[2:4], messages[3:5]) ||
		!reflect.DeepEqual(report.Messages[4:], messages[len(messages)-4:]) {
		t.Fatalf("summary lost protected messages or split a tool batch: %+v", report.Messages)
	}
	for _, fact := range []string{"Finish the migration", "Keep the ID", "exit code 17", "Run tests", "Preserve the schema"} {
		if !strings.Contains(report.Messages[1].Text(), fact) {
			t.Errorf("summary missing %q", fact)
		}
	}
}

func TestTokenTriggerCanReplaceAllHistoryAndChunkSummaryInput(t *testing.T) {
	messages := []aiprot.Message{
		aiprot.TextMessage(aiprot.RoleSystem, "keep system"),
		aiprot.TextMessage(aiprot.RoleUser, "begin "+strings.Repeat("字", 2000)+" end"),
		aiprot.TextMessage(aiprot.RoleAssistant, "completed"),
	}
	keep := 0
	calls := 0
	seen := strings.Builder{}
	compressor, err := compression.New(protocol.Config{
		ContextWindow: 1024, TriggerPercent: 70, KeepRecentRounds: &keep,
	}, func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		calls++
		prompt := request.Messages[1].Text()
		_, chunk, found := strings.Cut(prompt, "Older transcript to summarize:\n")
		if !found || !utf8.ValidString(chunk) || compression.Measure(request.Messages, 0).Tokens+*request.MaxOutputTokens > 1024 {
			t.Fatal("summary chunk was malformed or exceeded the configured window")
		}
		seen.WriteString(chunk)
		if calls > 1 && !strings.Contains(prompt, "Prior summary of earlier transcript chunks:") {
			t.Fatal("subsequent chunk lacked the running summary")
		}
		return summaryResponse(0), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	report, err := compressor.Compact(context.Background(), protocol.Request{Model: "test", Messages: messages})
	if err != nil {
		t.Fatal(err)
	}
	if calls < 2 || report.SummarizedRounds != 1 || report.Before.Percent <= 100 || report.After.Percent >= 70 ||
		report.SummaryUsage.TotalTokens != calls*10 || len(report.Messages) != 2 || !strings.Contains(seen.String(), messages[1].Text()) {
		t.Fatalf("history was not compacted from all chunks: %+v", report)
	}
}

func TestSummaryFailureRetainsHistory(t *testing.T) {
	messages := []aiprot.Message{
		aiprot.TextMessage(aiprot.RoleUser, "old prompt"),
		aiprot.TextMessage(aiprot.RoleAssistant, "old reply"),
		aiprot.TextMessage(aiprot.RoleUser, "current prompt"),
	}
	keep := 1
	failure := errors.New("summary unavailable")
	for _, test := range []struct {
		name     string
		response aiprot.ModelResponse
		err      error
	}{
		{name: "invalid response", response: aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, `{"user_goal":"missing other fields"}`)}},
		{name: "invalid field type", response: aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, `{"user_goal":"goal","decisions":["valid",42],"key_facts":"","open_items":"","agreements":"","keep_recent_rounds":1}`)}},
		{name: "provider error", response: summaryResponse(1), err: failure},
	} {
		t.Run(test.name, func(t *testing.T) {
			compressor, err := compression.New(protocol.Config{KeepRecentRounds: &keep}, func(context.Context, aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				return test.response, test.err
			})
			if err != nil {
				t.Fatal(err)
			}
			report, err := compressor.Compact(context.Background(), protocol.Request{Model: "test", Messages: messages, MaxHistoryRounds: 1})
			if err == nil || (test.err != nil && !errors.Is(err, failure)) || report.SummarizedRounds != 0 || !reflect.DeepEqual(report.Messages, messages) {
				t.Fatalf("summary failure changed history: %+v, %v", report, err)
			}
		})
	}
}

func TestSummaryDisablesThinkingForTheSelectedModel(t *testing.T) {
	for _, test := range []struct {
		model         string
		options, want map[string]any
		reasoning     *aiprot.ReasoningOptions
	}{
		{model: "qwen4-35b-a3b-uncensored", want: map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}}},
		{model: "vendor/Qwen3", options: map[string]any{"enable_thinking": true}, want: map[string]any{"enable_thinking": false}},
		{model: "custom", options: map[string]any{
			"reasoning_effort": "high", "reasoning": map[string]any{"effort": "high"},
			"chat_template_kwargs": map[string]any{"enable_thinking": true, "other": true},
		}, want: map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false, "other": true}}},
		{model: "gpt-5.1", want: map[string]any{}, reasoning: &aiprot.ReasoningOptions{Effort: "none"}},
		{model: "gpt-4o", want: map[string]any{}},
	} {
		t.Run(test.model, func(t *testing.T) {
			keep := 0
			config := protocol.Config{SummaryModel: test.model, SummaryProviderOptions: test.options, KeepRecentRounds: &keep}
			original := config.Clone()
			compressor, err := compression.New(config, func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				if !reflect.DeepEqual(request.ProviderOptions, test.want) || !reflect.DeepEqual(request.Reasoning, test.reasoning) {
					t.Fatalf("summary options = %+v, reasoning = %+v", request.ProviderOptions, request.Reasoning)
				}
				return summaryResponse(0), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			report, err := compressor.Compact(t.Context(), protocol.Request{
				Model: "main", ForceSummary: true, Messages: []aiprot.Message{aiprot.TextMessage(aiprot.RoleUser, "older request")},
				ProviderOptions: map[string]any{"thinking": map[string]any{"type": "enabled"}},
			})
			if err != nil || report.SummarizedRounds != 1 || !reflect.DeepEqual(config, original) {
				t.Fatalf("unexpected summary or changed configuration: %+v, %v", config, err)
			}
		})
	}
}

func TestSummaryRequestsSchemaAndAcceptsStringArrays(t *testing.T) {
	keep := 0
	compressor, err := compression.New(protocol.Config{KeepRecentRounds: &keep}, func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		format := request.OutputFormat
		if format == nil || format.Type != aiprot.OutputJSONSchema || !format.Strict || format.Name != "conversation_summary" {
			t.Fatalf("missing strict summary schema: %+v", format)
		}
		var schema struct {
			Properties           map[string]struct{ Type string }
			Required             []string
			AdditionalProperties bool
		}
		if err := json.Unmarshal(format.Schema, &schema); err != nil || schema.AdditionalProperties || len(schema.Required) != 6 {
			t.Fatalf("invalid summary schema: %s, %v", format.Schema, err)
		}
		for _, name := range []string{"user_goal", "decisions", "key_facts", "open_items", "agreements"} {
			if schema.Properties[name].Type != "string" {
				t.Errorf("%s is not a string in the schema", name)
			}
		}
		if schema.Properties["keep_recent_rounds"].Type != "integer" {
			t.Fatal("keep_recent_rounds is not an integer")
		}
		return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, `{"user_goal":"goal","decisions":["first decision","second decision"],"key_facts":[],"open_items":["continue"],"agreements":"","keep_recent_rounds":0}`)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	report, err := compressor.Compact(t.Context(), protocol.Request{
		Model: "test", ForceSummary: true, Messages: []aiprot.Message{aiprot.TextMessage(aiprot.RoleUser, "older request")},
	})
	if err != nil || report.SummarizedRounds != 1 || !strings.Contains(report.Messages[0].Text(), "first decision\nsecond decision") || !strings.Contains(report.Messages[0].Text(), "Open items: continue") {
		t.Fatalf("array summary was not retained: %+v, %v", report, err)
	}
}

func TestSummarySchemaFallbackOnUnsupportedFormat(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		message  string
		fallback bool
	}{
		{name: "unsupported schema", message: "response_format json_schema is not supported", fallback: true},
		{name: "unrelated invalid request", message: "input exceeds context window"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			keep, calls := 0, 0
			failure := &aiprot.Error{Code: aiprot.ErrorUpstream, Message: scenario.message, CallInfo: aiprot.CallInfo{StatusCode: 400}}
			compressor, err := compression.New(protocol.Config{KeepRecentRounds: &keep}, func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				calls++
				if calls == 1 {
					if request.OutputFormat == nil {
						t.Fatal("initial request lacked schema")
					}
					return aiprot.ModelResponse{}, failure
				}
				if request.OutputFormat != nil || !strings.Contains(request.Messages[1].Text(), "older request") {
					t.Fatal("fallback did not retry the same transcript without schema")
				}
				return summaryResponse(0), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			report, err := compressor.Compact(t.Context(), protocol.Request{
				Model: "test", ForceSummary: true, Messages: []aiprot.Message{aiprot.TextMessage(aiprot.RoleUser, "older request")},
			})
			if scenario.fallback {
				if err != nil || calls != 2 || report.SummarizedRounds != 1 {
					t.Fatalf("fallback failed: %+v, calls=%d, err=%v", report, calls, err)
				}
			} else if !errors.Is(err, failure) || calls != 1 {
				t.Fatalf("unrelated error retried: calls=%d, err=%v", calls, err)
			}
		})
	}
}

func TestForcedSummaryFoldsInAnEarlierSummary(t *testing.T) {
	keep := 0
	calls := 0
	compressor, err := compression.New(protocol.Config{KeepRecentRounds: &keep}, func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		calls++
		prompt := request.Messages[1].Text()
		if calls == 2 && (!strings.Contains(prompt, "Finish the migration") || !strings.Contains(prompt, "new decision")) {
			t.Fatal("the next summary lacked the old summary or the new messages")
		}
		return summaryResponse(0), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	request := protocol.Request{
		Model: "test", ForceSummary: true, Messages: []aiprot.Message{aiprot.TextMessage(aiprot.RoleUser, "old goal")},
	}
	first, err := compressor.Compact(ctx, request)
	if err != nil || len(first.Messages) != 1 {
		t.Fatalf("first compaction: %+v %v", first, err)
	}
	request.Messages = append(first.Messages, aiprot.TextMessage(aiprot.RoleUser, "new decision"))
	second, err := compressor.Compact(ctx, request)
	if err != nil || calls != 2 || len(second.Messages) != 1 || !strings.HasPrefix(second.Messages[0].Text(), protocol.SummaryMarker) {
		t.Fatalf("expected one replacement summary: %+v %v", second, err)
	}
}
