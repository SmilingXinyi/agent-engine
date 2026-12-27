package local

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	"github.com/SmilingXinyi/agent-engine/cli/local/protocol"
	mcpprot "github.com/SmilingXinyi/agent-engine/mcp-runtime/protocol"
)

func TestAutoReviewBatch(t *testing.T) {
	root := newProject(t)
	writeFile(t, filepath.Join(root, ".agents/tools.yaml"), []byte(`{"builtinTools":{"shell":{},"write_file":{},"apply_patch":{}}}`))
	writeFile(t, filepath.Join(root, "note"), []byte("old\n"))
	marker := filepath.Join(root, "mcp")
	writeJSON(t, filepath.Join(root, ".agents", mcpConfigName), mcpprot.Config{Servers: map[string]mcpprot.ServerConfig{"demo": mcpServer(t, marker, "touch")}})
	var reviews []string
	mainCalls := 0
	instance := openTest(t, root, protocol.OpenOptions{Approval: protocol.ApprovalAuto, Provider: fakeProvider(func(ctx context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		if id := request.Metadata[protocol.GuardianMetadataKey]; id != "" {
			reviews = append(reviews, id)
			if len(request.Tools) != 0 || len(request.Messages) != 2 || !strings.Contains(request.Messages[1].Text(), "update note") || request.OutputFormat == nil || !request.OutputFormat.Strict {
				t.Fatalf("invalid review %+v", request)
			}
			response := answer(`{"outcome":"deny","rationale":"unauthorized"}`)
			if id == "shell" {
				response = answer(`{"outcome":"allow","rationale":"permitted command"}`)
			}
			response.Usage.TotalTokens = 7
			return response, nil
		}
		mainCalls++
		if mainCalls == 1 {
			for _, tool := range request.Tools {
				if !strings.Contains(string(tool.InputSchema), "risk_level") {
					t.Fatalf("missing risk field for %s", tool.Name)
				}
			}
			return calls(
				subagentCall("patch", "apply_patch", `{"path":"note","patch":"@@ -1 +1 @@\n-old\n+new\n","risk_level":"medium"}`),
				subagentCall("mcp", "demo_touch", `{"risk_level":"low"}`),
				subagentCall("write", "write_file", `{"path":"note","content":"blocked","risk_level":"high"}`),
				subagentCall("shell", "shell", `{"command":"printf ok > marker","risk_level":"low"}`),
				subagentCall("missing", "write_file", `{"path":"note","content":"blocked"}`),
				subagentCall("invalid", "write_file", `{"path":"note","content":"blocked","risk_level":3}`),
			), nil
		}
		return answer("done"), nil
	})})
	result, err := instance.Execute(t.Context(), "update note and create marker")
	if err != nil || mainCalls != 2 || strings.Join(reviews, ",") != "write,shell,missing,invalid" || len(result.ToolCalls) != 6 {
		t.Fatalf("reviews=%v main=%d err=%v result=%+v", reviews, mainCalls, err, result)
	}
	for _, record := range result.ToolCalls {
		denied := record.Call.Name == "write_file"
		if record.Result.IsError != denied || denied && !strings.Contains(record.Result.Text(), "unauthorized") {
			t.Errorf("unexpected result %+v", record)
		}
	}
	for file, want := range map[string]string{"note": "new\n", "marker": "ok", "mcp.called": root} {
		data, err := os.ReadFile(filepath.Join(root, file))
		if err != nil || string(data) != want {
			t.Errorf("%s=%q err=%v", file, data, err)
		}
	}
	count := 0
	for _, event := range events(t, root) {
		if event.Type == protocol.ModelUsage && event.Data.ModelUsage.Purpose == "guardian" {
			count++
		}
	}
	if count != 4 || len(instance.History()) != 9 {
		t.Fatalf("usage events=%d history=%+v", count, instance.History())
	}
}

func TestGuardianFailure(t *testing.T) {
	for _, scenario := range []string{"malformed", "unavailable", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			root := newProject(t)
			writeFile(t, filepath.Join(root, ".agents/tools.yaml"), []byte(`{"builtinTools":{"write_file":{}}}`))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			manual := 0
			options := protocol.OpenOptions{Approval: protocol.ApprovalAuto}
			if scenario != "unavailable" {
				options.ConfirmTool = func(context.Context, loopprot.ToolConfirmationInfo) (loopprot.ToolConfirmationDecision, error) {
					manual++
					return loopprot.ToolConfirmationDecision{Approved: true}, nil
				}
			}
			options.Provider = fakeProvider(func(_ context.Context, req aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				if req.Metadata[protocol.GuardianMetadataKey] != "" {
					switch scenario {
					case "malformed":
						return answer(`{"outcome":"allow"}`), nil
					case "cancelled":
						cancel()
						return answer(`{"outcome":"allow","rationale":"late"}`), nil
					default:
						return aiprot.ModelResponse{}, errors.New("unavailable")
					}
				}
				if len(req.Messages[len(req.Messages)-1].ToolResults()) != 0 {
					return answer("done"), nil
				}
				return calls(subagentCall("write", "write_file", `{"path":"note","content":"ok","risk_level":"high"}`)), nil
			})
			instance := openTest(t, root, options)
			_, err := instance.Execute(ctx, "test")
			if scenario == "cancelled" && !errors.Is(err, context.Canceled) || scenario != "cancelled" && err != nil {
				t.Fatalf("error %v", err)
			}
			_, err = os.Stat(filepath.Join(root, "note"))
			if scenario == "malformed" {
				if manual != 1 || err != nil {
					t.Fatalf("manual=%d err=%v", manual, err)
				}
			} else if manual != 0 || !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected execution manual=%d err=%v", manual, err)
			}
		})
	}
}
