package model

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReasoningReplayScope(t *testing.T) {
	isolateXDGDirs(t)
	if (*Client)(nil).ReasoningSource("model-a") != "" {
		t.Fatal("nil client attributed reasoning")
	}
	c := &Client{BaseURL: " HTTPS://Example.org/V1/chat/completions/ "}
	if got := c.ReasoningSource(" Model-A "); got != "https://example.org/v1|chat|model-a" {
		t.Fatalf("unexpected canonical source %q", got)
	}
	c = &Client{BaseURL: "https://example.org/Other?query=ignored#fragment", API: " Responses "}
	if got := c.ReasoningSource("Model-B"); got != "https://example.org/other|responses|model-b" {
		t.Fatalf("unexpected canonical source %q", got)
	}
	var requestBody atomic.Value
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		requestBody.Store(string(body))
		if r.URL.Path == "/responses" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"type":"response.output_text.delta","delta":"ok"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"answer","reasoning_content":"private step"}}]}`)
	})
	a := httptest.NewServer(handler)
	defer a.Close()
	b := httptest.NewServer(handler)
	defer b.Close()
	client := NewClient(a.URL, "", "chat", "en")
	resp, err := client.StreamChat(t.Context(), ChatRequest{Model: "model-a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.ReasoningSource != a.URL+"|chat|model-a" || resp.ReasoningContent != "private step" {
		t.Fatalf("unexpected reasoning response %+v", resp)
	}
	for _, tc := range []struct {
		name          string
		client        *Client
		model, source string
		keep          bool
	}{
		{"same", client, "model-a", resp.ReasoningSource, true},
		{"provider", NewClient(b.URL, "", "chat", "en"), "model-a", resp.ReasoningSource, false},
		{"model", client, "model-b", resp.ReasoningSource, false},
		{"api", NewClient(a.URL, "", "responses", "en"), "model-a", resp.ReasoningSource, false},
		{"other API source", client, "model-a", a.URL + "|responses|model-a", false},
		{"legacy", client, "model-a", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := Message{Role: "assistant", Content: resp.Content, ReasoningContent: resp.ReasoningContent, ReasoningSource: tc.source, LyonThinking: "local only"}
			got, err := tc.client.StreamChat(t.Context(), ChatRequest{Model: tc.model, Messages: []Message{msg}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			body := requestBody.Load().(string)
			if got.ReasoningSource != tc.client.ReasoningSource(tc.model) {
				t.Errorf("wrong response source %q", got.ReasoningSource)
			}
			if !strings.Contains(body, "answer") || strings.Contains(body, "reasoning_source") || strings.Contains(body, "lyon_thinking") || strings.Contains(body, "local only") {
				t.Errorf("unexpected replay payload %s", body)
			}
			if strings.Contains(body, `"reasoning_content"`) != tc.keep || strings.Contains(body, "private step") != tc.keep {
				t.Errorf("reasoning replay want %t, got %s", tc.keep, body)
			}
		})
	}
}

func TestScanSSELinesSplitCRLF(t *testing.T) {
	r := io.MultiReader(strings.NewReader("a\r"), strings.NewReader("\nb\rc\nd\r"))
	s := bufio.NewScanner(r)
	s.Split(scanSSELines)
	var lines []string
	for s.Scan() {
		lines = append(lines, s.Text())
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(lines, []string{"a", "b", "c", "d"}) {
		t.Fatalf("unexpected lines: %q", lines)
	}
}

func TestSSELineEndingsAndBOM(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parse func(io.Reader, func(StreamEvent)) (*ChatResponse, error)
		event string
	}{
		{"chat", parseChatSSE, `{"error":null,"choices":[{"delta":{"content":"%s"}}]}`},
		{"responses", parseResponsesSSE, `{"error":null,"type":"response.output_text.delta","delta":"%s","response":{"error":null}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := io.MultiReader(
				strings.NewReader("\ufeffdata: "+fmt.Sprintf(tc.event, "a")+"\r\rdata: \ufeff"+fmt.Sprintf(tc.event, "b")+"\r"),
				strings.NewReader("\n\r\ndata: "+fmt.Sprintf(tc.event, "c")),
			)
			resp, err := tc.parse(r, nil)
			if err != nil || resp.Content != "abc" {
				t.Fatalf("got %+v, %v; want abc", resp, err)
			}
		})
	}
}

func TestStreamChatHTTP200Errors(t *testing.T) {
	isolateXDGDirs(t)
	for _, tc := range []struct {
		name, api, contentType, body, code string
	}{
		{"JSON BOM and null", "chat", "application/json", "\ufeff" + `{"error": null, "choices":[{"message":{"content":"ok"}}]}`, ""},
		{"chat SSE BOM CR and null", "chat", "text/event-stream", "\ufeffdata: {\"error\":null,\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\r\rdata: [DONE]\r", ""},
		{"responses SSE BOM CR and null", "responses", "text/event-stream", "\ufeffdata: {\"error\":null,\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\rdata: {\"type\":\"response.completed\",\"response\":{\"error\":null}}\r", ""},
		{"JSON numeric code", "chat", "application/json", `{"error":{"code":123,"message":"failed"}}`, "123"},
		{"chat type", "chat", "text/event-stream", `data: {"error":{"type":"invalid_request","message":"failed"}}`, "invalid_request"},
		{"responses code", "responses", "text/event-stream", `data: {"error":{"code":"invalid","message":"failed"}}`, "invalid"},
		{"responses nested quota", "responses", "text/event-stream", `data: {"type":"response.failed","error":null,"response":{"error":{"code":"quota_exhausted","message":"failed"}}}`, "quota_exhausted"},
		{"chat string quota", "chat", "text/event-stream", `data: {"error":"quota_exhausted"}`, "quota_exhausted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			c := NewClient(srv.URL, "", tc.api, "en")
			resp, err := c.StreamChat(context.Background(), ChatRequest{}, nil)
			switch tc.code {
			case "":
				if err != nil || resp.Content != "ok" {
					t.Fatalf("got %+v, %v; want ok", resp, err)
				}
				if resp.ReasoningSource != srv.URL+"|"+tc.api+"|" {
					t.Errorf("response attributed to %q", resp.ReasoningSource)
				}
			case "quota_exhausted":
				var quota *QuotaError
				if !errors.As(err, &quota) || quota.Code != tc.code {
					t.Fatalf("want quota error, got %T: %v", err, err)
				}
			default:
				var api *APIError
				if !errors.As(err, &api) || api.StatusCode != http.StatusOK || api.Code != tc.code || api.Message != "failed" {
					t.Fatalf("want HTTP 200 APIError with code %q, got %T: %v", tc.code, err, err)
				}
			}
		})
	}
}

