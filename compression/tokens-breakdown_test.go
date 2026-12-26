package compression

import (
	"encoding/json"
	"testing"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	"github.com/SmilingXinyi/agent-engine/compression/protocol"
)

func TestMeasureBreakdownPartitionsRequest(t *testing.T) {
	listing := "# Available Skills\n- audit: inspect\n"
	call := aiprot.ToolCall{ID: "id", Name: "get_skill", Arguments: json.RawMessage(`{"name":"audit"}`)}
	result := aiprot.ToolResult{ToolCallID: "id", ToolName: "get_skill", Content: []aiprot.ContentPart{{Type: aiprot.ContentText, Text: "loaded skill"}}}
	request := aiprot.ModelRequest{
		Messages: []aiprot.Message{
			aiprot.TextMessage(aiprot.RoleSystem, "system\n"+listing),
			aiprot.TextMessage(aiprot.RoleUser, "你好"),
			{Role: aiprot.RoleAssistant, Parts: []aiprot.ContentPart{{Type: aiprot.ContentToolCall, ToolCall: &call}}},
			{Role: aiprot.RoleTool, Parts: []aiprot.ContentPart{{Type: aiprot.ContentToolResult, ToolResult: &result}}},
			protocol.NewSummaryMessage("earlier conversation"),
		},
		Tools: []aiprot.ToolDefinition{{Name: "get_skill", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	}
	got := MeasureBreakdown(request, 1000, listing)
	if got.Total != MeasureRequest(request) || got.WindowPercent == nil || *got.WindowPercent != float64(got.Total)/10 {
		t.Fatalf("inconsistent totals: %+v", got)
	}
	for _, key := range []string{"system", "skills", "conversation", "toolCalls", "summary", "toolDefinitions", "overhead"} {
		if got.Categories[key] <= 0 {
			t.Fatalf("missing %s: %+v", key, got.Categories)
		}
	}
	result.IsError = true
	request.Messages[3].Parts[0].ToolResult = &result
	failed := MeasureBreakdown(request, 0, listing)
	if failed.Categories["toolResults"] == 0 || failed.WindowPercent != nil {
		t.Fatalf("failed result: %+v", failed)
	}
}
