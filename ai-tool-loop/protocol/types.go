// Package protocol defines sequential model/tool execution and its observations.
package protocol

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
)

const (
	DefaultMaxSteps         = 10
	DefaultMaxHistoryRounds = 10
)

const (
	// MetadataRunID identifies one execution on every model call.
	MetadataRunID = "run_id"
	// MetadataStep is the 1-based model-call index on every model call.
	MetadataStep = "step"
)

// StopReason describes why execution ended, not whether a business task succeeded.
type StopReason string

const (
	StopNatural   StopReason = "natural"
	StopMaxSteps  StopReason = "max_steps"
	StopWithdrawn StopReason = "withdrawn"
	StopError     StopReason = "error"
)

// WithdrawTurnError signals an explicit withdrawal at a compression prompt.
// The loop ends with StopWithdrawn and restores the pre-turn context.
type WithdrawTurnError struct{}

// ModelFinishError identifies an abnormal model termination before tool dispatch.
// The partial model response remains available in Result.LastResponse.
type ModelFinishError struct {
	Reason    aiprot.FinishReason
	Step      int
	RequestID string
}

// Tool pairs a model-visible definition with its required executor.
type Tool struct {
	Definition aiprot.ToolDefinition
	Execute    func(context.Context, json.RawMessage) (aiprot.ToolResult, error)
}

// ToolDenialPolicy controls what happens after a confirmation rejects a call.
type ToolDenialPolicy string

const (
	ToolDenialContinue ToolDenialPolicy = "continue"
	ToolDenialStop     ToolDenialPolicy = "stop"
)

// ToolConfirmationInfo is an independent snapshot of one known tool call.
type ToolConfirmationInfo struct {
	RunID      string
	Step       int
	RequestID  string
	Call       aiprot.ToolCall
	Definition aiprot.ToolDefinition
}

// ToolConfirmationDecision is a caller's decision. The zero value denies a call.
type ToolConfirmationDecision struct {
	Approved bool
	Reason   string
}

// ToolDeniedError identifies a rejected call in ToolEndInfo.Error and, with
// ToolDenialStop, the run error. It can be inspected with errors.As.
type ToolDeniedError struct {
	ToolName   string
	ToolCallID string
	Reason     string
}

// Request is one sequential execution. Generation settings are copied onto
// each ordinary model call. Message.ProviderOptions travel with Messages.
// MetadataRunID, MetadataStep, and the SDK request ID are reserved and
// overwritten for each call. Extension data follows SDK Clone rules: use acyclic
// JSON-shaped data for isolation; custom application objects remain shared.
// Callers must not mutate inputs concurrently with execution or cloning.
type Request struct {
	Model           string
	Messages        []aiprot.Message
	Tools           []Tool
	Temperature     *float64
	MaxOutputTokens *int
	ToolChoice      aiprot.ToolChoice
	Reasoning       *aiprot.ReasoningOptions
	OutputFormat    *aiprot.OutputFormat
	ProviderOptions map[string]any
	Metadata        map[string]string
	Options         RunOptions
}

type RunOptions struct {
	// MaxSteps counts ordinary model calls, including the final answer. Zero uses DefaultMaxSteps.
	MaxSteps int
	// MaxHistoryRounds triggers a summary when Compression is set. Otherwise
	// it bounds the rounds sent to the model. Zero uses DefaultMaxHistoryRounds.
	MaxHistoryRounds int
	Compression      *compressionprot.Config
	// ConfirmToolResultCompression asks for approval before sending a tool
	// result to a separate summary request. Nil grants no approval. Return
	// *WithdrawTurnError to discard this turn from the resumable context.
	ConfirmToolResultCompression compressionprot.ConfirmToolResultCompressionFunc
	// Steering accepts additional user input for this run. Use one handle per run.
	Steering *Steering
	// ConfirmTool runs synchronously before each known tool executes. Nil allows
	// execution without confirmation. Callbacks must honor context cancellation;
	// errors and panics stop the run, regardless of ToolDenialPolicy.
	ConfirmTool func(context.Context, ToolConfirmationInfo) (ToolConfirmationDecision, error)
	// ToolDenialPolicy defaults to ToolDenialContinue when empty.
	ToolDenialPolicy ToolDenialPolicy
	Hooks            Hooks
}

