package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	"github.com/SmilingXinyi/agent-engine/ai-sdk/providers/openai"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
)

// A trace is diagnostic only. The sequential loop writes one record at a time,
// so a long run need not keep all its model requests in memory.
type turnTrace struct {
	requestID string
	file      *os.File
	err       error
}

type traceRecord struct {
	Type        string                `json:"type"`
	Time        time.Time             `json:"time"`
	RunID       string                `json:"run_id,omitempty"`
	RequestID   string                `json:"request_id,omitempty"`
	Messages    []aiprot.Message      `json:"messages,omitempty"`
	Request     *aiprot.ModelRequest  `json:"request,omitempty"`
	Response    *aiprot.ModelResponse `json:"response,omitempty"`
	HTTP        *openai.HTTPAttempt   `json:"http,omitempty"`
	RawResponse string                `json:"raw_response,omitempty"`
	DurationMS  int64                 `json:"duration_ms,omitempty"`
	Error       string                `json:"error,omitempty"`
}

func (trace *turnTrace) start(root string, info loopprot.RunStartInfo) {
	directory := filepath.Join(root, ".agents", "state", "turns")
	if trace.err = ensureDirectory(directory); trace.err != nil {
		return
	}
	path := filepath.Join(directory, "latest.ndjson")
	if trace.err = regularOrMissing(path); trace.err != nil {
		return
	}
	trace.file, trace.err = os.CreateTemp(directory, ".latest-*")
	if trace.err != nil {
		return
	}
	// Replace the old file only once the new context has been written.
	trace.write(traceRecord{Type: "context", Time: info.StartedAt.UTC(), RunID: info.RunID, Messages: info.Request.Messages})
	if trace.err == nil {
		trace.err = os.Rename(trace.file.Name(), path)
	}
	if trace.err != nil {
		_ = os.Remove(trace.file.Name())
	}
}

func (trace *turnTrace) write(record any) {
	if trace.file != nil && trace.err == nil {
		trace.err = json.NewEncoder(trace.file).Encode(record)
	}
}

func (trace *turnTrace) finish(warn func(string)) {
	if trace.file != nil {
		trace.err = errors.Join(trace.err, trace.file.Close())
	}
	if trace.err != nil {
		warn(fmt.Sprintf("Incomplete turn trace: %v", trace.err))
	}
	*trace = turnTrace{}
}

func (trace *turnTrace) httpAttempt(attempt openai.HTTPAttempt) {
	trace.write(traceRecord{Type: "http_attempt", Time: time.Now().UTC(), RequestID: trace.requestID, HTTP: &attempt})
}

func (trace *turnTrace) request(_ context.Context, info aiprot.RequestInfo) error {
	trace.requestID = info.RequestID
	trace.write(traceRecord{Type: "request", Time: info.Timestamp.UTC(), RequestID: info.RequestID, Request: &info.Request})
	return nil
}

func (trace *turnTrace) response(_ context.Context, info aiprot.ResponseInfo) error {
	var raw string
	if len(info.Response.Raw) > 0 && !json.Valid(info.Response.Raw) {
		raw = string(info.Response.Raw)
		info.Response.Raw = nil
	}
	// A provider may return unfinished tool JSON on interruption. Preserve
	// such fragments as strings so the rest of the trace remains readable.
	for _, part := range info.Response.Message.Parts {
		if call := part.ToolCall; call != nil && !json.Valid(call.Arguments) {
			call.Arguments, _ = json.Marshal(string(call.Arguments))
		}
	}
	record := traceRecord{Type: "response", RawResponse: raw, Time: time.Now().UTC(), RequestID: info.RequestID, Response: &info.Response, DurationMS: info.Duration.Milliseconds()}
	if info.Error != nil {
		record.Error = info.Error.Error()
		var failure *aiprot.Error
		if errors.As(info.Error, &failure) && len(failure.Body) > 0 {
			record.RawResponse = string(failure.Body)
		}
	}
	trace.write(record)
	return nil
}