func TestStreamChatCompletionsMultimodalWirePayload(t *testing.T) {
	var mu sync.Mutex
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		mu.Lock()
		if err := json.Unmarshal(raw, &capturedBody); err != nil {
			mu.Unlock()
			t.Fatalf("unmarshal body: %v", err)
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"saw image"}}]}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL+"/v1", "test-key", "chat", "en")
	resp, err := c.StreamChat(context.Background(), ChatRequest{
		Model: "vision-model",
		Messages: []Message{
			{
				Role: "user",
				ContentParts: []ContentPart{
					{Type: "text", Text: "What is in this screenshot?"},
					{
						Type: "image_url",
						ImageURL: &ImageURL{
							URL:    "data:image/png;base64,iVBORw0KGgo=",
							Detail: "high",
						},
					},
				},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("StreamChat chat multimodal: %v", err)
	}
	if resp.Content != "saw image" {
		t.Errorf("resp.Content = %q, want saw image", resp.Content)
	}

	mu.Lock()
	defer mu.Unlock()
	msgs, ok := capturedBody["messages"].([]any)
	if !ok || len(msgs) != 1 {
		t.Fatalf("expected 1 wire message, got %#v", capturedBody["messages"])
	}
	msg0, ok := msgs[0].(map[string]any)
	if !ok {
		t.Fatalf("unexpected msg0 type: %T", msgs[0])
	}
	if _, hasContentParts := msg0["content_parts"]; hasContentParts {
		t.Errorf("wire message must serialize ContentParts under 'content', not 'content_parts'")
	}
	parts, ok := msg0["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("expected 2 content parts under 'content', got %#v", msg0["content"])
	}

	p0 := parts[0].(map[string]any)
	if p0["type"] != "text" || p0["text"] != "What is in this screenshot?" {
		t.Errorf("unexpected part[0]: %#v", p0)
	}
	p1 := parts[1].(map[string]any)
	imgObj, ok := p1["image_url"].(map[string]any)
	if p1["type"] != "image_url" || !ok {
		t.Fatalf("unexpected part[1]: %#v", p1)
	}
	if imgObj["url"] != "data:image/png;base64,iVBORw0KGgo=" || imgObj["detail"] != "high" {
		t.Errorf("unexpected image_url object: %#v", imgObj)
	}
}

func TestStreamResponsesMultimodalWirePayload(t *testing.T) {
	var mu sync.Mutex
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		mu.Lock()
		if err := json.Unmarshal(raw, &capturedBody); err != nil {
			mu.Unlock()
			t.Fatalf("unmarshal body: %v", err)
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"analyzed\"}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":2,\"total_tokens\":7}}}\n\n")
	}))
	defer srv.Close()

	c := NewClient(srv.URL+"/v1", "test-key", "responses", "en")
	resp, err := c.StreamChat(context.Background(), ChatRequest{
		Model: "gpt-4o",
		Messages: []Message{
			{Role: "system", Content: "Be concise."},
			{
				Role: "user",
				ContentParts: []ContentPart{
					{Type: "text", Text: "Inspect this UI"},
					{Type: "text", Text: ""}, // empty text skipped
					{Type: "image_url", ImageURL: &ImageURL{URL: "data:image/png;base64,AAAA"}},
					{Type: "image_url", ImageURL: nil}, // nil ImageURL skipped
				},
			},
			{
				Role: "assistant",
				ToolCalls: []ToolCall{
					{ID: "call_9", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"a.txt"}`}},
				},
			},
			{
				Role:       "tool",
				ToolCallID: "call_9",
				Content:    "file-body",
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("StreamChat responses multimodal: %v", err)
	}
	if resp.Content != "analyzed" || resp.Usage.TotalTokens != 7 {
		t.Errorf("unexpected response: %+v", resp)
	}

	mu.Lock()
	defer mu.Unlock()
	if capturedBody["instructions"] != "Be concise." {
		t.Errorf("instructions = %#v, want 'Be concise.'", capturedBody["instructions"])
	}
	inputItems, ok := capturedBody["input"].([]any)
	if !ok || len(inputItems) != 3 {
		t.Fatalf("expected 3 input items (user, function_call, function_call_output), got %#v", capturedBody["input"])
	}

	userItem := inputItems[0].(map[string]any)
	if userItem["role"] != "user" {
		t.Errorf("input[0].role = %#v", userItem["role"])
	}
	parts, ok := userItem["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("expected 2 non-empty multimodal parts in responses input, got %#v", userItem["content"])
	}
	tp := parts[0].(map[string]any)
	ip := parts[1].(map[string]any)
	if tp["type"] != "input_text" || tp["text"] != "Inspect this UI" {
		t.Errorf("unexpected input_text part: %#v", tp)
	}
	if ip["type"] != "input_image" || ip["image_url"] != "data:image/png;base64,AAAA" {
		t.Errorf("unexpected input_image part: %#v", ip)
	}

	fcItem := inputItems[1].(map[string]any)
	if fcItem["type"] != "function_call" || fcItem["call_id"] != "call_9" {
		t.Errorf("unexpected function_call item: %#v", fcItem)
	}
	fcoItem := inputItems[2].(map[string]any)
	if fcoItem["type"] != "function_call_output" || fcoItem["call_id"] != "call_9" || fcoItem["output"] != "file-body" {
		t.Errorf("unexpected function_call_output item: %#v", fcoItem)
	}
}

func TestReasoningEffortWirePayload(t *testing.T) {
	isolateXDGDirs(t)

	var mu sync.Mutex
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("unmarshal body: %v", err)
		}
		mu.Lock()
		capturedBody = body
		mu.Unlock()

		switch r.URL.Path {
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
		case "/v1/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"analyzed\"}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":2,\"total_tokens\":7}}}\n\n")
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cases := []struct {
		name       string
		api        string
		effort     string
		wantEffort string // effort sent on the wire; "" sends no reasoning field at all
		wantText   string
	}{
		{"chat sends low", "chat", "low", "low", "ok"},
		{"responses sends low", "responses", "low", "low", "analyzed"},
		{"chat trims and lowercases", "chat", " Low ", "low", "ok"},
		{"responses lowercases", "responses", "LOW", "low", "analyzed"},
		{"chat omits none", "chat", "none", "", "ok"},
		{"responses omits none", "responses", "none", "", "analyzed"},
		{"chat omits spaced none", "chat", "  None  ", "", "ok"},
		{"responses omits whitespace", "responses", "   ", "", "analyzed"},
		{"chat omits empty", "chat", "", "", "ok"},
		{"responses omits empty", "responses", "", "", "analyzed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			capturedBody = nil
			mu.Unlock()

			c := NewClient(srv.URL+"/v1", "", tc.api, "en")
			resp, err := c.StreamChat(context.Background(), ChatRequest{
				Model:           "gpt-4o",
				Messages:        []Message{{Role: "user", Content: "ping"}},
				ReasoningEffort: tc.effort,
			}, nil)
			if err != nil {
				t.Fatalf("StreamChat %s: %v", tc.api, err)
			}
			if resp.Content != tc.wantText {
				t.Errorf("Content = %q, want %q", resp.Content, tc.wantText)
			}

			mu.Lock()
			body := capturedBody
			mu.Unlock()
			if body == nil {
				t.Fatal("the server captured no request body")
			}
			key, other := "reasoning_effort", "reasoning"
			if tc.api == "responses" {
				key, other = "reasoning", "reasoning_effort"
			}
			got, ok := body[key]
			switch {
			case tc.wantEffort == "":
				if ok {
					t.Errorf("%s body must omit %s, got %#v", tc.api, key, got)
				}
			case !ok:
				t.Errorf("%s body lacks %s, want %q", tc.api, key, tc.wantEffort)
			case tc.api == "responses":
				if want := map[string]any{"effort": tc.wantEffort}; !reflect.DeepEqual(got, want) {
					t.Errorf("reasoning = %#v, want %#v", got, want)
				}
			case got != tc.wantEffort:
				t.Errorf("reasoning_effort = %#v, want %q", got, tc.wantEffort)
			}
			if got, ok := body[other]; ok {
				t.Errorf("%s body must not carry %s, got %#v", tc.api, other, got)
			}
		})
	}
}

func TestRetry429WithBackoffVsQuotaNoRetry(t *testing.T) {
	t.Run("HTTP429TransientRetriesWithExponentialBackoff", func(t *testing.T) {
		var mu sync.Mutex
		var times []time.Time

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			times = append(times, time.Now())
			attempt := len(times)
			mu.Unlock()

			if attempt <= 2 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":"rate_limit_exceeded","message":"too many requests"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok-after-429"}}]}`))
		}))
		defer srv.Close()

		c := NewClient(srv.URL+"/v1", "k", "chat", "en")
		c.MaxRetries = 3
		c.RetryBaseDelay = 20 * time.Millisecond

		resp, err := c.StreamChat(context.Background(), ChatRequest{
			Model:    "m",
			Messages: []Message{{Role: "user", Content: "ping"}},
		}, nil)
		if err != nil {
			t.Fatalf("expected 429 transient recovery, got: %v", err)
		}
		if resp.Content != "ok-after-429" {
			t.Errorf("Content = %q, want ok-after-429", resp.Content)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(times) != 3 {
			t.Fatalf("expected 3 attempts, got %d", len(times))
		}
		gap1 := times[1].Sub(times[0])
		gap2 := times[2].Sub(times[1])
		if gap1 < 15*time.Millisecond {
			t.Errorf("first retry backoff too short: %v (want >= 15ms)", gap1)
		}
		if gap2 < 30*time.Millisecond {
			t.Errorf("second retry backoff too short: %v (want >= 30ms)", gap2)
		}
	})

	t.Run("HTTP429ExhaustsMaxRetries", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":"rate_limit_exceeded","message":"still busy"}}`))
		}))
		defer srv.Close()

		c := NewClient(srv.URL+"/v1", "k", "chat", "en")
		c.MaxRetries = 2
		c.RetryBaseDelay = time.Millisecond

		_, err := c.StreamChat(context.Background(), ChatRequest{
			Model:    "m",
			Messages: []Message{{Role: "user", Content: "ping"}},
		}, nil)
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError after exhausting retries, got %T: %v", err, err)
		}
		if apiErr.StatusCode != http.StatusTooManyRequests || apiErr.Code != "rate_limit_exceeded" {
			t.Errorf("unexpected APIError: %+v", apiErr)
		}
		if hits.Load() != 3 {
			t.Errorf("expected 3 total hits (1 + 2 retries), got %d", hits.Load())
		}
	})

	quotaCases := []struct {
		name     string
		status   int
		body     string
		wantCode string
	}{
		{
			name:     "insufficient_balance_code",
			status:   http.StatusTooManyRequests,
			body:     `{"error":{"code":"insufficient_balance","message":"wallet balance empty"}}`,
			wantCode: "insufficient_balance",
		},
		{
			name:     "quota_exhausted_code",
			status:   http.StatusTooManyRequests,
			body:     `{"error":{"code":"quota_exhausted","message":"monthly limit reached"}}`,
			wantCode: "quota_exhausted",
		},
		{
			name:     "insufficient_balance_in_message_only",
			status:   http.StatusPaymentRequired,
			body:     `{"error":{"message":"Account error: insufficient_balance on current plan"}}`,
			wantCode: "insufficient_balance",
		},
		{
			name:     "quota_exhausted_in_message_only",
			status:   http.StatusTooManyRequests,
			body:     `{"message":"upstream quota_exhausted for key"}`,
			wantCode: "quota_exhausted",
		},
	}

	for _, tc := range quotaCases {
		t.Run("QuotaErrorNoRetry_"+tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := NewClient(srv.URL+"/v1", "k", "chat", "en")
			c.MaxRetries = 3
			c.RetryBaseDelay = time.Millisecond

			_, err := c.StreamChat(context.Background(), ChatRequest{
				Model:    "m",
				Messages: []Message{{Role: "user", Content: "ping"}},
			}, nil)
			var qErr *QuotaError
			if !errors.As(err, &qErr) {
				t.Fatalf("expected *QuotaError, got %T: %v", err, err)
			}
			if qErr.Code != tc.wantCode {
				t.Errorf("QuotaError.Code = %q, want %q", qErr.Code, tc.wantCode)
			}
			if hits.Load() != 1 {
				t.Errorf("QuotaError must NOT retry, got %d hits", hits.Load())
			}
		})
	}
}