// Steering holds user messages for one run. Its zero value is ready to use.
// A Steering must not be copied after first use. Submit and Unapplied are safe
// to call concurrently with execution.
type Steering struct {
	mu      sync.Mutex
	started bool
	sealed  bool
	pending []string
}

// Result owns execution snapshots. Usage includes summary calls; LastResponse
// and Steps describe ordinary conversation calls. Hook errors can end a run
// after a successful model response, so callers must also inspect StopReason.
type Result struct {
	RunID        string
	LastResponse aiprot.ModelResponse
	Messages     []aiprot.Message
	// ContextMessages is the resumable working history when compression is
	// enabled. Messages holds the full execution record.
	ContextMessages []aiprot.Message
	// IncompleteTail counts trailing Messages omitted from ContextMessages
	// by a failed or step-limited final step. Pair its tool calls before reuse.
	IncompleteTail int
	Steps          []StepResult
	ToolCalls      []ToolCallRecord
	Usage          aiprot.Usage
	StopReason     StopReason
}

type StepResult struct {
	Step       int
	RequestID  string
	Response   aiprot.ModelResponse
	StartedAt  time.Time
	FinishedAt time.Time
}

type ToolCallRecord struct {
	// ExecutionStarted distinguishes dispatch from approval or hook failure.
	ExecutionStarted bool
	Step             int
	Call             aiprot.ToolCall
	Result           aiprot.ToolResult
	// Confirmation is nil when no decision was returned successfully.
	Confirmation *ToolConfirmationDecision
	Error        string
	StartedAt    time.Time
	FinishedAt   time.Time
}

// Hooks receive independent protocol-data snapshots (see Request). Returning
// an error stops execution; end-hook errors are joined with the original error.
// Panics become errors.
type Hooks struct {
	OnRunStart    func(context.Context, RunStartInfo) error
	OnRunEnd      func(context.Context, RunEndInfo) error
	OnStepStart   func(context.Context, StepStartInfo) error
	OnStepEnd     func(context.Context, StepEndInfo) error
	OnSteering    func(context.Context, SteeringInfo) error
	OnToolStart   func(context.Context, ToolStartInfo) error
	OnToolEnd     func(context.Context, ToolEndInfo) error
	OnCompression func(context.Context, CompressionInfo) error
}

// CompressionInfo describes the estimate for a pending model request.
type CompressionInfo struct {
	RunID              string
	Step               int
	BeforeTokens       int
	AfterTokens        int
	SummarizedRounds   int
	TrimmedToolResults int
}

// SteeringInfo identifies a user message being added to the next model request.
type SteeringInfo struct {
	RunID     string
	Step      int
	RequestID string
	Message   aiprot.Message
}

type RunStartInfo struct {
	RunID     string
	Request   Request
	StartedAt time.Time
}

type RunEndInfo struct {
	RunID      string
	Request    Request
	Result     Result
	Error      error
	StartedAt  time.Time
	FinishedAt time.Time
	Duration   time.Duration
}

type StepStartInfo struct {
	RunID     string
	Step      int
	RequestID string
	Request   aiprot.ModelRequest
	StartedAt time.Time
}

type StepEndInfo struct {
	RunID      string
	Step       int
	RequestID  string
	Request    aiprot.ModelRequest
	Result     StepResult
	ToolCalls  []ToolCallRecord
	Error      error
	StartedAt  time.Time
	FinishedAt time.Time
	Duration   time.Duration
}

type ToolStartInfo struct {
	RunID     string
	Step      int
	RequestID string
	Call      aiprot.ToolCall
	StartedAt time.Time
}

type ToolEndInfo struct {
	RunID        string
	Step         int
	RequestID    string
	Call         aiprot.ToolCall
	Result       aiprot.ToolResult
	Confirmation *ToolConfirmationDecision
	Error        error
	StartedAt    time.Time
	FinishedAt   time.Time
	Duration     time.Duration
}
