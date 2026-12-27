// Package protocol defines workspace configuration and the durable event format.
package protocol

import (
	"context"
	"time"

	skillprot "github.com/SmilingXinyi/agent-engine/agent-skill/protocol"
	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	toolsprot "github.com/SmilingXinyi/agent-engine/ai-tools/protocol"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
)

const FormatVersion = 1

// GuardianMetadataKey identifies independent approval requests in model hooks.
const GuardianMetadataKey = "guardian_tool_call_id"

type ApprovalMode string

const (
	ApprovalWrites ApprovalMode = "writes"
	ApprovalAll    ApprovalMode = "all"
	ApprovalAuto   ApprovalMode = "auto"
)

type LoopMode string

const (
	LoopSingle LoopMode = "single"
	LoopDual   LoopMode = "dual"
)

type BuiltinToolOption struct {
	Name    string
	Default toolsprot.ToolConfig
}

type BuiltinToolGroup struct {
	Label string
	Tools []BuiltinToolOption
}

// InitOptions selects settings for a new workspace. SelectBuiltinTools is
// called only when tools.yaml is missing. Its entries override the displayed
// defaults by tool name. An error stops initialization before config files are written.
type InitOptions struct {
	SelectBuiltinTools func([]BuiltinToolGroup) (map[string]toolsprot.ToolConfig, error)
}

// TurnOptions overrides the configured model and loop mode for one execution. Steering
// accepts additional input only in dual mode. Use a new handle for each turn.
type TurnOptions struct {
	// Model selects one of the workspace's available models on its current service.
	// The empty value uses the configured model.
	Model    string
	Mode     LoopMode
	Steering *loopprot.Steering
}

// Config is a workspace-local override of process model settings. APIKeyEnv is
// an environment variable name, never a credential. A zero TurnTimeoutSeconds
// leaves the turn without a workspace-imposed deadline.
// A non-nil Compression replaces the workspace compression preset.
type Config struct {
	LoopMode           LoopMode                `json:"loopMode,omitempty"`
	Model              string                  `json:"model,omitempty"`
	BaseURL            string                  `json:"baseURL,omitempty"`
	APIType            string                  `json:"apiType,omitempty"`
	APIKeyEnv          string                  `json:"apiKeyEnv,omitempty"`
	MaxSteps           int                     `json:"maxSteps,omitempty"`
	MaxHistoryRounds   int                     `json:"maxHistoryRounds,omitempty"`
	TurnTimeoutSeconds int                     `json:"turnTimeoutSeconds,omitempty"`
	ModelMaxRetries    *int                    `json:"modelMaxRetries,omitempty"`
	MaxOutputTokens    *int                    `json:"maxOutputTokens,omitempty"`
	ReasoningEffort    string                  `json:"reasoningEffort,omitempty"`
	ProviderOptions    map[string]any          `json:"providerOptions,omitempty"`
	Compression        *compressionprot.Config `json:"compression,omitempty"`

	// DisableCompression keeps only recent history without generating summaries.
	DisableCompression bool `json:"disableCompression,omitempty"`
}

// OpenOptions injects execution dependencies and terminal-independent policy.
// Provider bypasses provider construction, but Config.Model is still required.
// A nil ConfirmTool denies calls requiring approval. Hooks are observational;
// errors stop the existing loop. Warn reports repairs and interrupted runs.
// RequireShellPurpose adds a model-provided goal to built-in Shell calls.
type OpenOptions struct {
	// DisableTurnTrace suppresses raw requests, credentials and responses in
	// turns/latest.ndjson. Conversation history remains enabled.
	DisableTurnTrace bool
	// BuiltinSkills shares the get_skill catalog with project skills. Names
	// must be unique across both sources.
	BuiltinSkills       []skillprot.Skill
	Provider            aiprot.Provider
	Approval            ApprovalMode
	RequireShellPurpose bool
	ConfirmTool         func(context.Context, loopprot.ToolConfirmationInfo) (loopprot.ToolConfirmationDecision, error)
	// AskUser supplies interactive answers for the ask_user tool and for
	// approval to summarize oversized tool results.
	AskUser         toolsprot.AskUserFunc
	OnModelResponse func(context.Context, ModelResponseInfo) error
	Hooks           loopprot.Hooks
	Warn            func(string)
}

// ModelResponseInfo describes a model call made directly by the workspace.
type ModelResponseInfo struct {
	aiprot.ResponseInfo
	APIType string
}

type EventType string

const (
	RunStarted   EventType = "run_started"
	UserMessage  EventType = "user_message"
	ModelMessage EventType = "model_message"
	ModelUsage   EventType = "model_usage"
	ToolStarted  EventType = "tool_started"
	ToolResult   EventType = "tool_result"
	RunEnded     EventType = "run_ended"
	ContextReset EventType = "context_reset"
)

// Event is one newline-terminated journal record. Each file has its own sequence.
type Event struct {
	Version  int       `json:"version"`
	Sequence uint64    `json:"sequence"`
	Time     time.Time `json:"time"`
	Type     EventType `json:"type"`
	RunID    string    `json:"run_id,omitempty"`
	Data     EventData `json:"data"`
}

// ModelUsageData describes a single model response and its diagnostics.
type ModelUsageData struct {
	Model                        string              `json:"model"`
	RequestID                    string              `json:"request_id"`
	ContextTokensEstimate        int                 `json:"context_tokens_estimate"`
	ToolDefinitionTokensEstimate int                 `json:"tool_definition_tokens_estimate,omitempty"`
	MaxOutputTokens              *int                `json:"max_output_tokens,omitempty"`
	DurationMS                   int64               `json:"duration_ms,omitempty"`
	Purpose                      string              `json:"purpose,omitempty"`
	Usage                        *aiprot.Usage       `json:"usage,omitempty"`
	FinishReason                 aiprot.FinishReason `json:"finish_reason,omitempty"`
	// ResponseText records internal or failed calls without adding them to conversation history.
	ResponseText *string `json:"response_text,omitempty"`
	Error        string  `json:"error,omitempty"`
}

// ToolUsageData estimates the call part and the original result message before compression.
type ToolUsageData struct {
	CallTokensEstimate   int `json:"call_tokens_estimate"`
	ResultTokensEstimate int `json:"result_tokens_estimate"`
}

type EventData struct {
	SystemPrompt string              `json:"system_prompt,omitempty"`
	ToolUsage    *ToolUsageData      `json:"tool_usage,omitempty"`
	Cancelled    bool                `json:"cancelled,omitempty"`
	ModelUsage   *ModelUsageData     `json:"model_usage,omitempty"`
	Message      *aiprot.Message     `json:"message,omitempty"`
	ToolCallID   string              `json:"tool_call_id,omitempty"`
	StopReason   loopprot.StopReason `json:"stop_reason,omitempty"`
	Error        string              `json:"error,omitempty"`
}

// ConfigChange describes a validated change to a workspace configuration file.
type ConfigChange struct {
	Name   string
	Before *string
	After  string
}

type ConfigureOptions struct {
	Provider aiprot.Provider
	Review   func(context.Context, []ConfigChange, []string) (bool, error)
}
