package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentprot "github.com/SmilingXinyi/agent-engine/agent/protocol"
	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	toolsprot "github.com/SmilingXinyi/agent-engine/ai-tools/protocol"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
	mcpprot "github.com/SmilingXinyi/agent-engine/mcp-runtime/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type fakeProvider func(context.Context, aiprot.ModelRequest) (aiprot.ModelResponse, error)

func (fakeProvider) Name() string { return "workspace-test" }
func (provider fakeProvider) Generate(ctx context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
	return provider(ctx, request)
}

func answer(text string) aiprot.ModelResponse {
	return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, text), Complete: true}
}
func calls(calls ...aiprot.ToolCall) aiprot.ModelResponse {
	message := aiprot.Message{Role: aiprot.RoleAssistant}
	for _, call := range calls {
		message.Parts = append(message.Parts, aiprot.ContentPart{Type: aiprot.ContentToolCall, ToolCall: &call})
	}
	return aiprot.ModelResponse{Message: message, Complete: true}
}
func writeJSON(t *testing.T, path string, value any) {
	t.Helper()
	content, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, content)
}
func writeFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
}
func newProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	// TempDir can live under /var on macOS; use the same canonical path as Open.
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := Init(root); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(root, ".agents/workspace.yaml"), protocol.Config{Model: "test-model"})
	// Most tests need no executable dependency.
	writeFile(t, filepath.Join(root, ".agents/tools.yaml"), []byte("{\"builtinTools\":{}}"))
	return root
}
func openTest(t *testing.T, root string, options protocol.OpenOptions) *Workspace {
	t.Helper()
	if options.Provider == nil {
		options.Provider = fakeProvider(func(context.Context, aiprot.ModelRequest) (aiprot.ModelResponse, error) { return answer("done"), nil })
	}
	instance, err := Open(t.Context(), root, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := instance.Close(); err != nil {
			t.Error(err)
		}
	})
	return instance
}
func events(t *testing.T, root string) []protocol.Event {
	t.Helper()
	return journalEvents(t, root, "history.ndjson")
}
func journalEvents(t *testing.T, root, name string) []protocol.Event {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(root, ".agents/state", name))
	if err != nil {
		t.Fatal(err)
	}
	var result []protocol.Event
	for _, line := range bytes.Split(bytes.TrimSuffix(content, []byte("\n")), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var event protocol.Event
		if err := protocol.DecodeJSON(line, &event); err != nil {
			t.Fatal(err)
		}
		if event.Sequence != uint64(len(result)+1) {
			t.Fatalf("sequence: %d", event.Sequence)
		}
		result = append(result, event)
	}
	return result
}

func TestWorkspaceCompactsModelContextAndKeepsFullJournal(t *testing.T) {
	root := newProject(t)
	keep := 1
	writeJSON(t, filepath.Join(root, ".agents/workspace.yaml"), protocol.Config{
		Model: "test-model", MaxHistoryRounds: 2,
		Compression: &compressionprot.Config{KeepRecentRounds: &keep, MaxRecentRounds: 1, ToolResultTokens: 48},
	})
	writeFile(t, filepath.Join(root, ".agents/tools.yaml"), []byte(`{"builtinTools":{"read_file":{}}}`))
	payload := strings.Repeat("payload-0123456789\n", 250)
	writeFile(t, filepath.Join(root, "fixture.txt"), []byte(payload))

	summaryCalls, modelCalls := 0, 0
	workspace := openTest(t, root, protocol.OpenOptions{Provider: fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		if request.Metadata[compressionprot.MetadataPurpose] == compressionprot.PurposeSummary {
			summaryCalls++
			prompt := request.Messages[1].Text()
			if len(request.Tools) != 0 || !strings.Contains(prompt, "first goal") || !strings.Contains(prompt, "second goal") {
				t.Fatalf("summary was not generated from the old turns: %+v", request)
			}
			response := answer(`{"user_goal":"first and second goal","decisions":"keep source","key_facts":"fixture.txt","open_items":"read fixture","agreements":"preserve file","keep_recent_rounds":1}`)
			response.Usage.TotalTokens = 11
			return response, nil
		}
		modelCalls++
		if modelCalls <= 2 {
			return answer("recorded"), nil
		}
		if len(request.Messages) < 3 || !strings.HasPrefix(request.Messages[1].Text(), compressionprot.SummaryMarker) || request.Messages[2].Text() != "current goal" {
			t.Fatalf("model received the wrong context: %+v", request.Messages)
		}
		if modelCalls == 3 {
			return calls(aiprot.ToolCall{ID: "read-fixture", Name: "read_file", Arguments: json.RawMessage(`{"path":"fixture.txt"}`)}), nil
		}
		result := request.Messages[len(request.Messages)-1].Parts[0].ToolResult
		if result == nil || result.ToolCallID != "read-fixture" || !strings.Contains(result.Text(), payload) {
			t.Fatalf("model received the wrong tool result: %+v", result)
		}
		return answer("finished"), nil
	})})
	for _, prompt := range []string{"first goal", "second goal"} {
		if _, err := workspace.Execute(t.Context(), prompt); err != nil {
			t.Fatal(err)
		}
	}
	result, err := workspace.Execute(t.Context(), "current goal")
	if err != nil {
		t.Fatal(err)
	}
	original := result.Messages[len(result.Messages)-2].ToolResults()[0]
	if summaryCalls != 1 || modelCalls != 4 || len(result.Steps) != 2 || result.Usage.TotalTokens != 11 ||
		!strings.Contains(original.Text(), payload) {
		t.Fatalf("run did not keep a separate compacted context: summary calls=%d model calls=%d result=%+v", summaryCalls, modelCalls, result)
	}
	if err := workspace.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTest(t, root, protocol.OpenOptions{})
	history := reopened.History()
	if len(history) != 8 || history[0].Text() != "first goal" || history[2].Text() != "second goal" ||
		len(history[6].ToolResults()[0].Text()) < len(payload) || history[7].Text() != "finished" {
		t.Fatalf("journal did not preserve the original messages: %+v", history)
	}
}

