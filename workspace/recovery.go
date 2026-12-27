package workspace

import (
	"encoding/json"
	"strings"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loop "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
)

// completeBatch closes only the final, interrupted batch. Never replay a call.
// Invalid partial model output can contribute text but never tool arguments.
func completeBatch(messages []aiprot.Message, run loop.Result) []aiprot.Message {
	end := len(messages)
	for end > 0 && messages[end-1].Role == aiprot.RoleTool {
		end--
	}
	if end == 0 || messages[end-1].Role != aiprot.RoleAssistant {
		return messages
	}
	response := messages[end-1]
	calls := response.ToolCalls()
	for _, part := range response.Parts {
		if part.Type == aiprot.ContentToolCall && part.ToolCall == nil {
			return partialText(messages[:end-1], response)
		}
	}
	seen := make(map[string]bool)
	for _, call := range calls {
		var args map[string]json.RawMessage
		if seen[call.ID] || strings.TrimSpace(call.ID) == "" || strings.TrimSpace(call.Name) == "" || json.Unmarshal(call.Arguments, &args) != nil || args == nil {
			return partialText(messages[:end-1], response)
		}
		seen[call.ID] = true
	}
	recordStart := len(run.ToolCalls) - (len(messages) - end)
	for i, call := range calls {
		index := end + i
		reason := "Tool was not executed because the run stopped."
		if index < len(messages) {
			record := run.ToolCalls[recordStart+i]
			if record.Error == "" || record.Step != len(run.Steps) || record.Confirmation != nil && !record.Confirmation.Approved {
				continue
			}
			if record.ExecutionStarted {
				reason = "Tool outcome unknown. Verify external effects before retrying."
			}
		}
		value := aiprot.TextToolResult(reason)
		value.IsError = true
		value.ToolName, value.ToolCallID = call.Name, call.ID
		message := aiprot.Message{Role: aiprot.RoleTool, Parts: []aiprot.ContentPart{{Type: aiprot.ContentToolResult, ToolResult: &value}}}
		if index < len(messages) {
			messages[index] = message
		} else {
			messages = append(messages, message)
		}
	}
	return messages
}

func partialText(prefix []aiprot.Message, response aiprot.Message) []aiprot.Message {
	if text := response.Text(); text != "" {
		return append(prefix, aiprot.TextMessage(aiprot.RoleAssistant, text))
	}
	return prefix
}
