package workspace

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	agentprot "github.com/SmilingXinyi/agent-engine/agent/protocol"
	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	"github.com/SmilingXinyi/agent-engine/compression"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

type pendingCall struct {
	call    aiprot.ToolCall
	started bool
}

type completedRun struct {
	runID        string
	messageCount int
}

type journal struct {
	file     *os.File
	sequence uint64
	poison   error
}

type history struct {
	mu    sync.Mutex
	trace turnTrace
	journal
	lastReset     uint64
	completedRuns map[uint64]completedRun
	messages      []aiprot.Message
	active        string
	runStart      int
	pending       map[string]*pendingCall
	order         []string
}

func openHistory(path string, warn func(string)) (*history, error) {
	history := &history{
		pending:       make(map[string]*pendingCall),
		completedRuns: make(map[uint64]completedRun),
	}
	if err := history.journal.open(path, warn, func(line []byte) error {
		var event protocol.Event
		if err := protocol.DecodeJSON(line, &event); err != nil {
			return err
		}
		if err := history.validate(event); err != nil {
			return err
		}
		history.apply(event)
		return nil
	}); err != nil {
		return nil, err
	}
	return history, nil
}

// Diagnostic journals count committed lines without replaying their contents.
func (log *journal) open(path string, warn func(string), replay func([]byte) error) (err error) {
	if err := regularOrMissing(path); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = file.Close()
		}
	}()
	if err := syncDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	reader := bufio.NewReader(file)
	var offset int64
	for {
		line, readErr := reader.ReadBytes('\n')
		if readErr == io.EOF {
			if len(line) > 0 {
				if err := file.Truncate(offset); err != nil {
					return err
				}
				if err := file.Sync(); err != nil {
					return err
				}
				if warn != nil {
					warn("Discarded an uncommitted trailing fragment in " + filepath.Base(path) + ".")
				}
			}
			break
		}
		if readErr != nil {
			return readErr
		}
		if replay != nil {
			if err := replay(line); err != nil {
				return fmt.Errorf("invalid history at byte %d: %w", offset, err)
			}
		}
		log.sequence++
		offset += int64(len(line))
	}
	log.file = file
	return nil
}