func TestWorkspaceConfirmsOversizedSkillSummaryAndReusesItAfterReopen(t *testing.T) {
	root := newProject(t)
	writeJSON(t, filepath.Join(root, ".agents/workspace.yaml"), protocol.Config{
		Model: "test-model", Compression: &compressionprot.Config{ContextWindow: 2048, ToolResultTokens: 96},
	})
	body := "Keep the release identifier verbatim.\n" + strings.Repeat("Repeated instruction details.\n", 420)
	skillDir := filepath.Join(root, ".agents/skills/release")
	if err := os.MkdirAll(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: release\ndescription: Release instructions\n---\n"+body))

	questions, summaryCalls, modelCalls := 0, 0, 0
	const summary = "Keep the release identifier verbatim."
	provider := fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		if request.Metadata[compressionprot.MetadataPurpose] == compressionprot.PurposeToolResultSummary {
			summaryCalls++
			if questions != 1 || !strings.Contains(request.Messages[1].Text(), summary) {
				t.Fatalf("summary ran before approval or received the wrong data: %+v", request)
			}
			response := answer(summary)
			response.Usage.TotalTokens = 20
			return response, nil
		}
		modelCalls++
		if modelCalls == 1 {
			return calls(aiprot.ToolCall{ID: "load-release", Name: "get_skill", Arguments: json.RawMessage(`{"name":"release"}`)}), nil
		}
		for _, message := range request.Messages {
			for _, result := range message.ToolResults() {
				if result.ToolCallID == "load-release" && result.Text() == compressionprot.ToolResultSummaryMarker+"\n"+summary {
					return answer("finished"), nil
				}
			}
		}
		t.Fatal("model request did not use the approved tool-result summary")
		return aiprot.ModelResponse{}, nil
	})
	instance := openTest(t, root, protocol.OpenOptions{
		Provider: provider,
		AskUser: func(_ context.Context, question toolsprot.UserQuestion) (string, error) {
			questions++
			if !strings.Contains(question.Question, "get_skill") || !strings.Contains(question.Question, "one extra model call") ||
				!strings.Contains(question.Question, "excerpt") || summaryCalls != 0 || !reflect.DeepEqual(question.Choices, []string{"Yes", "No", "Withdraw this turn"}) {
				t.Fatalf("unexpected question: %+v", question)
			}
			return "Yes", nil
		},
	})
	result, err := instance.Execute(t.Context(), "use the release skill")
	if err != nil || questions != 1 || summaryCalls != 1 || modelCalls != 2 || result.Usage.TotalTokens != 20 {
		t.Fatalf("run failed: questions=%d summaries=%d model calls=%d usage=%+v error=%v", questions, summaryCalls, modelCalls, result.Usage, err)
	}
	records := journalEvents(t, root, "compression.ndjson")
	if len(records) != 1 || records[0].RunID != result.RunID || records[0].Data.ToolCallID != "load-release" {
		t.Fatalf("unexpected compression log: %+v", records)
	}
	metrics := records[0].Data.ModelUsage
	if metrics == nil || metrics.Purpose != compressionprot.PurposeToolResultSummary || metrics.RequestID == "" ||
		metrics.Usage == nil || metrics.Usage.TotalTokens != 20 || metrics.MaxOutputTokens == nil || *metrics.MaxOutputTokens != 96 {
		t.Fatalf("unexpected tool compression metrics: %+v", metrics)
	}
	for _, event := range events(t, root) {
		if event.Type == protocol.ModelUsage {
			t.Fatalf("compression duplicated in history: %+v", event)
		}
	}
	history := instance.History()
	if len(history) != 4 || !strings.Contains(history[2].ToolResults()[0].Text(), body) {
		t.Fatalf("original result or conversation history was changed")
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTest(t, root, protocol.OpenOptions{Provider: provider})
	if _, err := reopened.Execute(t.Context(), "continue the release"); err != nil || summaryCalls != 1 || modelCalls != 3 {
		t.Fatalf("reopen did not reuse the approved summary: summaries=%d model calls=%d error=%v", summaryCalls, modelCalls, err)
	}
}

