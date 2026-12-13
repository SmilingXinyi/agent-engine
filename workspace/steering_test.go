package workspace

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

func TestDualTurnPersistsSteeringAndSupportsSingleOverride(t *testing.T) {
	root := newProject(t)
	writeJSON(t, filepath.Join(root, ".agents/workspace.yaml"), protocol.Config{Model: "test-model", LoopMode: protocol.LoopDual})
	writeFile(t, filepath.Join(root, ".agents/tools.yaml"), []byte(`{"builtinTools":{"read_file":{}}}`))
	writeFile(t, filepath.Join(root, "fixture.txt"), []byte("fixture data"))
	steering := new(loopprot.Steering)
	var requestIDs []string
	usage := aiprot.Usage{InputTokens: 100, OutputTokens: 20, ReasoningTokens: 5, TotalTokens: 120, CacheReadTokens: 80, CacheMissTokens: 20}
	provider := fakeProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		requestIDs = append(requestIDs, request.Metadata[loopprot.MetadataRunID])
		switch len(requestIDs) {
		case 1:
			return calls(aiprot.ToolCall{ID: "read-1", Name: "read_file", Arguments: json.RawMessage(`{"path":"fixture.txt"}`)}), nil
		case 2:
			last := request.Messages[len(request.Messages)-2:]
			if last[0].Role != aiprot.RoleTool || last[1].Text() != "check the fixture" {
				t.Fatalf("invalid steering order: %+v", last)
			}
		}
		response := answer("done")
		response.Usage = usage
		return response, nil
	})
	instance := openTest(t, root, protocol.OpenOptions{Provider: provider, Hooks: loopprot.Hooks{
		OnToolEnd: func(context.Context, loopprot.ToolEndInfo) error { return steering.Submit("check the fixture") },
	}})
	if instance.LoopMode() != protocol.LoopDual {
		t.Fatal("configured mode was not used")
	}
	result, err := instance.ExecuteTurn(t.Context(), "read it", protocol.TurnOptions{Steering: steering})
	if err != nil || result.StopReason != loopprot.StopNatural || len(result.Steps) != 2 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if _, err := instance.ExecuteTurn(t.Context(), "explicit single", protocol.TurnOptions{Mode: protocol.LoopSingle}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(requestIDs[:2], []string{result.RunID, result.RunID}) || requestIDs[2] == result.RunID {
		t.Fatalf("wrong run IDs: %v", requestIDs)
	}
	var journal []protocol.EventType
	for _, event := range events(t, root) {
		if event.RunID == result.RunID {
			journal = append(journal, event.Type)
			if event.Type == protocol.ModelMessage {
				metrics := event.Data.ModelUsage
				if metrics == nil || metrics.Model != "test-model" || metrics.RequestID == "" || metrics.ContextTokensEstimate <= 0 {
					t.Fatalf("missing model response metrics: %+v", metrics)
				}
				if event.Data.Message.Text() == "done" && (metrics.Usage == nil || *metrics.Usage != usage) {
					t.Fatalf("usage not persisted: %+v", metrics)
				}
			}
		}
	}
	want := []protocol.EventType{protocol.RunStarted, protocol.UserMessage, protocol.ModelMessage, protocol.ToolStarted, protocol.ToolResult, protocol.UserMessage, protocol.ModelMessage, protocol.RunEnded}
	if !slices.Equal(journal, want) {
		t.Fatalf("journal order = %v", journal)
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	instance = openTest(t, root, protocol.OpenOptions{})
	var users []string
	for _, message := range instance.History() {
		if message.Role == aiprot.RoleUser {
			users = append(users, message.Text())
		}
	}
	if !slices.Equal(users, []string{"read it", "check the fixture", "explicit single"}) || instance.LoopMode() != protocol.LoopDual {
		t.Fatalf("reopened with users=%v mode=%s", users, instance.LoopMode())
	}
}
