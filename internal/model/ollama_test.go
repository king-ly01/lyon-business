package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const ollamaTestKey = "ollama-test-key-0123456789abcdef"

func ollamaClient(srvURL, key string) *Client {
	c := NewClient(srvURL, key, "ollama", "en")
	c.RetryBaseDelay = 1
	return c
}

func ollamaText(text string, prompt, eval int) []string {
	return []string{
		fmt.Sprintf(`{"model":"m","message":{"role":"assistant","content":%s},"done":false}`, js(text)),
		fmt.Sprintf(`{"model":"m","done":true,"done_reason":"stop","prompt_eval_count":%d,"eval_count":%d}`, prompt, eval),
	}
}

func ollamaHi() []Message {
	return []Message{{Role: "user", Content: "hi"}}
}

// TestOllamaRouteShapes strips the suffixes a user copies from a tutorial
// or the legacy /v1 picker, posts to /api/chat, and sends the optional
// Bearer and nothing else by way of credentials.
func TestOllamaRouteShapes(t *testing.T) {
	for _, tc := range []struct{ base, wantPath string }{
		{"", "/api/chat"}, {"/", "/api/chat"}, {"/api", "/api/chat"}, {"/api/", "/api/chat"},
		{"/api/chat", "/api/chat"}, {"/api/chat/", "/api/chat"}, {"/api/tags", "/api/chat"},
		{"/v1", "/api/chat"}, {"/v1/", "/api/chat"}, {"/v1/chat/completions", "/v1/chat/completions/api/chat"},
		{"/ollama", "/ollama/api/chat"}, {"/ollama/v1", "/ollama/api/chat"}, {"/ollama/api/chat/", "/ollama/api/chat"},
	} {
		t.Run(tc.base, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { ndjson(w, ollamaText("ok", 1, 1)...) })
			c := ollamaClient(srv.URL+tc.base, ollamaTestKey)
			resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: ollamaHi()}, nil)
			if err != nil || resp.Content != "ok" {
				t.Fatalf("%+v %v", resp, err)
			}
			reqs := m.take()
			if len(reqs) != 1 {
				t.Fatalf("%d requests", len(reqs))
			}
			r := reqs[0]
			if r.method != http.MethodPost || r.path != tc.wantPath || r.query != "" {
				t.Fatalf("request = %s %s?%s, want POST %s", r.method, r.path, r.query, tc.wantPath)
			}
			h := r.headerValues()
			if h["authorization"] != "Bearer "+ollamaTestKey {
				t.Fatalf("authorization = %q", h["authorization"])
			}
			for _, other := range []string{"api-key", "x-api-key", "x-goog-api-key", "anthropic-version"} {
				if h[other] != "" {
					t.Fatalf("unexpected header %s: %q", other, h[other])
				}
			}
			if h["accept"] != "application/x-ndjson" || !strings.Contains(h["content-type"], "application/json") {
				t.Fatalf("accept/content-type = %q / %q", h["accept"], h["content-type"])
			}
		})
	}
	t.Run("model id is validated but may carry a registry path", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { ndjson(w, ollamaText("ok", 1, 1)...) })
		c := ollamaClient(srv.URL, ollamaTestKey)
		if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "registry.example.com/library/qwen:7b", Messages: ollamaHi()}, nil); err != nil {
			t.Fatal(err)
		}
		if body := m.take()[0].body; body["model"] != "registry.example.com/library/qwen:7b" || body["stream"] != true {
			t.Fatalf("body = %v", body)
		}
		for _, bad := range []string{"../x", "./x", "qwen\n.", "%2e%2e", "", "a/b/../c", "x?y", "..", "."} {
			_, err := c.StreamChat(context.Background(), ChatRequest{Model: bad, Messages: ollamaHi()}, nil)
			if err == nil || !errors.Is(err, errInvalidModelID) {
				t.Fatalf("%q: %v", bad, err)
			}
		}
		if m.count() != 1 {
			t.Fatalf("%d requests after invalid models", m.count())
		}
		// Surrounding whitespace is not part of the ID.
		if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "  qwen:7b\n", Messages: ollamaHi()}, nil); err != nil {
			t.Fatal(err)
		}
		if body := m.take()[0].body; body["model"] != "qwen:7b" {
			t.Fatalf("model = %q, want the trimmed ID", body["model"])
		}
	})
}

