package openai

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"
	"unicode/utf8"
)

// HTTPAttempt describes one non-streaming application attempt, including
// credentials. Bodies are the HTTP entity bytes seen by the provider.
type HTTPAttempt struct {
	Attempt            int         `json:"attempt"`
	Method             string      `json:"method"`
	URL                string      `json:"url"`
	RequestHeaders     http.Header `json:"request_headers"`
	RequestBody        string      `json:"request_body"`
	Status             string      `json:"status,omitempty"`
	StatusCode         int         `json:"status_code,omitempty"`
	Protocol           string      `json:"protocol,omitempty"`
	ResponseHeaders    http.Header `json:"response_headers,omitempty"`
	ResponseBody       string      `json:"response_body"`
	ResponseBodyBase64 []byte      `json:"response_body_base64,omitempty"`
	StartedAt          time.Time   `json:"started_at"`
	Error              string      `json:"error,omitempty"`
}

// WithHTTPTrace returns a copy sharing the client. The observer receives
// unredacted data synchronously and must not log it to a public sink.
func (provider *Provider) WithHTTPTrace(observe func(HTTPAttempt)) *Provider {
	traced := *provider
	traced.observeHTTP = observe
	return &traced
}

func (provider *Provider) tracedRequest(request *http.Request, body []byte, number int) (*http.Response, error) {
	attempt := HTTPAttempt{Attempt: number, Method: request.Method, URL: request.URL.String(), RequestBody: string(body), StartedAt: time.Now().UTC()}
	// The transport adds fields such as Host, User-Agent and Content-Length.
	// Its callbacks may run concurrently or even after Do returns.
	var mu sync.Mutex
	sent := make(http.Header)
	trace := &httptrace.ClientTrace{WroteHeaderField: func(key string, values []string) {
		mu.Lock()
		defer mu.Unlock()
		for _, value := range values {
			sent.Add(key, value)
		}
	}}
	response, err := provider.httpClient.Do(request.WithContext(httptrace.WithClientTrace(request.Context(), trace)))
	mu.Lock()
	attempt.RequestHeaders = sent.Clone()
	mu.Unlock()
	if len(attempt.RequestHeaders) == 0 {
		attempt.RequestHeaders = request.Header.Clone()
	}
	if response != nil {
		attempt.Status = response.Status
		attempt.StatusCode = response.StatusCode
		attempt.Protocol = response.Proto
		attempt.ResponseHeaders = response.Header.Clone()
	}
	if err != nil {
		attempt.Error = err.Error()
		provider.observeHTTP(attempt)
		return response, err
	}
	response.Body = &observedBody{ReadCloser: response.Body, attempt: attempt, observe: provider.observeHTTP}
	return response, nil
}

type observedBody struct {
	io.ReadCloser
	body    bytes.Buffer
	attempt HTTPAttempt
	observe func(HTTPAttempt)
}

func (body *observedBody) Read(p []byte) (int, error) {
	n, err := body.ReadCloser.Read(p)
	body.body.Write(p[:n])
	if err != nil && err != io.EOF {
		body.attempt.Error = err.Error()
	}
	return n, err
}

func (body *observedBody) Close() error {
	err := body.ReadCloser.Close()
	if utf8.Valid(body.body.Bytes()) {
		body.attempt.ResponseBody = body.body.String()
	} else {
		body.attempt.ResponseBodyBase64 = body.body.Bytes()
	}
	body.observe(body.attempt)
	return err
}