// validate only examines a record and current replay state; failed validation
// never changes state or disk. No full-history copy is made per event.
func (history *history) validate(event protocol.Event) error {
	if event.Version != protocol.FormatVersion {
		return fmt.Errorf("unsupported history version %d", event.Version)
	}
	if event.Sequence != history.sequence+1 || event.Sequence == 0 {
		return fmt.Errorf("unexpected history sequence %d", event.Sequence)
	}
	if event.Time.IsZero() {
		return fmt.Errorf("history event has no timestamp")
	}
	data := event.Data
	if data.SystemPrompt != "" && (event.Type != protocol.RunStarted || len(history.messages) != 0) {
		return fmt.Errorf("unexpected system prompt")
	}
	if data.ToolUsage != nil && (event.Type != protocol.ToolResult || data.ToolUsage.CallTokensEstimate < 0 || data.ToolUsage.ResultTokensEstimate < 0) {
		return fmt.Errorf("invalid tool usage")
	}
	if data.Cancelled && (event.Type != protocol.RunEnded || data.StopReason != loopprot.StopError) {
		return fmt.Errorf("unexpected cancellation")
	}
	if data.ModelUsage != nil && event.Type != protocol.ModelMessage && event.Type != protocol.ModelUsage {
		return fmt.Errorf("unexpected model usage data")
	}
	if event.Type == protocol.RunStarted {
		if history.active != "" || event.RunID == "" {
			return fmt.Errorf("invalid run start")
		}
	} else if event.Type == protocol.ContextReset {
		if history.active != "" || event.RunID != "" {
			return fmt.Errorf("cannot reset an active run")
		}
	} else if history.active == "" || event.RunID != history.active {
		return fmt.Errorf("event does not belong to the active run")
	}
	switch event.Type {
	case protocol.RunStarted, protocol.ContextReset:
		if data.Message != nil || data.ToolCallID != "" || data.StopReason != "" || data.Error != "" {
			return fmt.Errorf("unexpected event data")
		}
	case protocol.UserMessage, protocol.ModelMessage:
		if len(history.pending) != 0 {
			return fmt.Errorf("message precedes pending tool results")
		}
		role := aiprot.RoleUser
		if event.Type == protocol.ModelMessage {
			role = aiprot.RoleAssistant
		}
		if data.Message == nil || data.Message.Role != role || len(data.Message.Parts) == 0 || data.ToolCallID != "" || data.StopReason != "" || data.Error != "" {
			return fmt.Errorf("invalid message event")
		}
		if err := validateMessage(*data.Message); err != nil {
			return err
		}
	case protocol.ModelUsage:
		metrics := data.ModelUsage
		if metrics == nil || (metrics.Usage == nil && metrics.ResponseText == nil && metrics.Error == "" && metrics.FinishReason == "") ||
			data.Message != nil || data.ToolCallID != "" || data.StopReason != "" || data.Error != "" {
			return fmt.Errorf("invalid model usage event")
		}
	case protocol.ToolStarted:
		pending := history.pending[data.ToolCallID]
		if pending == nil || pending.started || data.Message != nil || data.StopReason != "" || data.Error != "" {
			return fmt.Errorf("invalid tool start")
		}
	case protocol.ToolResult:
		if data.Message == nil || data.Message.Role != aiprot.RoleTool || len(data.Message.Parts) != 1 || data.ToolCallID != "" || data.StopReason != "" || data.Error != "" {
			return fmt.Errorf("invalid tool result event")
		}
		part := data.Message.Parts[0]
		if part.Type != aiprot.ContentToolResult || part.ToolResult == nil {
			return fmt.Errorf("missing tool result")
		}
		pending := history.pending[part.ToolResult.ToolCallID]
		if pending == nil || pending.call.Name != part.ToolResult.ToolName {
			return fmt.Errorf("tool result does not match pending call")
		}
	case protocol.RunEnded:
		if len(history.pending) != 0 || data.Message != nil || data.ToolCallID != "" {
			return fmt.Errorf("invalid run end")
		}
		switch data.StopReason {
		case loopprot.StopNatural, loopprot.StopMaxSteps, loopprot.StopWithdrawn, loopprot.StopError:
		default:
			return fmt.Errorf("invalid stop reason")
		}
	default:
		return fmt.Errorf("unknown history event %q", event.Type)
	}
	return nil
}

func historyError(err error) string {
	var failure *aiprot.Error
	if errors.As(err, &failure) {
		// Upstream error messages can include authentication data from the request.
		message := fmt.Sprintf("model request failed: %s", failure.Code)
		if failure.CallInfo.StatusCode != 0 {
			message += fmt.Sprintf(" (HTTP %d)", failure.CallInfo.StatusCode)
		}
		return message
	}
	return err.Error()
}

func validateMessage(message aiprot.Message) error {
	messages := []aiprot.Message{message}
	for _, call := range message.ToolCalls() {
		if !json.Valid(call.Arguments) || !bytes.HasPrefix(bytes.TrimSpace(call.Arguments), []byte("{")) {
			return fmt.Errorf("tool arguments must be a JSON object")
		}
		result := aiprot.ToolResult{ToolCallID: call.ID, ToolName: call.Name}
		messages = append(messages, resultMessage(result))
	}
	return (agentprot.Request{Model: "history-validation", History: messages}).Validate()
}

func (history *history) apply(event protocol.Event) {
	switch event.Type {
	case protocol.RunStarted:
		history.active = event.RunID
		history.runStart = len(history.messages)
	case protocol.UserMessage, protocol.ModelMessage:
		message := event.Data.Message.Clone()
		history.messages = append(history.messages, message)
		for _, call := range message.ToolCalls() {
			history.pending[call.ID] = &pendingCall{call: call.Clone()}
			history.order = append(history.order, call.ID)
		}
	case protocol.ToolStarted:
		history.pending[event.Data.ToolCallID].started = true
	case protocol.ToolResult:
		message := event.Data.Message.Clone()
		history.messages = append(history.messages, message)
		delete(history.pending, message.Parts[0].ToolResult.ToolCallID)
		if len(history.pending) == 0 {
			history.order = nil
		}
	case protocol.RunEnded:
		switch {
		case event.Data.StopReason == loopprot.StopWithdrawn:
			clear(history.messages[history.runStart:])
			history.messages = history.messages[:history.runStart]
		case event.Data.StopReason == loopprot.StopNatural || event.Data.Cancelled:
			history.completedRuns[event.Sequence] = completedRun{runID: event.RunID, messageCount: len(history.messages)}
		}
		history.active = ""
	case protocol.ContextReset:
		history.lastReset = event.Sequence
		history.messages = nil
		clear(history.completedRuns)
	}
}