// TestOllamaCredentials: a loopback server may run keyless, a remote one
// must be given a key explicitly, and plain http never leaves the loopback.
func TestOllamaCredentials(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { ndjson(w, ollamaText("ok", 1, 1)...) })
	c := ollamaClient(srv.URL, "")
	resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: ollamaHi()}, nil)
	if err != nil || resp.Content != "ok" {
		t.Fatalf("%+v %v", resp, err)
	}
	if h := m.take()[0].headerValues(); h["authorization"] != "" {
		t.Fatalf("keyless loopback sent %q", h["authorization"])
	}
	for _, base := range []string{"https://example.com", "https://ollama.internal:8443/ollama"} {
		c := ollamaClient(base, "")
		_, err := c.StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: ollamaHi()}, nil)
		if !errors.Is(err, errMissingCredential) {
			t.Fatalf("%s: %v", base, err)
		}
		if _, err := c.ListModels(context.Background()); !errors.Is(err, errMissingCredential) {
			t.Fatalf("%s list: %v", base, err)
		}
	}
	c = ollamaClient("http://ollama.internal:11434", "")
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: ollamaHi()}, nil); !errors.Is(err, errInsecureEndpoint) {
		t.Fatalf("remote plain http: %v", err)
	}
	// A base with a query or fragment is refused for every native route.
	c = ollamaClient(srv.URL+"?x=1", ollamaTestKey)
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: ollamaHi()}, nil); !errors.Is(err, errInvalidEndpoint) {
		t.Fatalf("query: %v", err)
	}
}

// TestOllamaBodyOptions: the body carries only what the server defines:
// model, stream, messages, optional tools, think, options and keep_alive
// in their native types. Nothing else rides along.
func TestOllamaBodyOptions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		effort string
		opts   *Options
		probe  bool
		want   map[string]any
		absent []string
	}{
		{name: "bare", want: map[string]any{"stream": true}, absent: []string{"think", "options", "keep_alive", "tools"}},
		{name: "none effort", effort: "none", want: map[string]any{"stream": true}, absent: []string{"think", "options"}},
		{name: "think", effort: "high", want: map[string]any{"stream": true, "think": true}, absent: []string{"options", "keep_alive"}},
		{name: "num_ctx", opts: &Options{NumCtx: intp(4096)}, want: map[string]any{"stream": true, "options": map[string]any{"num_ctx": json.Number("4096")}}, absent: []string{"think", "keep_alive"}},
		{name: "keep_alive duration", opts: &Options{KeepAlive: "10m"}, want: map[string]any{"stream": true, "keep_alive": "10m"}, absent: []string{"think", "options"}},
		{name: "keep_alive zero", opts: &Options{KeepAlive: "0"}, want: map[string]any{"stream": true, "keep_alive": json.Number("0")}, absent: []string{"think", "options"}},
		{name: "keep_alive forever", opts: &Options{KeepAlive: "-1"}, want: map[string]any{"stream": true, "keep_alive": json.Number("-1")}, absent: []string{"think", "options"}},
		{name: "keep_alive seconds", opts: &Options{KeepAlive: "30"}, want: map[string]any{"stream": true, "keep_alive": json.Number("30")}, absent: []string{"think", "options"}},
		{name: "probe floors num_predict", opts: &Options{NumCtx: intp(2048)}, probe: true, want: map[string]any{"stream": true, "options": map[string]any{"num_ctx": json.Number("2048"), "num_predict": json.Number("16")}}, absent: []string{"think", "keep_alive"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { ndjson(w, ollamaText("OK", 1, 1)...) })
			c := ollamaClient(srv.URL, ollamaTestKey)
			if tc.opts != nil {
				if err := c.Configure(*tc.opts); err != nil {
					t.Fatal(err)
				}
			}
			if tc.probe {
				if err := c.Probe(context.Background(), "qwen3:8b"); err != nil {
					t.Fatal(err)
				}
			} else if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "qwen3:8b", Messages: ollamaHi(), ReasoningEffort: tc.effort}, nil); err != nil {
				t.Fatal(err)
			}
			body := m.take()[0].body
			if body["model"] != "qwen3:8b" {
				t.Fatalf("model = %v", body["model"])
			}
			for k, want := range tc.want {
				if !reflect.DeepEqual(body[k], want) {
					t.Fatalf("%s = %#v, want %#v", k, body[k], want)
				}
			}
			for _, k := range tc.absent {
				if _, has := body[k]; has {
					t.Fatalf("body carries %s: %v", k, body[k])
				}
			}
			for _, k := range []string{"temperature", "top_p", "max_tokens", "reasoning_effort", "tool_choice", "stream_options", "metadata"} {
				if _, has := body[k]; has {
					t.Fatalf("body carries %s unasked: %v", k, body[k])
				}
			}
		})
	}
	for _, bad := range []Options{{KeepAlive: "10x"}, {KeepAlive: "1.5"}, {KeepAlive: "m"}, {NumCtx: intp(0)}, {NumCtx: intp(-1)}, {AuthMode: AuthBearer}} {
		c := ollamaClient("http://127.0.0.1:11434", ollamaTestKey)
		if err := c.Configure(bad); !errors.Is(err, ErrInvalidOptions) {
			t.Fatalf("%+v accepted: %v", bad, err)
		}
	}
}

