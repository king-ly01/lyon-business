package model

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNormalizeBaseURL(t *testing.T) {
	cases := map[string]string{
		"https://api.openai.com/v1/":                 "https://api.openai.com/v1",
		"https://api.openai.com/v1/chat/completions": "https://api.openai.com/v1",
		"https://api.openai.com/v1/responses/":       "https://api.openai.com/v1",
		"https://api.openai.com/v1/models":           "https://api.openai.com/v1",
		"http://localhost:11434":                     "http://localhost:11434",
	}
	for in, want := range cases {
		if got := NormalizeBaseURL(in); got != want {
			t.Errorf("NormalizeBaseURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestListModelsFallbackToV1(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			http.NotFound(w, r)
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"},{"id":"deepseek-chat"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "test-key", "chat", "en")
	models, err := c.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 2 || models[0].ID != "deepseek-chat" || models[1].ID != "gpt-4o" {
		t.Fatalf("unexpected models: %+v", models)
	}
}

func TestStreamChatCompletionsSSE(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`{"choices":[{"delta":{"reasoning_content":"step 1"}}]}`,
			`{"choices":[{"delta":{"content":"Hello "}}]}`,
			`{"choices":[{"delta":{"content":"world"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.txt\"}"}}]}}]}`,
			`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
		}
		for _, ch := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", ch)
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := NewClient(srv.URL+"/v1/chat/completions", "k", "chat", "en")
	var events []StreamEvent
	resp, err := c.StreamChat(context.Background(), ChatRequest{
		Model:    "test-model",
		Messages: []Message{{Role: "user", Content: "hi"}},
	}, func(ev StreamEvent) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	if resp.ReasoningContent != "step 1" {
		t.Errorf("ReasoningContent = %q", resp.ReasoningContent)
	}
	if resp.Content != "Hello world" {
		t.Errorf("Content = %q", resp.Content)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Function.Name != "read_file" || resp.ToolCalls[0].Function.Arguments != `{"path":"a.txt"}` {
		t.Errorf("unexpected ToolCalls: %+v", resp.ToolCalls)
	}
	if resp.Usage.TotalTokens != 15 {
		t.Errorf("Usage = %+v", resp.Usage)
	}
	if len(events) < 4 {
		t.Errorf("expected at least 4 stream events, got %d", len(events))
	}
}

func TestStreamResponsesSSE(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		lines := []string{
			`{"type":"response.reasoning.delta","delta":"thinking..."}`,
			`{"type":"response.output_text.delta","delta":"Done."}`,
			`{"type":"response.output_item.added","item":{"id":"item_1","type":"function_call","call_id":"fc_1","name":"list_dir","arguments":""}}`,
			`{"type":"response.function_call_arguments.delta","item_id":"item_1","delta":"{\"path\":\".\"}"}`,
			`{"type":"response.completed","response":{"usage":{"input_tokens":8,"output_tokens":4,"total_tokens":12}}}`,
		}
		for _, l := range lines {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", l)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL+"/v1", "k", "responses", "en")
	resp, err := c.StreamChat(context.Background(), ChatRequest{
		Model:    "gpt-4o",
		Messages: []Message{{Role: "user", Content: "list"}},
	}, nil)
	if err != nil {
		t.Fatalf("StreamChat responses: %v", err)
	}
	if resp.Content != "Done." || resp.ReasoningContent != "thinking..." {
		t.Errorf("unexpected content/reasoning: %+v", resp)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "fc_1" || resp.ToolCalls[0].Function.Arguments != `{"path":"."}` {
		t.Errorf("unexpected tool calls: %+v", resp.ToolCalls)
	}
	if resp.Usage.TotalTokens != 12 {
		t.Errorf("usage = %+v", resp.Usage)
	}
}

func TestRetryTransientAndQuotaNoRetry(t *testing.T) {
	var transientHits atomic.Int32
	srvTransient := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := transientHits.Add(1)
		if n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"temporary overload"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"recovered"}}]}`))
	}))
	defer srvTransient.Close()

	c := NewClient(srvTransient.URL+"/v1", "k", "chat", "en")
	c.RetryBaseDelay = time.Millisecond
	resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
	if err != nil {
		t.Fatalf("expected recovery after transient errors, got: %v", err)
	}
	if resp.Content != "recovered" || transientHits.Load() != 3 {
		t.Errorf("unexpected result: content=%q hits=%d", resp.Content, transientHits.Load())
	}

	// Non-retryable quota error
	var quotaHits atomic.Int32
	srvQuota := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		quotaHits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":"upstream_account_restricted","message":"account window restricted"}}`))
	}))
	defer srvQuota.Close()

	c2 := NewClient(srvQuota.URL+"/v1", "k", "chat", "zh-CN")
	c2.RetryBaseDelay = time.Millisecond
	_, err = c2.StreamChat(context.Background(), ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
	var qErr *QuotaError
	if !errors.As(err, &qErr) {
		t.Fatalf("expected *QuotaError, got %T: %v", err, err)
	}
	if quotaHits.Load() != 1 {
		t.Errorf("quota error should NOT retry, got %d hits", quotaHits.Load())
	}
	if !strings.Contains(qErr.Error(), "/models") {
		t.Errorf("quota error advice should mention /models, got %q", qErr.Error())
	}
}

func TestInsufficientParametersDoesNotSwitchModel(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":{"code":"invalid_request_error","message":"insufficient parameters: quota_id"}}`)
	}))
	defer srv.Close()
	client := NewClient(srv.URL, "", "chat", "en")
	client.ConfigureFallback("primary", []string{"other"}, func(string, string) { t.Error("unexpected fallback") }, func() { t.Error("unexpected quota advice") })
	_, err := client.StreamChat(context.Background(), ChatRequest{Model: "primary"}, nil)
	var api *APIError
	if !errors.As(err, &api) || api.StatusCode != 400 || hits.Load() != 1 {
		t.Fatalf("err=%v hits=%d", err, hits.Load())
	}
}

func TestFallbackEligibility(t *testing.T) {
	for _, tc := range []struct {
		status  int
		message string
		want    bool
	}{{400, "invalid parameter", false}, {400, "quota exceeded", true}, {429, "", true}, {503, "", true}, {401, "", false}} {
		if limited(&APIError{StatusCode: tc.status, Message: tc.message}) != tc.want {
			t.Errorf("%+v", tc)
		}
	}
}
