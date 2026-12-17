package protocol

import (
	"fmt"
	"maps"
	"math"
	"strings"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	"github.com/SmilingXinyi/agent-engine/ai-sdk/utils"
)

func (config Config) Validate() error {
	if config.ContextWindow < 0 || config.ToolResultTokens < 0 || config.MaxRecentRounds < 0 ||
		(config.KeepRecentRounds != nil && *config.KeepRecentRounds < 0) {
		return fmt.Errorf("compression limits must be nonnegative")
	}
	if math.IsNaN(config.TriggerPercent) || config.TriggerPercent < 0 || config.TriggerPercent > 100 {
		return fmt.Errorf("compression triggerPercent must be between 0 and 100")
	}
	defaults := config.WithDefaults()
	if defaults.MaxRecentRounds < *defaults.KeepRecentRounds {
		return fmt.Errorf("compression maxRecentRounds must be at least keepRecentRounds")
	}
	return nil
}

func (config Config) WithDefaults() Config {
	if config.TriggerPercent == 0 {
		config.TriggerPercent = 80
	}
	if config.ToolResultTokens == 0 {
		config.ToolResultTokens = 1024
	}
	if config.KeepRecentRounds == nil {
		keep := 2
		config.KeepRecentRounds = &keep
	}
	if config.MaxRecentRounds == 0 && *config.KeepRecentRounds > 0 {
		config.MaxRecentRounds = max(4, *config.KeepRecentRounds)
	}
	return config.Clone()
}

func (config Config) Clone() Config {
	if config.KeepRecentRounds != nil {
		keep := *config.KeepRecentRounds
		config.KeepRecentRounds = &keep
	}
	config.SummaryProviderOptions = utils.CloneJSONMap(config.SummaryProviderOptions)
	return config
}

func NewContextUsage(tokens, window int) ContextUsage {
	usage := ContextUsage{Tokens: tokens, ContextWindow: window}
	if window > 0 {
		usage.Percent = float64(tokens) / float64(window) * 100
	}
	return usage
}

// NewSummaryMessage marks a synthetic assistant message for future compaction.
func NewSummaryMessage(text string) aiprot.Message {
	message := aiprot.TextMessage(aiprot.RoleAssistant, SummaryMarker+"\n"+text)
	message.Metadata = map[string]any{summaryMetadataKey: true}
	return message
}

// IsSummary reports whether a message carries the compression marker.
func IsSummary(message aiprot.Message) bool {
	marked, _ := message.Metadata[summaryMetadataKey].(bool)
	return marked && message.Role == aiprot.RoleAssistant && strings.HasPrefix(message.Text(), SummaryMarker+"\n")
}

// MarkToolResultSummary attaches a local marker to an approved replacement.
func MarkToolResultSummary(result *aiprot.ToolResult) {
	result.Metadata = maps.Clone(result.Metadata)
	if result.Metadata == nil {
		result.Metadata = make(map[string]any, 1)
	}
	result.Metadata[toolSummaryMetadataKey] = true
}

func IsToolResultSummary(result *aiprot.ToolResult) bool {
	marked, _ := result.Metadata[toolSummaryMetadataKey].(bool)
	return marked
}

// IsCompactedMessage identifies model-visible history changed by compression.
func IsCompactedMessage(message aiprot.Message) bool {
	if IsSummary(message) {
		return true
	}
	for _, part := range message.Parts {
		if part.ToolResult != nil && IsToolResultSummary(part.ToolResult) {
			return true
		}
	}
	return false
}