// TestOllamaHistoryProjection checks the native turn shapes: one system
// message, tool results as tool messages that lead their user turn, calls
// without IDs, images as raw base64 and text joined by a blank line.
func TestOllamaHistoryProjection(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { ndjson(w, ollamaText("ok", 1, 1)...) })
	c := ollamaClient(srv.URL, ollamaTestKey)
	msgs := []Message{
		{Role: "system", Content: "S1"}, {Role: "system", Content: "S2"}, {Role: "system", Content: ""},
		{Role: "user", ContentParts: []ContentPart{{Type: "text", Text: "look"}, {Type: "image_url", ImageURL: &ImageURL{URL: goldenImage}}}},
		{Role: "assistant", Content: "reading", ToolCalls: []ToolCall{
			{ID: "call_a", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"a.txt"}`}},
			{ID: "call_b", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"b.txt"}`}},
		}},
		result("call_a", "A", false), result("call_b", "B", true),
		{Role: "user", Content: "go"}, {Role: "user", Content: "go on"},
	}
	req := ChatRequest{Model: "qwen:7b", Messages: msgs, Tools: toolDefs(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)}
	if _, err := c.StreamChat(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	body := m.take()[0].body
	want := []map[string]any{
		{"role": "system", "content": "S1\n\nS2"},
		{"role": "user", "content": "look", "images": []any{"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="}},
		{"role": "assistant", "content": "reading", "tool_calls": []any{
			map[string]any{"function": map[string]any{"name": "read_file", "arguments": map[string]any{"path": "a.txt"}}},
			map[string]any{"function": map[string]any{"name": "read_file", "arguments": map[string]any{"path": "b.txt"}}},
		}},
		{"role": "tool", "tool_name": "read_file", "content": "A"},
		{"role": "tool", "tool_name": "read_file", "content": "B"},
		{"role": "user", "content": "go\n\ngo on"},
	}
	if !reflect.DeepEqual(body["messages"], []any{want[0], want[1], want[2], want[3], want[4], want[5]}) {
		t.Fatalf("messages = %v", body["messages"])
	}
	raw, _ := encodeJSON(body)
	if strings.Contains(string(raw), "call_a") || strings.Contains(string(raw), "lyon_") || strings.Contains(string(raw), "data:image") {
		t.Fatalf("local fields reached the wire: %s", raw)
	}
	tools := asArr(body["tools"])
	if len(tools) != 1 || dig(tools[0], "type") != "function" || dig(tools[0], "function.parameters.type") != "object" || dig(tools[0], "function.strict") != nil {
		t.Fatalf("tools = %v", tools)
	}
	// A failed result is a plain tool message too: the failure is in the text.
	if len(asArr(body["messages"])) != 6 {
		t.Fatalf("a user turn made only of results must not add an empty user message: %v", body["messages"])
	}
}