func TestNormalizeBaseURLDoubleAndTrailingPaths(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{
			in:   "  https://api.example.com/v1///  ",
			want: "https://api.example.com/v1",
		},
		{
			in:   "https://api.example.com/v1/chat/completions///",
			want: "https://api.example.com/v1",
		},
		{
			in:   "https://api.example.com/v1/CHAT/COMPLETIONS/",
			want: "https://api.example.com/v1",
		},
		{
			in:   "https://api.example.com/v1//chat/completions/",
			want: "https://api.example.com/v1",
		},
		{
			in:   "https://api.example.com/v1/models/chat/completions",
			want: "https://api.example.com/v1",
		},
		{
			in:   "https://api.example.com/proxy/v1/responses//",
			want: "https://api.example.com/proxy/v1",
		},
		{
			in:   "https://api.example.com/proxy/v1/models///",
			want: "https://api.example.com/proxy/v1",
		},
		{
			in:   "https://api.example.com/v1/v1/",
			want: "https://api.example.com/v1/v1",
		},
		{
			in:   "https://api.example.com/v1/chat/completions/responses",
			want: "https://api.example.com/v1/chat/completions",
		},
	}

	for _, tc := range cases {
		if got := NormalizeBaseURL(tc.in); got != tc.want {
			t.Errorf("NormalizeBaseURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestListModels404WhenV1ModelsMissing(t *testing.T) {
	t.Run("BareHostTriesModelsThenV1ModelsAndReturns404", func(t *testing.T) {
		var mu sync.Mutex
		var paths []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"no models endpoint"}}`))
		}))
		defer srv.Close()

		c := NewClient(srv.URL, "k", "chat", "en")
		_, err := c.ListModels(context.Background())

		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError, got %T: %v", err, err)
		}
		if apiErr.StatusCode != http.StatusNotFound || apiErr.Code != "not_found" {
			t.Errorf("unexpected APIError: %+v", apiErr)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(paths) != 2 || paths[0] != "/models" || paths[1] != "/v1/models" {
			t.Errorf("expected requests [/models /v1/models], got %v", paths)
		}
	})

	t.Run("NonBareV1PathDoesNotDoubleV1On404", func(t *testing.T) {
		var mu sync.Mutex
		var paths []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			http.NotFound(w, r)
		}))
		defer srv.Close()

		c := NewClient(srv.URL+"/v1", "k", "chat", "en")
		_, err := c.ListModels(context.Background())

		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError, got %T: %v", err, err)
		}
		if apiErr.StatusCode != http.StatusNotFound {
			t.Errorf("StatusCode = %d, want 404", apiErr.StatusCode)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(paths) != 1 || paths[0] != "/v1/models" {
			t.Errorf("expected single request [/v1/models], got %v", paths)
		}
	})
}

func isolateXDGDirs(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
}

type failingRoundTripper struct {
	failures int32
	failure  error
	calls    atomic.Int32
	timesMu  sync.Mutex
	times    []time.Time
	next     http.RoundTripper
}

func (f *failingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	f.timesMu.Lock()
	f.times = append(f.times, time.Now())
	f.timesMu.Unlock()
	if f.calls.Add(1) <= f.failures {
		return nil, f.failure
	}
	return f.next.RoundTrip(req)
}

func TestNewClientRetryDefaults(t *testing.T) {
	isolateXDGDirs(t)

	c := NewClient("", "", "", "en")
	if DefaultMaxRetries != 6 {
		t.Errorf("DefaultMaxRetries = %d, want 6", DefaultMaxRetries)
	}
	if c.MaxRetries != 6 {
		t.Errorf("MaxRetries = %d, want 6", c.MaxRetries)
	}
	if c.RetryBaseDelay != 500*time.Millisecond {
		t.Errorf("RetryBaseDelay = %v, want 500ms", c.RetryBaseDelay)
	}
}

func TestRetryBackoffProgression(t *testing.T) {
	isolateXDGDirs(t)
	for base, delaysMS := range map[time.Duration][]time.Duration{
		500 * time.Millisecond: {500, 1000, 2000, 4000, 8000, 16000, 16000},
		20 * time.Millisecond:  {20, 40, 80, 160, 320, 640, 1280, 2560, 5120, 10240, 16000},
		20 * time.Second:       {16000},
	} {
		for attempt, ms := range delaysMS {
			if got := retryBackoff(base, attempt, ""); got != ms*time.Millisecond {
				t.Errorf("base %v, attempt %d: got %v, want %dms", base, attempt, got, ms)
			}
		}
		if got := retryBackoff(base, 100, ""); got != 16*time.Second {
			t.Errorf("base %v, attempt 100: got %v, want 16s", base, got)
		}
	}
}

func TestRetryBackoffHonoursRetryAfterHeader(t *testing.T) {
	isolateXDGDirs(t)

	now := time.Now()
	in20s := now.Add(20 * time.Second).UTC().Format(http.TimeFormat)
	in5min := now.Add(5 * time.Minute).UTC().Format(http.TimeFormat)
	anHourAgo := now.Add(-time.Hour).UTC().Format(http.TimeFormat)

	cases := []struct {
		name    string
		base    time.Duration
		attempt int
		header  string
		min     time.Duration
		max     time.Duration
	}{
		{
			name:   "delta_seconds_larger_than_backoff_wins",
			base:   20 * time.Millisecond,
			header: "7",
			min:    7 * time.Second,
			max:    7 * time.Second,
		},
		{
			name:   "delta_seconds_capped_at_30s",
			base:   20 * time.Millisecond,
			header: "120",
			min:    30 * time.Second,
			max:    30 * time.Second,
		},
		{
			name:   "delta_seconds_beyond_uint64_capped_at_30s",
			base:   20 * time.Millisecond,
			header: "184467440737095516160",
			min:    30 * time.Second,
			max:    30 * time.Second,
		},
		{
			name:   "delta_seconds_overflowing_duration_capped_at_30s",
			base:   20 * time.Millisecond,
			header: "18446744074",
			min:    30 * time.Second,
			max:    30 * time.Second,
		},
		{
			name:   "delta_seconds_zero_loses_to_backoff",
			base:   20 * time.Millisecond,
			header: "0",
			min:    20 * time.Millisecond,
			max:    20 * time.Millisecond,
		},
		{
			name:    "delta_seconds_smaller_than_capped_backoff_loses",
			base:    20 * time.Millisecond,
			attempt: 10,
			header:  "7",
			min:     16 * time.Second,
			max:     16 * time.Second,
		},
		{
			name:    "delta_seconds_larger_than_capped_backoff_wins",
			base:    20 * time.Millisecond,
			attempt: 10,
			header:  "20",
			min:     20 * time.Second,
			max:     20 * time.Second,
		},
		{
			name:   "http_date_wins",
			base:   20 * time.Millisecond,
			header: in20s,
			min:    18 * time.Second, // HTTP dates omit fractional seconds.
			max:    20 * time.Second,
		},
		{
			name:   "http_date_capped_at_30s",
			base:   20 * time.Millisecond,
			header: in5min,
			min:    30 * time.Second,
			max:    30 * time.Second,
		},
		{
			name:   "http_date_in_the_past_loses_to_backoff",
			base:   20 * time.Millisecond,
			header: anHourAgo,
			min:    20 * time.Millisecond,
			max:    20 * time.Millisecond,
		},
		{
			name:   "empty_header_uses_backoff",
			base:   20 * time.Millisecond,
			header: "",
			min:    20 * time.Millisecond,
			max:    20 * time.Millisecond,
		},
		{
			name:   "malformed_header_uses_backoff",
			base:   20 * time.Millisecond,
			header: "soon",
			min:    20 * time.Millisecond,
			max:    20 * time.Millisecond,
		},
		{
			name:   "negative_delta_uses_backoff",
			base:   20 * time.Millisecond,
			header: "-3",
			min:    20 * time.Millisecond,
			max:    20 * time.Millisecond,
		},
		{
			name:   "fractional_delta_uses_backoff",
			base:   20 * time.Millisecond,
			header: "1.5",
			min:    20 * time.Millisecond,
			max:    20 * time.Millisecond,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := retryBackoff(tc.base, tc.attempt, tc.header)
			if got < tc.min || got > tc.max {
				t.Errorf("retryBackoff(%v, %d, %q) = %v, want [%v, %v]", tc.base, tc.attempt, tc.header, got, tc.min, tc.max)
			}
		})
	}
}

func TestRetrySixAlternating429And503ThenSuccess(t *testing.T) {
	isolateXDGDirs(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n <= 6 {
			status := http.StatusTooManyRequests
			if n%2 == 0 {
				status = http.StatusServiceUnavailable
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"code":"try_later","message":"busy"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok-after-six"}}]}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL+"/v1", "", "chat", "en")
	c.RetryBaseDelay = time.Millisecond

	resp, err := c.StreamChat(context.Background(), ChatRequest{
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "ping"}},
	}, nil)
	if err != nil {
		t.Fatalf("expected recovery on the 7th request, got: %v", err)
	}
	if resp.Content != "ok-after-six" {
		t.Errorf("Content = %q, want ok-after-six", resp.Content)
	}
	if got := hits.Load(); got != 7 {
		t.Errorf("hits = %d, want 7 (1 initial + 6 retries)", got)
	}
}

func TestRetrySevenTransientFailuresReturnLastAPIError(t *testing.T) {
	isolateXDGDirs(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		status := http.StatusServiceUnavailable
		if n%2 == 1 {
			status = http.StatusTooManyRequests
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":{"code":"try_later","message":"busy %d"}}`, n)
	}))
	defer srv.Close()

	c := NewClient(srv.URL+"/v1", "", "chat", "en")
	c.RetryBaseDelay = time.Millisecond

	_, err := c.StreamChat(context.Background(), ChatRequest{
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "ping"}},
	}, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError after 7 failed requests, got %T: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusTooManyRequests || apiErr.Message != "busy 7" {
		t.Errorf("expected the 7th and final error to surface, got %+v", apiErr)
	}
	if got := hits.Load(); got != 7 {
		t.Errorf("hits = %d, want 7 (1 initial + 6 retries)", got)
	}
}

