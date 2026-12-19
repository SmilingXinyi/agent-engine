package mcpruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/SmilingXinyi/agent-engine/mcp-runtime/protocol"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPConfiguredHeadersStayOnOriginalOrigin(t *testing.T) {
	var foreignRequests atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignRequests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer foreign.Close()
	var sameOriginRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" || r.Header.Get("X-API-Key") != "test" {
			t.Error("configured headers did not reach the original origin")
		}
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/target", http.StatusTemporaryRedirect)
		case "/foreign":
			http.Redirect(w, r, foreign.URL, http.StatusTemporaryRedirect)
		case "/target":
			sameOriginRequests.Add(1)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()
	originalClient := server.Client()
	originalTransport := originalClient.Transport
	var redirects int
	originalClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		redirects++
		return nil
	}
	transport := buildTransport(protocol.ServerConfig{URL: server.URL, HTTPClient: originalClient,
		Headers: map[string]string{"Authorization": "Bearer test", "X-API-Key": "test"}}).(*sdk.StreamableClientTransport)
	for _, path := range []string{"/same", "/foreign"} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		response, err := transport.HTTPClient.Do(request)
		if response != nil {
			response.Body.Close()
		}
		if path == "/same" && (err != nil || response.StatusCode != http.StatusOK) {
			t.Fatalf("same-origin redirect failed: %v", err)
		}
		if path == "/foreign" && (err == nil || !strings.Contains(err.Error(), "different origin")) {
			t.Fatalf("cross-origin redirect was not blocked: %v", err)
		}
	}
	if foreignRequests.Load() != 0 || sameOriginRequests.Load() != 1 || redirects != 2 || originalClient.Transport != originalTransport {
		t.Fatal("unexpected redirect, client mutation, or network request")
	}
	// The caller's redirect policy remains authoritative for allowed origins.
	originalClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	transport = buildTransport(protocol.ServerConfig{URL: server.URL, HTTPClient: originalClient,
		Headers: map[string]string{"Authorization": "Bearer test", "X-API-Key": "test"}}).(*sdk.StreamableClientTransport)
	response, err := transport.HTTPClient.Get(server.URL + "/same")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusTemporaryRedirect || sameOriginRequests.Load() != 1 {
		t.Fatal("custom redirect policy was ignored")
	}
}

func TestMCPConfiguredHeadersBlockForeignSSESessionEndpoint(t *testing.T) {
	var posts atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer foreign.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "test" {
			t.Error("configured header missing from SSE stream request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", foreign.URL)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	runtime, err := Start(ctx, protocol.Config{Servers: map[string]protocol.ServerConfig{
		"sse": {URL: server.URL, Type: "sse", Headers: map[string]string{"X-API-Key": "test"}, HTTPClient: server.Client()},
	}})
	if runtime != nil {
		defer runtime.Close()
	}
	// The SDK may wrap an initialization write failure as a closed connection.
	// The observable contract is that startup fails without contacting the
	// foreign endpoint or waiting for a deadline.
	if err == nil || ctx.Err() != nil || posts.Load() != 0 {
		t.Fatalf("cross-origin SSE endpoint was not blocked: posts=%d err=%v", posts.Load(), err)
	}
}

func TestMCPHeaderOriginIncludesSchemeAndEffectivePort(t *testing.T) {
	for _, scenario := range []struct {
		target string
		allow  bool
	}{
		{"https://example.test:443/new", true},
		{"https://EXAMPLE.TEST/new", true},
		{"http://example.test:443/new", false},
		{"https://example.test:8443/new", false},
		{"https://other.example.test/new", false},
	} {
		t.Run(scenario.target, func(t *testing.T) {
			endpoint, _ := url.Parse("https://example.test/mcp")
			baseCalls := 0
			transport := &headerTransport{endpoint: endpoint, headers: http.Header{"X-Api-Key": {"test"}}, base: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				baseCalls++
				if request.Header.Get("X-API-Key") != "test" {
					t.Fatal("configured header missing")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
			})}
			request, err := http.NewRequest(http.MethodGet, scenario.target, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := transport.RoundTrip(request)
			if response != nil {
				response.Body.Close()
			}
			if (err == nil) != scenario.allow || (baseCalls == 1) != scenario.allow || request.Header.Get("X-API-Key") != "" {
				t.Fatalf("origin decision=%v, base calls=%d, error=%v", err == nil, baseCalls, err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return fn(request) }

func TestStdioFrameLimit(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const responseBytes = 17 * 1024 * 1024
	for _, scenario := range []struct {
		name  string
		limit int
		fails bool
	}{
		{name: "default-16-MiB", fails: true},
		{name: "configured-64-MiB", limit: 64 * 1024 * 1024},
		{name: "configured-1-MiB", limit: 1024 * 1024, fails: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			// Large JSON frames under the race detector can take more than the
			// usual 10 seconds on hosted macOS runners.
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			runtime, err := Start(ctx, protocol.Config{Servers: map[string]protocol.ServerConfig{
				"local": {
					Command: executable, Args: []string{"-test.run=^$"}, MaxLineLength: scenario.limit,
					Env: map[string]string{helperServerEnv: "1", "MCP_TEST_RESPONSE_BYTES": strconv.Itoa(responseBytes)},
				},
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer runtime.Close()
			result, err := runtime.Tools[0].Execute(ctx, json.RawMessage(`{}`))
			if scenario.fails {
				if err == nil || !strings.Contains(err.Error(), "exceeded the configured maximum line length") {
					t.Fatalf("expected frame limit error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if text := result.Text(); len(text) != responseBytes || strings.Trim(text, "x") != "" {
				t.Fatalf("large response was truncated or corrupted; bytes=%d", len(text))
			}
			// The same session must remain usable after a large frame.
			if _, err := runtime.Tools[0].Execute(ctx, json.RawMessage(`{}`)); err != nil {
				t.Fatalf("session failed after receiving a large frame: %v", err)
			}
			if err := runtime.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCommandTransportReapsUnresponsiveProcess(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"wait-for-term", "ignore-term"} {
		t.Run(mode, func(t *testing.T) {
			command := exec.Command(executable, "-test.run=^$")
			command.Env = append(os.Environ(), helperServerEnv+"="+mode, "GORACE=atexit_sleep_ms=0")
			transport := &commandTransport{command: command, maxLineLength: 1024, terminateDuration: 25 * time.Millisecond}
			connection, err := transport.Connect(testContext(t))
			if err != nil {
				t.Fatal(err)
			}
			defer connection.Close()
			// The helper announces readiness after installing its signal handler.
			if _, err := connection.Read(testContext(t)); err != nil {
				t.Fatal(err)
			}
			err = connection.Close()
			if command.ProcessState == nil {
				t.Fatal("subprocess was not reaped")
			}
			if mode == "wait-for-term" {
				if err != nil || !command.ProcessState.Success() {
					t.Fatalf("SIGTERM shutdown failed: %v", err)
				}
			} else {
				var exitError *exec.ExitError
				if !errors.As(err, &exitError) {
					t.Fatalf("expected killed subprocess error, got %v", err)
				}
				status, ok := exitError.Sys().(syscall.WaitStatus)
				if !ok || status.Signal() != syscall.SIGKILL {
					t.Fatalf("expected SIGKILL, got %v", exitError)
				}
			}
			if repeated := connection.Close(); (repeated == nil) != (err == nil) {
				t.Fatalf("repeated Close changed error: first=%v second=%v", err, repeated)
			}
		})
	}
}