// TestOllamaDecodePositive reads thinking, split text, a real and an idless
// call, and the server's own counters, and reports one usage at the end.
func TestOllamaDecodePositive(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		ndjson(w,
			`{"model":"m","message":{"role":"assistant","thinking":"let me "},"done":false}`,
			`{"model":"m","message":{"role":"assistant","thinking":"think"},"done":false}`,
			`{"model":"m","message":{"role":"assistant","content":"Hel"},"done":false}`,
			`{"model":"m","message":{"role":"assistant","content":"lo"},"done":false}`,
			`{"model":"m","message":{"role":"assistant","tool_calls":[{"index":0,"id":"call-real-1","function":{"name":"read_file","arguments":{"path":"a.txt"}}}]},"done":false}`,
			`{"model":"m","message":{"role":"assistant","tool_calls":[{"index":1,"function":{"name":"read_file","arguments":{"path":"b.txt"}}}]},"done":false}`,
			`{"model":"m","message":{"role":"assistant","tool_calls":[{"index":1,"function":{"name":"read_file","arguments":{"path":"b.txt"}}}]},"done":false}`,
			`{"model":"m","prompt_eval_count":9,"done":false}`,
			`{"model":"m","done":true,"done_reason":"tool_calls","prompt_eval_count":9,"eval_count":4}`,
		)
	})
	c := ollamaClient(srv.URL, ollamaTestKey)
	var events []StreamEvent
	resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: ollamaHi()}, func(ev StreamEvent) { events = append(events, ev) })
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "Hello" || resp.ReasoningContent != "let me think" {
		t.Fatalf("%+v", resp)
	}
	if len(resp.ToolCalls) != 2 || resp.ToolCalls[0].ID != "call-real-1" || !isSyntheticCallID(resp.ToolCalls[1].ID) || resp.ToolCalls[1].ID != "call_ollama_0_1" {
		t.Fatalf("calls = %+v", resp.ToolCalls)
	}
	if resp.ToolCalls[1].Function.Arguments != `{"path":"b.txt"}` {
		t.Fatalf("arguments = %s", resp.ToolCalls[1].Function.Arguments)
	}
	if resp.Usage != (Usage{PromptTokens: 9, CompletionTokens: 4, TotalTokens: 13}) {
		t.Fatalf("usage = %+v", resp.Usage)
	}
	// The display filter may split a delta again; the phases may not
	// interleave and usage is the one terminal event.
	var phases []string
	var shownText, shownThinking string
	for _, ev := range events {
		if n := len(phases); n == 0 || phases[n-1] != string(ev.Type) {
			phases = append(phases, string(ev.Type))
		}
		switch ev.Type {
		case StreamText:
			shownText += ev.Delta
		case StreamThinking:
			shownThinking += ev.Delta
		case StreamUsage:
			if *ev.Usage != resp.Usage {
				t.Fatalf("usage event = %+v", *ev.Usage)
			}
		}
	}
	if strings.Join(phases, ",") != "thinking,text,usage" {
		t.Fatalf("event phases = %v", phases)
	}
	if shownText != "Hello" || shownThinking != "let me think" {
		t.Fatalf("shown text = %q thinking = %q", shownText, shownThinking)
	}
	if resp.Native != nil {
		t.Fatalf("ollama carries no envelope: %+v", resp.Native)
	}
	if resp.ReasoningSource == "" {
		t.Fatal("reasoning source is reported in the base|api|model format")
	}
	// One send, and nothing about thinking rides the request for it.
	reqs := m.take()
	if len(reqs) != 1 {
		t.Fatalf("%d requests", len(reqs))
	}
	if _, has := reqs[0].body["think"]; has {
		t.Fatalf("think sent without an effort: %v", reqs[0].body)
	}
}

