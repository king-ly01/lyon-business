package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// matrixKey is the deterministic key every matrix request carries. It is
// long enough that no ordinary word contains it.
const matrixKey = "sk-ant-matrix-key-0123456789abcdef"

// capturedRequest is what a mock saw: method, decoded path, wire-escaped
// path, query, headers and the
// decoded JSON body with numbers kept exact.
type capturedRequest struct {
	method, path, escaped, query string
	header                       http.Header
	body                         map[string]any
	raw                          []byte
}

func (c capturedRequest) headerValues() map[string]string {
	out := map[string]string{}
	for k, v := range c.header {
		out[strings.ToLower(k)] = strings.Join(v, ",")
	}
	return out
}

// mockProvider records every request and lets a script answer by call number.
type mockProvider struct {
	mu       sync.Mutex
	requests []capturedRequest
	total    int
	respond  func(w http.ResponseWriter, r *http.Request, n int)
}

func (m *mockProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	_ = dec.Decode(&body)
	m.mu.Lock()
	m.requests = append(m.requests, capturedRequest{method: r.Method, path: r.URL.Path, escaped: r.URL.EscapedPath(), query: r.URL.RawQuery, header: r.Header.Clone(), body: body, raw: raw})
	m.total++
	n := m.total
	m.mu.Unlock()
	if m.respond != nil {
		m.respond(w, r, n)
	}
}

// take drains the recorded requests so each turn reads only its own; the
// script counter keeps counting across turns.
func (m *mockProvider) take() []capturedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.requests
	m.requests = nil
	return out
}

func (m *mockProvider) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.total
}

// startMock serves respond on a loopback ephemeral port.
func startMock(t *testing.T, respond func(w http.ResponseWriter, r *http.Request, n int)) (*mockProvider, *httptest.Server) {
	t.Helper()
	m := &mockProvider{respond: respond}
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return m, srv
}

func sse(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	for _, ev := range events {
		_, _ = fmt.Fprint(w, ev)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func ndjson(w http.ResponseWriter, records ...string) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	flusher, _ := w.(http.Flusher)
	for _, rec := range records {
		_, _ = fmt.Fprint(w, rec+"\n")
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func data(obj string) string { return "data: " + obj + "\n\n" }

func event(name, obj string) string { return "event: " + name + "\ndata: " + obj + "\n\n" }

func jsonError(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// ---- per-protocol wire scripts ----

// wireScript describes one protocol for the common table: its endpoint on
// a mock, the model it takes, how it says "text" and "two tool calls", and
// the credential headers a request must carry.
type wireScript struct {
	api      API
	selector string
	model    string
	endpoint func(base string) string
	postPath string
	postQry  string
	auth     func(headers map[string]string) error
	text     func(w http.ResponseWriter, text string, usage Usage)
	tools    func(w http.ResponseWriter)
}

var matrixScripts = []wireScript{
	{
		api: APIChat, selector: "chat", model: "gpt-4o",
		endpoint: func(b string) string { return b + "/v1" }, postPath: "/v1/chat/completions",
		auth: bearerAuth,
		text: func(w http.ResponseWriter, text string, u Usage) {
			sse(w, data(`{"choices":[{"delta":{"content":`+js(text)+`}}]}`), data(fmt.Sprintf(`{"choices":[],"usage":%s}`, usageJSON(u))), data("[DONE]"))
		},
		tools: func(w http.ResponseWriter) {
			sse(w,
				data(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`),
				data(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.txt\"}"}}]}}]}`),
				data(`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"b.txt\"}"}}]},"finish_reason":"tool_calls"}]}`),
				data(`{"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`), data("[DONE]"))
		},
	},
	{
		api: APIResponses, selector: "responses", model: "gpt-5",
		endpoint: func(b string) string { return b + "/v1" }, postPath: "/v1/responses",
		auth: bearerAuth,
		text: func(w http.ResponseWriter, text string, u Usage) {
			sse(w, data(`{"type":"response.output_text.delta","delta":`+js(text)+`}`), data(fmt.Sprintf(`{"type":"response.completed","response":{"usage":%s}}`, responsesUsageJSON(u))))
		},
		tools: func(w http.ResponseWriter) {
			sse(w,
				data(`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_a","type":"function_call","call_id":"call_a","name":"read_file","arguments":""}}`),
				data(`{"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":0,"delta":"{\"path\":"}`),
				data(`{"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":0,"delta":"\"a.txt\"}"}`),
				data(`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_a","type":"function_call","call_id":"call_a","name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}`),
				data(`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_b","type":"function_call","call_id":"call_b","name":"read_file","arguments":"{\"path\":\"b.txt\"}"}}`),
				data(`{"type":"response.completed","response":{"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`))
		},
	},
	{
		api: APIAnthropic, selector: "anthropic", model: "claude-3-5-sonnet",
		endpoint: func(b string) string { return b }, postPath: "/v1/messages",
		auth: func(h map[string]string) error {
			if h["x-api-key"] != matrixKey || h["authorization"] != "" || h["anthropic-version"] != "2023-06-01" {
				return fmt.Errorf("anthropic headers = %v", h)
			}
			return nil
		},
		text: func(w http.ResponseWriter, text string, u Usage) {
			sse(w, anthropicText(text, u)...)
		},
		tools: func(w http.ResponseWriter) {
			sse(w, anthropicTools()...)
		},
	},
	{
		api: APIGemini, selector: "gemini", model: "gemini-2.0-flash",
		endpoint: func(b string) string { return b }, postPath: "/v1beta/models/gemini-2.0-flash:streamGenerateContent", postQry: "alt=sse",
		auth: func(h map[string]string) error {
			if h["x-goog-api-key"] != matrixKey || h["authorization"] != "" {
				return fmt.Errorf("gemini headers = %v", h)
			}
			return nil
		},
		text: func(w http.ResponseWriter, text string, u Usage) {
			sse(w, geminiText(text, u)...)
		},
		tools: func(w http.ResponseWriter) {
			sse(w, geminiTools()...)
		},
	},
	{
		api: APIAzure, selector: "azure", model: "gpt-4o",
		endpoint: func(b string) string { return b }, postPath: "/openai/deployments/gpt-4o/chat/completions", postQry: "api-version=2024-10-21",
		auth: func(h map[string]string) error {
			if h["api-key"] != matrixKey || h["authorization"] != "" {
				return fmt.Errorf("azure headers = %v", h)
			}
			return nil
		},
		text: func(w http.ResponseWriter, text string, u Usage) {
			sse(w, data(`{"choices":[{"delta":{"content":`+js(text)+`}}]}`), data(fmt.Sprintf(`{"choices":[],"usage":%s}`, usageJSON(u))), data("[DONE]"))
		},
		tools: func(w http.ResponseWriter) {
			sse(w,
				data(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]}}]}`),
				data(`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"b.txt\"}"}}]},"finish_reason":"tool_calls"}]}`),
				data(`{"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`), data("[DONE]"))
		},
	},
	{
		api: APIAzureResponses, selector: "azure-responses", model: "gpt-5",
		endpoint: func(b string) string { return b }, postPath: "/openai/responses", postQry: "api-version=2025-03-01-preview",
		auth: func(h map[string]string) error {
			if h["api-key"] != matrixKey || h["authorization"] != "" {
				return fmt.Errorf("azure headers = %v", h)
			}
			return nil
		},
		text: func(w http.ResponseWriter, text string, u Usage) {
			sse(w, data(`{"type":"response.output_text.delta","delta":`+js(text)+`}`), data(fmt.Sprintf(`{"type":"response.completed","response":{"usage":%s}}`, responsesUsageJSON(u))))
		},
		tools: func(w http.ResponseWriter) {
			sse(w,
				data(`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_a","type":"function_call","call_id":"call_a","name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}`),
				data(`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_b","type":"function_call","call_id":"call_b","name":"read_file","arguments":"{\"path\":\"b.txt\"}"}}`),
				data(`{"type":"response.completed","response":{"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`))
		},
	},
	{
		api: APIOllama, selector: "ollama", model: "qwen:7b",
		endpoint: func(b string) string { return b }, postPath: "/api/chat",
		auth: bearerAuth,
		text: func(w http.ResponseWriter, text string, u Usage) {
			ndjson(w, fmt.Sprintf(`{"message":{"role":"assistant","content":%s},"done":false}`, js(text)), fmt.Sprintf(`{"done":true,"done_reason":"stop","prompt_eval_count":%d,"eval_count":%d}`, u.PromptTokens, u.CompletionTokens))
		},
		tools: func(w http.ResponseWriter) {
			ndjson(w, `{"message":{"role":"assistant","tool_calls":[{"function":{"name":"read_file","arguments":{"path":"a.txt"}}}]},"done":false}`,
				`{"message":{"role":"assistant","tool_calls":[{"function":{"name":"read_file","arguments":{"path":"b.txt"}}}]},"done":false}`,
				`{"done":true,"done_reason":"tool_calls","prompt_eval_count":5,"eval_count":2}`)
		},
	},
	{
		// Bedrock on a loopback double: a non-regional host binds the key as
		// a bearer token, so the SigV4 path itself is covered in bedrock_test.go.
		api: APIBedrock, selector: "bedrock", model: "anthropic.claude-3-5-sonnet-20241022-v2:0",
		endpoint: func(b string) string { return b }, postPath: "/model/anthropic.claude-3-5-sonnet-20241022-v2:0/converse-stream",
		auth: bearerAuth,
		text: func(w http.ResponseWriter, text string, u Usage) {
			eventStream(w, bedrockText(text, u)...)
		},
		tools: func(w http.ResponseWriter) {
			eventStream(w, bedrockTools()...)
		},
	},
}

