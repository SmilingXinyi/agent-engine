package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentskill "github.com/SmilingXinyi/agent-engine/agent-skill"
	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	cliprot "github.com/SmilingXinyi/agent-engine/cli/protocol"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

type cliProvider func(context.Context, aiprot.ModelRequest) (aiprot.ModelResponse, error)

func (cliProvider) Name() string { return "cli-test" }
func (provider cliProvider) Generate(ctx context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
	return provider(ctx, request)
}

func project(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := workspace.Init(root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agents/workspace.yaml"), []byte("{\"model\":\"test\"}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agents/tools.yaml"), []byte("{\"builtinTools\":{\"write_file\":{}}}"), 0600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestDisplaySeparatesCompressionUsage(t *testing.T) {
	var output bytes.Buffer
	display := runDisplay{output: &output}
	var options protocol.OpenOptions
	display.attach(&options)
	respond := func(purpose string, input int, elapsed time.Duration) {
		t.Helper()
		info := protocol.ModelResponseInfo{ResponseInfo: aiprot.ResponseInfo{
			Request: aiprot.ModelRequest{
				Metadata: map[string]string{compressionprot.MetadataPurpose: purpose},
				Messages: []aiprot.Message{aiprot.TextMessage(aiprot.RoleUser, "question")},
			},
			Response: aiprot.ModelResponse{
				Message: aiprot.TextMessage(aiprot.RoleAssistant, "response "+purpose),
				Usage:   aiprot.Usage{InputTokens: input, OutputTokens: 2, ReasoningTokens: 1, TotalTokens: input + 2},
			},
			Duration: elapsed,
		}}
		if err := options.OnModelResponse(t.Context(), info); err != nil {
			t.Fatal(err)
		}
	}
	respond(compressionprot.PurposeSummary, 100, time.Second)
	respond("", 10, 3*time.Second)
	respond(compressionprot.PurposeToolResultSummary, 200, time.Second)
	display.finish(loopprot.Result{}, nil, 5*time.Second)
	got := output.String()
	if !strings.Contains(got, "model 3s · tools") || !strings.Contains(got, "[tokens] context estimate") ||
		!strings.Contains(got, "provider input 10 · output 2 · reasoning 1 · total 12\n") ||
		!strings.Contains(got, "[compression] calls 2 · model 2s · provider input 300 · output 4 · reasoning 2 · total 304\n") ||
		strings.Contains(got, "_summary") {
		t.Fatalf("mixed summary and ordinary output: %s", got)
	}
	output.Reset()
	display.reset()
	respond(compressionprot.PurposeSummary, 25, time.Second)
	display.finish(loopprot.Result{}, errors.New("summary failed"), time.Second)
	if strings.Contains(output.String(), "[tokens]") || !strings.Contains(output.String(), "[compression] calls 1 · model 1s · provider input 25") {
		t.Fatalf("missing or stale usage after summary failure: %s", output.String())
	}
}

func TestThinkingBlockOnlyForOrdinarySuccessfulResponses(t *testing.T) {
	var output bytes.Buffer
	display := runDisplay{output: &output}
	var options protocol.OpenOptions
	display.attach(&options)
	respond := func(metadata map[string]string, reasoning string, err error) {
		t.Helper()
		info := protocol.ModelResponseInfo{ResponseInfo: aiprot.ResponseInfo{
			Request: aiprot.ModelRequest{Metadata: metadata},
			Response: aiprot.ModelResponse{Message: aiprot.Message{Role: aiprot.RoleAssistant, Parts: []aiprot.ContentPart{
				{Type: aiprot.ContentReasoning, Text: reasoning},
				{Type: aiprot.ContentText, Text: "answer"},
			}}},
			Error: err,
		}}
		if err := options.OnModelResponse(t.Context(), info); err != nil {
			t.Fatal(err)
		}
	}
	respond(map[string]string{compressionprot.MetadataPurpose: compressionprot.PurposeSummary}, "summary", nil)
	respond(map[string]string{protocol.GuardianMetadataKey: "review"}, "internal", nil)
	respond(nil, "partial", context.Canceled)
	respond(nil, " \t\n", nil)
	respond(nil, "第一步\n\x1b[31m第二步\n", nil)
	if got, want := output.String(), "answer\n[thinking]\n  │ 第一步\n  │ \\x1b[31m第二步\nanswer\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestInitAndArgumentErrors(t *testing.T) {
	root := t.TempDir()
	var output bytes.Buffer
	for range 2 {
		if err := Run(t.Context(), []string{"init", root}, cliprot.Options{Input: io.NopCloser(strings.NewReader("")), Output: &output}); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(output.String(), ".agents/state/") {
		t.Fatal(output.String())
	}
	for _, args := range [][]string{nil, {"invalid"}, {"chat", "--approval", "invalid", root}, {"chat", root, "extra"}} {
		if err := Run(t.Context(), args, cliprot.Options{Input: io.NopCloser(strings.NewReader("")), Output: &output}); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestAllWarnsBeforeChat(t *testing.T) {
	t.Setenv("AGENT_LLM_BASE_URL", "http://127.0.0.1:1/v1")
	var output bytes.Buffer
	options := cliprot.Options{Input: io.NopCloser(strings.NewReader("/exit\n")), Output: &output}
	if err := Run(t.Context(), []string{"chat", "--approval", "all", project(t)}, options); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "--approval all skips confirmation") {
		t.Fatal(output.String())
	}
}

func TestVersionCommand(t *testing.T) {
	var output bytes.Buffer
	options := cliprot.Options{Input: io.NopCloser(strings.NewReader("")), Output: &output}
	if err := Run(t.Context(), []string{"--version"}, options); err != nil {
		t.Fatal(err)
	}
	if output.String() != version+"\n" {
		t.Fatalf("--version printed %q, want %q", output.String(), version+"\n")
	}
	for _, args := range [][]string{{"version"}, {"--version", "extra"}} {
		if err := Run(t.Context(), args, options); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	output.Reset()
	if err := Run(t.Context(), []string{"help"}, options); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "agent-engine --version") {
		t.Fatal(output.String())
	}
}

func TestChatConfigSkillAndProjectSkill(t *testing.T) {
	root := project(t)
	skills := filepath.Join(root, ".agents", "skills")
	if err := os.Mkdir(filepath.Join(skills, "check-links"), 0700); err != nil {
		t.Fatal(err)
	}
	builtin, err := agentskill.Parse(configSkillSource)
	if err != nil {
		t.Fatal(err)
	}
	call := func(id, name, arguments string) aiprot.ModelResponse {
		toolCall := aiprot.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(arguments)}
		return aiprot.ModelResponse{Message: aiprot.Message{Role: aiprot.RoleAssistant, Parts: []aiprot.ContentPart{{Type: aiprot.ContentToolCall, ToolCall: &toolCall}}}}
	}
	requests := 0
	options := protocol.OpenOptions{Provider: cliProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		requests++
		system := request.Messages[0].Text()
		if !strings.Contains(system, builtin.Description) || strings.Contains(system, builtin.Body) ||
			(strings.Contains(system, "Check local links") != (requests >= 4)) {
			t.Errorf("unexpected skill listing on request %d: %s", requests, system)
		}
		switch requests {
		case 1:
			return call("config", "get_skill", `{"name":"agent-engine-config"}`), nil
		case 2:
			results := request.Messages[len(request.Messages)-1].ToolResults()
			if len(results) != 1 || results[0].Text() != builtin.Body {
				t.Errorf("expected full built-in instructions, got %v", results)
			}
			return call("install", "write_file", `{"path":".agents/skills/check-links/SKILL.md","content":"---\nname: check-links\ndescription: Check local links\n---\nInspect link targets."}`), nil
		case 4:
			return call("project", "get_skill", `{"name":"check-links"}`), nil
		case 5:
			results := request.Messages[len(request.Messages)-1].ToolResults()
			if len(results) != 1 || !strings.Contains(results[0].Text(), "Inspect link targets.") {
				t.Errorf("unexpected project skill: %v", results)
			}
		}
		return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, "done")}, nil
	})}
	var output bytes.Buffer
	for _, input := range []string{"安装 check-links skill\ny\n/exit\n", "检查链接\n/exit\n"} {
		if err := chat(t.Context(), root, options, io.NopCloser(strings.NewReader(input)), &output, nil); err != nil {
			t.Fatal(err)
		}
	}
	if requests != 5 || !strings.Contains(output.String(), "Execute write_file") || strings.Contains(output.String(), "Execute get_skill") {
		t.Fatal(output.String())
	}
	local, err := agentskill.Load(skills)
	if err != nil || len(local) != 1 || local[0].Name != "check-links" {
		t.Fatalf("local skills=%v err=%v", local, err)
	}
}

