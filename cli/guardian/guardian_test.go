package guardian

import (
	"context"
	"encoding/json"
	"testing"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
)

func answer(text string) aiprot.ModelResponse {
	return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, text), Complete: true}
}
func TestGuardianRejectsInvalidResponses(t *testing.T) {
	truncated := answer(`{"outcome":"allow","rationale":"ok"}`)
	truncated.FinishReason = aiprot.FinishLength
	for _, response := range []aiprot.ModelResponse{
		truncated,
		answer(`{"outcome":"allow","rationale":"ok","extra":true}`),
		answer(`{"outcome":"allow","rationale":"ok"} {}`),
		answer(`{"outcome":"unknown","rationale":"unclear"}`),
	} {
		if decision, err := guardianDecision(response); err == nil || decision.Approved {
			t.Fatalf("accepted invalid response: %+v", response)
		}
	}
}

func TestRiskFieldCollisionAndLocalReview(t *testing.T) {
	var policy Policy
	tools := []loopprot.Tool{{Definition: aiprot.ToolDefinition{Name: "api", InputSchema: json.RawMessage(`{"type":"object","properties":{"risk_level":{"type":"integer"}}}`)}, Execute: func(_ context.Context, raw json.RawMessage) (aiprot.ToolResult, error) {
		if string(raw) != `{"risk_level":7}` {
			t.Fatal(string(raw))
		}
		return aiprot.ToolResult{}, nil
	}}}
	if err := policy.Prepare(tools); err != nil {
		t.Fatal(err)
	}
	if _, err := tools[0].Execute(t.Context(), json.RawMessage(`{"risk_level":7,"_risk_level":"medium"}`)); err != nil {
		t.Fatal(err)
	}
	if !destructiveAction("repo_deleteFile", nil) || !destructiveAction("system_service", map[string]json.RawMessage{"action": json.RawMessage(`"restart"`)}) || destructiveAction("apply_patch", map[string]json.RawMessage{"patch": json.RawMessage(`"delete"`)}) {
		t.Fatal("unexpected action classification")
	}
}