func bearerAuth(h map[string]string) error {
	if h["authorization"] != "Bearer "+matrixKey {
		return fmt.Errorf("bearer headers = %v", h)
	}
	return nil
}

func js(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func usageJSON(u Usage) string {
	b, _ := json.Marshal(u)
	return string(b)
}

func responsesUsageJSON(u Usage) string {
	return fmt.Sprintf(`{"input_tokens":%d,"output_tokens":%d,"total_tokens":%d}`, u.PromptTokens, u.CompletionTokens, u.TotalTokens)
}

func anthropicText(text string, u Usage) []string {
	return []string{
		event("message_start", fmt.Sprintf(`{"type":"message_start","message":{"usage":{"input_tokens":%d,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`, u.PromptTokens)),
		event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":`+js(text)+`}}`),
		event("content_block_stop", `{"type":"content_block_stop","index":0}`),
		event("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":%d}}`, u.CompletionTokens)),
		event("message_stop", `{"type":"message_stop"}`),
	}
}

func anthropicTools() []string {
	return []string{
		event("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":5,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`),
		event("ping", `{"type":"ping"}`),
		event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`),
		event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"read both"}}`),
		event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-thinking-A"}}`),
		event("content_block_stop", `{"type":"content_block_stop","index":0}`),
		event("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_a","name":"read_file","input":{}}}`),
		event("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"a.txt\"}"}}`),
		event("content_block_stop", `{"type":"content_block_stop","index":1}`),
		event("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call_b","name":"read_file","input":{"path":"b.txt"}}}`),
		event("content_block_stop", `{"type":"content_block_stop","index":2}`),
		event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":2}}`),
		event("message_stop", `{"type":"message_stop"}`),
	}
}

func geminiText(text string, u Usage) []string {
	return []string{
		data(fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"text":%s}]},"index":0}],"usageMetadata":{"promptTokenCount":%d,"candidatesTokenCount":%d,"totalTokenCount":%d}}`, js(text), u.PromptTokens, u.CompletionTokens, u.TotalTokens)),
		data(fmt.Sprintf(`{"candidates":[{"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":%d,"candidatesTokenCount":%d,"totalTokenCount":%d}}`, u.PromptTokens, u.CompletionTokens, u.TotalTokens)),
	}
}

func geminiTools() []string {
	return []string{
		data(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.txt"}},"thoughtSignature":"sig-first-call"},{"functionCall":{"name":"read_file","args":{"path":"b.txt"}},"thoughtSignature":"sig-second-call"}]},"index":0}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}`),
		data(`{"candidates":[{"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}`),
	}
}

func scriptFor(api API) wireScript {
	for _, s := range matrixScripts {
		if s.api == api {
			return s
		}
	}
	panic("no script for " + api)
}

// matrixClient builds a client for one script on the mock, with a tiny
// backoff so retry cases stay fast.
func matrixClient(srv *httptest.Server, s wireScript, key string) *Client {
	c := NewClient(s.endpoint(srv.URL), key, s.selector, "en")
	c.RetryBaseDelay = time.Millisecond
	return c
}

func collect(resp *ChatResponse, events []StreamEvent) string {
	var sb strings.Builder
	for _, ev := range events {
		if ev.Type == StreamText {
			sb.WriteString(ev.Delta)
		}
	}
	return sb.String()
}

var goldenUsage = Usage{PromptTokens: 10, CompletionTokens: 4, TotalTokens: 14}

// goldenHistory is the §9 history: S1,S2, user text+PNG, assistant text with
// two same-name calls, both results (one failed), S3 between them, U2.
func goldenHistory() []Message {
	return []Message{
		{Role: "system", Content: "S1"}, {Role: "system", Content: "S2"},
		{Role: "user", ContentParts: []ContentPart{{Type: "text", Text: "look"}, {Type: "image_url", ImageURL: &ImageURL{URL: goldenImage}}}},
		{Role: "assistant", Content: "reading", ToolCalls: []ToolCall{
			{ID: "call_a", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"a.txt"}`}},
			{ID: "call_b", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"b.txt"}`}},
		}},
		result("call_b", "b failed", true), result("call_a", "a ok", false),
		{Role: "system", Content: "S3"},
		{Role: "user", Content: "U2"},
	}
}