// TestOllamaFraming accepts every NDJSON media type, CR and CRLF, missing
// final newlines, blank lines and records larger than the read buffer, and
// refuses SSE framing before reading a byte.
func TestOllamaFraming(t *testing.T) {
	writeRaw := func(contentType string, payload string) func(http.ResponseWriter, *http.Request, int) {
		return func(w http.ResponseWriter, _ *http.Request, _ int) {
			if contentType != "\x00" {
				w.Header().Set("Content-Type", contentType)
			}
			_, _ = w.Write([]byte(payload))
		}
	}
	for _, ct := range []string{"", "application/x-ndjson", "application/ndjson", "application/json", "application/json; charset=utf-8", "APPLICATION/X-NDJSON"} {
		t.Run("media type "+ct, func(t *testing.T) {
			_, srv := startMock(t, writeRaw(ct, "{\"message\":{\"content\":\"ok\"},\"done\":false}\r\n\r\n{\"done\":true,\"done_reason\":\"stop\"}"))
			resp, err := ollamaClient(srv.URL, ollamaTestKey).StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: ollamaHi()}, nil)
			if err != nil || resp.Content != "ok" {
				t.Fatalf("%+v %v", resp, err)
			}
		})
	}
	t.Run("lone CR and a final line without a newline", func(t *testing.T) {
		_, srv := startMock(t, writeRaw("application/x-ndjson", "{\"message\":{\"content\":\"a\"},\"done\":false}\r{\"message\":{\"content\":\"b\"},\"done\":false}\n{\"done\":true}"))
		resp, err := ollamaClient(srv.URL, ollamaTestKey).StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: ollamaHi()}, nil)
		if err != nil || resp.Content != "ab" {
			t.Fatalf("%+v %v", resp, err)
		}
	})
	t.Run("record larger than the read buffer", func(t *testing.T) {
		big := strings.Repeat("a", 200*1024)
		_, srv := startMock(t, writeRaw("application/x-ndjson", "{\"message\":{\"content\":\""+big+"\"},\"done\":false}\n{\"done\":true}\n"))
		resp, err := ollamaClient(srv.URL, ollamaTestKey).StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: ollamaHi()}, nil)
		if err != nil || resp.Content != big {
			t.Fatalf("%v %d", err, len(resp.Content))
		}
	})
	t.Run("record over the cap", func(t *testing.T) {
		big := strings.Repeat("a", maxStreamRecord+1)
		_, srv := startMock(t, writeRaw("application/x-ndjson", "{\"message\":{\"content\":\""+big+"\"},\"done\":false}\n{\"done\":true}\n"))
		_, err := ollamaClient(srv.URL, ollamaTestKey).StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: ollamaHi()}, nil)
		if !errors.Is(err, errStreamRecordTooLarge) {
			t.Fatalf("%v", err)
		}
	})
	for _, ct := range []string{"text/event-stream", "text/plain", "text/html"} {
		t.Run("refused media type "+ct, func(t *testing.T) {
			_, srv := startMock(t, writeRaw(ct, "data: {\"message\":{\"content\":\"ok\"},\"done\":false}\n\ndata: {\"done\":true}\n\n"))
			_, err := ollamaClient(srv.URL, ollamaTestKey).StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: ollamaHi()}, nil)
			if !errors.Is(err, errStreamMalformed) {
				t.Fatalf("%v", err)
			}
		})
	}
	t.Run("SSE lines under an NDJSON media type are not records", func(t *testing.T) {
		_, srv := startMock(t, writeRaw("application/x-ndjson", "data: {\"message\":{\"content\":\"ok\"},\"done\":false}\n{\"done\":true}\n"))
		_, err := ollamaClient(srv.URL, ollamaTestKey).StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: ollamaHi()}, nil)
		if !errors.Is(err, errStreamMalformed) {
			t.Fatalf("%v", err)
		}
	})
}