func TestChatRejectsDuplicateConfigSkill(t *testing.T) {
	root := project(t)
	path := filepath.Join(root, ".agents/skills/SKILL.md")
	if err := os.WriteFile(path, []byte(configSkillSource), 0600); err != nil {
		t.Fatal(err)
	}
	options := protocol.OpenOptions{Provider: cliProvider(nil)}
	err := chat(t.Context(), root, options, io.NopCloser(strings.NewReader("/exit\n")), io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), `duplicate skill "agent-engine-config"`) {
		t.Fatalf("unexpected error: %v", err)
	}
	// The host chooses which built-ins to supply. The same project opens
	// without a name conflict outside the CLI.
	instance, err := workspace.Open(t.Context(), root, options)
	if err != nil {
		t.Fatal(err)
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestChatCompressCommand(t *testing.T) {
	root := project(t)
	summaries := 0
	options := protocol.OpenOptions{Provider: cliProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		if request.Metadata["compression_purpose"] == "conversation_summary" {
			summaries++
			return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, `{"user_goal":"work","decisions":"","key_facts":"","open_items":"","agreements":"","keep_recent_rounds":0}`), Complete: true}, nil
		}
		return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, "done"), Complete: true}, nil
	})}
	var output bytes.Buffer
	input := io.NopCloser(strings.NewReader("/help\n/compress\nwork\n/compress\n/exit\n"))
	if err := chat(t.Context(), root, options, input, &lockedWriter{writer: &output}, nil); err != nil {
		t.Fatal(err)
	}
	if summaries != 1 || !strings.Contains(output.String(), "/compress") || !strings.Contains(output.String(), "Context compressed") {
		t.Fatalf("summaries=%d output=%s", summaries, output.String())
	}
}