func TestRetryTransportErrorsUsePlainBackoff(t *testing.T) {
	isolateXDGDirs(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok-after-transport"}}]}`))
	}))
	defer srv.Close()

	rt := &failingRoundTripper{failures: 2, failure: errors.New("connection refused"), next: http.DefaultTransport}
	c := NewClient(srv.URL+"/v1", "", "chat", "en")
	c.HTTPClient.Transport = rt
	c.RetryBaseDelay = 20 * time.Millisecond

	resp, err := c.StreamChat(context.Background(), ChatRequest{
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "ping"}},
	}, nil)
	if err != nil {
		t.Fatalf("expected recovery after transport errors, got: %v", err)
	}
	if resp.Content != "ok-after-transport" {
		t.Errorf("Content = %q, want ok-after-transport", resp.Content)
	}
	if got := rt.calls.Load(); got != 3 {
		t.Errorf("RoundTrip calls = %d, want 3 (2 failures + 1 success)", got)
	}

	rt.timesMu.Lock()
	defer rt.timesMu.Unlock()
	if len(rt.times) != 3 {
		t.Fatalf("expected 3 RoundTrip timestamps, got %d", len(rt.times))
	}
	gap1 := rt.times[1].Sub(rt.times[0])
	gap2 := rt.times[2].Sub(rt.times[1])
	if gap1 < 15*time.Millisecond {
		t.Errorf("first retry backoff too short: %v (want >= 15ms)", gap1)
	}
	if gap2 < 30*time.Millisecond {
		t.Errorf("second retry backoff too short: %v (want >= 30ms)", gap2)
	}
}