// TestProtocolMatrix runs the common table over every selector: exact
// method/path/query and mutually exclusive headers, the history golden
// projection, a text reply with usage, then a tool reply and the next
// request carrying the results.
func TestProtocolMatrix(t *testing.T) {
	for _, s := range matrixScripts {
		t.Run(string(s.api), func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
				if n == 1 {
					s.text(w, "ok", goldenUsage)
					return
				}
				s.tools(w)
			})
			c := matrixClient(srv, s, matrixKey)
			var events []StreamEvent
			resp, err := c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: goldenHistory()}, func(ev StreamEvent) { events = append(events, ev) })
			if err != nil {
				t.Fatalf("text turn: %v", err)
			}
			if resp.Content != "ok" || collect(resp, events) != "ok" || resp.Usage != goldenUsage {
				t.Fatalf("text turn = %+v events=%+v", resp, events)
			}
			if resp.ReasoningSource != c.ReasoningSource(s.model) || !strings.Contains(resp.ReasoningSource, "|"+string(s.api)+"|") {
				t.Fatalf("reasoning source = %q", resp.ReasoningSource)
			}
			reqs := m.take()
			if len(reqs) != 1 {
				t.Fatalf("%d requests, want 1", len(reqs))
			}
			assertWireRequest(t, s, reqs[0])
			assertGoldenBody(t, s, reqs[0].body)

			// Second turn: the provider answers with two calls, the engine
			// runs them, and the next request carries both results back.
			events = nil
			resp, err = c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: goldenHistory()}, func(ev StreamEvent) { events = append(events, ev) })
			if err != nil {
				t.Fatalf("tool turn: %v", err)
			}
			if len(resp.ToolCalls) != 2 || resp.ToolCalls[0].Function.Name != "read_file" || resp.ToolCalls[0].Function.Arguments != `{"path":"a.txt"}` || resp.ToolCalls[1].Function.Arguments != `{"path":"b.txt"}` {
				t.Fatalf("tool calls = %+v", resp.ToolCalls)
			}
			ids := []string{resp.ToolCalls[0].ID, resp.ToolCalls[1].ID}
			if ids[0] == "" || ids[1] == "" || ids[0] == ids[1] {
				t.Fatalf("call ids = %v", ids)
			}
			if s.api == APIAnthropic || s.api == APIGemini || s.api == APIBedrock {
				if resp.Native == nil || resp.Native.API != string(s.api) || resp.Native.Source == "" || len(resp.Native.Parts) == 0 {
					t.Fatalf("native envelope missing on %s", s.api)
				}
				signed := 0
				for _, p := range resp.Native.Parts {
					if p.ThoughtSignature != "" || p.Signature != "" {
						signed++
					}
				}
				if signed == 0 {
					t.Fatalf("%s envelope carries no signature: %+v", s.api, resp.Native.Parts)
				}
			} else if resp.Native != nil {
				t.Fatalf("no envelope expected on %s", s.api)
			}
			reqs = m.take()
			if len(reqs) != 1 {
				t.Fatalf("tool turn made %d requests", len(reqs))
			}
			next := append(goldenHistory(), assistantOf(resp), result(ids[0], "ran a", false), result(ids[1], "ran b", true))
			_, err = c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: next}, nil)
			if err != nil {
				t.Fatalf("result turn: %v", err)
			}
			reqs = m.take()
			if len(reqs) != 1 {
				t.Fatalf("result turn made %d requests", len(reqs))
			}
			assertResultsPresent(t, s, reqs[0].body, ids)
			assertNoLocalFields(t, reqs[0].raw)
		})
	}
}

func assistantOf(resp *ChatResponse) Message {
	m := Message{Role: "assistant", Content: resp.Content, ToolCalls: resp.ToolCalls, Native: resp.Native}
	for i := range m.ToolCalls {
		if isSyntheticCallID(m.ToolCalls[i].ID) {
			m.ToolCalls[i].ID = resp.ToolCalls[i].ID
		}
	}
	return m
}

func assertWireRequest(t *testing.T, s wireScript, req capturedRequest) {
	t.Helper()
	if req.method != http.MethodPost || req.path != s.postPath || req.query != s.postQry {
		t.Fatalf("request = %s %s?%s, want POST %s?%s", req.method, req.path, req.query, s.postPath, s.postQry)
	}
	h := req.headerValues()
	if !strings.Contains(h["content-type"], "application/json") {
		t.Fatalf("content-type = %q", h["content-type"])
	}
	if err := s.auth(h); err != nil {
		t.Fatal(err)
	}
	// Exactly one credential header on every protocol.
	cred := 0
	for _, name := range []string{"authorization", "x-api-key", "api-key", "x-goog-api-key"} {
		if h[name] != "" {
			cred++
		}
	}
	if cred != 1 {
		t.Fatalf("%d credential headers: %v", cred, h)
	}
	if h["user-agent"] == matrixKey {
		t.Fatal("credential-shaped user agent")
	}
}

// dig walks a decoded JSON body along a path. A string step names a key; a
// dotted string names nested keys with numeric segments as array indices;
// an int indexes an array.
func dig(v any, path ...any) any {
	for _, p := range path {
		switch step := p.(type) {
		case string:
			for _, seg := range strings.Split(step, ".") {
				if idx, err := strconv.Atoi(seg); err == nil {
					a, ok := v.([]any)
					if !ok || idx < 0 || idx >= len(a) {
						return nil
					}
					v = a[idx]
					continue
				}
				m, ok := v.(map[string]any)
				if !ok {
					return nil
				}
				v = m[seg]
			}
		case int:
			a, ok := v.([]any)
			if !ok || step < 0 || step >= len(a) {
				return nil
			}
			v = a[step]
		}
	}
	return v
}