func TestChatConfirmationHistoryAndReset(t *testing.T) {
	root := project(t)
	requests := 0
	options := protocol.OpenOptions{Provider: cliProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		requests++
		if requests == 1 {
			call := aiprot.ToolCall{ID: "write", Name: "write_file", Arguments: json.RawMessage("{\"path\":\"note\",\"content\":\"hello\"}")}
			return aiprot.ModelResponse{Message: aiprot.Message{Role: aiprot.RoleAssistant, Parts: []aiprot.ContentPart{{Type: aiprot.ContentToolCall, ToolCall: &call}}}}, nil
		}
		return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, "done")}, nil
	})}
	var output bytes.Buffer
	input := io.NopCloser(strings.NewReader("/help\nwrite a note\ny\n/history\n/reset\nn\n/history\n/reset\ny\n/history\n/exit\n"))
	if err := chat(t.Context(), root, options, input, &lockedWriter{writer: &output}, nil); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(root, "note"))
	if err != nil || string(content) != "hello" {
		t.Fatalf("content=%s err=%v", content, err)
	}
	if !strings.Contains(output.String(), "Execute write_file") || !strings.Contains(output.String(), "Context reset.") ||
		!strings.Contains(output.String(), "tokens ~") || !strings.Contains(output.String(), "tool definitions ~") || strings.Contains(output.String(), "[system]") {
		t.Fatal(output.String())
	}
	reopened, err := workspace.Open(t.Context(), root, options)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if len(reopened.History()) != 0 {
		t.Fatal("reset did not persist")
	}
	log, err := os.ReadFile(filepath.Join(root, ".agents/state/history.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(log, []byte("\"type\":\"context_reset\"")) != 1 {
		t.Fatal("reset denial was ignored")
	}
}