func TestTransportQuotaErrorStopsRetries(t *testing.T) {
	isolateXDGDirs(t)
	rt := &failingRoundTripper{failures: 7, failure: &QuotaError{Code: "quota_exhausted"}}
	c := NewClient("http://example.invalid/v1", "", "chat", "en")
	c.HTTPClient.Transport = rt
	c.RetryBaseDelay = time.Millisecond
	_, err := c.ListModels(context.Background())
	var quota *QuotaError
	if !errors.As(err, &quota) || rt.calls.Load() != 1 {
		t.Fatalf("got %v after %d attempts, want quota error after one", err, rt.calls.Load())
	}
}

func TestRetryWaitsForRetryAfterHeader(t *testing.T) {
	isolateXDGDirs(t)

	var mu sync.Mutex
	var times []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		n := len(times)
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"back in a second"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok-after-retry-after"}}]}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL+"/v1", "", "chat", "en")
	c.RetryBaseDelay = 20 * time.Millisecond

	resp, err := c.StreamChat(context.Background(), ChatRequest{
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "ping"}},
	}, nil)
	if err != nil {
		t.Fatalf("expected recovery after Retry-After, got: %v", err)
	}
	if resp.Content != "ok-after-retry-after" {
		t.Errorf("Content = %q, want ok-after-retry-after", resp.Content)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(times) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(times))
	}
	gap := times[1].Sub(times[0])
	if gap < time.Second {
		t.Errorf("second request arrived after %v, want >= 1s per Retry-After", gap)
	}
	if gap > 5*time.Second {
		t.Errorf("second request arrived after %v, want about 1s", gap)
	}
}

func TestRetryWaitIsCancellable(t *testing.T) {
	isolateXDGDirs(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"back in 30s"}}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL+"/v1", "", "chat", "en")
	c.RetryBaseDelay = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timer := time.AfterFunc(200*time.Millisecond, cancel)
	defer timer.Stop()

	start := time.Now()
	_, err := c.StreamChat(ctx, ChatRequest{
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "ping"}},
	}, nil)
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %T: %v", err, err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("StreamChat took %v to return; cancellation during the Retry-After wait was not honoured", elapsed)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("hits = %d, want 1 (no retry after cancellation)", got)
	}
}

