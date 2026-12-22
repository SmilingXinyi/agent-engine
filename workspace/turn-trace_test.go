package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	"github.com/SmilingXinyi/agent-engine/compression"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

func readTrace(t *testing.T, root, id string) []traceRecord {
	t.Helper()
	path := filepath.Join(root, ".agents/state/turns", "latest.ndjson")
	stat, err := os.Stat(path)
	if err != nil || stat.Mode().Perm() != 0600 {
		t.Fatalf("trace permissions: %v, %v", stat, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var records []traceRecord
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		var record traceRecord
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	if len(records) == 0 || records[0].RunID != id {
		t.Fatalf("wrong trace for %s", id)
	}
	files, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected only latest trace: %v %v", files, err)
	}
	return records
}

func TestTurnTraceAndToolEstimates(t *testing.T) {
	root := newProject(t)
	writeFile(t, filepath.Join(root, ".agents/tools.yaml"), []byte("builtinTools: {read_file: {}}"))
	writeFile(t, filepath.Join(root, "fixture"), []byte("工具结果"))
	writeFile(t, filepath.Join(root, ".agents/prompt.md"), []byte("project rules"))
	writeJSON(t, filepath.Join(root, ".agents/workspace.yaml"), protocol.Config{Model: "test", ProviderOptions: map[string]any{"key": "secret-value"}})
	count := 0
	call := aiprot.ToolCall{ID: "read", Name: "read_file", Arguments: json.RawMessage(`{"path":"fixture"}`)}
	instance := openTest(t, root, protocol.OpenOptions{Provider: fakeProvider(func(_ context.Context, req aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		count++
		if count == 2 {
			return calls(call), nil
		}
		response := answer("final answer")
		response.CallInfo.Headers = map[string][]string{"Set-Cookie": {"secret-value"}}
		response.Raw = json.RawMessage(`{"api_key":"secret-value"}`)
		return response, nil
	})})
	first, err := instance.Execute(t.Context(), "previous question")
	if err != nil {
		t.Fatal(err)
	}
	readTrace(t, root, first.RunID)
	result, err := instance.Execute(t.Context(), "read fixture")
	if err != nil {
		t.Fatal(err)
	}
	records := readTrace(t, root, result.RunID)
	var kinds []string
	for _, record := range records {
		kinds = append(kinds, record.Type)
	}
	if !slices.Equal(kinds, []string{"context", "user_message", "request", "response", "tool_started", "tool_result", "request", "response", "run_ended"}) ||
		records[0].RunID != result.RunID || len(records[0].Messages) != 4 || records[0].Messages[1].Text() != "previous question" ||
		records[2].Request.Messages[3].Text() != "read fixture" || len(records[2].Request.Tools) == 0 ||
		records[2].RequestID == "" || records[2].RequestID != records[3].RequestID || records[3].Response.Message.ToolCalls()[0].ID != call.ID ||
		!strings.Contains(records[6].Request.Messages[5].ToolResults()[0].Text(), "工具结果") || records[7].Response.Message.Text() != "final answer" {
		t.Fatalf("incomplete trace: %+v", records)
	}
	if records[2].Request.ProviderOptions["key"] != "secret-value" || records[7].Response.CallInfo.Headers["Set-Cookie"][0] != "secret-value" || string(records[7].Response.Raw) != `{"api_key":"secret-value"}` {
		t.Fatal("lost native options, headers or raw result")
	}
	if err := instance.Reset(t.Context()); err != nil {
		t.Fatal(err)
	}
	reset, err := instance.Execute(t.Context(), "fresh")
	if err != nil {
		t.Fatal(err)
	}
	if len(readTrace(t, root, reset.RunID)[0].Messages) != 2 {
		t.Fatal("turns not isolated")
	}
	var starts, results int
	for _, event := range events(t, root) {
		switch event.Type {
		case protocol.RunStarted:
			starts++
			if (event.RunID == result.RunID) != (event.Data.SystemPrompt == "") || (event.Data.SystemPrompt != "" && !strings.Contains(event.Data.SystemPrompt, "project rules")) {
				t.Fatalf("wrong system prompt: %+v", event)
			}
		case protocol.ModelMessage:
			if event.Data.ModelUsage.ToolDefinitionTokensEstimate <= 0 {
				t.Fatal("missing tool schema estimate")
			}
		case protocol.ToolResult:
			results++
			usage := event.Data.ToolUsage
			if usage == nil || usage.CallTokensEstimate <= 0 || usage.ResultTokensEstimate != compression.Measure([]aiprot.Message{*event.Data.Message}, 0).Tokens {
				t.Fatalf("tool usage: %+v", usage)
			}
		}
	}
	if starts != 3 || results != 1 {
		t.Fatalf("starts=%d results=%d", starts, results)
	}
}

func TestCancelPreservesCompactionAndPartialText(t *testing.T) {
	root := newCheckpointProject(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	summaries := 0
	options := protocol.OpenOptions{Provider: fakeProvider(func(_ context.Context, req aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		if req.Metadata[compressionprot.MetadataPurpose] != "" {
			summaries++
			return answer(checkpointSummary), nil
		}
		if req.Messages[len(req.Messages)-1].Text() == "interrupted" {
			partial := answer("partial answer")
			partial.Message.Parts = append(partial.Message.Parts, aiprot.ContentPart{Type: aiprot.ContentToolCall, ToolCall: &aiprot.ToolCall{ID: "unfinished", Name: "read_file", Arguments: json.RawMessage(`{"path":`)}})
			cancel()
			return partial, ctx.Err()
		}
		return answer("ok"), nil
	})}
	instance := openTest(t, root, options)
	for _, text := range []string{"old", "recent"} {
		if _, err := instance.Execute(t.Context(), text); err != nil {
			t.Fatal(err)
		}
	}
	result, err := instance.Execute(ctx, "interrupted")
	if !errors.Is(err, context.Canceled) || result.StopReason != loopprot.StopError || summaries != 1 {
		t.Fatalf("cancel: %v, summaries=%d", err, summaries)
	}
	records := events(t, root)
	if !records[len(records)-1].Data.Cancelled {
		t.Fatal("cancellation missing")
	}
	trace := readTrace(t, root, result.RunID)
	if trace[len(trace)-1].Type != "run_ended" || trace[len(trace)-2].Error == "" {
		t.Fatalf("incomplete cancellation trace: %+v", trace)
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	// Give the follow-up enough room to observe the saved summary without further compaction.
	writeJSON(t, filepath.Join(root, ".agents/workspace.yaml"), protocol.Config{Model: "test-model"})
	reopened := openTest(t, root, protocol.OpenOptions{Provider: fakeProvider(func(_ context.Context, req aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		var texts []string
		for _, m := range req.Messages {
			if len(m.ToolCalls()) != 0 || m.Role == aiprot.RoleTool {
				t.Fatal("cancelled tool replayed")
			}
			texts = append(texts, m.Text())
		}
		if !strings.Contains(strings.Join(texts, " "), "long-lived goal") || slices.Contains(texts, "old") || !slices.Equal(texts[len(texts)-3:], []string{"interrupted", "partial answer", "continue"}) {
			t.Fatalf("lost compacted or partial conversation: %v", texts)
		}
		return answer("continued"), nil
	})})
	if _, err := reopened.Execute(t.Context(), "continue"); err != nil {
		t.Fatal(err)
	}
}

func TestTraceFailureDoesNotBlockConversation(t *testing.T) {
	root := newProject(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, ".agents/state/turns")); err != nil {
		t.Skip(err)
	}
	var warnings []string
	instance := openTest(t, root, protocol.OpenOptions{Warn: func(s string) { warnings = append(warnings, s) }})
	if _, err := instance.Execute(t.Context(), "question"); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(outside)
	if err != nil || len(files) != 0 || len(warnings) != 1 || len(instance.History()) != 2 {
		t.Fatalf("files=%v err=%v warnings=%v", files, err, warnings)
	}
}

func TestLatestTraceIncludesHTTPRetriesAndRawBodies(t *testing.T) {
	root := newProject(t)
	const success = "  " + `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"extra":"foreign"}` + "\n"
	const retry = "upstream busy\xff\n"
	var count atomic.Int32
	incoming := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		incoming <- string(body)
		w.Header().Add("Set-Cookie", "session=test")
		w.Header().Add("Set-Cookie", "other=example")
		switch count.Add(1) {
		case 1:
			w.WriteHeader(503)
			io.WriteString(w, retry)
		case 2:
			io.WriteString(w, success)
		default:
			w.WriteHeader(400)
			io.WriteString(w, "invalid input")
		}
	}))
	defer server.Close()
	t.Setenv("TEST_TRACE_KEY", "example-key")
	retries := 1
	writeJSON(t, filepath.Join(root, ".agents/workspace.yaml"), protocol.Config{Model: "test", BaseURL: server.URL, APIKeyEnv: "TEST_TRACE_KEY", ModelMaxRetries: &retries})
	instance, err := Open(t.Context(), root, protocol.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	first, err := instance.Execute(t.Context(), "question")
	if err != nil {
		t.Fatal(err)
	}
	records := readTrace(t, root, first.RunID)
	var attempts []traceRecord
	for _, r := range records {
		if r.Type == "http_attempt" {
			attempts = append(attempts, r)
		}
	}
	if len(attempts) != 2 {
		t.Fatalf("attempts=%d", len(attempts))
	}
	for i, record := range attempts {
		a := record.HTTP
		if record.RequestID != first.Steps[0].RequestID || a.Attempt != i+1 || a.RequestBody != <-incoming ||
			a.RequestHeaders.Get("Authorization") != "Bearer example-key" || a.RequestHeaders.Get("Content-Length") == "" ||
			a.URL != server.URL+"/chat/completions" || a.Method != "POST" ||
			!slices.Equal(a.ResponseHeaders.Values("Set-Cookie"), []string{"session=test", "other=example"}) ||
			(i == 0 && string(a.ResponseBodyBase64) != retry) || (i == 1 && a.ResponseBody != success) || a.StatusCode != []int{503, 200}[i] {
			t.Fatalf("bad attempt %d: %+v", i, a)
		}
	}
	second, err := instance.Execute(t.Context(), "follow up")
	if err == nil {
		t.Fatal("expected upstream error")
	}
	records = readTrace(t, root, second.RunID)
	if len(records) != 6 || records[3].HTTP.ResponseBody != "invalid input" || records[4].RawResponse != "invalid input" || records[4].Error == "" || records[5].Type != "run_ended" {
		t.Fatalf("lost failure: %+v", records)
	}
	raw, err := os.ReadFile(filepath.Join(root, ".agents/state/history.ndjson"))
	if err != nil || bytes.Contains(raw, []byte("example-key")) {
		t.Fatalf("credentials in history or read error: %v", err)
	}
}
