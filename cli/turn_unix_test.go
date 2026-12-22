//go:build darwin || linux

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	loopprot "github.com/SmilingXinyi/agent-engine/ai-tool-loop/protocol"
	toolsprot "github.com/SmilingXinyi/agent-engine/ai-tools/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
	"github.com/charmbracelet/x/term"
)

func TestTTYWithdrawAtCompressionPrompt(t *testing.T) {
	root := project(t)
	for name, content := range map[string]string{
		".agents/workspace.yaml": "model: test\ncompression: {contextWindow: 2048}\n",
		".agents/tools.yaml":     "builtinTools: {read_file: {}}\n",
		"large.txt":              strings.Repeat("large output ", 1500),
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	master, slave, transcript := terminalPair(t)
	requests := make(chan aiprot.ModelRequest, 3)
	options := protocol.OpenOptions{Provider: cliProvider(func(_ context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		requests <- request
		if request.Messages[len(request.Messages)-1].Text() == "read it" {
			call := &aiprot.ToolCall{ID: "read", Name: "read_file", Arguments: json.RawMessage(`{"path":"large.txt"}`)}
			return aiprot.ModelResponse{Message: aiprot.Message{Role: aiprot.RoleAssistant, Parts: []aiprot.ContentPart{
				{Type: aiprot.ContentToolCall, ToolCall: call},
			}}}, nil
		}
		return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, "finished")}, nil
	})}
	finished := startTTYChat(t, root, options, slave)
	transcript.wait(t, ">\r\n")
	typeKeys(t, master, "read it\r")
	awaitChatRequest(t, requests)
	transcript.wait(t, "3. Withdraw this turn")
	transcript.wait(t, "Answer (number or text):")
	typeKeys(t, master, "3\r")
	mark := transcript.waitAfter(t, 0, "[run] turn withdrawn")
	transcript.waitAfter(t, mark, ">\r\n")
	typeKeys(t, master, "new prompt\r")
	next := awaitChatRequest(t, requests)
	if len(next.Messages) != 2 || next.Messages[1].Text() != "new prompt" {
		t.Fatal("withdrawn tool turn reached the next model request")
	}
	mark = transcript.waitAfter(t, mark, "[run] model reply ended")
	transcript.waitAfter(t, mark, ">\r\n")
	typeKeys(t, master, "/exit\r")
	awaitChatExit(t, finished)
}

func TestTTYChatSingleShowsThinkingAndErrorThenReady(t *testing.T) {
	t.Setenv("NO_COLOR", "0")
	root := project(t)
	master, slave, transcript := terminalPair(t)
	allowFailure := make(chan struct{})
	options := protocol.OpenOptions{Provider: cliProvider(func(ctx context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		if request.Messages[len(request.Messages)-1].Text() == "fail this turn" {
			select {
			case <-allowFailure:
				return aiprot.ModelResponse{}, errors.New("simulated failure")
			case <-ctx.Done():
				return aiprot.ModelResponse{}, ctx.Err()
			}
		}
		return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, "recovered")}, nil
	})}
	finished := startTTYChat(t, root, options, slave)
	transcript.wait(t, "\x1b[92m")
	transcript.wait(t, "Ready")
	transcript.wait(t, ">\r\n")
	mark := transcript.mark()
	typeKeys(t, master, "fail this turn\r")
	transcript.waitAfter(t, mark, "\x1b[94m")
	transcript.waitAfter(t, mark, "Thinking")
	transcript.waitAfter(t, mark, "Ctrl+C cancels the turn")
	close(allowFailure)
	mark = transcript.waitAfter(t, mark, "[run] execution failed")
	transcript.waitAfter(t, mark, "\x1b[91m")
	mark = transcript.waitAfter(t, mark, "Error")
	transcript.waitAfter(t, mark, ">\r\n")
	typeKeys(t, master, "recover\r")
	mark = transcript.waitAfter(t, mark, "[run] model reply ended")
	mark = transcript.waitAfter(t, mark, "Ready")
	transcript.waitAfter(t, mark, ">\r\n")
	typeKeys(t, master, "/exit\r")
	awaitChatExit(t, finished)
}