func TestLyonThinkingStrippedFromRequests(t *testing.T) {
	isolateXDGDirs(t)

	msg := Message{
		Role:         "assistant",
		Content:      "done",
		LyonThinking: "private replay scratchpad",
	}
	marshaled, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	if !strings.Contains(string(marshaled), `"lyon_thinking":"private replay scratchpad"`) {
		t.Fatalf("expected lyon_thinking in serialized Message for storage, got %s", marshaled)
	}

	var bodies []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(bodyBytes))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.HasSuffix(r.URL.Path, "/responses") {
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	req := ChatRequest{
		Model: "m",
		Messages: []Message{
			{Role: "user", Content: "hi"},
			msg,
			{Role: "user", Content: "next"},
		},
	}

	for _, api := range []string{"chat", "responses"} {
		c := NewClient(srv.URL+"/v1", "k", api, "en")
		if _, err := c.StreamChat(context.Background(), req, nil); err != nil {
			t.Fatalf("%s StreamChat failed: %v", api, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("got %d requests, want 2", len(bodies))
	}
	for i, body := range bodies {
		if strings.Contains(body, "lyon_thinking") || strings.Contains(body, "private replay scratchpad") {
			t.Errorf("request %d leaked lyon_thinking onto the wire: %s", i, body)
		}
	}
}

// responsesServer routes /v1/responses to onResponses, answers every other
// path with the JSON content "chat-ok" and records each request path.
func responsesServer(t *testing.T, onResponses http.HandlerFunc) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if r.URL.Path != "/v1/responses" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"chat-ok"}}]}`))
			return
		}
		onResponses(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
}

func TestResponsesUnsupportedFallsBackToChatCompletions(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			isolateXDGDirs(t)
			srv, paths := responsesServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"code":"unsupported","message":"no responses here"}}`))
			})
			c := NewClient(srv.URL+"/v1", "", "responses", "en")
			c.RetryBaseDelay = 5 * time.Second // any retry or backoff before the fallback would exceed the bound below
			req := ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "ping"}}}

			start := time.Now()
			resp, err := c.StreamChat(t.Context(), req, nil)
			if err != nil || resp.Content != "chat-ok" {
				t.Fatalf("fallback: got %+v, %v", resp, err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Errorf("fallback took %v; it must follow the %d at once", elapsed, status)
			}
			if resp.ReasoningSource != c.ReasoningSource("m") {
				t.Errorf("fallback response attributed to %q, want %q", resp.ReasoningSource, c.ReasoningSource("m"))
			}
			if got, want := paths(), []string{"/v1/responses", "/v1/chat/completions"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("first call hit %v, want %v", got, want)
			}
			if !c.responsesUnsupported.Load() {
				t.Fatalf("responses %d was not cached", status)
			}
			for range 2 {
				if _, err := c.StreamChat(t.Context(), req, nil); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := c.CloneWithMaxRetries(0).StreamChat(t.Context(), req, nil); err != nil {
				t.Fatal(err)
			}
			if got, want := paths(), slices.Repeat([]string{"/v1/chat/completions"}, 3); !reflect.DeepEqual(got[2:], want) {
				t.Fatalf("after caching hit %v, want %v (client and clone skip the probe)", got[2:], want)
			}
		})
	}
}

func TestResponsesOtherErrorsDoNotTriggerFallback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		probes int // /responses requests before the error surfaces
		quota  bool
	}{
		{"400", http.StatusBadRequest, `{"error":{"code":"invalid_request","message":"bad"}}`, 1, false},
		{"403", http.StatusForbidden, `{"error":{"code":"forbidden","message":"no"}}`, 1, false},
		{"429 quota", http.StatusTooManyRequests, `{"error":{"code":"insufficient_quota","message":"no"}}`, 1, true},
		{"500", http.StatusInternalServerError, `{"error":{"message":"broke"}}`, 1, false},
		{"503 retries", http.StatusServiceUnavailable, `{"error":{"message":"busy"}}`, 3, false},
		{"200 stream error", http.StatusOK, `data: {"error":{"code":"invalid","message":"failed"}}`, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateXDGDirs(t)
			var fail atomic.Bool
			fail.Store(true)
			srv, paths := responsesServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if !fail.Load() {
					_, _ = fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"responses-ok\"}\n\n")
					return
				}
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			})
			c := NewClient(srv.URL+"/v1", "", "responses", "en")
			c.MaxRetries, c.RetryBaseDelay = 2, time.Millisecond
			req := ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "ping"}}}

			_, err := c.StreamChat(t.Context(), req, nil)
			var apiErr *APIError
			var quotaErr *QuotaError
			if tc.quota {
				if !errors.As(err, &quotaErr) {
					t.Fatalf("want QuotaError, got %T: %v", err, err)
				}
			} else if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status {
				t.Fatalf("want APIError %d, got %T: %v", tc.status, err, err)
			}
			if c.responsesUnsupported.Load() {
				t.Fatal("a non-404/405 error must not cache the fallback")
			}
			if got, want := paths(), slices.Repeat([]string{"/v1/responses"}, tc.probes); !reflect.DeepEqual(got, want) {
				t.Fatalf("hit %v, want %d probes of /v1/responses and no chat fallback", got, tc.probes)
			}
			fail.Store(false)
			if resp, err := c.StreamChat(t.Context(), req, nil); err != nil || resp.Content != "responses-ok" {
				t.Fatalf("responses must still be used after %d: %+v, %v", tc.status, resp, err)
			}
		})
	}
}

func TestIsResponsesUnsupported(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{&APIError{StatusCode: http.StatusNotFound}, true},
		{fmt.Errorf("wrapped: %w", &APIError{StatusCode: http.StatusMethodNotAllowed}), true},
		{&APIError{StatusCode: http.StatusInternalServerError}, false},
		{&QuotaError{Code: "quota_exhausted"}, false},
		{errors.New("connection refused"), false},
	} {
		if got := isResponsesUnsupported(tc.err); got != tc.want {
			t.Errorf("isResponsesUnsupported(%v) = %t, want %t", tc.err, got, tc.want)
		}
	}
}

func TestResponsesPromptCacheKey(t *testing.T) {
	isolateXDGDirs(t)
	var mu sync.Mutex
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		_ = json.Unmarshal(raw, &body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if r.URL.Path == "/v1/responses" {
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	for _, tc := range []struct{ name, api, sessionID, want string }{
		{"responses sends key", "responses", "sess-1", "lyonex:sess-1"},
		{"responses trims", "responses", "  sess-1\t\n", "lyonex:sess-1"},
		{"responses omits blank", "responses", "", ""},
		{"responses omits whitespace", "responses", " \t ", ""},
		{"chat never sends key", "chat", "sess-1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			body = nil
			mu.Unlock()
			c := NewClient(srv.URL+"/v1", "", tc.api, "en")
			req := ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "ping"}}, SessionID: tc.sessionID}
			if _, err := c.StreamChat(t.Context(), req, nil); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			got, ok := body["prompt_cache_key"]
			mu.Unlock()
			switch {
			case tc.want == "" && ok:
				t.Errorf("%s sent prompt_cache_key %q", tc.api, got)
			case tc.want != "" && got != tc.want:
				t.Errorf("prompt_cache_key = %#v, want %q", got, tc.want)
			}
		})
	}
}