func TestChatModelPickerSwitchesSubsequentRequests(t *testing.T) {
	t.Setenv("AGENT_LLM_BASE_URL", "")
	root := project(t)
	path := filepath.Join(root, ".agents/workspace.yaml")
	const config = "model: deepseek-flash\n"
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var models, prompts []string
	options := protocol.OpenOptions{Provider: cliProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		var visible []string
		for _, message := range request.Messages {
			if message.Role == aiprot.RoleUser {
				visible = append(visible, message.Text())
			}
		}
		if len(visible) == 0 {
			return aiprot.ModelResponse{}, errors.New("request has no user prompt")
		}
		prompts = append(prompts, visible[len(visible)-1])
		if !slices.Equal(visible, prompts) {
			return aiprot.ModelResponse{}, fmt.Errorf("model switch changed conversation history: %v, want %v", visible, prompts)
		}
		models = append(models, request.Model)
		return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, "done")}, nil
	})}
	var output bytes.Buffer
	input := io.NopCloser(strings.NewReader(
		"/model\n2\nfirst\n/model unavailable\n/model\n\nsecond\n/model deepseek-flash\nthird\n/model deepseek-v4-pro\nfourth\n/exit\n",
	))
	if err := chat(t.Context(), root, options, input, &lockedWriter{writer: &output}, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(models, []string{"deepseek-v4-pro", "deepseek-v4-pro", "deepseek-flash", "deepseek-v4-pro"}) ||
		!slices.Equal(prompts, []string{"first", "second", "third", "fourth"}) {
		t.Fatalf("models=%v prompts=%v output=%s", models, prompts, output.String())
	}
	if !strings.Contains(output.String(), "1. deepseek-flash (current)") ||
		!strings.Contains(output.String(), "2. deepseek-v4-pro (current)") ||
		!strings.Contains(output.String(), "choose an available model with /model") {
		t.Fatal(output.String())
	}
	saved, err := os.ReadFile(path)
	if err != nil || string(saved) != config {
		t.Fatalf("session model changed workspace config: %s, %v", saved, err)
	}
}

func TestActiveModelCommandStaysOutOfSteeringAndQueue(t *testing.T) {
	var output bytes.Buffer
	turns := chatTurns{model: "deepseek-flash", models: []string{"deepseek-flash", "deepseek-v4-pro"}, output: &output}
	steering := new(loopprot.Steering)
	var late []string
	turns.activeInput(steering, inputLine{text: "/model", queued: true}, &late, nil)
	if !turns.pickModel || turns.model != "deepseek-flash" {
		t.Fatalf("picker was not deferred: %+v", turns)
	}
	turns.activeInput(steering, inputLine{text: "/model deepseek-v4-pro"}, &late, nil)
	if turns.model != "deepseek-v4-pro" || turns.pickModel || len(turns.queue) != 0 || len(late) != 0 || len(steering.Unapplied()) != 0 {
		t.Fatalf("model command leaked into turn input: %+v", turns)
	}
}