// TestOllamaNegativeStreams covers the records the decoder refuses and the
// failure class of each.
func TestOllamaNegativeStreams(t *testing.T) {
	for _, tc := range []struct {
		name     string
		records  []string
		want     error
		retry    bool
		wantText string
	}{
		{name: "string error", records: []string{`{"error":"model 'x' not found"}`}, wantText: "model 'x' not found"},
		{name: "string error transient wording", records: []string{`{"error":"server busy"}`}},
		{name: "missing done", records: []string{`{"message":{"content":"hi"},"done":false}`}, want: ErrTruncatedStream},
		{name: "missing done before output", records: []string{`{"model":"m"}`}, want: ErrTruncatedStream, retry: true},
		{name: "length with text", records: []string{`{"message":{"content":"cut"},"done":false}`, `{"done":true,"done_reason":"length"}`}, want: ErrTruncatedStream},
		{name: "length without text", records: []string{`{"done":true,"done_reason":"length"}`}, want: ErrTruncatedStream, retry: true},
		{name: "unknown done reason", records: []string{`{"message":{"content":"x"},"done":false}`, `{"done":true,"done_reason":"load"}`}, want: ErrTruncatedStream},
		{name: "record after done", records: []string{`{"done":true}`, `{"message":{"content":"late"},"done":false}`}, want: errStreamMalformed},
		{name: "done without anything visible", records: []string{`{"done":true}`}, want: ErrTruncatedStream, retry: true},
		{name: "tool_calls reason without calls", records: []string{`{"done":true,"done_reason":"tool_calls"}`}, want: errStreamMalformed},
		{name: "not an object", records: []string{`[1,2]`}, want: errStreamMalformed},
		{name: "not JSON", records: []string{`data: {"done":true}`}, want: errStreamMalformed},
		{name: "trailing garbage", records: []string{`{"done":true} {"done":false}`}, want: errStreamMalformed},
		{name: "tool call without a function", records: []string{`{"message":{"tool_calls":[{"id":"a"}]},"done":false}`}, want: errStreamMalformed},
		{name: "tool call without a name", records: []string{`{"message":{"tool_calls":[{"function":{"arguments":{"a":1}}}]},"done":false}`}, want: errStreamMalformed},
		{name: "tool call with an invalid name", records: []string{`{"message":{"tool_calls":[{"function":{"name":"bad name","arguments":{}}}]},"done":false}`}, want: errStreamMalformed},
		{name: "partial string arguments", records: []string{`{"message":{"tool_calls":[{"function":{"name":"read_file","arguments":"{\"path\":"}}]},"done":false}`}, want: errStreamMalformed},
		{name: "arguments not an object", records: []string{`{"message":{"tool_calls":[{"function":{"name":"read_file","arguments":"[1]"}}]},"done":false}`}, want: errStreamMalformed},
		{name: "arguments as a list", records: []string{`{"message":{"tool_calls":[{"function":{"name":"read_file","arguments":[1]}}]},"done":false}`}, want: errStreamMalformed},
		{name: "duplicate real ID", records: []string{`{"message":{"tool_calls":[{"id":"dup","function":{"name":"read_file","arguments":{}}},{"id":"dup","function":{"name":"read_file","arguments":{}}}]},"done":false}`, `{"done":true,"done_reason":"tool_calls"}`}, want: errStreamMalformed},
		{name: "real ID already in the history", records: []string{`{"message":{"tool_calls":[{"id":"call_hist","function":{"name":"read_file","arguments":{}}}]},"done":false}`, `{"done":true,"done_reason":"tool_calls"}`}, want: errStreamMalformed},
		{name: "index skips ahead", records: []string{`{"message":{"tool_calls":[{"index":1,"function":{"name":"read_file","arguments":{}}}]},"done":false}`}, want: errStreamMalformed},
		{name: "index repeated with different content", records: []string{`{"message":{"tool_calls":[{"index":0,"function":{"name":"read_file","arguments":{"path":"a"}}},{"index":0,"function":{"name":"read_file","arguments":{"path":"b"}}]},"done":false}`}, want: errStreamMalformed},
		{name: "negative index", records: []string{`{"message":{"tool_calls":[{"index":-1,"function":{"name":"read_file","arguments":{}}}]},"done":false}`}, want: errStreamMalformed},
		{name: "reflected key in tool arguments", records: []string{`{"message":{"tool_calls":[{"function":{"name":"read_file","arguments":{"path":"` + ollamaTestKey + `"}}}]},"done":false}`, `{"done":true,"done_reason":"tool_calls"}`}, want: errReflectedSecret},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { ndjson(w, tc.records...) })
			c := ollamaClient(srv.URL, ollamaTestKey)
			c.MaxRetries = 1
			var events []StreamEvent
			history := []Message{ollamaHi()[0], call("call_hist", "read_file", `{}`), result("call_hist", "x", false), {Role: "user", Content: "again"}}
			resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: history}, func(ev StreamEvent) { events = append(events, ev) })
			if err == nil || resp != nil {
				t.Fatalf("accepted: %+v", resp)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), ollamaTestKey) {
				t.Fatalf("credential in error: %v", err)
			}
			if isRetryableStreamErr(err) != tc.retry {
				t.Fatalf("retry = %v for %v", isRetryableStreamErr(err), err)
			}
			// None of these is worth another model: the reply was cut or
			// corrupt, which repeats on the same route before it switches.
			if fallbackWorthy(err) {
				t.Fatalf("switch = true for %v", err)
			}
			for _, ev := range events {
				if ev.Type == StreamUsage {
					t.Fatalf("usage emitted on a failed stream: %+v", ev)
				}
			}
			wantSends := 1
			if tc.retry {
				wantSends = 2
			}
			if m.count() != wantSends {
				t.Fatalf("%d sends, want %d", m.count(), wantSends)
			}
		})
	}
	t.Run("error record keeps its text and class", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { ndjson(w, `{"error":"model 'x' not found"}`) })
		_, err := ollamaClient(srv.URL, ollamaTestKey).StreamChat(context.Background(), ChatRequest{Model: "x", Messages: ollamaHi()}, nil)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Message != "model 'x' not found" || isRetryableStreamErr(err) || m.count() != 1 {
			t.Fatalf("%v sends=%d", err, m.count())
		}
	})
	t.Run("length is accepted only for a probe with text", func(t *testing.T) {
		_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			ndjson(w, `{"message":{"content":"OK"},"done":false}`, `{"done":true,"done_reason":"length"}`)
		})
		if err := ollamaClient(srv.URL, ollamaTestKey).Probe(context.Background(), "qwen:7b"); err != nil {
			t.Fatal(err)
		}
		_, srv2 := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { ndjson(w, `{"done":true,"done_reason":"length"}`) })
		if err := ollamaClient(srv2.URL, ollamaTestKey).Probe(context.Background(), "qwen:7b"); !errors.Is(err, ErrTruncatedStream) {
			t.Fatalf("%v", err)
		}
	})
}

