package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	wire "github.com/SmilingXinyi/agent-engine/cli/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

func machineProject(t *testing.T) string {
	t.Helper()
	root := project(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string
				Content string
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			t.Errorf("request: %v", err)
			http.Error(w, "bad", 400)
			return
		}
		last := req.Messages[len(req.Messages)-1]
		w.Header().Set("Content-Type", "application/json")
		if last.Role == "user" && last.Content == "write" {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"file","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"note\",\"content\":\"changed\"}"}}]},"finish_reason":"tool_calls"}]}`)
			return
		}
		if last.Content == "fail" {
			http.Error(w, "private body", 400)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": last.Content}, "finish_reason": "stop"}}})
	}))
	t.Cleanup(server.Close)
	t.Setenv("AGENT_LLM_BASE_URL", server.URL+"/v1")
	t.Setenv("AGENT_LLM_TOKEN", "test-secret")
	return root
}

type rpcPipe struct {
	writer *io.PipeWriter
	lines  chan string
	done   chan error
}

func startRPC(t *testing.T, root string) *rpcPipe {
	t.Helper()
	input, writer := io.Pipe()
	reader, output := io.Pipe()
	p := &rpcPipe{writer: writer, lines: make(chan string, 64), done: make(chan error, 1)}
	go func() {
		err := Run(t.Context(), []string{"rpc", root}, wire.Options{Input: input, Output: output})
		output.Close()
		p.done <- err
	}()
	go func() {
		defer close(p.lines)
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			p.lines <- scanner.Text()
		}
	}()
	t.Cleanup(func() { writer.Close(); reader.Close() })
	return p
}

func (p *rpcPipe) send(t *testing.T, line string) {
	t.Helper()
	if _, err := fmt.Fprintln(p.writer, line); err != nil {
		t.Fatal(err)
	}
}

func (p *rpcPipe) next(t *testing.T) wire.RPCMessage {
	t.Helper()
	for {
		select {
		case line, open := <-p.lines:
			var msg wire.RPCMessage
			if !open || protocol.DecodeJSON([]byte(line), &msg) != nil || msg.JSONRPC != "2.0" || strings.Contains(line, "test-secret") {
				t.Fatalf("unexpected output: %s", line)
			}
			if msg.Method != "turn/event" {
				return msg
			}
			var event wire.TurnEvent
			if protocol.DecodeJSON(msg.Params, &event) != nil || event.RunID == "" || event.Step < 1 {
				t.Fatalf("event: %s", line)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timeout reading RPC response")
		}
	}
}

func (p *rpcPipe) close(t *testing.T) {
	t.Helper()
	p.writer.Close()
	select {
	case err := <-p.done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("workspace did not close")
	}
}

const hello = `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":1,"confirmTool":true}}`
const writeRequest = `{"jsonrpc":"2.0","id":"write","method":"turn/run","params":{"prompt":"write"}}`

func TestRPCContextTracksCompletedTurn(t *testing.T) {
	root := machineProject(t)
	p := startRPC(t, root)
	p.send(t, hello)
	if msg := p.next(t); msg.Error != nil {
		t.Fatal(msg.Error)
	}
	p.send(t, `{"jsonrpc":"2.0","id":1,"method":"context/get","params":{}}`)
	var initial struct {
		Total int `json:"total"`
	}
	if err := json.Unmarshal(p.next(t).Result, &initial); err != nil || initial.Total == 0 {
		t.Fatalf("initial: %+v %v", initial, err)
	}
	p.send(t, `{"jsonrpc":"2.0","id":2,"method":"turn/run","params":{"prompt":"hello"}}`)
	var result wire.TurnResult
	if err := json.Unmarshal(p.next(t).Result, &result); err != nil || result.Context == nil || result.Context.Total <= initial.Total {
		t.Fatalf("turn: %+v %v", result, err)
	}
	p.send(t, `{"jsonrpc":"2.0","id":3,"method":"context/get","params":{}}`)
	var current struct {
		Total int `json:"total"`
	}
	if err := json.Unmarshal(p.next(t).Result, &current); err != nil || current.Total != result.Context.Total {
		t.Fatalf("current: %+v %v", current, err)
	}
	p.close(t)
}