func TestLocalOnlyMessageFieldsStayOffTheWire(t *testing.T) {
	isolateXDGDirs(t)
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if r.URL.Path == "/v1/responses" {
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	for _, api := range []string{"chat", "responses"} {
		c := NewClient(srv.URL+"/v1", "", api, "en")
		prior := Message{
			Role: "assistant", Content: "earlier answer",
			ReasoningContent: "earlier reasoning", ReasoningSource: c.ReasoningSource("m"),
			LyonThinking: "scratchpad marker", LyonElapsedMS: 987654321,
		}
		req := ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}, prior, {Role: "user", Content: "next"}}}
		if _, err := c.StreamChat(t.Context(), req, nil); err != nil {
			t.Fatalf("%s StreamChat: %v", api, err)
		}
		mu.Lock()
		body := bodies[len(bodies)-1]
		mu.Unlock()
		for _, leak := range []string{"lyon_elapsed_ms", "lyon_thinking", "reasoning_source", "scratchpad marker", "987654321"} {
			if strings.Contains(body, leak) {
				t.Errorf("%s wire leaked %q: %s", api, leak, body)
			}
		}
		if !strings.Contains(body, "earlier answer") {
			t.Errorf("%s wire lost the assistant content: %s", api, body)
		}
		if got := strings.Contains(body, "earlier reasoning"); got != (api == "chat") {
			t.Errorf("%s reasoning replay = %t, want it only on chat: %s", api, got, body)
		}
	}
}

func TestMessageLyonElapsedMSJSON(t *testing.T) {
	stored, err := json.Marshal(Message{Role: "assistant", Content: "done", LyonElapsedMS: 1234})
	if err != nil || !strings.Contains(string(stored), `"lyon_elapsed_ms":1234`) {
		t.Fatalf("stored message = %s, %v; want lyon_elapsed_ms", stored, err)
	}
	if stored, err = json.Marshal(Message{Role: "assistant"}); err != nil || strings.Contains(string(stored), "lyon_elapsed_ms") {
		t.Errorf("a zero duration must be omitted, got %s, %v", stored, err)
	}
	var back Message
	if err := json.Unmarshal([]byte(`{"role":"assistant","lyon_elapsed_ms":42}`), &back); err != nil || back.LyonElapsedMS != 42 {
		t.Errorf("round trip = %+v, %v; want 42ms", back, err)
	}
}

func TestNewClientTransport(t *testing.T) {
	isolateXDGDirs(t)
	c := NewClient("", "", "", "en")
	if c.HTTPClient.Timeout != 5*time.Minute {
		t.Errorf("client timeout = %v, want 5m", c.HTTPClient.Timeout)
	}
	tr, ok := c.HTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport = %T, want *http.Transport", c.HTTPClient.Transport)
	}
	if tr.Proxy == nil || reflect.ValueOf(tr.Proxy).Pointer() != reflect.ValueOf(http.ProxyFromEnvironment).Pointer() {
		t.Error("Proxy is not http.ProxyFromEnvironment")
	}
	if !tr.ForceAttemptHTTP2 || tr.MaxIdleConns != 100 || tr.MaxIdleConnsPerHost != 16 ||
		tr.IdleConnTimeout != 90*time.Second || tr.TLSHandshakeTimeout != 10*time.Second || tr.ExpectContinueTimeout != 1*time.Second {
		t.Errorf("unexpected transport tuning: %+v", tr)
	}
	if tr.DialContext == nil {
		t.Fatal("DialContext is not set")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	conn, err := tr.DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, ok := conn.(*net.TCPConn); !ok {
		t.Fatalf("DialContext returned %T, want *net.TCPConn", conn)
	}
}