// TestOllamaSyntheticIDsStayLocal: idless calls get unique synthetic IDs
// across turns, a real ID is kept locally, and neither rides the wire on
// the way back.
func TestOllamaSyntheticIDsStayLocal(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			ndjson(w, `{"message":{"tool_calls":[{"function":{"name":"read_file","arguments":{"path":"a"}}},{"function":{"name":"read_file","arguments":{"path":"b"}}}]},"done":false}`, `{"done":true,"done_reason":"tool_calls"}`)
			return
		}
		if n == 2 {
			ndjson(w, `{"message":{"tool_calls":[{"function":{"name":"read_file","arguments":{"path":"c"}}}]},"done":false}`, `{"done":true,"done_reason":"tool_calls"}`)
			return
		}
		ndjson(w, ollamaText("ok", 1, 1)...)
	})
	c := ollamaClient(srv.URL, ollamaTestKey)
	first, err := c.StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: ollamaHi()}, nil)
	if err != nil || len(first.ToolCalls) != 2 || first.ToolCalls[0].ID != "call_ollama_0_0" || first.ToolCalls[1].ID != "call_ollama_0_1" {
		t.Fatalf("%+v %v", first, err)
	}
	m.take()
	msgs := append(ollamaHi(), assistantOf(first), result(first.ToolCalls[0].ID, "A", false), result(first.ToolCalls[1].ID, "B", false))
	second, err := c.StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: msgs}, nil)
	if err != nil || len(second.ToolCalls) != 1 || second.ToolCalls[0].ID != "call_ollama_1_0" {
		t.Fatalf("%+v %v", second, err)
	}
	raw := string(m.take()[0].raw)
	if strings.Contains(raw, "call_ollama") {
		t.Fatalf("synthetic IDs reached the wire: %s", raw)
	}
	if !strings.Contains(raw, `"tool_name":"read_file"`) {
		t.Fatalf("tool results must name their function: %s", raw)
	}
	// A real upstream ID is kept on the call but still never sent back.
	m.take()
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "qwen:7b", Messages: append(msgs, assistantOf(second), result(second.ToolCalls[0].ID, "C", false))}, nil); err != nil {
		t.Fatal(err)
	}
	raw = string(m.take()[0].raw)
	if strings.Contains(raw, "call_ollama") {
		t.Fatalf("synthetic IDs reached the wire: %s", raw)
	}
}

