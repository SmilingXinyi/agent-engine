// Package protocol defines command runtime dependencies.
package protocol

import (
	"encoding/json"
	"io"
	"os"

	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
)

// Options supplies streams and an optional signal channel. The caller registers
// signals; nil Signals disables signal-channel handling. Interactive commands
// and machine commands own and close Input when used. Output remains caller-owned.
type Options struct {
	Input   io.ReadCloser
	Output  io.Writer
	Signals <-chan os.Signal
}

const RPCVersion = 1

// RPCMessage is a single JSON-RPC record. IDs are strings or integers.
type RPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type InitializeParams struct {
	ProtocolVersion int  `json:"protocolVersion"`
	ConfirmTool     bool `json:"confirmTool,omitempty"`
	AskUser         bool `json:"askUser,omitempty"`
}

type RunParams struct {
	Prompt string `json:"prompt"`
	Model  string `json:"model,omitempty"`
}

type TurnEvent struct {
	RequestID any         `json:"requestId"`
	RunID     string      `json:"runId"`
	Type      string      `json:"type"`
	Step      int         `json:"step"`
	Tool      *ToolStatus `json:"tool,omitempty"`
}

type ToolStatus struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

type TurnResult struct {
	RunID      string                            `json:"runId"`
	StopReason string                            `json:"stopReason"`
	Text       string                            `json:"text"`
	Usage      TokenUsage                        `json:"usage"`
	Tools      []ToolStatus                      `json:"tools"`
	Error      string                            `json:"error,omitempty"`
	Context    *compressionprot.ContextBreakdown `json:"context,omitempty"`
}

type TokenUsage struct {
	InputTokens  int `json:"inputTokens"`
	OutputTokens int `json:"outputTokens"`
	TotalTokens  int `json:"totalTokens"`
}
