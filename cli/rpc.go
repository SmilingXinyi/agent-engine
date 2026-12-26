package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	wire "github.com/SmilingXinyi/agent-engine/cli/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

// The session loop owns stdout, request routing and lifecycle. Only the turn
// runs concurrently, so cancel and callback replies never queue behind it.
type rpcSession struct {
	directory  string
	output     *json.Encoder
	instance   *workspace.Workspace
	outgoing   chan rpcUpdate
	finished   chan wire.TurnResult
	activeID   any
	cancelTurn context.CancelFunc
	callbackID int
	pending    chan json.RawMessage
}

type rpcUpdate struct {
	method string
	params any
	reply  chan json.RawMessage
}

func serveRPC(parent context.Context, directory string, input io.Reader, output io.Writer) (err error) {
	ctx, cancel := context.WithCancel(parent)
	session := rpcSession{
		directory: directory, output: json.NewEncoder(output),
		outgoing: make(chan rpcUpdate), finished: make(chan wire.TurnResult, 1),
	}
	defer func() {
		cancel()
		if session.cancelTurn != nil {
			session.cancelTurn()
			<-session.finished
		}
		if session.instance != nil {
			err = errors.Join(err, session.instance.Close())
		}
	}()
	lines := make(chan string)
	readErr := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(input)
		scanner.Buffer(nil, maxInputBytes+2)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
		readErr <- scanner.Err()
		// Let the dispatcher finish the already decoded request before EOF.
		// Bound shutdown if an MCP connection stalls inside initialize.
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			cancel()
		}
	}()
	for {
		select {
		case err = <-readErr:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case line := <-lines:
			err = session.receive(ctx, []byte(line))
		case update := <-session.outgoing:
			message := map[string]any{"jsonrpc": "2.0", "method": update.method, "params": update.params}
			if update.reply != nil {
				session.callbackID++
				message["id"] = session.hostID()
				session.pending = update.reply
			}
			err = session.output.Encode(message)
		case result := <-session.finished:
			id := session.activeID
			session.cancelTurn()
			session.cancelTurn, session.activeID, session.pending = nil, nil, nil
			err = session.respond(id, result)
		}
		if err != nil {
			return err
		}
	}
}

func (s *rpcSession) hostID() string { return fmt.Sprintf("host-%d", s.callbackID) }

func (s *rpcSession) respond(id, result any) error {
	return s.output.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (s *rpcSession) fail(id any, code int, message string) error {
	return s.output.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": wire.RPCError{Code: code, Message: message}})
}

func (s *rpcSession) receive(ctx context.Context, line []byte) error {
	if !utf8.Valid(line) || !json.Valid(line) {
		return s.fail(nil, -32700, "invalid JSON")
	}
	var msg wire.RPCMessage
	if protocol.DecodeJSON(line, &msg) != nil || msg.JSONRPC != "2.0" {
		return s.fail(nil, -32600, "invalid JSON-RPC request")
	}
	if msg.Method == "" && (msg.Result != nil || msg.Error != nil) {
		// Late replies to cancelled requests must never approve a subsequent call.
		if id, ok := msg.ID.(string); s.pending != nil && ok && id == s.hostID() {
			if msg.Error != nil {
				msg.Result = nil
			}
			s.pending <- msg.Result
			s.pending = nil
		}
		return nil
	}
	if msg.Method == "" || msg.Result != nil || msg.Error != nil {
		return s.fail(nil, -32600, "invalid request")
	}
	switch id := msg.ID.(type) {
	case nil:
		return nil // notifications cannot start work
	case string:
	case json.Number:
		if _, err := id.Int64(); err != nil {
			return s.fail(nil, -32600, "expected integer request ID")
		}
	default:
		return s.fail(nil, -32600, "invalid request ID")
	}
	if msg.Method == "initialize" {
		return s.initialize(ctx, msg)
	}
	if s.instance == nil {
		return s.fail(msg.ID, -32000, "initialize first")
	}
	switch msg.Method {
	case "context/get":
		if s.cancelTurn != nil {
			return s.fail(msg.ID, -32002, "workspace busy")
		}
		var params struct {
			Model string `json:"model,omitempty"`
		}
		if len(msg.Params) > 0 && protocol.DecodeJSON(msg.Params, &params) != nil {
			return s.fail(msg.ID, -32602, "expected optional model")
		}
		usage, err := s.instance.ContextUsage(params.Model)
		if err != nil {
			return s.fail(msg.ID, -32602, "context unavailable")
		}
		return s.respond(msg.ID, usage)
	case "turn/run":
		if s.cancelTurn != nil {
			return s.fail(msg.ID, -32002, "workspace busy")
		}
		var params wire.RunParams
		if protocol.DecodeJSON(msg.Params, &params) != nil || strings.TrimSpace(params.Prompt) == "" {
			return s.fail(msg.ID, -32602, "expected prompt and optional model")
		}
		if params.Model != "" && !slices.Contains(s.instance.AvailableModels(), params.Model) {
			return s.fail(msg.ID, -32602, "model unavailable")
		}
		runCtx, cancel := context.WithCancel(ctx)
		s.activeID, s.cancelTurn = msg.ID, cancel
		go func() { s.finished <- executePrompt(runCtx, s.instance, params) }()
		return nil
	case "turn/cancel":
		var params struct {
			RequestID any `json:"requestId"`
		}
		if protocol.DecodeJSON(msg.Params, &params) != nil || !validRequestID(params.RequestID) {
			return s.fail(msg.ID, -32602, "expected requestId")
		}
		matched := s.cancelTurn != nil && params.RequestID == s.activeID
		if matched {
			s.cancelTurn()
		}
		return s.respond(msg.ID, map[string]bool{"accepted": matched})
	default:
		return s.fail(msg.ID, -32601, "unknown method")
	}
}

func validRequestID(id any) bool {
	switch value := id.(type) {
	case string:
		return true
	case json.Number:
		_, err := value.Int64()
		return err == nil
	default:
		return false
	}
}

func (s *rpcSession) initialize(ctx context.Context, msg wire.RPCMessage) error {
	if s.instance != nil {
		return s.fail(msg.ID, -32000, "already initialized")
	}
	var params wire.InitializeParams
	if protocol.DecodeJSON(msg.Params, &params) != nil || params.ProtocolVersion != wire.RPCVersion {
		return s.fail(msg.ID, -32602, "expected protocolVersion 1 and optional confirmTool, askUser booleans")
	}
	options := machineOptions()
	options.Hooks = s.progressHooks()
	if params.ConfirmTool {
		options.ConfirmTool = s.confirm
	}
	if params.AskUser {
		options.AskUser = s.ask
	}
	instance, err := workspace.Open(ctx, s.directory, options)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return s.fail(msg.ID, -32002, "workspace busy")
		}
		return s.fail(msg.ID, -32001, "cannot open workspace: check init, configuration and MCP connections")
	}
	s.instance = instance
	return s.respond(msg.ID, map[string]any{"protocolVersion": wire.RPCVersion, "version": version, "model": instance.Model(), "models": instance.AvailableModels()})
}