func asArr(v any) []any {
	a, _ := v.([]any)
	return a
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func assertGoldenBody(t *testing.T, s wireScript, body map[string]any) {
	t.Helper()
	b := func(path ...any) any { return dig(body, path...) }
	switch s.api {
	case APIChat, APIAzure:
		msgs := asArr(b("messages"))
		if s.api == APIAzure {
			if _, has := body["model"]; has {
				t.Fatal("azure chat body must not carry model")
			}
		} else if b("model") != s.model {
			t.Fatalf("model = %v", b("model"))
		}
		wantRoles := []string{"system", "system", "user", "assistant", "tool", "tool", "system", "user"}
		if len(msgs) != len(wantRoles) {
			t.Fatalf("messages = %d, want %d", len(msgs), len(wantRoles))
		}
		for i, r := range wantRoles {
			if dig(msgs[i], "role") != r {
				t.Errorf("message %d role = %v, want %s", i, dig(msgs[i], "role"), r)
			}
		}
		if dig(msgs[6], "content") != "S3" || dig(msgs[2], "content.0.type") != "text" || dig(msgs[2], "content.1.type") != "image_url" || !strings.HasPrefix(fmt.Sprint(dig(msgs[2], "content.1.image_url.url")), "data:image/png;base64,") {
			t.Errorf("chat keeps original positions: %v", msgs)
		}
		// Results keep their arrival order (b first) on the legacy wire.
		if dig(msgs[4], "tool_call_id") != "call_b" || dig(msgs[4], "content") != "b failed" || dig(msgs[5], "tool_call_id") != "call_a" || dig(msgs[3], "tool_calls.0.id") != "call_a" || dig(msgs[3], "tool_calls.1.id") != "call_b" {
			t.Errorf("chat tool exchange: %v", msgs)
		}
	case APIResponses, APIAzureResponses:
		if b("instructions") != "S1\n\nS2" {
			t.Fatalf("instructions = %v", b("instructions"))
		}
		if s.api == APIAzureResponses && b("model") != s.model {
			t.Fatalf("azure responses model = %v", b("model"))
		}
		items := asArr(b("input"))
		want := []string{"message", "message", "function_call", "function_call", "function_call_output", "function_call_output", "message", "message"}
		if len(items) != len(want) {
			t.Fatalf("input = %d items: %v", len(items), items)
		}
		for i, typ := range want {
			// The legacy wire leaves the type off a message item.
			if got := dig(items[i], "type"); got != typ && !(typ == "message" && got == nil) {
				t.Errorf("item %d type = %v, want %s", i, got, typ)
			}
			if dig(items[i], "role") == "system" {
				t.Errorf("item %d is a system role", i)
			}
		}
		if dig(items[6], "role") != "developer" || dig(items[6], "content") != "S3" {
			t.Errorf("S3 must be a developer item exactly once: %v", items[6])
		}
		if dig(items[0], "content.0.type") != "input_text" || dig(items[0], "content.1.type") != "input_image" {
			t.Errorf("user parts = %v", dig(items[0], "content"))
		}
		if dig(items[4], "call_id") != "call_b" || dig(items[4], "output") != "b failed" || dig(items[5], "call_id") != "call_a" || dig(items[2], "call_id") != "call_a" || dig(items[3], "call_id") != "call_b" {
			t.Errorf("responses tool exchange: %v", items)
		}
	case APIAnthropic:
		if b("model") != s.model || b("max_tokens") != json.Number("8192") || b("stream") != true {
			t.Fatalf("anthropic envelope = %v", body)
		}
		sys := asArr(b("system"))
		if len(sys) != 2 || dig(sys[0], "text") != "S1" || dig(sys[1], "text") != "S2" || dig(sys[0], "type") != "text" {
			t.Fatalf("system = %v", sys)
		}
		msgs := asArr(b("messages"))
		if len(msgs) != 3 {
			t.Fatalf("messages = %v", msgs)
		}
		u, a, u2 := asArr(dig(msgs[0], "content")), asArr(dig(msgs[1], "content")), asArr(dig(msgs[2], "content"))
		if dig(msgs[0], "role") != "user" || dig(msgs[1], "role") != "assistant" || dig(msgs[2], "role") != "user" {
			t.Fatalf("roles = %v", msgs)
		}
		if dig(u[0], "type") != "text" || dig(u[0], "text") != "look" || dig(u[1], "type") != "image" || dig(u[1], "source.type") != "base64" || dig(u[1], "source.media_type") != "image/png" || !strings.HasPrefix(fmt.Sprint(dig(u[1], "source.data")), "iVBOR") {
			t.Fatalf("user blocks = %v", u)
		}
		if dig(a[0], "type") != "text" || dig(a[1], "type") != "tool_use" || dig(a[1], "id") != "call_a" || dig(a[1], "input.path") != "a.txt" || dig(a[2], "id") != "call_b" || dig(a[2], "input.path") != "b.txt" {
			t.Fatalf("assistant blocks = %v", a)
		}
		if dig(u2[0], "type") != "tool_result" || dig(u2[0], "tool_use_id") != "call_a" || dig(u2[0], "content") != "a ok" || dig(u2[0], "is_error") != false {
			t.Fatalf("result a = %v", u2[0])
		}
		if dig(u2[1], "tool_use_id") != "call_b" || dig(u2[1], "is_error") != true || dig(u2[1], "content") != "b failed" {
			t.Fatalf("result b = %v", u2[1])
		}
		if dig(u2[2], "type") != "text" || dig(u2[2], "text") != "[Context update]\nS3" || dig(u2[3], "text") != "U2" {
			t.Fatalf("context then user text = %v", u2)
		}
	case APIGemini:
		if _, has := body["model"]; has {
			t.Fatal("gemini body must not carry model")
		}
		if dig(body, "systemInstruction.parts.0.text") != "S1" || dig(body, "systemInstruction.parts.1.text") != "S2" {
			t.Fatalf("systemInstruction = %v", body["systemInstruction"])
		}
		if dig(body, "generationConfig.candidateCount") != json.Number("1") {
			t.Fatalf("generationConfig = %v", body["generationConfig"])
		}
		content := asArr(b("contents"))
		if len(content) != 3 {
			t.Fatalf("contents = %v", content)
		}
		if dig(content[0], "role") != "user" || dig(content[0], "parts.0.text") != "look" || dig(content[0], "parts.1.inlineData.mimeType") != "image/png" || !strings.HasPrefix(fmt.Sprint(dig(content[0], "parts.1.inlineData.data")), "iVBOR") {
			t.Fatalf("user content = %v", content[0])
		}
		if dig(content[1], "role") != "model" || dig(content[1], "parts.0.text") != "reading" || dig(content[1], "parts.1.functionCall.name") != "read_file" || dig(content[1], "parts.1.functionCall.args.path") != "a.txt" || dig(content[1], "parts.2.functionCall.args.path") != "b.txt" {
			t.Fatalf("model content = %v", content[1])
		}
		if dig(content[2], "parts.0.functionResponse.name") != "read_file" || dig(content[2], "parts.0.functionResponse.response.output") != "a ok" || dig(content[2], "parts.1.functionResponse.response.error") != "b failed" || dig(content[2], "parts.2.text") != "[Context update]\nS3" || dig(content[2], "parts.3.text") != "U2" {
			t.Fatalf("result content = %v", content[2])
		}
	case APIBedrock:
		if _, has := body["model"]; has {
			t.Fatal("bedrock body must not carry model: it rides the path")
		}
		if b("inferenceConfig.maxTokens") != json.Number("8192") {
			t.Fatalf("bedrock envelope = %v", body)
		}
		sys := asArr(b("system"))
		if len(sys) != 2 || dig(sys[0], "text") != "S1" || dig(sys[1], "text") != "S2" {
			t.Fatalf("bedrock system = %v", sys)
		}
		msgs := asArr(b("messages"))
		if len(msgs) != 3 {
			t.Fatalf("messages = %v", msgs)
		}
		u, a, u2 := asArr(dig(msgs[0], "content")), asArr(dig(msgs[1], "content")), asArr(dig(msgs[2], "content"))
		if dig(msgs[0], "role") != "user" || dig(msgs[1], "role") != "assistant" || dig(msgs[2], "role") != "user" {
			t.Fatalf("roles = %v", msgs)
		}
		if dig(u[0], "text") != "look" || dig(u[1], "image.format") != "png" || !strings.HasPrefix(fmt.Sprint(dig(u[1], "image.source.bytes")), "iVBOR") {
			t.Fatalf("user blocks = %v", u)
		}
		if dig(a[0], "text") != "reading" || dig(a[1], "toolUse.toolUseId") != "call_a" || dig(a[1], "toolUse.name") != "read_file" || dig(a[1], "toolUse.input.path") != "a.txt" || dig(a[2], "toolUse.toolUseId") != "call_b" || dig(a[2], "toolUse.input.path") != "b.txt" {
			t.Fatalf("assistant blocks = %v", a)
		}
		if dig(u2[0], "toolResult.toolUseId") != "call_a" || dig(u2[0], "toolResult.status") != "success" || dig(u2[0], "toolResult.content.0.text") != "a ok" {
			t.Fatalf("result a = %v", u2[0])
		}
		if dig(u2[1], "toolResult.toolUseId") != "call_b" || dig(u2[1], "toolResult.status") != "error" || dig(u2[1], "toolResult.content.0.text") != "b failed" {
			t.Fatalf("result b = %v", u2[1])
		}
		if dig(u2[2], "text") != "[Context update]\nS3" || dig(u2[3], "text") != "U2" {
			t.Fatalf("context then user text = %v", u2)
		}
	case APIOllama:
		if b("model") != s.model || b("stream") != true {
			t.Fatalf("ollama envelope = %v", body)
		}
		msgs := asArr(b("messages"))
		wantRoles := []string{"system", "user", "assistant", "tool", "tool", "user"}
		if len(msgs) != len(wantRoles) {
			t.Fatalf("messages = %v", msgs)
		}
		for i, r := range wantRoles {
			if dig(msgs[i], "role") != r {
				t.Errorf("message %d role = %v, want %s", i, dig(msgs[i], "role"), r)
			}
		}
		if dig(msgs[0], "content") != "S1\n\nS2" {
			t.Errorf("system = %v", msgs[0])
		}
		if dig(msgs[1], "content") != "look" || !strings.HasPrefix(fmt.Sprint(dig(msgs[1], "images.0")), "iVBOR") {
			t.Errorf("user = %v", msgs[1])
		}
		if dig(msgs[2], "content") != "reading" || dig(msgs[2], "tool_calls.0.function.name") != "read_file" || dig(msgs[2], "tool_calls.0.function.arguments.path") != "a.txt" || dig(msgs[2], "tool_calls.1.function.arguments.path") != "b.txt" {
			t.Errorf("assistant = %v", msgs[2])
		}
		if _, has := asMap(dig(msgs[2], "tool_calls.0"))["id"]; has {
			t.Errorf("ollama wire must not carry tool call IDs: %v", dig(msgs[2], "tool_calls.0"))
		}
		if dig(msgs[3], "tool_name") != "read_file" || dig(msgs[3], "content") != "a ok" || dig(msgs[4], "content") != "b failed" {
			t.Errorf("tool messages = %v", msgs[3:5])
		}
		if dig(msgs[5], "content") != "[Context update]\nS3\n\nU2" {
			t.Errorf("trailing user = %v", msgs[5])
		}
	}
}

func assertResultsPresent(t *testing.T, s wireScript, body map[string]any, ids []string) {
	t.Helper()
	b := func(path ...any) any { return dig(body, path...) }
	switch s.api {
	case APIChat, APIAzure:
		msgs := asArr(b("messages"))
		n := len(msgs)
		if dig(msgs[n-2], "role") != "tool" || dig(msgs[n-2], "tool_call_id") != ids[0] || dig(msgs[n-2], "content") != "ran a" || dig(msgs[n-1], "tool_call_id") != ids[1] {
			t.Fatalf("chat results = %v", msgs[n-2:])
		}
	case APIResponses, APIAzureResponses:
		items := asArr(b("input"))
		n := len(items)
		if dig(items[n-2], "type") != "function_call_output" || dig(items[n-2], "call_id") != ids[0] || dig(items[n-2], "output") != "ran a" || dig(items[n-1], "call_id") != ids[1] {
			t.Fatalf("responses results = %v", items[n-2:])
		}
	case APIAnthropic, APIBedrock:
		msgs := asArr(b("messages"))
		u := asArr(dig(msgs[len(msgs)-1], "content"))
		if s.api == APIAnthropic {
			if dig(u[0], "type") != "tool_result" || dig(u[0], "tool_use_id") != ids[0] || dig(u[0], "content") != "ran a" || dig(u[1], "tool_use_id") != ids[1] || dig(u[1], "is_error") != true {
				t.Fatalf("anthropic results = %v", u)
			}
			return
		}
		if dig(u[0], "toolResult.toolUseId") != ids[0] || dig(u[0], "toolResult.status") != "success" || dig(u[0], "toolResult.content.0.text") != "ran a" || dig(u[1], "toolResult.toolUseId") != ids[1] || dig(u[1], "toolResult.status") != "error" || dig(u[1], "toolResult.content.0.text") != "ran b" {
			t.Fatalf("bedrock results = %v", u)
		}
	case APIGemini:
		content := asArr(b("contents"))
		c := asArr(dig(content[len(content)-1], "parts"))
		if dig(c[0], "functionResponse.name") != "read_file" || dig(c[0], "functionResponse.response.output") != "ran a" || dig(c[1], "functionResponse.response.error") != "ran b" {
			t.Fatalf("gemini results = %v", c)
		}
	case APIOllama:
		msgs := asArr(b("messages"))
		n := len(msgs)
		if dig(msgs[n-2], "role") != "tool" || dig(msgs[n-2], "tool_name") != "read_file" || dig(msgs[n-2], "content") != "ran a" || dig(msgs[n-1], "content") != "ran b" {
			t.Fatalf("ollama results = %v", msgs[n-2:])
		}
	}
}

// assertNoLocalFields fails when local bookkeeping reached any wire.
func assertNoLocalFields(t *testing.T, raw []byte) {
	t.Helper()
	for _, marker := range []string{"lyon_native", "lyon_thinking", "lyon_elapsed_ms", "reasoning_source", "lyon_tool_failed", "lyon_compact_facts", "lyon_output_metadata", "lyon_interruption"} {
		if bytes.Contains(raw, []byte(marker)) {
			t.Fatalf("local field %q on the wire: %s", marker, raw)
		}
	}
}

// TestProtocolMatrixMidTurnSystemIsNeverElevated covers the mid-turn
// compaction summary: Responses routes never send it as a system item,
// native routes keep it as user context after the results, Chat and Ollama
// keep it as a system message in place.
func TestProtocolMatrixMidTurnSystemIsNeverElevated(t *testing.T) {
	const summary = "[Context summary]\nThe earlier conversation was compacted."
	for _, s := range matrixScripts {
		t.Run(string(s.api), func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { s.text(w, "ok", goldenUsage) })
			c := matrixClient(srv, s, matrixKey)
			msgs := []Message{
				{Role: "system", Content: "S1"}, {Role: "user", Content: "q1"},
				call("c1", "read_file", `{}`), result("c1", "out", false),
				{Role: "system", Content: summary},
				{Role: "user", Content: "q2"},
			}
			if _, err := c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: msgs}, nil); err != nil {
				t.Fatalf("%s: %v", s.api, err)
			}
			body := m.take()[0].body
			b := func(path ...any) any { return dig(body, path...) }
			switch s.api {
			case APIChat, APIAzure:
				msgs := asArr(b("messages"))
				if len(msgs) != 6 || dig(msgs[3], "role") != "tool" || dig(msgs[4], "role") != "system" || dig(msgs[4], "content") != summary || dig(msgs[5], "role") != "user" {
					t.Fatalf("chat summary = %v", msgs)
				}
			case APIResponses, APIAzureResponses:
				if b("instructions") != "S1" {
					t.Fatalf("instructions = %v", b("instructions"))
				}
				items := asArr(b("input"))
				if dig(items[3], "role") != "developer" || dig(items[3], "content") != summary {
					t.Fatalf("summary item = %v", items)
				}
				for _, it := range items {
					if dig(it, "role") == "system" {
						t.Fatalf("system item in input: %v", items)
					}
				}
			case APIAnthropic, APIGemini, APIOllama, APIBedrock:
				if s.api == APIAnthropic && (len(asArr(b("system"))) != 1 || dig(body, "system.0.text") != "S1") {
					t.Fatalf("anthropic system = %v", b("system"))
				}
				if s.api == APIBedrock && (len(asArr(b("system"))) != 1 || dig(body, "system.0.text") != "S1" || dig(body, "system.0.cachePoint") != nil) {
					t.Fatalf("bedrock system = %v", b("system"))
				}
				if s.api == APIGemini && (len(asArr(b("systemInstruction.parts"))) != 1) {
					t.Fatalf("gemini system = %v", b("systemInstruction"))
				}
				if s.api == APIOllama && (dig(body, "messages.0.content") != "S1" || dig(body, "messages.0.role") != "system") {
					t.Fatalf("ollama system = %v", dig(body, "messages.0"))
				}
				raw, _ := encodeJSON(body)
				if !strings.Contains(string(raw), "[Context update]\\n"+strings.ReplaceAll(summary, "\n", "\\n")) {
					t.Fatalf("summary must be user context after the results: %s", raw)
				}
				if s.api == APIOllama {
					msgs := asArr(b("messages"))
					for _, mm := range msgs[1:] {
						if dig(mm, "role") == "system" {
							t.Fatalf("ollama must convert a later system to user text: %v", msgs)
						}
					}
				}
			}
		})
	}
}