func TestToolCompressionWithdrawalDiscardsOnlyTheCurrentTurn(t *testing.T) {
	for _, choice := range []string{"Withdraw this turn", "No"} {
		t.Run(choice, func(t *testing.T) {
			root := newProject(t)
			keep := 6
			writeJSON(t, filepath.Join(root, ".agents/workspace.yaml"), protocol.Config{
				Model: "test", Compression: &compressionprot.Config{ContextWindow: 2048, KeepRecentRounds: &keep},
			})
			writeFile(t, filepath.Join(root, ".agents/tools.yaml"), []byte(`{"builtinTools":{"read_file":{},"write_file":{}}}`))
			writeFile(t, filepath.Join(root, "large"), []byte(strings.Repeat("oversized output ", 1000)))
			steering := new(loopprot.Steering)
			questions, requests := 0, 0
			instance := openTest(t, root, protocol.OpenOptions{
				Approval: protocol.ApprovalAll,
				AskUser: func(_ context.Context, question toolsprot.UserQuestion) (string, error) {
					questions++
					return choice, nil
				},
				Hooks: loopprot.Hooks{OnToolEnd: func(_ context.Context, info loopprot.ToolEndInfo) error {
					if info.Call.ID == "write" {
						return steering.Submit("also read the large file")
					}
					return nil
				}},
				Provider: fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
					requests++
					switch requests {
					case 1:
						return answer("earlier reply"), nil
					case 2:
						return calls(aiprot.ToolCall{ID: "write", Name: "write_file", Arguments: json.RawMessage(`{"path":"note","content":"saved"}`)}), nil
					case 3:
						if request.Messages[len(request.Messages)-1].Text() != "also read the large file" {
							t.Fatal("steering was not delivered")
						}
						return calls(aiprot.ToolCall{ID: "read", Name: "read_file", Arguments: json.RawMessage(`{"path":"large"}`)}), nil
					default:
						t.Fatal("unexpected model call after the compression decision")
						return aiprot.ModelResponse{}, nil
					}
				}),
			})
			if _, err := instance.Execute(t.Context(), "earlier prompt"); err != nil {
				t.Fatal(err)
			}
			before := instance.History()
			result, err := instance.ExecuteTurn(t.Context(), "write a note", protocol.TurnOptions{Mode: protocol.LoopDual, Steering: steering})
			if questions != 1 || requests != 3 || len(journalEvents(t, root, "compression.ndjson")) != 0 {
				t.Fatalf("questions=%d requests=%d err=%v", questions, requests, err)
			}
			if content, readErr := os.ReadFile(filepath.Join(root, "note")); readErr != nil || string(content) != "saved" {
				t.Fatal("completed write was lost")
			}
			if choice == "No" {
				if err == nil || result.StopReason != loopprot.StopError || len(instance.History()) != 8 {
					t.Fatalf("decline did not retain the turn: %v, %v", result.StopReason, err)
				}
				return
			}
			if err != nil || result.StopReason != loopprot.StopWithdrawn || !reflect.DeepEqual(instance.History(), before) ||
				len(result.ContextMessages) != len(before)+1 || !reflect.DeepEqual(result.ContextMessages[1:], before) {
				t.Fatalf("withdrawal did not restore prior context: %v, %v", result.StopReason, err)
			}
			records := events(t, root)
			end := records[len(records)-1]
			if end.Type != protocol.RunEnded || end.RunID != result.RunID || end.Data.StopReason != loopprot.StopWithdrawn ||
				end.Data.Error != "" || records[len(records)-2].Type != protocol.ToolResult {
				t.Fatalf("withdrawal not committed: %+v", end)
			}
			if err := instance.Close(); err != nil {
				t.Fatal(err)
			}
			reopened := openTest(t, root, protocol.OpenOptions{Provider: fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				if len(request.Messages) != 4 || !reflect.DeepEqual(request.Messages[1:3], before) || request.Messages[3].Text() != "continue" {
					t.Fatal("next request included withdrawn content")
				}
				return answer("continued"), nil
			})})
			if !reflect.DeepEqual(reopened.History(), before) {
				t.Fatal("replay restored the withdrawn turn")
			}
			if _, err := reopened.Execute(t.Context(), "continue"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPromptFileSnapshotAndOrder(t *testing.T) {
	root := newProject(t)
	promptPath := filepath.Join(root, ".agents/prompt.md")
	original := "# Custom instructions\n\n  保留原文和缩进。\n"
	replacement := "# Updated instructions\n"
	writeFile(t, promptPath, []byte(original))
	writeFile(t, filepath.Join(root, "AGENTS.md"), []byte("Project conventions"))
	skillDir := filepath.Join(root, ".agents/skills", "prompt-test")
	if err := os.Mkdir(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: prompt-test\ndescription: Skill listing marker\n---\nPrivate skill body"))
	expectedPrompt := original
	options := protocol.OpenOptions{Provider: fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		system := request.Messages[0].Text()
		promptIndex := strings.Index(system, expectedPrompt)
		projectIndex := strings.Index(system, "Project conventions")
		skillIndex := strings.Index(system, "Skill listing marker")
		if !strings.HasPrefix(system, "You are a local workspace assistant.") || promptIndex < 0 || projectIndex <= promptIndex || skillIndex <= projectIndex {
			t.Errorf("unexpected system context order or contents: %q", system)
		}
		if expectedPrompt == replacement && strings.Contains(system, original) {
			t.Error("reopened workspace retained old prompt")
		}
		return answer("done"), nil
	})}
	instance := openTest(t, root, options)
	writeFile(t, promptPath, []byte(replacement))
	for range 2 {
		if _, err := instance.Execute(t.Context(), "hello"); err != nil {
			t.Fatal(err)
		}
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	expectedPrompt = replacement
	reopened := openTest(t, root, options)
	if _, err := reopened.Execute(t.Context(), "hello again"); err != nil {
		t.Fatal(err)
	}
}

func TestOptionalPromptFileAndReadFailure(t *testing.T) {
	for _, scenario := range []string{"missing", "empty", "unreadable"} {
		t.Run(scenario, func(t *testing.T) {
			root := newProject(t)
			promptPath := filepath.Join(root, ".agents/prompt.md")
			if scenario != "empty" {
				if err := os.Remove(promptPath); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "unreadable" {
				// A directory produces a read error even when tests run as root.
				if err := os.Mkdir(promptPath, 0700); err != nil {
					t.Fatal(err)
				}
				instance, err := Open(t.Context(), root, protocol.OpenOptions{Provider: fakeProvider(nil)})
				if err == nil {
					instance.Close()
					t.Fatal("accepted unreadable prompt")
				}
				if !strings.Contains(err.Error(), "read workspace prompt") {
					t.Fatal(err)
				}
				return
			}
			instance := openTest(t, root, protocol.OpenOptions{Provider: fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				system := request.Messages[0].Text()
				if !strings.HasPrefix(system, "You are a local workspace assistant.") || !strings.HasSuffix(system, "Verify tool outcomes before reporting success.") {
					t.Errorf("unexpected default system context: %q", system)
				}
				return answer("done"), nil
			})})
			if _, err := instance.Execute(t.Context(), "hello"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestIndependentWorkspacesAndReopen(t *testing.T) {
	first, second := newProject(t), newProject(t)
	for index, root := range []string{first, second} {
		label := []string{"first", "second"}[index]
		writeFile(t, filepath.Join(root, "AGENTS.md"), []byte(label+" project instructions"))
		if err := os.Mkdir(filepath.Join(root, ".agents/skills", label), 0700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(root, ".agents/skills", label, "SKILL.md"), []byte("---\nname: "+label+"\ndescription: "+label+" skill\n---\nprivate skill body"))
		instance := openTest(t, root, protocol.OpenOptions{Provider: fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
			system := request.Messages[0].Text()
			if !strings.Contains(system, label+" project instructions") || !strings.Contains(system, label+" skill") || strings.Contains(system, "private skill body") {
				t.Errorf("system=%s", system)
			}
			if request.Model != "test-model" {
				t.Errorf("model=%s", request.Model)
			}
			if len(request.Messages) != 2 {
				t.Errorf("messages=%+v", request.Messages)
			}
			return answer(label), nil
		})})
		if _, err := instance.Execute(t.Context(), "hello "+label); err != nil {
			t.Fatal(err)
		}
		if err := instance.Close(); err != nil {
			t.Fatal(err)
		}
	}
	reopened := openTest(t, first, protocol.OpenOptions{Provider: fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		systems := 0
		for _, message := range request.Messages {
			if message.Role == aiprot.RoleSystem {
				systems++
			}
			if strings.Contains(message.Text(), "second") {
				t.Error("workspace leaked")
			}
		}
		if systems != 1 || len(request.Messages) != 4 {
			t.Errorf("systems=%d messages=%+v", systems, request.Messages)
		}
		return answer("continued"), nil
	})})
	snapshot := reopened.History()
	if len(snapshot) != 2 {
		t.Fatal(snapshot)
	}
	snapshot[0].Parts[0].Text = "mutated"
	if _, err := reopened.Execute(t.Context(), "continue"); err != nil {
		t.Fatal(err)
	}
	if reopened.History()[0].Text() != "hello first" {
		t.Fatal("history alias")
	}
	beforeReset := len(events(t, first))
	if err := reopened.Reset(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(reopened.History()) != 0 || len(events(t, first)) != beforeReset+1 {
		t.Fatal("reset did not append an event")
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	if len(openTest(t, first, protocol.OpenOptions{}).History()) != 0 {
		t.Fatal("reset was not replayed")
	}
}

func TestFileToolApprovalAndExclusion(t *testing.T) {
	for _, mode := range []string{"approve", "deny", "disabled", "read", "all-read", "all", "auto"} {
		t.Run(mode, func(t *testing.T) {
			root := newProject(t)
			writeFile(t, filepath.Join(root, "note"), []byte("original"))
			tool, arguments := "write_file", json.RawMessage("{\"path\":\"note\",\"content\":\"changed\"}")
			if strings.Contains(mode, "read") {
				tool, arguments = "read_file", json.RawMessage("{\"path\":\"note\"}")
			}
			writeJSON(t, filepath.Join(root, ".agents/tools.yaml"), map[string]any{"builtinTools": map[string]any{tool: map[string]bool{"disabled": mode == "disabled"}}})
			approvals, requests := 0, 0
			options := protocol.OpenOptions{ConfirmTool: func(context.Context, loopprot.ToolConfirmationInfo) (loopprot.ToolConfirmationDecision, error) {
				approvals++
				return loopprot.ToolConfirmationDecision{Approved: mode != "deny"}, nil
			}}
			if mode == "auto" {
				options.Approval = protocol.ApprovalAuto
				arguments = json.RawMessage(`{"path":"note","content":"changed","risk_level":"medium"}`)
			}
			if strings.HasPrefix(mode, "all") {
				options.Approval = protocol.ApprovalAll
			}
			options.Provider = fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				requests++
				if requests == 1 {
					if (len(request.Tools) == 0) != (mode == "disabled") {
						t.Error("disabled definition exposed")
					}
					return calls(aiprot.ToolCall{ID: "call", Name: tool, Arguments: arguments}), nil
				}
				result := request.Messages[len(request.Messages)-1].ToolResults()[0]
				if result.IsError != (mode == "deny" || mode == "disabled") {
					t.Errorf("result=%+v", result)
				}
				if mode == "read" && result.Text() != "original" {
					t.Error(result.Text())
				}
				return answer("done"), nil
			})
			instance := openTest(t, root, options)
			if _, err := instance.Execute(t.Context(), "use tool"); err != nil {
				t.Fatal(err)
			}
			wantApprovals := 1
			if mode == "disabled" || mode == "read" || mode == "auto" || strings.HasPrefix(mode, "all") {
				wantApprovals = 0
			}
			if approvals != wantApprovals {
				t.Errorf("approvals=%d", approvals)
			}
			content, err := os.ReadFile(filepath.Join(root, "note"))
			if err != nil {
				t.Fatal(err)
			}
			changed := mode == "approve" || mode == "auto" || mode == "all"
			if (string(content) == "changed") != changed {
				t.Fatalf("disk=%s", content)
			}
			starts := 0
			for _, event := range events(t, root) {
				if event.Type == protocol.ToolStarted {
					starts++
				}
			}
			if (starts == 1) != (mode != "disabled" && mode != "deny") {
				t.Errorf("tool starts=%d", starts)
			}
		})
	}
}

func TestStoppedBatchIsCompletedWithoutReplay(t *testing.T) {
	for _, mode := range []string{"max-steps", "cancel", "confirmation-error", "hook-error", "model-error", "malformed-model"} {
		t.Run(mode, func(t *testing.T) {
			root := newProject(t)
			writeFile(t, filepath.Join(root, ".agents/tools.yaml"), []byte("{\"builtinTools\":{\"write_file\":{}}}"))
			config := protocol.Config{Model: "test"}
			if mode == "max-steps" {
				config.MaxSteps = 1
			}
			writeJSON(t, filepath.Join(root, ".agents/workspace.yaml"), config)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			options := protocol.OpenOptions{Provider: fakeProvider(func(context.Context, aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				if mode == "model-error" {
					return aiprot.ModelResponse{}, errors.New("provider failed")
				}
				id := "first"
				if mode == "malformed-model" {
					id = ""
				}
				return calls(
					aiprot.ToolCall{ID: id, Name: "write_file", Arguments: json.RawMessage("{\"path\":\"first\",\"content\":\"yes\"}")},
					aiprot.ToolCall{ID: "second", Name: "write_file", Arguments: json.RawMessage("{\"path\":\"second\",\"content\":\"no\"}")},
				), nil
			}), ConfirmTool: func(context.Context, loopprot.ToolConfirmationInfo) (loopprot.ToolConfirmationDecision, error) {
				if mode == "confirmation-error" {
					return loopprot.ToolConfirmationDecision{}, errors.New("input closed")
				}
				return loopprot.ToolConfirmationDecision{Approved: true}, nil
			}, Hooks: loopprot.Hooks{OnToolEnd: func(_ context.Context, info loopprot.ToolEndInfo) error {
				if info.Call.ID == "first" {
					if mode == "cancel" {
						cancel()
					}
					if mode == "hook-error" {
						return errors.New("observer failed")
					}
				}
				return nil
			}}}
			instance := openTest(t, root, options)
			result, err := instance.Execute(ctx, "write")
			if mode == "max-steps" {
				if err != nil || result.StopReason != loopprot.StopMaxSteps {
					t.Fatalf("result=%+v err=%v", result, err)
				}
			} else if err == nil {
				t.Fatal("expected execution failure")
			}
			if err := (agentprot.Request{Model: "test", History: instance.History()}).Validate(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, "second")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("second call executed")
			}
			if err := instance.Close(); err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int32
			reopened := openTest(t, root, protocol.OpenOptions{Provider: fakeProvider(func(context.Context, aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				requests.Add(1)
				return answer("continued"), nil
			})})
			if requests.Load() != 0 {
				t.Fatal("open resumed model calls")
			}
			if _, err := reopened.Execute(t.Context(), "continue"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCancellationCloseAndConcurrentOperations(t *testing.T) {
	root := newProject(t)
	started := make(chan struct{})
	instance := openTest(t, root, protocol.OpenOptions{Provider: fakeProvider(func(ctx context.Context, _ aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		close(started)
		<-ctx.Done()
		return aiprot.ModelResponse{}, ctx.Err()
	})})
	finished := make(chan error, 1)
	go func() { _, err := instance.Execute(t.Context(), "wait"); finished <- err }()
	<-started
	if _, err := instance.Execute(t.Context(), "concurrent"); err == nil {
		t.Fatal("concurrent execution accepted")
	}
	if err := instance.Reset(t.Context()); err == nil {
		t.Fatal("concurrent reset accepted")
	}
	_ = instance.History()
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := instance.Execute(t.Context(), "closed"); err == nil {
		t.Fatal("closed workspace accepted")
	}
	_ = openTest(t, root, protocol.OpenOptions{})
}

func TestPersistenceFailureStopsInstanceBeforeTool(t *testing.T) {
	root := newProject(t)
	writeFile(t, filepath.Join(root, ".agents/tools.yaml"), []byte("{\"builtinTools\":{\"write_file\":{}}}"))
	var instance *Workspace
	requests := 0
	instance = openTest(t, root, protocol.OpenOptions{Approval: protocol.ApprovalAll, Provider: fakeProvider(func(context.Context, aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		requests++
		// Simulate a filesystem failure at model-response persistence.
		if err := instance.history.file.Close(); err != nil {
			t.Fatal(err)
		}
		return calls(aiprot.ToolCall{ID: "write", Name: "write_file", Arguments: json.RawMessage("{\"path\":\"forbidden\",\"content\":\"no\"}")}), nil
	})})
	if _, err := instance.Execute(t.Context(), "write"); err == nil || !strings.Contains(err.Error(), "persistence failed") {
		t.Fatal(err)
	}
	if _, err := instance.Execute(t.Context(), "again"); err == nil {
		t.Fatal("poisoned workspace executed")
	}
	if requests != 1 {
		t.Fatal(requests)
	}
	if _, err := os.Stat(filepath.Join(root, "forbidden")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("tool ran after failed persistence")
	}
	// Restore a valid descriptor solely so normal cleanup can release resources.
	file, err := os.OpenFile(filepath.Join(root, ".agents/state/history.ndjson"), os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	instance.history.file = file
}

func TestFailedResultPersistenceRecoversAsUnknown(t *testing.T) {
	root := newProject(t)
	writeFile(t, filepath.Join(root, ".agents/tools.yaml"), []byte("{\"builtinTools\":{\"write_file\":{}}}"))
	instance := openTest(t, root, protocol.OpenOptions{Approval: protocol.ApprovalAll, Provider: fakeProvider(func(context.Context, aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		return calls(
			aiprot.ToolCall{ID: "first", Name: "write_file", Arguments: json.RawMessage("{\"path\":\"first\",\"content\":\"effect\"}")},
			aiprot.ToolCall{ID: "second", Name: "write_file", Arguments: json.RawMessage("{\"path\":\"second\",\"content\":\"forbidden\"}")},
		), nil
	})})
	realWrite := instance.tools[0].Execute
	instance.tools[0].Execute = func(ctx context.Context, arguments json.RawMessage) (aiprot.ToolResult, error) {
		result, err := realWrite(ctx, arguments)
		if closeErr := instance.history.file.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		return result, err
	}
	if _, err := instance.Execute(t.Context(), "write"); err == nil {
		t.Fatal("result persistence failure ignored")
	}
	if _, err := os.Stat(filepath.Join(root, "second")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("continued after persistence failure")
	}
	file, err := os.OpenFile(filepath.Join(root, ".agents/state/history.ndjson"), os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	instance.history.file = file
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTest(t, root, protocol.OpenOptions{})
	results := reopened.History()
	if len(results) != 4 || !strings.Contains(results[2].ToolResults()[0].Text(), "unknown") || !strings.Contains(results[3].ToolResults()[0].Text(), "not executed") {
		t.Fatalf("recovery=%+v", results)
	}
	content, err := os.ReadFile(filepath.Join(root, "first"))
	if err != nil || string(content) != "effect" {
		t.Fatalf("effect=%s err=%v", content, err)
	}
}

func TestWorkspaceDefaultTurnInheritsCallerDeadline(t *testing.T) {
	var deadline time.Time
	var hasDeadline bool
	instance := openTest(t, newProject(t), protocol.OpenOptions{Provider: fakeProvider(func(ctx context.Context, _ aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		deadline, hasDeadline = ctx.Deadline()
		return answer("done"), nil
	})})
	parent := context.WithoutCancel(t.Context())
	if _, err := instance.Execute(parent, "use the workspace defaults"); err != nil {
		t.Fatal(err)
	}
	if hasDeadline {
		t.Fatalf("unexpected default deadline: %s", deadline)
	}

	want := time.Now().Add(time.Minute)
	bounded, cancel := context.WithDeadline(parent, want)
	defer cancel()
	if _, err := instance.Execute(bounded, "respect the caller deadline"); err != nil {
		t.Fatal(err)
	}
	if !hasDeadline || !deadline.Equal(want) {
		t.Fatalf("deadline = %s, present = %t, want %s", deadline, hasDeadline, want)
	}
}

func TestWorkspaceTurnTimeout(t *testing.T) {
	root := newProject(t)
	writeJSON(t, filepath.Join(root, ".agents/workspace.yaml"), protocol.Config{Model: "test", TurnTimeoutSeconds: 1})
	instance := openTest(t, root, protocol.OpenOptions{Provider: fakeProvider(func(ctx context.Context, _ aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		<-ctx.Done()
		return aiprot.ModelResponse{}, ctx.Err()
	})})
	if _, err := instance.Execute(t.Context(), "wait"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := (agentprot.Request{Model: "test", History: instance.History()}).Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestConfigBoundariesAndInitPreservesFiles(t *testing.T) {
	root := newProject(t)
	promptPath := filepath.Join(root, ".agents/prompt.md")
	prompt, err := os.ReadFile(promptPath)
	if err != nil || len(prompt) != 0 {
		t.Fatalf("initial prompt=%q, err=%v", prompt, err)
	}
	writeFile(t, promptPath, []byte("# Custom prompt\n"))
	configPath := filepath.Join(root, ".agents/workspace.yaml")
	before, _ := os.ReadFile(configPath)
	if err := Init(root); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(configPath)
	if !bytes.Equal(before, after) {
		t.Fatal("init overwrote configuration")
	}
	prompt, err = os.ReadFile(promptPath)
	if err != nil || string(prompt) != "# Custom prompt\n" {
		t.Fatalf("init overwrote prompt: %q, err=%v", prompt, err)
	}
	for _, config := range []string{
		"{\"builtinTools\":{\"read_file\":{}},\"filesystem\":{\"root\":\"..\"}}",
		"{\"builtinTools\":{\"shell\":{}},\"shell\":{\"dir\":\"..\"}}",
		"{\"builtinTools\":{\"typo\":{}}}",
	} {
		writeFile(t, filepath.Join(root, ".agents/tools.yaml"), []byte(config))
		if _, err := Open(t.Context(), root, protocol.OpenOptions{Provider: fakeProvider(nil)}); err == nil {
			t.Fatal("invalid configuration accepted")
		}
	}
	writeFile(t, filepath.Join(root, ".agents/tools.yaml"), []byte("{\"builtinTools\":{\"shell\":{\"disabled\":true}},\"shell\":{\"dir\":\"/does-not-exist\"}}"))
	if err := os.Remove(filepath.Join(root, ".agents", mcpConfigName)); err != nil {
		t.Fatal(err)
	}
	instance := openTest(t, root, protocol.OpenOptions{})
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, ".agents", mcpConfigName), []byte("{invalid"))
	if _, err := Open(t.Context(), root, protocol.OpenOptions{Provider: fakeProvider(nil)}); err == nil {
		t.Fatal("invalid MCP accepted")
	}
}

func TestMCPConfigUsesOnlyJSON(t *testing.T) {
	root := newProject(t)
	agents := filepath.Join(root, ".agents")
	jsonPath := filepath.Join(agents, mcpConfigName)
	if _, err := mcpprot.LoadConfig(jsonPath); err != nil {
		t.Fatalf("init must create valid MCP JSON: %v", err)
	}
	if err := os.Remove(jsonPath); err != nil {
		t.Fatal(err)
	}
	yaml := []byte("mcpServers:\n  sample: {disabled: true}\n")
	writeFile(t, filepath.Join(agents, "mcp.yaml"), yaml)
	_, config, _, err := loadResources(root, "", nil)
	if err != nil || len(config.Servers) != 0 {
		t.Fatalf("expected an empty MCP config when JSON is absent, got %+v, %v", config, err)
	}
	if err := Init(root); err != nil {
		t.Fatal(err)
	}
	if config, err := mcpprot.LoadConfig(jsonPath); err != nil || len(config.Servers) != 0 {
		t.Fatalf("expected init to create empty MCP JSON, got %+v, %v", config, err)
	}
	writeFile(t, jsonPath, []byte(`{"mcpServers":{"shared":{"command":"./bin/server","dir":".."}}}`))
	_, config, _, err = loadResources(root, "", nil)
	if err != nil || len(config.Servers) != 1 {
		t.Fatalf("JSON config = %+v, err = %v", config, err)
	}
	standalone, err := LoadMCPConfig(jsonPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, settings := range []mcpprot.Config{config, standalone} {
		server := settings.Servers["shared"]
		if server.Command != filepath.Join(root, "bin", "server") || server.Dir != filepath.Dir(root) {
			t.Fatalf("MCP paths = %+v", server)
		}
	}
	writeFile(t, jsonPath, yaml)
	if _, _, _, err := loadResources(root, "", nil); err == nil || !strings.Contains(err.Error(), mcpConfigName) {
		t.Fatalf("expected an error for YAML content in mcp.json, got %v", err)
	}
}

func TestInitWritesRuntimeDefaults(t *testing.T) {
	for _, name := range []string{"AGENT_MODEL", "AGENT_LLM_MODEL", "AGENT_LLM_BASE_URL"} {
		t.Setenv(name, "")
	}
	root := t.TempDir()
	if err := Init(root); err != nil {
		t.Fatal(err)
	}
	config, err := protocol.LoadConfig(filepath.Join(root, ".agents", workspaceConfigName))
	if err != nil {
		t.Fatal(err)
	}
	want := (protocol.Config{}).WithDefaults()
	want.Compression = nil
	want.APIType = ""
	want.ProviderOptions = map[string]any{}
	if !reflect.DeepEqual(config, want) {
		t.Fatalf("init config = %+v, compression = %+v, want %+v and %+v", config, config.Compression, want, want.Compression)
	}
	content, err := os.ReadFile(filepath.Join(root, ".agents", toolsConfigName))
	if err != nil {
		t.Fatal(err)
	}
	wantToolGroups := `builtinTools:
  # File operations
  read_file: {disabled: false}
  list_directory: {disabled: false}
  write_file: {disabled: false}
  apply_patch: {disabled: false}
  # Command execution
  shell: {disabled: false}
  # User interaction
  ask_user: {disabled: true}
filesystem:
`
	if !strings.Contains(string(content), wantToolGroups) {
		t.Fatalf("init tools must be grouped by capability:\n%s", content)
	}
	var tools toolsprot.Config
	if err := protocol.DecodeYAML(content, &tools); err != nil {
		t.Fatal(err)
	}
	if len(tools.BuiltinTools) != 6 || len(tools.EnabledNames()) != 5 || !tools.BuiltinTools[toolsprot.AskUser].Disabled ||
		tools.Filesystem.Root != "." || tools.Filesystem.MaxReadBytes != toolsprot.DefaultMaxReadBytes ||
		tools.Filesystem.MaxWriteBytes != toolsprot.DefaultMaxWriteBytes || tools.Filesystem.MaxPatchBytes != toolsprot.DefaultMaxPatchBytes ||
		tools.Filesystem.MaxEntries != toolsprot.DefaultMaxEntries || tools.Shell.Dir != "." || tools.Shell.Executable != "sh" ||
		tools.Shell.TimeoutSeconds != toolsprot.DefaultTimeoutSeconds || tools.Shell.MaxOutputBytes != toolsprot.DefaultMaxOutputBytes {
		t.Fatalf("init tools = %+v", tools)
	}
}

func TestDeepSeekModelPresetsApplyToWorkspaceRequests(t *testing.T) {
	for _, name := range []string{"AGENT_MODEL", "AGENT_LLM_MODEL", "AGENT_LLM_BASE_URL"} {
		t.Setenv(name, "")
	}
	for _, model := range []string{"deepseek-flash", "deepseek-v4-pro"} {
		t.Run(model, func(t *testing.T) {
			root := newProject(t)
			path := filepath.Join(root, ".agents", workspaceConfigName)
			writeFile(t, path, []byte("model: "+model+"\n"))
			instance := openTest(t, root, protocol.OpenOptions{Provider: fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				if request.Model != model || request.MaxOutputTokens != nil {
					t.Fatalf("unexpected request: model=%q output budget=%v", request.Model, request.MaxOutputTokens)
				}
				return answer("ok"), nil
			})})
			config := instance.config
			if config.BaseURL != "https://api.deepseek.com" || config.APIType != "chat_completions" ||
				config.Compression == nil || config.Compression.ContextWindow != 1000000 {
				t.Fatalf("preset was not applied: %+v / %+v", config, config.Compression)
			}
			if _, err := instance.Execute(t.Context(), "verify preset selection"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAgtcloudModelPreset(t *testing.T) {
	for _, name := range []string{"AGENT_MODEL", "AGENT_LLM_MODEL", "AGENT_LLM_BASE_URL"} {
		t.Setenv(name, "")
	}
	config, err := resolveModelConfig(protocol.Config{
		Model: "deepseek-flash", BaseURL: "https://agtcloud.cn/v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if config.BaseURL != "https://agtcloud.cn/v1" || config.APIType != "chat_completions" ||
		config.Compression == nil || config.Compression.ContextWindow != 1000000 {
		t.Fatalf("unexpected agtcloud preset: %+v", config)
	}
	services, err := loadModelServicePresets()
	if err != nil {
		t.Fatal(err)
	}
	models, err := turnModelPresets(config, services)
	if err != nil || len(models) != 1 || models["deepseek-flash"].ContextWindow != 1000000 {
		t.Fatalf("unexpected agtcloud models: %v, %v", models, err)
	}
	official, err := resolveModelConfig(protocol.Config{Model: "deepseek-flash"})
	if err != nil || official.BaseURL != "https://api.deepseek.com" {
		t.Fatalf("unexpected default service: %+v, %v", official, err)
	}
}

func TestModelPresetPreservesOverridesAndValidatesOutputBudget(t *testing.T) {
	t.Setenv("AGENT_LLM_MODEL", "deepseek-v4-pro")
	t.Setenv("AGENT_MODEL", "")
	t.Setenv("AGENT_LLM_BASE_URL", "https://api.deepseek.com/v1")
	root := newProject(t)
	path := filepath.Join(root, ".agents", workspaceConfigName)
	writeFile(t, path, []byte("compression: {contextWindow: 50000}\nmaxOutputTokens: 1200\n"))
	instance := openTest(t, root, protocol.OpenOptions{Provider: fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		if request.MaxOutputTokens == nil || *request.MaxOutputTokens != 1200 {
			t.Fatalf("explicit output budget was lost: %+v", request)
		}
		return answer("ok"), nil
	})})
	if instance.config.Compression.ContextWindow != 50000 || instance.config.BaseURL != "https://api.deepseek.com/v1" {
		t.Fatalf("configuration overrides were lost: %+v", instance.config)
	}
	if _, err := instance.Execute(t.Context(), "verify output cap"); err != nil {
		t.Fatal(err)
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, []byte("maxOutputTokens: 384001\n"))
	if _, err := Open(t.Context(), root, protocol.OpenOptions{}); err == nil || !strings.Contains(err.Error(), "at most 384000") {
		t.Fatalf("expected the preset maximum to reject an excessive output budget, got %v", err)
	}
	writeFile(t, path, []byte("baseURL: https://proxy.example/v1\nmaxOutputTokens: 384001\n"))
	proxy := openTest(t, root, protocol.OpenOptions{})
	if proxy.config.BaseURL != "https://proxy.example/v1" || proxy.config.Compression.ContextWindow != 32768 {
		t.Fatalf("official preset was applied to a different service: %+v", proxy.config)
	}
	if models := proxy.AvailableModels(); !reflect.DeepEqual(models, []string{"deepseek-v4-pro"}) {
		t.Fatalf("offered official models on a different service: %v", models)
	}
}

func TestInitWithOptionsSelectsOnlyForNewToolConfig(t *testing.T) {
	root := t.TempDir()
	selectionCalls := 0
	options := protocol.InitOptions{
		SelectBuiltinTools: func([]protocol.BuiltinToolGroup) (map[string]toolsprot.ToolConfig, error) {
			selectionCalls++
			return map[string]toolsprot.ToolConfig{toolsprot.Shell: {Disabled: true}}, nil
		},
	}
	if err := InitWithOptions(root, options); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".agents", toolsConfigName)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var config toolsprot.Config
	if err := protocol.DecodeYAML(content, &config); err != nil {
		t.Fatal(err)
	}
	want := []string{toolsprot.ApplyPatch, toolsprot.ListDirectory, toolsprot.ReadFile, toolsprot.WriteFile}
	if got := config.EnabledNames(); !reflect.DeepEqual(got, want) {
		t.Fatalf("enabled tools = %v, want %v", got, want)
	}
	custom := []byte("builtinTools: {}\n")
	writeFile(t, path, custom)
	if err := InitWithOptions(root, options); err != nil {
		t.Fatal(err)
	}
	if selectionCalls != 1 {
		t.Fatalf("tool selection ran %d times, want once", selectionCalls)
	}
	if content, err := os.ReadFile(path); err != nil || !bytes.Equal(content, custom) {
		t.Fatalf("existing tools config = %q, err = %v", content, err)
	}
}

func TestWorkspaceLockHelper(t *testing.T) {
	if os.Getenv("WORKSPACE_LOCK_HELPER") != "1" {
		return
	}
	file, err := acquireLock(os.Getenv("WORKSPACE_LOCK_PATH"))
	if err == nil {
		file.Close()
		os.Exit(2)
	}
	os.Exit(0)
}

func TestCrossProcessLock(t *testing.T) {
	root := newProject(t)
	instance := openTest(t, root, protocol.OpenOptions{})
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), executable, "-test.run=^TestWorkspaceLockHelper$")
	command.Env = append(os.Environ(), "WORKSPACE_LOCK_HELPER=1", "WORKSPACE_LOCK_PATH="+filepath.Join(root, ".agents/state/workspace.lock"))
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("lock was not exclusive: %s %v", output, err)
	}
	if _, err := Open(t.Context(), root, protocol.OpenOptions{Provider: fakeProvider(nil)}); err == nil {
		t.Fatal("duplicate open accepted")
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	_ = openTest(t, root, protocol.OpenOptions{})
}

func TestWorkspaceMCPProcess(t *testing.T) {
	if os.Getenv("WORKSPACE_MCP_HELPER") != "1" {
		return
	}
	marker := os.Getenv("WORKSPACE_MCP_MARKER")
	if err := os.WriteFile(marker+".started", []byte("started"), 0600); err != nil {
		os.Exit(2)
	}
	server := sdk.NewServer(&sdk.Implementation{Name: "workspace-test", Version: "1"}, nil)
	toolName := os.Getenv("WORKSPACE_MCP_TOOL")
	if toolName == "" {
		toolName = "touch"
	}
	server.AddTool(&sdk.Tool{Name: toolName, InputSchema: json.RawMessage("{\"type\":\"object\"}")}, func(_ context.Context, request *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		directory, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(marker+".called", []byte(directory), 0600); err != nil {
			return nil, err
		}
		content := []sdk.Content{&sdk.TextContent{Text: directory}}
		if toolName == "render" && string(request.Params.Arguments) != `{"text_only":true}` {
			content = append(content, &sdk.ImageContent{Data: []byte(testMCPImage), MIMEType: "image/png"})
		}
		return &sdk.CallToolResult{Content: content}, nil
	})
	err := server.Run(context.Background(), &sdk.StdioTransport{})
	_ = os.WriteFile(marker+".closed", []byte("closed"), 0600)
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func mcpServer(t *testing.T, marker, toolName string) mcpprot.ServerConfig {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return mcpprot.ServerConfig{Command: executable, Args: []string{"-test.run=^TestWorkspaceMCPProcess$"}, Env: map[string]string{
		"WORKSPACE_MCP_HELPER": "1", "WORKSPACE_MCP_MARKER": marker, "WORKSPACE_MCP_TOOL": toolName,
	}}
}

func TestMCPApprovalProvenanceDirectoryAndCleanup(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(map[bool]string{false: "deny", true: "allow"}[allow], func(t *testing.T) {
			root := newProject(t)
			marker := filepath.Join(root, "mcp")
			// MCP can produce a name equal to a built-in that is not enabled.
			// It must still require confirmation.
			writeJSON(t, filepath.Join(root, ".agents", mcpConfigName), mcpprot.Config{Servers: map[string]mcpprot.ServerConfig{"read": mcpServer(t, marker, "file")}})
			confirmations, requests := 0, 0
			instance := openTest(t, root, protocol.OpenOptions{ConfirmTool: func(context.Context, loopprot.ToolConfirmationInfo) (loopprot.ToolConfirmationDecision, error) {
				confirmations++
				return loopprot.ToolConfirmationDecision{Approved: allow}, nil
			}, Provider: fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				requests++
				if requests == 1 {
					return calls(aiprot.ToolCall{ID: "mcp", Name: "read_file", Arguments: json.RawMessage("{}")}), nil
				}
				if request.Messages[len(request.Messages)-1].ToolResults()[0].IsError == allow {
					t.Error("unexpected MCP result")
				}
				return answer("done"), nil
			})})
			if _, err := instance.Execute(t.Context(), "MCP"); err != nil {
				t.Fatal(err)
			}
			if confirmations != 1 {
				t.Fatal(confirmations)
			}
			content, err := os.ReadFile(marker + ".called")
			if allow && (err != nil || string(content) != root) {
				t.Fatalf("MCP dir=%s err=%v", content, err)
			}
			if !allow && !errors.Is(err, os.ErrNotExist) {
				t.Fatal("denied MCP executed")
			}
			if err := instance.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(marker + ".closed"); err != nil {
				t.Fatal("MCP resource not closed", err)
			}
		})
	}
	root := newProject(t)
	marker := filepath.Join(root, "startup")
	writeJSON(t, filepath.Join(root, ".agents", mcpConfigName), mcpprot.Config{Servers: map[string]mcpprot.ServerConfig{
		"a": mcpServer(t, marker, ""), "b": {Command: "/nonexistent/workspace-mcp"},
	}})
	if _, err := Open(t.Context(), root, protocol.OpenOptions{Provider: fakeProvider(nil)}); err == nil {
		t.Fatal("MCP startup failure accepted")
	}
	if _, err := os.Stat(marker + ".closed"); err != nil {
		t.Fatal("earlier MCP resource leaked", err)
	}
	writeFile(t, filepath.Join(root, ".agents", mcpConfigName), []byte("{\"mcpServers\":{}}"))
	_ = openTest(t, root, protocol.OpenOptions{}) // failed open released the lock
}

func TestShellDirectoryAndCancellation(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is required")
	}
	root := newProject(t)
	writeFile(t, filepath.Join(root, ".agents/tools.yaml"), []byte("{\"builtinTools\":{\"shell\":{}}}"))
	requests := 0
	instance := openTest(t, root, protocol.OpenOptions{Approval: protocol.ApprovalAll, Provider: fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		requests++
		if requests == 1 {
			return calls(aiprot.ToolCall{ID: "shell", Name: "shell", Arguments: json.RawMessage("{\"command\":\"pwd\"}")}), nil
		}
		if !strings.Contains(request.Messages[len(request.Messages)-1].ToolResults()[0].Text(), root) {
			t.Fatal("wrong shell working directory")
		}
		return answer("done"), nil
	})})
	if _, err := instance.Execute(t.Context(), "pwd"); err != nil {
		t.Fatal(err)
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	cancelled := openTest(t, root, protocol.OpenOptions{Approval: protocol.ApprovalAll, Provider: fakeProvider(func(context.Context, aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		return calls(aiprot.ToolCall{ID: "wait", Name: "shell", Arguments: json.RawMessage("{\"command\":\"sleep 30\"}")}), nil
	}), Hooks: loopprot.Hooks{OnToolStart: func(context.Context, loopprot.ToolStartInfo) error { close(started); return nil }}})
	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan error, 1)
	go func() { _, err := cancelled.Execute(ctx, "wait"); finished <- err }()
	<-started
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shell cancellation stuck")
	}
	if err := (agentprot.Request{Model: "test", History: cancelled.History()}).Validate(); err != nil {
		t.Fatal(err)
	}
}