func (history *history) append(kind protocol.EventType, runID string, data protocol.EventData) error {
	history.mu.Lock()
	defer history.mu.Unlock()
	if history.poison != nil {
		return history.poison
	}
	event := history.newEvent(kind, runID, data)
	if err := history.validate(event); err != nil {
		return err
	}
	if kind == protocol.ToolResult {
		result := event.Data.Message.Parts[0].ToolResult
		call := history.pending[result.ToolCallID].call
		usage := &protocol.ToolUsageData{}
		usage.CallTokensEstimate, usage.ResultTokensEstimate = compression.MeasureTool(call, *result)
		event.Data.ToolUsage = usage
	}
	if err := history.write(event); err != nil {
		return err
	}
	history.apply(event)
	switch kind {
	case protocol.UserMessage, protocol.ToolStarted, protocol.ToolResult, protocol.RunEnded:
		history.trace.write(event)
	}
	return nil
}

func (log *journal) newEvent(kind protocol.EventType, runID string, data protocol.EventData) protocol.Event {
	return protocol.Event{Version: protocol.FormatVersion, Sequence: log.sequence + 1, Time: time.Now().UTC(), Type: kind, RunID: runID, Data: data}
}

func (log *journal) write(event protocol.Event) error {
	if log.poison != nil {
		return log.poison
	}
	content, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("encode journal entry: %w", err)
	}
	content = append(content, '\n')
	count, err := log.file.Write(content)
	if err == nil && count != len(content) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = log.file.Sync()
	}
	if err != nil {
		log.poison = fmt.Errorf("%s persistence failed; close and reopen workspace: %w", filepath.Base(log.file.Name()), err)
		return log.poison
	}
	log.sequence = event.Sequence
	return nil
}

func (history *history) snapshot() []aiprot.Message {
	return history.snapshotAfter(0)
}

func (history *history) snapshotAfter(messageCount int) []aiprot.Message {
	history.mu.Lock()
	defer history.mu.Unlock()
	messages := history.messages[messageCount:]
	result := make([]aiprot.Message, len(messages))
	for index, message := range messages {
		result[index] = message.Clone()
	}
	return result
}

func (history *history) runID() string {
	history.mu.Lock()
	defer history.mu.Unlock()
	return history.active
}

func (history *history) healthy() error {
	history.mu.Lock()
	defer history.mu.Unlock()
	return history.poison
}

// completePending records recovery results without executing any tool. A tool
// start is persisted by the executor wrapper, after approval and before effects.
func (history *history) completePending(warn func(string)) error {
	history.mu.Lock()
	var pending []pendingCall
	for _, id := range history.order {
		if call := history.pending[id]; call != nil {
			pending = append(pending, *call)
		}
	}
	runID := history.active
	history.mu.Unlock()
	for _, call := range pending {
		text := "Tool was not executed because the run stopped. Do not assume any effects."
		if call.started {
			text = "Tool execution started but its outcome is unknown. Verify external effects before retrying; this call was not replayed."
		}
		if warn != nil {
			warn(fmt.Sprintf("%s (%s): %s", call.call.Name, call.call.ID, text))
		}
		result := aiprot.TextToolResult(text)
		result.ToolCallID, result.ToolName, result.IsError = call.call.ID, call.call.Name, true
		message := resultMessage(result)
		if err := history.append(protocol.ToolResult, runID, protocol.EventData{Message: &message}); err != nil {
			return err
		}
	}
	return nil
}

func resultMessage(result aiprot.ToolResult) aiprot.Message {
	return aiprot.Message{Role: aiprot.RoleTool, Parts: []aiprot.ContentPart{{Type: aiprot.ContentToolResult, ToolResult: &result}}}
}

func regularOrMissing(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("state path must be a regular file, not a symlink: %s", path)
	}
	return nil
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