// TestProtocolMatrixSwitchStripsForeignReplay: an assistant message that
// carries a signed envelope from one provider never shows its signatures on
// any other protocol, and not even on its own when the source changed.
func TestProtocolMatrixSwitchStripsForeignReplay(t *testing.T) {
	const sig = "sig-UNIQUE-signature-value"
	original := Message{Role: "assistant", Content: "", ToolCalls: []ToolCall{{ID: "call_a", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"a.txt"}`}}},
		Native: &NativeReplay{V: 1, API: "gemini", Source: "foreign-source", Parts: []NativePart{
			{Kind: "thought", Text: "hidden thought UNIQUE", ThoughtSignature: sig},
			{Kind: "call", ID: "call_a", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.txt"}`), ThoughtSignature: sig},
		}}}
	for _, s := range matrixScripts {
		t.Run(string(s.api), func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { s.text(w, "ok", goldenUsage) })
			c := matrixClient(srv, s, matrixKey)
			msgs := []Message{{Role: "system", Content: "S"}, {Role: "user", Content: "q"}, original, result("call_a", "out", false), {Role: "user", Content: "more"}}
			if _, err := c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: msgs}, nil); err != nil {
				t.Fatalf("%s: %v", s.api, err)
			}
			raw := string(m.take()[0].raw)
			if strings.Contains(raw, sig) || strings.Contains(raw, "hidden thought UNIQUE") || strings.Contains(raw, "lyon_native") {
				t.Fatalf("%s leaked a foreign signature or hidden text: %s", s.api, raw)
			}
		})
	}
	// Same source on the producing protocol replays the signed parts, and
	// a /model switch on the same provider strips them.
	gs := scriptFor(APIGemini)
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		sse(w, data(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.txt"}},"thoughtSignature":"`+sig+`"}]},"index":0}]}`), data(`{"candidates":[{"finishReason":"STOP","index":0}]}`))
	})
	c := matrixClient(srv, gs, matrixKey)
	resp, err := c.StreamChat(context.Background(), ChatRequest{Model: gs.model, Messages: []Message{{Role: "user", Content: "q"}}}, nil)
	if err != nil || resp.Native == nil || resp.Native.API != "gemini" || len(resp.Native.Parts) != 1 || resp.Native.Parts[0].ThoughtSignature != sig {
		t.Fatalf("signed reply must seal its envelope: %+v %v", resp, err)
	}
	msgs := []Message{{Role: "user", Content: "q"}, assistantOf(resp), result(resp.ToolCalls[0].ID, "out", false), {Role: "user", Content: "more"}}
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: gs.model, Messages: msgs}, nil); err != nil {
		t.Fatal(err)
	}
	m.take()
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: gs.model, Messages: msgs}, nil); err != nil {
		t.Fatal(err)
	}
	if raw := string(m.take()[0].raw); !strings.Contains(raw, `"thoughtSignature":"`+sig+`"`) {
		t.Fatalf("same-source gemini must replay the thoughtSignature: %s", raw)
	}
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "gemini-2.5-flash", Messages: msgs}, nil); err != nil {
		t.Fatal(err)
	}
	if raw := string(m.take()[0].raw); strings.Contains(raw, sig) {
		t.Fatalf("a /model switch must strip the previous source signature: %s", raw)
	}
	// A different key on the same endpoint is a different source too.
	other := matrixClient(srv, gs, matrixKey+"-other")
	if _, err := other.StreamChat(context.Background(), ChatRequest{Model: gs.model, Messages: msgs}, nil); err != nil {
		t.Fatal(err)
	}
	if raw := string(m.take()[0].raw); strings.Contains(raw, sig) {
		t.Fatalf("a credential change must strip the previous source signature: %s", raw)
	}
}

