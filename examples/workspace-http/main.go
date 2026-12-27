// A loopback-only demonstration. Session names are not authentication.
package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	ai "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	"github.com/SmilingXinyi/agent-engine/workspace"
	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

// echoProvider makes continuity observable without credentials or a network model.
type echoProvider struct{}

func (echoProvider) Name() string { return "echo" }
func (echoProvider) Generate(ctx context.Context, req ai.ModelRequest) (ai.ModelResponse, error) {
	var prompts []string
	for _, message := range req.Messages {
		if message.Role == ai.RoleUser {
			prompts = append(prompts, message.Text())
		}
	}
	return ai.ModelResponse{Message: ai.TextMessage(ai.RoleAssistant, strings.Join(prompts, " → ")), FinishReason: ai.FinishStop, Complete: true}, ctx.Err()
}

type session struct {
	mu    sync.Mutex
	state protocol.State
}

type service struct {
	options  protocol.Options
	mu       sync.Mutex
	sessions map[string]*session
}

func (s *service) session(id string) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing := s.sessions[id]; existing != nil {
		return existing
	}
	// This demo has no eviction. A production host also needs tenant authentication.
	if len(s.sessions) >= 128 {
		return nil
	}
	current := new(session)
	s.sessions[id] = current
	return current
}

func (s *service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/chat" {
		http.NotFound(w, r)
		return
	}
	var input struct {
		Session string `json:"session"`
		Prompt  string `json:"prompt"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil || protocol.DecodeJSON(body, &input) != nil || strings.TrimSpace(input.Session) == "" || strings.TrimSpace(input.Prompt) == "" {
		http.Error(w, "expected session and prompt", http.StatusBadRequest)
		return
	}
	current := s.session(input.Session)
	if current == nil {
		http.Error(w, "session limit", http.StatusServiceUnavailable)
		return
	}
	if !current.mu.TryLock() {
		http.Error(w, "session busy", http.StatusConflict)
		return
	}
	defer current.mu.Unlock()
	runtime, err := workspace.New(s.options)
	if err != nil {
		http.Error(w, "configuration error", http.StatusInternalServerError)
		return
	}
	result, err := runtime.Execute(r.Context(), protocol.Request{Prompt: input.Prompt, State: current.state})
	// A cancelled turn can still include completed tool results.
	current.state = result.State
	if err != nil {
		http.Error(w, "execution failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"text": result.Run.LastResponse.Message.Text(), "stopReason": string(result.Run.StopReason)})
}

func newService(provider ai.Provider) *service {
	return &service{sessions: make(map[string]*session), options: protocol.Options{
		Provider: provider, Config: protocol.Config{Model: "demo", DisableCompression: true, MaxHistoryRounds: 4},
	}}
}

func main() {
	server := http.Server{Addr: "127.0.0.1:8080", Handler: newService(echoProvider{}), ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}