func TestCloneWithMaxRetries(t *testing.T) {
	isolateXDGDirs(t)
	if (*Client)(nil).CloneWithMaxRetries(1) != nil {
		t.Fatal("nil client CloneWithMaxRetries must return nil")
	}
	var hits atomic.Int32
	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"busy"}}`))
	}))
	t.Cleanup(busy.Close)
	c := NewClient(busy.URL+"/v1/", "placeholder", "chat", "en")
	c.MaxRetries, c.RetryBaseDelay = 4, time.Millisecond

	clone := c.CloneWithMaxRetries(1)
	if clone == c {
		t.Fatal("CloneWithMaxRetries returned the receiver")
	}
	if clone.BaseURL != c.BaseURL || clone.APIKey != c.APIKey || clone.API != c.API || clone.Lang != c.Lang ||
		clone.HTTPClient != c.HTTPClient || clone.RetryBaseDelay != c.RetryBaseDelay {
		t.Errorf("clone lost a field: %+v", clone)
	}
	if clone.MaxRetries != 1 || c.MaxRetries != 4 {
		t.Errorf("MaxRetries: clone %d, original %d; want 1 and 4", clone.MaxRetries, c.MaxRetries)
	}
	if clone.responsesUnsupported.Load() {
		t.Error("a fresh clone inherited a fallback that never happened")
	}

	req := ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "ping"}}}
	if _, err := c.StreamChat(t.Context(), req, nil); err == nil {
		t.Fatal("expected the 503 to surface")
	}
	if got := hits.Swap(0); got != 5 {
		t.Errorf("original made %d requests, want 5 (1 + 4 retries)", got)
	}
	if _, err := clone.StreamChat(t.Context(), req, nil); err == nil {
		t.Fatal("expected the 503 to surface")
	}
	if got := hits.Load(); got != 2 {
		t.Errorf("clone made %d requests, want 2 (1 + 1 retry)", got)
	}

	// A fallback learned through the clone stays on the clone.
	srv, paths := responsesServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
	})
	for _, x := range []*Client{c, clone} {
		x.BaseURL, x.API = srv.URL+"/v1", "responses"
	}
	if _, err := clone.StreamChat(t.Context(), req, nil); err != nil {
		t.Fatal(err)
	}
	if !clone.responsesUnsupported.Load() || c.responsesUnsupported.Load() {
		t.Fatal("the fallback cached on the clone must stay on the clone")
	}
	if _, err := c.StreamChat(t.Context(), req, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := paths(), []string{"/v1/responses", "/v1/chat/completions", "/v1/responses", "/v1/chat/completions"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("hit %v, want %v (each client probes once)", got, want)
	}
}

func TestTruncatedAndEmptySSERetriesAndErrors(t *testing.T) {
	t.Run("chat reasoning-only truncated SSE retries and recovers without corrupting onEvent", func(t *testing.T) {
		isolateXDGDirs(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if hits.Add(1) <= 2 {
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"stale thought\"}}]}\n\n")
				return
			}
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"clean thought\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"final answer\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		c := NewClient(srv.URL+"/v1", "", "chat", "en")
		c.MaxRetries = 3
		c.RetryBaseDelay = time.Millisecond

		var events []StreamEvent
		resp, err := c.StreamChat(context.Background(), ChatRequest{
			Model:    "m",
			Messages: []Message{{Role: "user", Content: "ping"}},
		}, func(ev StreamEvent) {
			events = append(events, ev)
		})
		if err != nil {
			t.Fatalf("expected recovery after truncated SSE, got: %v", err)
		}
		if resp.Content != "final answer" || resp.ReasoningContent != "clean thought" {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if hits.Load() != 3 {
			t.Fatalf("hits = %d, want 3", hits.Load())
		}
		wantEvents := []StreamEvent{
			{Type: StreamThinking, Delta: "clean thought"},
			{Type: StreamText, Delta: "final answer"},
		}
		if !reflect.DeepEqual(events, wantEvents) {
			t.Fatalf("events = %+v, want %+v (aborted attempt leaked into onEvent)", events, wantEvents)
		}
	})

	t.Run("chat reasoning-only truncated SSE exhausts retries and returns ErrTruncatedStream", func(t *testing.T) {
		isolateXDGDirs(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"partial thinking\"}}]}\n\n")
		}))
		defer srv.Close()

		c := NewClient(srv.URL+"/v1", "", "chat", "en")
		c.MaxRetries = 2
		c.RetryBaseDelay = time.Millisecond

		var events []StreamEvent
		_, err := c.StreamChat(context.Background(), ChatRequest{
			Model:    "m",
			Messages: []Message{{Role: "user", Content: "ping"}},
		}, func(ev StreamEvent) {
			events = append(events, ev)
		})
		if !errors.Is(err, ErrTruncatedStream) {
			t.Fatalf("expected ErrTruncatedStream, got %T: %v", err, err)
		}
		if hits.Load() != 3 {
			t.Fatalf("hits = %d, want 3 (1 initial + 2 retries)", hits.Load())
		}
		if len(events) != 0 {
			t.Fatalf("expected zero events on exhausted truncated retries, got %+v", events)
		}
	})

	t.Run("empty 200 SSE stream retries and fails with ErrTruncatedStream when exhausted", func(t *testing.T) {
		isolateXDGDirs(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := NewClient(srv.URL+"/v1", "", "chat", "en")
		c.MaxRetries = 2
		c.RetryBaseDelay = time.Millisecond

		_, err := c.StreamChat(context.Background(), ChatRequest{
			Model:    "m",
			Messages: []Message{{Role: "user", Content: "ping"}},
		}, nil)
		if !errors.Is(err, ErrTruncatedStream) {
			t.Fatalf("expected ErrTruncatedStream for empty 200 SSE body, got %T: %v", err, err)
		}
		if hits.Load() != 3 {
			t.Fatalf("hits = %d, want 3", hits.Load())
		}
	})

	t.Run("responses reasoning-only truncated SSE retries and recovers", func(t *testing.T) {
		isolateXDGDirs(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if hits.Add(1) == 1 {
				_, _ = fmt.Fprint(w, "data: {\"type\":\"response.reasoning.delta\",\"delta\":\"aborted reasoning\"}\n\n")
				return
			}
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.reasoning.delta\",\"delta\":\"good reasoning\"}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":3,\"output_tokens\":2,\"total_tokens\":5}}}\n\n")
		}))
		defer srv.Close()

		c := NewClient(srv.URL+"/v1", "", "responses", "en")
		c.MaxRetries = 2
		c.RetryBaseDelay = time.Millisecond

		var events []StreamEvent
		resp, err := c.StreamChat(context.Background(), ChatRequest{
			Model:    "m",
			Messages: []Message{{Role: "user", Content: "ping"}},
		}, func(ev StreamEvent) {
			events = append(events, ev)
		})
		if err != nil {
			t.Fatalf("expected responses recovery, got: %v", err)
		}
		if resp.Content != "done" || resp.ReasoningContent != "good reasoning" || resp.Usage.TotalTokens != 5 {
			t.Fatalf("unexpected responses result: %+v", resp)
		}
		if hits.Load() != 2 {
			t.Fatalf("hits = %d, want 2", hits.Load())
		}
		wantEvents := []StreamEvent{
			{Type: StreamThinking, Delta: "good reasoning"},
			{Type: StreamText, Delta: "done"},
			{Type: StreamUsage, Usage: &Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}},
		}
		if !reflect.DeepEqual(events, wantEvents) {
			t.Fatalf("events = %+v, want %+v", events, wantEvents)
		}
	})

	t.Run("responses truncated SSE exhausts retries and returns ErrTruncatedStream", func(t *testing.T) {
		isolateXDGDirs(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.reasoning.delta\",\"delta\":\"only thinking\"}\n\n")
		}))
		defer srv.Close()

		c := NewClient(srv.URL+"/v1", "", "responses", "en")
		c.MaxRetries = 2
		c.RetryBaseDelay = time.Millisecond

		_, err := c.StreamChat(context.Background(), ChatRequest{
			Model:    "m",
			Messages: []Message{{Role: "user", Content: "ping"}},
		}, nil)
		if !errors.Is(err, ErrTruncatedStream) {
			t.Fatalf("expected ErrTruncatedStream on responses exhaustion, got %T: %v", err, err)
		}
		if hits.Load() != 3 {
			t.Fatalf("hits = %d, want 3", hits.Load())
		}
	})

	t.Run("abrupt TCP drop mid-SSE body retries io.ErrUnexpectedEOF and recovers", func(t *testing.T) {
		isolateXDGDirs(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Error("ResponseWriter does not implement http.Hijacker")
					return
				}
				conn, buf, err := hj.Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				chunk := "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"cut off\"}}]}\n\n"
				_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(chunk), chunk)
				_ = buf.Flush()
				_ = conn.Close()
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"survived\"}}]}\n\ndata: [DONE]\n\n")
		}))
		defer srv.Close()

		c := NewClient(srv.URL+"/v1", "", "chat", "en")
		c.MaxRetries = 2
		c.RetryBaseDelay = time.Millisecond

		resp, err := c.StreamChat(context.Background(), ChatRequest{
			Model:    "m",
			Messages: []Message{{Role: "user", Content: "ping"}},
		}, nil)
		if err != nil {
			t.Fatalf("expected recovery after abrupt TCP drop, got: %v", err)
		}
		if resp.Content != "survived" || hits.Load() != 2 {
			t.Fatalf("unexpected result: resp=%+v hits=%d", resp, hits.Load())
		}
	})

	t.Run("finish_reason without DONE and response.done are accepted as terminal", func(t *testing.T) {
		chatResp, err := parseChatSSE(strings.NewReader("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thought\"},\"finish_reason\":\"length\"}]}\n\n"), nil)
		if err != nil || chatResp.ReasoningContent != "thought" {
			t.Fatalf("parseChatSSE with finish_reason failed: %+v, %v", chatResp, err)
		}
		respResp, err := parseResponsesSSE(strings.NewReader("data: {\"type\":\"response.reasoning.delta\",\"delta\":\"thought\"}\n\ndata: {\"type\":\"response.done\"}\n\n"), nil)
		if err != nil || respResp.ReasoningContent != "thought" {
			t.Fatalf("parseResponsesSSE with response.done failed: %+v, %v", respResp, err)
		}
	})
}
