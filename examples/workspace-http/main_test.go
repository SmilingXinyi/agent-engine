package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ai "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
)

func chat(ctx context.Context, service http.Handler, body string) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	service.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodPost, "/chat", strings.NewReader(body)))
	return response
}

func TestIndependentSessions(t *testing.T) {
	service := newService(echoProvider{})
	for _, test := range []struct{ body, want string }{
		{`{"session":"a","prompt":"blue"}`, "blue"},
		{`{"session":"b","prompt":"color?"}`, "color?"},
		{`{"session":"a","prompt":"color?"}`, "blue → color?"},
	} {
		response := chat(t.Context(), service, test.body)
		var result struct{ Text string }
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.Text != test.want {
			t.Fatalf("%d %s", response.Code, response.Body)
		}
	}
	if response := chat(t.Context(), service, `{"session":"a","prompt":"x","tools":["shell"]}`); response.Code != 400 {
		t.Fatal(response.Code)
	}
}

type blockingProvider struct {
	echoProvider
	started chan struct{}
}

func (p blockingProvider) Generate(ctx context.Context, r ai.ModelRequest) (ai.ModelResponse, error) {
	if r.Messages[len(r.Messages)-1].Text() == "wait" {
		close(p.started)
		<-ctx.Done()
		return ai.ModelResponse{}, ctx.Err()
	}
	return p.echoProvider.Generate(ctx, r)
}
func TestConcurrentAndCancelled(t *testing.T) {
	provider := blockingProvider{started: make(chan struct{})}
	service := newService(provider)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- chat(ctx, service, `{"session":"a","prompt":"wait"}`).Code }()
	select {
	case <-provider.started:
	case code := <-done:
		t.Fatal(code)
	}
	if code := chat(t.Context(), service, `{"session":"a","prompt":"busy"}`).Code; code != 409 {
		t.Fatal(code)
	}
	if code := chat(t.Context(), service, `{"session":"b","prompt":"other"}`).Code; code != 200 {
		t.Fatal(code)
	}
	cancel()
	if code := <-done; code != 500 {
		t.Fatal(code)
	}
	if code := chat(t.Context(), service, `{"session":"a","prompt":"resume"}`).Code; code != 200 {
		t.Fatal(code)
	}
}