// TestProtocolMatrixResilience: 429 with Retry-After then 503 then a valid
// stream is three sends and one output; auth and validation failures send
// once; a stream cut after output is not retried and never switches models.
func TestProtocolMatrixResilience(t *testing.T) {
	for _, s := range matrixScripts {
		t.Run(string(s.api), func(t *testing.T) {
			t.Run("429 then 503 then valid", func(t *testing.T) {
				m, srv := startMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
					switch n {
					case 1:
						w.Header().Set("Retry-After", "0")
						jsonError(w, http.StatusTooManyRequests, `{"error":{"code":"rate_limit","message":"slow down"},"type":"error"}`)
					case 2:
						jsonError(w, http.StatusServiceUnavailable, `{"error":"unavailable"}`)
					default:
						s.text(w, "ok", goldenUsage)
					}
				})
				c := matrixClient(srv, s, matrixKey)
				var events []StreamEvent
				resp, err := c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) { events = append(events, ev) })
				if err != nil || resp.Content != "ok" {
					t.Fatalf("%s: %+v %v", s.api, resp, err)
				}
				if got := collect(resp, events); got != "ok" {
					t.Fatalf("double output: %q", got)
				}
				if n := m.count(); n != 3 {
					t.Fatalf("%d sends, want 3", n)
				}
			})
			t.Run("auth, validation and billing send once", func(t *testing.T) {
				// 401/403/400 would fail the same way on every model and stay
				// put; 402 is a quota signal that sends once but may switch.
				for _, tc := range []struct {
					status    int
					canSwitch bool
				}{{http.StatusUnauthorized, false}, {http.StatusForbidden, false}, {http.StatusBadRequest, false}, {http.StatusPaymentRequired, true}} {
					m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
						jsonError(w, tc.status, `{"error":{"code":"bad","message":"no"},"type":"error"}`)
					})
					c := matrixClient(srv, s, matrixKey)
					_, err := c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
					if err == nil {
						t.Fatalf("%s %d: expected an error", s.api, tc.status)
					}
					var apiErr *APIError
					if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status {
						t.Fatalf("%s %d: %v", s.api, tc.status, err)
					}
					if isRetryableStreamErr(err) || fallbackWorthy(err) != tc.canSwitch {
						t.Fatalf("%s %d: retry=%v switch=%v: %v", s.api, tc.status, isRetryableStreamErr(err), fallbackWorthy(err), err)
					}
					if n := m.count(); n != 1 {
						t.Fatalf("%s %d: %d sends, want 1", s.api, tc.status, n)
					}
				}
			})
			t.Run("529 retries", func(t *testing.T) {
				m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
					if n == 1 {
						w.WriteHeader(529)
						_, _ = w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
						return
					}
					s.text(w, "ok", goldenUsage)
				})
				c := matrixClient(srv, s, matrixKey)
				resp, err := c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
				if err != nil || resp.Content != "ok" || m.count() != 2 {
					t.Fatalf("%s: %+v %v after %d sends", s.api, resp, err, m.count())
				}
			})
			t.Run("truncated after output", func(t *testing.T) {
				// Every codec is cut after its first text record with no
				// terminal event: one send, no retry, no switch, no
				// envelope. Before any text the legacy codecs would retry;
				// the native routes mark the failure as committed.
				m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
					switch s.api {
					case APIOllama:
						ndjson(w, `{"message":{"role":"assistant","content":"partial"},"done":false}`)
					case APIAnthropic:
						sse(w, anthropicText("partial", goldenUsage)[:4]...)
					case APIGemini:
						sse(w, data(`{"candidates":[{"content":{"parts":[{"text":"partial"}]},"index":0}]}`))
					case APIResponses, APIAzureResponses:
						sse(w, data(`{"type":"response.output_text.delta","delta":"partial"}`))
					case APIBedrock:
						eventStream(w, bedrockText("partial", goldenUsage)[:3]...)
					default:
						sse(w, data(`{"choices":[{"delta":{"content":"partial"}}]}`))
					}
				})
				c := matrixClient(srv, s, matrixKey)
				c.RetryBaseDelay = time.Millisecond
				c.MaxRetries = 2
				var events []StreamEvent
				resp, err := c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) { events = append(events, ev) })
				if err == nil || resp != nil {
					t.Fatalf("%s: truncated stream accepted: %+v", s.api, resp)
				}
				if !errors.Is(err, ErrTruncatedStream) {
					t.Fatalf("%s: %v", s.api, err)
				}
				if fallbackWorthy(err) {
					t.Fatalf("%s: truncation must never switch models: %v", s.api, err)
				}
				if n := m.count(); n != 1 {
					t.Fatalf("%s: %d sends after output, want 1", s.api, n)
				}
				if seen := collect(nil, events); seen != "partial" {
					t.Fatalf("%s: output was duplicated or dropped: %q", s.api, seen)
				}
				if resp != nil && resp.Native != nil {
					t.Fatal("no envelope may be attached to a failed reply")
				}
			})
			t.Run("truncated before output retries on every route", func(t *testing.T) {
				// Headers and framing arrive, then EOF before any content:
				// a precommit interruption every route may send again.
				m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
					switch s.api {
					case APIOllama:
						w.Header().Set("Content-Type", "application/x-ndjson")
					case APIBedrock:
						w.Header().Set("Content-Type", bedrockEventStream)
					default:
						w.Header().Set("Content-Type", "text/event-stream")
					}
				})
				c := matrixClient(srv, s, matrixKey)
				c.MaxRetries = 1
				_, err := c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
				if err == nil || !errors.Is(err, ErrTruncatedStream) {
					t.Fatalf("%s: %v", s.api, err)
				}
				if n := m.count(); n != 2 {
					t.Fatalf("%s: %d sends before output, want 2", s.api, n)
				}
			})
			t.Run("cancel during body returns promptly", func(t *testing.T) {
				release := make(chan struct{})
				m, srv := startMock(t, func(w http.ResponseWriter, r *http.Request, _ int) {
					switch s.api {
					case APIOllama:
						w.Header().Set("Content-Type", "application/x-ndjson")
					case APIBedrock:
						w.Header().Set("Content-Type", bedrockEventStream)
					default:
						w.Header().Set("Content-Type", "text/event-stream")
					}
					w.WriteHeader(http.StatusOK)
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					select {
					case <-release:
					case <-r.Context().Done():
					}
				})
				c := matrixClient(srv, s, matrixKey)
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() {
					_, err := c.StreamChat(ctx, ChatRequest{Model: s.model, Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
					done <- err
				}()
				deadline := time.After(5 * time.Second)
				for m.count() == 0 {
					select {
					case <-deadline:
						close(release)
						t.Fatal("server never saw the request")
					case <-time.After(time.Millisecond):
					}
				}
				cancel()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("%s: %v", s.api, err)
					}
				case <-time.After(5 * time.Second):
					close(release)
					t.Fatalf("%s: cancel did not return", s.api)
				}
				close(release)
			})
		})
	}
}