func TestRPCValidationAndWorkspaceOwnership(t *testing.T) {
	root := machineProject(t)
	p := startRPC(t, root)
	for _, tc := range []struct {
		line string
		code int
	}{
		{"bad", -32700},
		{`[]`, -32600},
		{writeRequest, -32000},
		{`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":99}}`, -32602},
		{hello, 0},
		{hello, -32000},
		{`{"jsonrpc":"2.0","id":3,"method":"nope"}`, -32601},
		{`{"jsonrpc":"2.0","id":4,"method":"turn/run","params":{"prompt":" ","unexpected":true}}`, -32602},
	} {
		p.send(t, tc.line)
		response := p.next(t)
		code := 0
		if response.Error != nil {
			code = response.Error.Code
		}
		if code != tc.code {
			t.Fatalf("%s: got %d", tc.line, code)
		}
	}
	other := startRPC(t, root)
	other.send(t, hello)
	if msg := other.next(t); msg.Error == nil || msg.Error.Code != -32002 {
		t.Fatal(msg)
	}
	other.close(t)
	p.send(t, writeRequest)
	if msg := p.next(t); msg.Method != "tool/confirm" {
		t.Fatal(msg)
	}
	p.close(t)
	instance, err := workspace.Open(t.Context(), root, protocol.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	instance.Close()
	if _, err := os.Stat(filepath.Join(root, "note")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("EOF approved a write")
	}
}

func TestRPCCancelAndLateApproval(t *testing.T) {
	root := machineProject(t)
	p := startRPC(t, root)
	p.send(t, hello)
	if msg := p.next(t); msg.Error != nil {
		t.Fatal(msg.Error)
	}
	p.send(t, writeRequest)
	first := p.next(t)
	if first.Method != "tool/confirm" {
		t.Fatal(first)
	}
	p.send(t, `{"jsonrpc":"2.0","id":{"bad":true},"result":{"approved":true}}`)
	p.send(t, `{"jsonrpc":"2.0","id":"invalid","method":"turn/cancel","params":{"requestId":{}}}`)
	if msg := p.next(t); msg.Error == nil || msg.Error.Code != -32602 {
		t.Fatal(msg)
	}
	p.send(t, `{"jsonrpc":"2.0","id":"busy","method":"turn/run","params":{"prompt":"second"}}`)
	if msg := p.next(t); msg.Error == nil || msg.Error.Code != -32002 {
		t.Fatal(msg)
	}
	p.send(t, `{"jsonrpc":"2.0","id":2,"method":"turn/cancel","params":{"requestId":"write"}}`)
	if msg := p.next(t); string(msg.Result) != `{"accepted":true}` {
		t.Fatal(msg)
	}
	var result wire.TurnResult
	if msg := p.next(t); json.Unmarshal(msg.Result, &result) != nil || result.Error != "cancelled" || result.StopReason != "error" {
		t.Fatalf("cancel: %s", msg.Result)
	}
	p.send(t, writeRequest)
	second := p.next(t)
	if first.ID == second.ID || second.Method != "tool/confirm" {
		t.Fatal(second)
	}
	p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":{"approved":true}}`, first.ID))
	p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":{"approved":false}}`, second.ID))
	if msg := p.next(t); json.Unmarshal(msg.Result, &result) != nil || result.StopReason != "natural" || len(result.Tools) != 1 || result.Tools[0].Status != "denied" {
		t.Fatalf("denied: %s", msg.Result)
	}
	p.close(t)
	if _, err := os.Stat(filepath.Join(root, "note")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("late approval caused write")
	}
}

func TestExecMachineOutput(t *testing.T) {
	for _, tc := range []struct {
		prompt, stop string
		limit        bool
	}{
		{"/exit\n第二行", "natural", false}, {"write", "natural", false}, {"write", "max_steps", true}, {"fail", "error", false},
	} {
		root := machineProject(t)
		if tc.limit {
			if err := os.WriteFile(filepath.Join(root, ".agents/workspace.yaml"), []byte("model: test\nmaxSteps: 1\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		var output bytes.Buffer
		err := Run(t.Context(), []string{"exec", "--json", root}, wire.Options{Input: io.NopCloser(strings.NewReader(tc.prompt)), Output: &output})
		var result wire.TurnResult
		if json.Unmarshal(output.Bytes(), &result) != nil || (err == nil) != (tc.stop == "natural") || result.StopReason != tc.stop || strings.Contains(output.String(), "private body") {
			t.Fatalf("output=%s err=%v", output.String(), err)
		}
		if tc.prompt == "write" && !tc.limit && (len(result.Tools) != 1 || result.Tools[0].Status != "denied") {
			t.Fatal(result)
		}
		if strings.HasPrefix(tc.prompt, "/") && result.Text != tc.prompt {
			t.Fatal(result)
		}
		for _, path := range []string{"note", ".agents/state/turns/latest.ndjson"} {
			if _, err := os.Stat(filepath.Join(root, path)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unexpected file", path)
			}
		}
	}
}

func TestMachineFraming(t *testing.T) {
	root := project(t)
	t.Setenv("AGENT_LLM_BASE_URL", "http://127.0.0.1:1/v1")
	var output bytes.Buffer
	run := func(args []string, line string) error {
		output.Reset()
		return Run(t.Context(), args, wire.Options{Input: io.NopCloser(strings.NewReader(line)), Output: &output})
	}
	// A pipe may close immediately after the last complete request.
	if err := run([]string{"rpc", root}, hello+"\n"); err != nil || !strings.Contains(output.String(), `"protocolVersion":1`) {
		t.Fatalf("handshake: %v %s", err, output.String())
	}
	for _, command := range []string{"rpc", "exec"} {
		if err := run([]string{command, "--unknown", root}, ""); err == nil || output.Len() != 0 {
			t.Fatalf("diagnostic on stdout: %s", output.String())
		}
		if err := run([]string{command, root}, strings.Repeat("x", maxInputBytes+10)); err == nil || output.Len() != 0 {
			t.Fatalf("oversize %s: %v", command, err)
		}
	}
}