func TestTTYChatDualQueuesAndSteersAcrossToolPrompts(t *testing.T) {
	root := project(t)
	if err := os.WriteFile(filepath.Join(root, ".agents/tools.yaml"), []byte("builtinTools: {write_file: {}, ask_user: {}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	master, slave, transcript := terminalPair(t)
	monitor, err := os.Open(slave.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer monitor.Close()
	initial, err := term.GetState(monitor.Fd())
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan aiprot.ModelRequest, 6)
	allowTools, allowContinuation := make(chan struct{}), make(chan struct{})
	count := 0
	options := protocol.OpenOptions{Provider: cliProvider(func(ctx context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		count++
		requests <- request
		switch count {
		case 1:
			select {
			case <-allowTools:
			case <-ctx.Done():
				return aiprot.ModelResponse{}, ctx.Err()
			}
			write := aiprot.ToolCall{ID: "write", Name: "write_file", Arguments: json.RawMessage(`{"path":"note","content":"hello"}`)}
			ask := aiprot.ToolCall{ID: "ask", Name: "ask_user", Arguments: json.RawMessage(`{"question":"Format?","choices":["YAML","JSON"]}`)}
			message := aiprot.Message{Role: aiprot.RoleAssistant, Parts: []aiprot.ContentPart{
				{Type: aiprot.ContentReasoning, Text: "Prepare the note"},
				{Type: aiprot.ContentToolCall, ToolCall: &write}, {Type: aiprot.ContentToolCall, ToolCall: &ask},
			}}
			return aiprot.ModelResponse{Message: message}, nil
		case 2:
			select {
			case <-allowContinuation:
			case <-ctx.Done():
				return aiprot.ModelResponse{}, ctx.Err()
			}
		}
		return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, "finished")}, nil
	})}
	finished := startTTYChat(t, root, options, slave)
	transcript.wait(t, "Ready")
	transcript.wait(t, ">\r\n")
	mark := transcript.mark()
	typeKeys(t, master, "/loop dual\r")
	transcript.waitAfter(t, mark, "[loop] next turn: dual")
	transcript.waitAfter(t, mark, "\x1b[>1u")
	mark = transcript.mark()
	typeKeys(t, master, "initial\r")
	first := awaitChatRequest(t, requests)
	transcript.waitAfter(t, mark, "Thinking")
	transcript.waitAfter(t, mark, "Tab queues >")
	mark = transcript.mark()
	typeKeys(t, master, "queued first\t")
	mark = transcript.waitAfter(t, mark, "[queue] 1 pending")
	transcript.waitAfter(t, mark, "Tab queues >")
	mark = transcript.mark()
	typeKeys(t, master, "queued second\t")
	mark = transcript.waitAfter(t, mark, "[queue] 2 pending")
	transcript.waitAfter(t, mark, "Tab queues >")
	mark = transcript.mark()
	typeKeys(t, master, "correct the draft")
	transcript.waitAfter(t, mark, "correct the draft")
	close(allowTools)
	mark = transcript.waitAfter(t, mark, "[thinking]")
	mark = transcript.waitAfter(t, mark, "Prepare the note")
	transcript.waitAfter(t, mark, "Awaiting approval")
	transcript.waitAfter(t, mark, "Approve [y/N]:")
	if _, err := os.Stat(filepath.Join(root, "note")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tool ran before approval: %v", err)
	}
	typeKeys(t, master, "y\r")
	transcript.waitAfter(t, mark, "Awaiting answer")
	transcript.waitAfter(t, mark, "Answer (number or text):")
	mark = transcript.mark()
	const followUp = "这两种格式有什么区别？"
	typeKeys(t, master, followUp+"\r")
	second := awaitChatRequest(t, requests)
	last := second.Messages[len(second.Messages)-1].ToolResults()
	if len(last) != 1 || last[0].Text() != followUp {
		t.Fatalf("wrong answer passed to ask_user: %+v", last)
	}
	transcript.waitAfter(t, mark, "correct the draft")
	transcript.waitAfter(t, mark, "[tool] ask_user · succeeded")
	mark = transcript.mark()
	typeKeys(t, master, "\x1b[13;2uwith another line\r")
	accepted := transcript.waitAfter(t, mark, "[steer] accepted for this turn")
	transcript.waitAfter(t, accepted, "Tab queues >")
	mark = transcript.mark()
	typeKeys(t, master, "/loop single\r")
	transcript.waitAfter(t, mark, "[loop] next turn: single")
	close(allowContinuation)
	third, fourth, fifth := awaitChatRequest(t, requests), awaitChatRequest(t, requests), awaitChatRequest(t, requests)
	id := func(request aiprot.ModelRequest) string { return request.Metadata[loopprot.MetadataRunID] }
	if id(first) == "" || id(first) != id(second) || id(first) != id(third) || id(third) == id(fourth) || id(fourth) == id(fifth) {
		t.Fatalf("incorrect run IDs: %q %q %q %q %q", id(first), id(second), id(third), id(fourth), id(fifth))
	}
	for index, request := range []aiprot.ModelRequest{third, fourth, fifth} {
		want := []string{"correct the draft\nwith another line", "queued first", "queued second"}[index]
		if got := request.Messages[len(request.Messages)-1].Text(); got != want {
			t.Fatalf("request %d = %q, want %q", index, got, want)
		}
	}
	ended := mark
	for range 3 {
		ended = transcript.waitAfter(t, ended, "[run] model reply ended")
	}
	transcript.waitAfter(t, ended, ">\r\n")
	typeKeys(t, master, "/exit\r")
	awaitChatExit(t, finished)
	state, err := term.GetState(monitor.Fd())
	if err != nil || !reflect.DeepEqual(state, initial) {
		t.Fatalf("terminal settings were not restored: %v, %v", state, err)
	}
	options.AskUser = func(context.Context, toolsprot.UserQuestion) (string, error) {
		return "", errors.New("unexpected ask_user during reopen")
	}
	reopened, err := workspace.Open(t.Context(), root, options)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var users []string
	for _, message := range reopened.History() {
		if message.Role == aiprot.RoleUser {
			users = append(users, message.Text())
		}
	}
	if !slices.Equal(users, []string{"initial", "correct the draft\nwith another line", "queued first", "queued second"}) || reopened.LoopMode() != protocol.LoopSingle {
		t.Fatalf("reopened with users=%q mode=%s", users, reopened.LoopMode())
	}
}