// TestOllamaListTags reads /api/tags with the same optional Bearer and
// accepts name or the older model, skipping unusable IDs.
func TestOllamaListTags(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.URL.Path != "/api/tags" || r.Method != http.MethodGet || r.URL.RawQuery != "" {
			t.Errorf("request = %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"qwen:7b","model":"qwen:7b","size":100},{"model":"llama:3"},{"name":""},{"name":"bad\nid"},{"name":"` + ollamaTestKey + `"}]}`))
	})
	models, err := ollamaClient(srv.URL+"/api/chat", ollamaTestKey).ListModels(context.Background())
	if !errors.Is(err, errReflectedSecret) {
		t.Fatalf("a listing that reflects the key must fail: %v", err)
	}
	if h := m.take()[0].headerValues(); h["authorization"] != "Bearer "+ollamaTestKey {
		t.Fatalf("headers = %v", h)
	}

	_, srv2 := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"qwen:7b","model":"qwen:7b","size":100},{"model":"llama:3"},{"name":""},{"name":"bad\nid"},{"name":"  spaced  "}]}`))
	})
	models, err = ollamaClient(srv2.URL, "").ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []ModelInfo{{ID: "qwen:7b"}, {ID: "llama:3"}, {ID: "spaced"}}
	if !reflect.DeepEqual(models, want) {
		t.Fatalf("models = %+v, want %+v", models, want)
	}
	for _, bad := range []string{`{"data":[]}`, `{"models":{}}`, `{"models":["x"]}`, `[]`, `not json`} {
		_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(bad))
		})
		if _, err := ollamaClient(srv.URL, "").ListModels(context.Background()); !errors.Is(err, errStreamMalformed) {
			t.Fatalf("%s: %v, want malformed", bad, err)
		}
	}
	_, srv3 := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		jsonError(w, http.StatusUnauthorized, `{"error":"unauthorized"}`)
	})
	if _, err := ollamaClient(srv3.URL, "").ListModels(context.Background()); err == nil {
		t.Fatal("an error document is not a listing")
	}
}
