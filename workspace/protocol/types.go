// Package protocol defines the host-owned state and dependencies of a turn.
package protocol

import (
	"context"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
)

type LoopMode string

const (
	LoopSingle LoopMode = "single"
	LoopDual   LoopMode = "dual"
)

// Config contains only serializable runtime settings.
type Config struct {
	SystemPrompt       string                  `json:"systemPrompt,omitempty"`
	LoopMode           LoopMode                `json:"loopMode,omitempty"`
	Model              string                  `json:"model,omitempty"`
	MaxSteps           int                     `json:"maxSteps,omitempty"`
	MaxHistoryRounds   int                     `json:"maxHistoryRounds,omitempty"`
	TurnTimeoutSeconds int                     `json:"turnTimeoutSeconds,omitempty"`
	MaxOutputTokens    *int                    `json:"maxOutputTokens,omitempty"`
	ReasoningEffort    string                  `json:"reasoningEffort,omitempty"`
	ProviderOptions    map[string]any          `json:"providerOptions,omitempty"`
	Compression        *compressionprot.Config `json:"compression,omitempty"`

	// DisableCompression keeps only recent history without generating summaries.
	DisableCompression bool `json:"disableCompression,omitempty"`
}

// Options borrows dependencies. The host owns their lifetime and concurrency.
type Options struct {
	Config                       Config
	Provider                     aiprot.Provider
	Tools                        []loopprot.Tool
	ConfirmTool                  func(context.Context, loopprot.ToolConfirmationInfo) (loopprot.ToolConfirmationDecision, error)
	ConfirmToolResultCompression compressionprot.ConfirmToolResultCompressionFunc
	Hooks                        loopprot.Hooks
	ModelHooks                   aiprot.Hooks
}

// State contains trusted resumable messages, without the configured system prompt.
// The zero value starts a new conversation.
type State struct {
	Messages []aiprot.Message `json:"messages,omitempty"`
}

type Request struct {
	Prompt   string
	State    State
	Steering *loopprot.Steering
}

// Result separates the transient run record from the state to persist.
type Result struct {
	Run   loopprot.Result
	State State
}