func TestTTYChatDualPausesQueueAndLetsUserResendSteering(t *testing.T) {
	root := project(t)
	if err := os.WriteFile(filepath.Join(root, ".agents/workspace.yaml"), []byte("model: test\nloopMode: dual\n"), 0600); err != nil {
		t.Fatal(err)
	}
	master, slave, transcript := terminalPair(t)
	requests := make(chan aiprot.ModelRequest, 6)
	options := protocol.OpenOptions{Provider: cliProvider(func(ctx context.Context, request aiprot.ModelRequest) (aiprot.ModelResponse, error) {
		requests <- request
		switch request.Messages[len(request.Messages)-1].Text() {
		case "cancel this", "exit from here":
			<-ctx.Done()
			return aiprot.ModelResponse{}, ctx.Err()
		default:
			return aiprot.ModelResponse{Message: aiprot.TextMessage(aiprot.RoleAssistant, "finished")}, nil
		}
	})}
	finished := startTTYChat(t, root, options, slave)
	transcript.wait(t, ">\r\n")
	mark := transcript.mark()
	typeKeys(t, master, "cancel this\r")
	awaitChatRequest(t, requests)
	mark = transcript.waitAfter(t, mark, "Tab queues >")
	typeKeys(t, master, "resume this\t")
	mark = transcript.waitAfter(t, mark, "[queue] 1 pending")
	mark = transcript.waitAfter(t, mark, "Tab queues >")
	typeKeys(t, master, "retry this\r")
	mark = transcript.waitAfter(t, mark, "[steer] accepted for this turn")
	mark = transcript.waitAfter(t, mark, "Tab queues >")
	typeKeys(t, master, "\x03")
	transcript.waitAfter(t, mark, "[steer] 1 unapplied")
	mark = transcript.waitAfter(t, mark, "[queue] paused")
	mark = transcript.waitAfter(t, mark, ">\r\n")
	select {
	case request := <-requests:
		t.Fatalf("a paused prompt ran: %+v", request)
	default:
	}
	typeKeys(t, master, "/steer retry\r")
	if retry := awaitChatRequest(t, requests); retry.Messages[len(retry.Messages)-1].Text() != "retry this" {
		t.Fatalf("wrong retried message: %+v", retry)
	}
	mark = transcript.waitAfter(t, mark, "[run] model reply ended")
	mark = transcript.waitAfter(t, mark, ">\r\n")
	typeKeys(t, master, "/queue resume\r")
	if resumed := awaitChatRequest(t, requests); resumed.Messages[len(resumed.Messages)-1].Text() != "resume this" {
		t.Fatalf("wrong resumed message: %+v", resumed)
	}
	mark = transcript.waitAfter(t, mark, "[run] model reply ended")
	mark = transcript.waitAfter(t, mark, ">\r\n")
	typeKeys(t, master, "exit from here\r")
	awaitChatRequest(t, requests)
	mark = transcript.waitAfter(t, mark, "Tab queues >")
	typeKeys(t, master, "discard on exit\t")
	mark = transcript.waitAfter(t, mark, "[queue] 1 pending")
	transcript.waitAfter(t, mark, "Tab queues >")
	typeKeys(t, master, "/exit\r")
	awaitChatExit(t, finished)
	if len(requests) != 0 {
		t.Fatalf("exit dispatched another prompt: %+v", <-requests)
	}
	reopened, err := workspace.Open(t.Context(), root, options)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var users []string
	for _, message := range reopened.History() {
		if message.Role == aiprot.RoleUser {
			users = append(users, message.Text())
		}
	}
	if !slices.Equal(users, []string{"cancel this", "retry this", "resume this", "exit from here"}) {
		t.Fatalf("incorrect saved history: %q", users)
	}
}

func awaitChatRequest(t *testing.T, requests <-chan aiprot.ModelRequest) aiprot.ModelRequest {
	t.Helper()
	select {
	case request := <-requests:
		return request
	case <-time.After(5 * time.Second):
		t.Fatal("model request did not arrive")
		return aiprot.ModelRequest{}
	}
}

func awaitChatExit(t *testing.T, finished <-chan error) {
	t.Helper()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("chat did not exit")
	}
}
