package compression

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	"github.com/SmilingXinyi/agent-engine/compression/protocol"
)

// MeasureBreakdown partitions the same estimate used by MeasureRequest.
// skillListing is the exact listing embedded in the system message.
func MeasureBreakdown(request aiprot.ModelRequest, window int, skillListing string) protocol.ContextBreakdown {
	result := protocol.ContextBreakdown{ContextWindow: window, Categories: map[string]int{}}
	add := func(category string, tokens int) { result.Categories[category] += tokens }
	for _, message := range request.Messages {
		add("overhead", 4+textTokens(string(message.Role))+textTokens(message.Name))
		if len(message.ProviderOptions) > 0 {
			options, _ := json.Marshal(message.ProviderOptions)
			add("overhead", textTokens(string(options)))
		}
		category := "conversation"
		if message.Role == aiprot.RoleSystem || message.Role == aiprot.RoleDeveloper {
			category = "system"
		}
		if protocol.IsSummary(message) {
			category = "summary"
		}
		for _, part := range message.Parts {
			partCategory := category
			if part.Type == aiprot.ContentReasoning && category != "summary" {
				partCategory = "reasoning"
			}
			if part.ToolCall != nil {
				partCategory = "toolCalls"
			}
			if part.ToolResult != nil {
				partCategory = "toolResults"
				if protocol.IsToolResultSummary(part.ToolResult) {
					partCategory = "summary"
				} else if part.ToolResult.ToolName == "get_skill" && !part.ToolResult.IsError {
					partCategory = "skills"
				}
			}
			count := contentTokens([]aiprot.ContentPart{part})
			if category == "system" && skillListing != "" && strings.Contains(part.Text, skillListing) {
				// Preserve total despite the estimator's rounding at boundaries.
				skillCount := min(count, textTokens(skillListing))
				add("skills", skillCount)
				count -= skillCount
			}
			add(partCategory, count)
		}
	}
	if len(request.Tools) > 0 {
		definitions, _ := json.Marshal(request.Tools)
		add("toolDefinitions", textTokens(string(definitions)))
	}
	if request.OutputFormat != nil {
		add("outputSchema", textTokens(string(request.OutputFormat.Schema)))
	}
	for _, tokens := range result.Categories {
		result.Total += tokens
	}
	if window > 0 {
		percent := float64(result.Total) * 100 / float64(window)
		result.WindowPercent = &percent
	}
	return result
}

// Measure estimates model-visible message tokens. A zero window reports only
// the token count. Percent can exceed 100.
func Measure(messages []aiprot.Message, contextWindow int) protocol.ContextUsage {
	return protocol.NewContextUsage(estimateTokens(messages), contextWindow)
}

// MeasureRequest estimates messages, tool definitions and the output schema sent in one call.
func MeasureRequest(request aiprot.ModelRequest) int {
	tokens := estimateTokens(request.Messages)
	if len(request.Tools) > 0 {
		definitions, _ := json.Marshal(request.Tools)
		tokens += textTokens(string(definitions))
	}
	if request.OutputFormat != nil {
		tokens += textTokens(string(request.OutputFormat.Schema))
	}
	return tokens
}

// MeasureTool estimates one assistant call part and its complete tool response
// message. The assistant envelope can be shared by several calls.
func MeasureTool(call aiprot.ToolCall, result aiprot.ToolResult) (callTokens, resultTokens int) {
	callTokens = contentTokens([]aiprot.ContentPart{{Type: aiprot.ContentToolCall, ToolCall: &call}})
	resultTokens = estimateTokens([]aiprot.Message{{Role: aiprot.RoleTool, Parts: []aiprot.ContentPart{{Type: aiprot.ContentToolResult, ToolResult: &result}}}})
	return
}

func estimateTokens(messages []aiprot.Message) int {
	tokens := 0
	for _, message := range messages {
		tokens += 4 + textTokens(string(message.Role)) + textTokens(message.Name)
		tokens += contentTokens(message.Parts)
		if len(message.ProviderOptions) > 0 {
			options, _ := json.Marshal(message.ProviderOptions)
			tokens += textTokens(string(options))
		}
	}
	return tokens
}

func contentTokens(parts []aiprot.ContentPart) int {
	tokens := 0
	for _, part := range parts {
		tokens += textTokens(part.Text) + textTokens(string(part.Data))
		if call := part.ToolCall; call != nil {
			tokens += 4 + textTokens(call.ID) + textTokens(call.Name) + textTokens(string(call.Arguments))
		}
		if result := part.ToolResult; result != nil {
			tokens += 4 + textTokens(result.ToolCallID) + textTokens(result.ToolName) + contentTokens(result.Content)
		}
		if part.Media != nil {
			// The provider determines the actual media cost. Inline base64 is
			// a transport encoding and is not counted as text.
			tokens += 1024
		}
	}
	return tokens
}

func textTokens(text string) int {
	return (textUnits(text) + 3) / 4
}

// An ASCII character costs one unit and a non-ASCII rune costs four units.
func textUnits(text string) int {
	units := 0
	for _, character := range text {
		units += runeUnits(character)
	}
	return units
}

func runeUnits(character rune) int {
	if character < utf8.RuneSelf {
		return 1
	}
	return 4
}

func prefixWithin(text string, units int) string {
	for index, character := range text {
		units -= runeUnits(character)
		if units < 0 {
			return text[:index]
		}
	}
	return text
}

func suffixWithin(text string, units int) string {
	end := len(text)
	for end > 0 {
		character, width := utf8.DecodeLastRuneInString(text[:end])
		units -= runeUnits(character)
		if units < 0 {
			break
		}
		end -= width
	}
	return text[end:]
}