func TestConfirmationEOFAndCancelledInputAreNotApproved(t *testing.T) {
	for _, eof := range []bool{true, false} {
		reader, writer := io.Pipe()
		prompts := newChatInput(reader, io.Discard)
		ctx, cancel := context.WithCancel(t.Context())
		finished := make(chan error, 1)
		go func() {
			decision, err := terminalConfirmation(prompts, io.Discard)(ctx, loopprot.ToolConfirmationInfo{})
			if decision.Approved {
				finished <- errors.New("unexpected approval")
				return
			}
			finished <- err
		}()
		if eof {
			writer.Close()
		} else {
			cancel()
		}
		select {
		case err := <-finished:
			if err == nil {
				t.Fatal("expected input failure")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("confirmation stuck")
		}
		if !eof {
			go func() { _, _ = io.WriteString(writer, "next prompt\n") }()
			select {
			case line := <-prompts.lines:
				if line.text != "next prompt" {
					t.Fatal(line)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("cancelled confirmation consumed future input")
			}
		}
		cancel()
		prompts.Close()
		writer.Close()
	}
}

type observingWriter struct {
	mu      sync.Mutex
	buffer  bytes.Buffer
	updates chan string
}

func (writer *observingWriter) Write(content []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	count, err := writer.buffer.Write(content)
	select {
	case writer.updates <- string(content):
	default:
	}
	return count, err
}
func waitOutput(t *testing.T, writer *observingWriter, text string) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case update := <-writer.updates:
			if strings.Contains(update, text) {
				return
			}
		case <-timer.C:
			t.Fatalf("missing output %q", text)
		}
	}
}

func TestInterruptCancelsRunThenAcceptsNextPrompt(t *testing.T) {
	root := project(t)
	reader, writer := io.Pipe()
	defer writer.Close()
	signals := make(chan os.Signal, 2)
	output := &observingWriter{updates: make(chan string, 50)}
	started := make(chan struct{})
	requests := 0
	options := protocol.OpenOptions{Provider: cliProvider(func(ctx context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		requests++
		if requests == 1 {
			close(started)
			<-ctx.Done()
			return aiprot.ModelResponse{}, ctx.Err()
		}
		if len(request.Messages) != 3 || request.Messages[1].Text() != "first" || request.Messages[2].Text() != "second" {
			t.Errorf("lost cancelled prompt: %+v", request.Messages)
		}
		return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, "continued")}, nil
	})}
	finished := make(chan error, 1)
	go func() { finished <- chat(t.Context(), root, options, reader, output, signals) }()
	if _, err := io.WriteString(writer, "first\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("model not started")
	}
	signals <- os.Interrupt
	waitOutput(t, output, "[run] cancelled")
	if _, err := io.WriteString(writer, "second\n"); err != nil {
		t.Fatal(err)
	}
	waitOutput(t, output, "[run] model reply ended")
	if _, err := io.WriteString(writer, "/exit\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("chat did not exit")
	}
	if requests != 2 {
		t.Fatal(requests)
	}
}