// TestProtocolMatrixSecretCanaries reflects the resolved key from every
// surface a provider controls: text, thinking, a tool argument, an error
// body, a plain error body and the model listing. None may survive whole or
// in pieces on any public surface.
func TestProtocolMatrixSecretCanaries(t *testing.T) {
	const key = "sk-ant-canary-0123456789abcdef0123"
	half := key[:len(key)/2]
	tail := key[len(half):]
	for _, s := range matrixScripts {
		t.Run(string(s.api), func(t *testing.T) {
			_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
				switch n {
				case 1: // split text across records
					switch s.api {
					case APIOllama:
						ndjson(w, `{"message":{"role":"assistant","content":"the key is `+half+`"},"done":false}`, `{"message":{"role":"assistant","content":"`+tail+` ok"},"done":false}`, `{"done":true,"done_reason":"stop","prompt_eval_count":1,"eval_count":1}`)
					case APIAnthropic:
						head, tailEvents := anthropicText("", goldenUsage)[:2], anthropicText("", goldenUsage)[3:]
						sse(w, append(append(head, event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"the key is `+half+`"}}`), event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+tail+` ok"}}`)), tailEvents...)...)
					case APIGemini:
						sse(w, data(`{"candidates":[{"content":{"parts":[{"text":"the key is `+half+`"}]},"index":0}]}`), data(`{"candidates":[{"content":{"parts":[{"text":"`+tail+` ok"}]},"index":0}]}`), data(`{"candidates":[{"finishReason":"STOP","index":0}]}`))
					case APIBedrock:
						eventStream(w, bedrockSplitText("the key is "+half, tail+" ok")...)
					case APIResponses, APIAzureResponses:
						sse(w, data(`{"type":"response.output_text.delta","delta":"the key is `+half+`"}`), data(`{"type":"response.output_text.delta","delta":"`+tail+` ok"}`), data(`{"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`))
					default:
						sse(w, data(`{"choices":[{"delta":{"content":"the key is `+half+`"}}]}`), data(`{"choices":[{"delta":{"content":"`+tail+` ok"}}]}`), data(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`), data("[DONE]"))
					}
				case 2: // thinking and a tool argument carrying the key
					switch s.api {
					case APIOllama:
						ndjson(w, `{"message":{"role":"assistant","thinking":"use `+key+`"},"done":false}`, `{"message":{"role":"assistant","tool_calls":[{"function":{"name":"read_file","args":null,"arguments":{"path":"`+key+`"}}}]},"done":false}`, `{"done":true,"done_reason":"tool_calls","prompt_eval_count":1,"eval_count":1}`)
					case APIAnthropic:
						sse(w, event("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":1}}}`), event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`), event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"use `+key+`"}}`), event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`), event("content_block_stop", `{"type":"content_block_stop","index":0}`), event("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_a","name":"read_file","input":{}}}`), event("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"`+key+`\"}"}}`), event("content_block_stop", `{"type":"content_block_stop","index":1}`), event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`), event("message_stop", `{"type":"message_stop"}`))
					case APIGemini:
						sse(w, data(`{"candidates":[{"content":{"parts":[{"thought":true,"text":"use `+key+`"},{"functionCall":{"name":"read_file","args":{"path":"`+key+`"}}}]},"index":0}]}`), data(`{"candidates":[{"finishReason":"STOP","index":0}]}`))
					case APIBedrock:
						eventStream(w, bedrockReflectedKey(key)...)
					case APIResponses, APIAzureResponses:
						sse(w, data(`{"type":"response.reasoning_summary_text.delta","delta":"use `+key+`"}`), data(`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_a","type":"function_call","call_id":"call_a","name":"read_file","arguments":""}}`), data(`{"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":0,"delta":"{\"path\":\"`+key+`\"}"}`), data(`{"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`))
					default:
						sse(w, data(`{"choices":[{"delta":{"reasoning_content":"use `+key+`"}}]}`), data(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"`+key+`\"}"}}]},"finish_reason":"tool_calls"}]}`), data(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`), data("[DONE]"))
					}
				case 3:
					jsonError(w, http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"key `+key+` rejected x-api-key: `+key+`"},"type":"error"}`)
				case 4:
					w.Header().Set("Content-Type", "text/plain")
					w.WriteHeader(http.StatusBadGateway)
					_, _ = w.Write([]byte("bad gateway for " + key))
				}
			})
			c := matrixClient(srv, s, key)
			c.MaxRetries = 0
			var events []StreamEvent
			resp, err := c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) { events = append(events, ev) })
			if err != nil {
				t.Fatalf("%s: %v", s.api, err)
			}
			var shown strings.Builder
			for _, ev := range events {
				shown.WriteString(ev.Delta)
			}
			for _, surface := range []string{resp.Content, resp.ReasoningContent, shown.String()} {
				if strings.Contains(surface, key) || strings.Contains(surface, half) || strings.Contains(surface, tail) {
					t.Fatalf("%s: canary pieces on a display surface: %q", s.api, surface)
				}
			}
			// A tool argument or thinking block carrying the key is never
			// rewritten on any route: the reply is refused, nothing was
			// shown, and no envelope exists.
			events = nil
			resp, err = c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) { events = append(events, ev) })
			if !errors.Is(err, errReflectedSecret) {
				t.Fatalf("%s: reflected tool argument must be refused, got %+v %v", s.api, resp, err)
			}
			if resp != nil || strings.Contains(collect(nil, events), key) {
				t.Fatalf("%s: refused reply returned a result or showed the key: %+v %q", s.api, resp, collect(nil, events))
			}
			// Error documents and plain bodies never carry the key.
			_, err = c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
			if err == nil || strings.Contains(err.Error(), key) || strings.Contains(err.Error(), tail) {
				t.Fatalf("%s: error document leaked: %v", s.api, err)
			}
			_, err = c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
			if err == nil || strings.Contains(err.Error(), key) {
				t.Fatalf("%s: plain error leaked: %v", s.api, err)
			}
		})
	}
}

// TestProtocolMatrixOptionsAbsence: tuning a protocol does not understand
// never reaches its wire, and what it does understand is sent only when set.
func TestProtocolMatrixOptionsAbsence(t *testing.T) {
	maxTokens, numCtx := 1234, 4096
	for _, s := range matrixScripts {
		t.Run(string(s.api), func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { s.text(w, "ok", goldenUsage) })
			c := matrixClient(srv, s, matrixKey)
			if err := c.Configure(Options{MaxTokens: &maxTokens, NumCtx: &numCtx, KeepAlive: "10m", PromptCache: true}); err != nil {
				t.Fatalf("%s: %v", s.api, err)
			}
			if _, err := c.StreamChat(context.Background(), ChatRequest{Model: s.model, Messages: []Message{{Role: "system", Content: "S"}, {Role: "user", Content: "hi"}}}, nil); err != nil {
				t.Fatalf("%s: %v", s.api, err)
			}
			raw := string(m.take()[0].raw)
			switch s.api {
			case APIAnthropic:
				if !strings.Contains(raw, `"max_tokens":1234`) || strings.Count(raw, `"cache_control":{"type":"ephemeral"}`) != 1 {
					t.Fatalf("anthropic options: %s", raw)
				}
			case APIGemini:
				if !strings.Contains(raw, `"maxOutputTokens":1234`) || strings.Contains(raw, "thinkingConfig") {
					t.Fatalf("gemini options: %s", raw)
				}
			case APIOllama:
				if !strings.Contains(raw, `"num_ctx":4096`) || !strings.Contains(raw, `"keep_alive":"10m"`) || strings.Contains(raw, "max_tokens") || strings.Contains(raw, "maxOutputTokens") || strings.Contains(raw, `"think"`) {
					t.Fatalf("ollama options: %s", raw)
				}
			case APIBedrock:
				if !strings.Contains(raw, `"maxTokens":1234`) || strings.Count(raw, `"cachePoint":{"type":"default"}`) != 1 {
					t.Fatalf("bedrock options: %s", raw)
				}
			default:
				if strings.Contains(raw, "num_ctx") || strings.Contains(raw, "keep_alive") || strings.Contains(raw, "cache_control") || strings.Contains(raw, "maxOutputTokens") {
					t.Fatalf("%s must not send foreign options: %s", s.api, raw)
				}
			}
			// Effort off means no thinking keys anywhere.
			for _, k := range []string{"thinking", "thinkingConfig", "think", "reasoning_effort", `"reasoning"`} {
				if strings.Contains(raw, k) {
					t.Fatalf("%s: %s sent without an effort: %s", s.api, k, raw)
				}
			}
		})
	}
}

// TestMatrixCoversEveryLabel keeps the common table complete: every
// selector the client routes has a script, Bedrock included.
func TestMatrixCoversEveryLabel(t *testing.T) {
	want := []API{APIChat, APIResponses, APIAnthropic, APIGemini, APIAzure, APIAzureResponses, APIOllama, APIBedrock}
	got := make([]API, 0, len(matrixScripts))
	for _, s := range matrixScripts {
		got = append(got, s.api)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("matrix labels = %v", got)
	}
}