func TestEOFOrIdleInterruptClosesWorkspace(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		root := project(t)
		reader, writer := io.Pipe()
		output := &observingWriter{updates: make(chan string, 20)}
		signals := make(chan os.Signal, 1)
		options := protocol.OpenOptions{Provider: cliProvider(func(context.Context, aiprot.ModelRequest) (aiprot.ModelResponse, error) {
			t.Error("idle chat called model")
			return aiprot.ModelResponse{}, nil
		})}
		finished := make(chan error, 1)
		go func() { finished <- chat(t.Context(), root, options, reader, output, signals) }()
		waitOutput(t, output, "Workspace ready")
		if interrupt {
			signals <- os.Interrupt
		} else {
			writer.Close()
		}
		select {
		case err := <-finished:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("chat did not exit")
		}
		writer.Close()
		instance, err := workspace.Open(t.Context(), root, options)
		if err != nil {
			t.Fatal("workspace lock leaked", err)
		}
		if err := instance.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// Exercise the exported runner, including output hooks and workspace ownership.
func TestRunChatLifecycle(t *testing.T) {
	root := project(t)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"choices":[{"message":{"role":"assistant","reasoning_content":"Choose a greeting","content":"hello from model"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	t.Setenv("AGENT_LLM_BASE_URL", server.URL+"/v1")
	t.Setenv("AGENT_LLM_TOKEN", "")
	t.Setenv("AGENT_LLM_API_KEY", "")
	var output bytes.Buffer
	input := &ownedInput{Reader: strings.NewReader("hello\n/exit\n")}
	if err := Run(t.Context(), []string{"chat", root}, cliprot.Options{Input: input, Output: &output}); err != nil {
		t.Fatal(err)
	}
	if !input.closed || !strings.Contains(output.String(), "[thinking]\n  │ Choose a greeting\nhello from model") || !strings.Contains(output.String(), "[run] model reply ended") {
		t.Fatalf("closed=%t output=%s", input.closed, output.String())
	}
	instance, err := workspace.Open(t.Context(), root, protocol.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	if len(instance.History()) != 2 {
		t.Fatalf("history=%v", instance.History())
	}
}

type ownedInput struct {
	*strings.Reader
	closed bool
}

func (input *ownedInput) Close() error { input.closed = true; return nil }

func TestRunValidatesStreams(t *testing.T) {
	for _, options := range []cliprot.Options{{}, {Input: io.NopCloser(strings.NewReader(""))}, {Output: io.Discard}} {
		if err := Run(t.Context(), []string{"init", t.TempDir()}, options); err == nil {
			t.Fatal("accepted missing stream")
		}
	}
}

func TestContinueReplaysHistoryWithoutModelRequest(t *testing.T) {
	root := project(t)
	session, err := workspace.Open(t.Context(), root, protocol.OpenOptions{
		Provider: cliProvider(func(context.Context, aiprot.ModelRequest) (aiprot.ModelResponse, error) {
			return aiprot.ModelResponse{Message: aiprot.Message{Role: aiprot.RoleAssistant, Parts: []aiprot.ContentPart{
				{Type: aiprot.ContentReasoning, Text: "saved reasoning"},
				{Type: aiprot.ContentText, Text: "saved reply"},
			}}}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.Execute(t.Context(), "saved prompt"); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_LLM_BASE_URL", "http://127.0.0.1:1/v1")
	for _, args := range [][]string{{"-c", root}, {"chat", "-c", root}} {
		var output bytes.Buffer
		if err := Run(t.Context(), args, cliprot.Options{Input: io.NopCloser(strings.NewReader("/exit\n")), Output: &output}); err != nil {
			t.Fatal(err)
		}
		transcript := output.String()
		if !strings.Contains(transcript, "[user] saved prompt\n[thinking]\n  │ saved reasoning\n[assistant] saved reply") || strings.Contains(transcript, "[run]") {
			t.Fatal(transcript)
		}
	}
}

func TestChatOnlyDisablesThinkingOnCompressionRequests(t *testing.T) {
	root := project(t)
	config := `model: qwen-test
reasoningEffort: high
providerOptions:
  enable_thinking: true
maxHistoryRounds: 1
compression:
  keepRecentRounds: 1
`
	if err := os.WriteFile(filepath.Join(root, ".agents/workspace.yaml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var summaries atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if payload["response_format"] != nil {
			summaries.Add(1)
			if payload["enable_thinking"] != false || payload["reasoning_effort"] != nil || payload["chat_template_kwargs"] != nil {
				t.Errorf("unexpected summary options: %v", payload)
			}
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{}"},"finish_reason":"length"}],"usage":{"prompt_tokens":40,"completion_tokens":2,"total_tokens":42}}`)
			return
		}
		if payload["enable_thinking"] != true || payload["reasoning_effort"] != "high" {
			t.Errorf("changed main request: %v", payload)
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`)
	}))
	defer server.Close()
	t.Setenv("AGENT_LLM_BASE_URL", server.URL)
	var output bytes.Buffer
	if err := Run(t.Context(), []string{"chat", root}, cliprot.Options{Input: io.NopCloser(strings.NewReader("first\nsecond\n/exit\n")), Output: &output}); err != nil {
		t.Fatal(err)
	}
	if summaries.Load() != 2 || !strings.Contains(output.String(), "[compression] calls 2") ||
		!strings.Contains(output.String(), "provider input 80 · output 4 · reasoning 0 · total 84") ||
		strings.Count(output.String(), "provider input 10 · output 2 · reasoning 0 · total 12") != 2 {
		t.Fatal(output.String())
	}
}

func TestModelRetryConfigurationAndDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name                       string
		status, retries, wantCalls int
	}{
		{"bad request", http.StatusBadRequest, 2, 1},
		{"temporary failure", http.StatusServiceUnavailable, 2, 2},
		{"disabled retries", http.StatusServiceUnavailable, 0, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := project(t)
			config := fmt.Sprintf("model: test\nmodelMaxRetries: %d\nreasoningEffort: low\nproviderOptions:\n  thinking: {type: disabled}\n", test.retries)
			if err := os.WriteFile(filepath.Join(root, ".agents/workspace.yaml"), []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload struct {
					ReasoningEffort string            `json:"reasoning_effort"`
					Thinking        map[string]string `json:"thinking"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.ReasoningEffort != "low" || payload.Thinking["type"] != "disabled" {
					t.Errorf("model payload=%+v err=%v", payload, err)
				}
				w.Header().Set("Content-Type", "application/json")
				if attempts.Add(1) == 1 || test.status == http.StatusBadRequest {
					w.WriteHeader(test.status)
					io.WriteString(w, `{"error":{"message":"private provider details (request_id: sample-upstream-id)"}}`)
					return
				}
				io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"retry worked"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`)
			}))
			defer server.Close()
			t.Setenv("AGENT_LLM_BASE_URL", server.URL)
			var output bytes.Buffer
			if err := Run(t.Context(), []string{"chat", root}, cliprot.Options{Input: io.NopCloser(strings.NewReader("test prompt\n/exit\n")), Output: &output}); err != nil {
				t.Fatal(err)
			}
			if int(attempts.Load()) != test.wantCalls {
				t.Fatalf("attempts=%d output=%s", attempts.Load(), output.String())
			}
			transcript := output.String()
			if test.wantCalls == 2 {
				if !strings.Contains(transcript, "retry worked") || !strings.Contains(transcript, "provider input 10") {
					t.Fatal(transcript)
				}
			} else {
				if !strings.Contains(transcript, "model=test api=chat_completions") ||
					!strings.Contains(transcript, fmt.Sprintf("attempts=1 HTTP %d request_id=sample-upstream-id", test.status)) ||
					strings.Contains(transcript, "private provider details") {
					t.Fatal(transcript)
				}
			}
		})
	}
}

func TestRunConfigurePreviewsAndApplies(t *testing.T) {
	root := project(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		proposal := `{"files":{"prompt.md":"Follow the project instructions.\n","mcp.json":"{\"mcpServers\":{\"example\":{\"disabled\":true}}}\n"},"missing":["Configure the MCP address before enabling it."]}`
		response := map[string]any{"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": proposal}, "finish_reason": "stop"}}}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	t.Setenv("AGENT_LLM_BASE_URL", server.URL)
	for _, test := range []struct{ answer, content string }{{"n\n", ""}, {"y\n", "Follow the project instructions.\n"}} {
		var output bytes.Buffer
		if err := Run(t.Context(), []string{"configure", root}, cliprot.Options{Input: io.NopCloser(strings.NewReader(test.answer)), Output: &output}); err != nil {
			t.Fatal(err)
		}
		transcript := output.String()
		if !strings.Contains(transcript, "Needs input · Configure the MCP address") ||
			!strings.Contains(transcript, "+ Follow the project instructions.") {
			t.Fatal(transcript)
		}
		content, err := os.ReadFile(filepath.Join(root, ".agents/prompt.md"))
		if err != nil || string(content) != test.content {
			t.Fatalf("prompt=%q err=%v", content, err)
		}
	}
	content, err := os.ReadFile(filepath.Join(root, ".agents/mcp.json"))
	if err != nil || !strings.Contains(string(content), `"example":{"disabled":true}`) || requests.Load() != 2 {
		t.Fatalf("MCP=%q requests=%d err=%v", content, requests.Load(), err)
	}
}

func TestChatShellPurposeApprovalAndHistory(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is unavailable")
	}
	for _, test := range []struct {
		name, answer, status string
	}{
		{name: "approve", answer: "y", status: "succeeded"},
		{name: "auto", status: "succeeded"},
		{name: "deny", answer: "n", status: "denied"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := project(t)
			if err := os.WriteFile(filepath.Join(root, ".agents/tools.yaml"), []byte("builtinTools: {shell: {}}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			const purpose = "验证工作区可以生成结果文件"
			const command = "printf verified > review-note"
			params := map[string]string{"command": command, "purpose": purpose}
			auto := test.name == "auto"
			if auto {
				params["risk_level"] = "low"
			}
			arguments, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			requests, reviews := 0, 0
			options := protocol.OpenOptions{Provider: cliProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
				if request.Metadata[protocol.GuardianMetadataKey] != "" {
					reviews++
					return aiprot.ModelResponse{Complete: true, Message: aiprot.TextMessage(aiprot.RoleAssistant, `{"outcome":"allow","rationale":"internal review"}`)}, nil
				}
				requests++
				if requests == 1 {
					if len(request.Tools) != 2 || request.Tools[0].Name != "shell" || request.Tools[1].Name != "get_skill" {
						t.Fatalf("tools=%v", request.Tools)
					}
					var schema struct {
						Required []string `json:"required"`
					}
					if err := json.Unmarshal(request.Tools[0].InputSchema, &schema); err != nil ||
						!slices.Contains(schema.Required, "purpose") || !slices.Contains(schema.Required, "command") {
						t.Fatalf("schema=%s err=%v", request.Tools[0].InputSchema, err)
					}
					call := aiprot.ToolCall{ID: "shell-test", Name: "shell", Arguments: arguments}
					return aiprot.ModelResponse{Message: aiprot.Message{Role: aiprot.RoleAssistant, Parts: []aiprot.ContentPart{{Type: aiprot.ContentToolCall, ToolCall: &call}}}}, nil
				}
				return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, "done")}, nil
			})}
			if auto {
				options.Approval = protocol.ApprovalAuto
			}
			var output bytes.Buffer
			input := io.NopCloser(strings.NewReader("check Shell\n" + test.answer + "\n/exit\n"))
			if err := chat(t.Context(), root, options, input, &output, nil); err != nil {
				t.Fatal(err)
			}
			transcript := output.String()
			approval := "Execute shell · " + purpose + "\nCommand: \"" + command + "\""
			if strings.Contains(transcript, approval) == auto || strings.Contains(transcript, "internal review") || (auto && reviews != 1) ||
				!strings.Contains(transcript, "[tool] shell · "+purpose+" · "+test.status+" · ") {
				t.Fatal(transcript)
			}
			content, err := os.ReadFile(filepath.Join(root, "review-note"))
			if test.status == "succeeded" {
				if err != nil || string(content) != "verified" {
					t.Fatalf("file=%q err=%v", content, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("denied Shell modified workspace: %v", err)
			}

			output.Reset()
			input = io.NopCloser(strings.NewReader("/exit\n"))
			if err := chat(t.Context(), root, options, input, &output, nil, chatDisplayOptions{resume: true}); err != nil {
				t.Fatal(err)
			}
			if requests != 2 || !strings.Contains(output.String(), "[tool] shell · "+purpose) {
				t.Fatalf("requests=%d transcript=%s", requests, output.String())
			}
		})
	}
}

func TestToolLabelForLegacyShellCall(t *testing.T) {
	call := aiprot.ToolCall{Name: "shell", Arguments: json.RawMessage(`{"command":"git status"}`)}
	if label := toolLabel(call); label != "shell - git" {
		t.Fatalf("legacy shell label = %q", label)
	}
}

func TestVerboseSystemPromptOnlyWithEmptyHistory(t *testing.T) {
	var output bytes.Buffer
	options := protocol.OpenOptions{Provider: cliProvider(func(context.Context, aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, "done")}, nil
	})}
	input := io.NopCloser(strings.NewReader("first\nsecond\n/reset\ny\nfresh\n/exit\n"))
	if err := chat(t.Context(), project(t), options, input, &lockedWriter{writer: &output}, nil, chatDisplayOptions{verbose: true}); err != nil {
		t.Fatal(err)
	}
	if strings.Count(output.String(), "[system] You are a local workspace assistant.") != 2 {
		t.Fatal(output.String())
	}
}
