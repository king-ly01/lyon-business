package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
)

const anthropicTestKey = "sk-ant-test-key-0123456789abcdef"

func anthropicClient(srvURL, key string) *Client {
	c := NewClient(srvURL, key, "anthropic", "en")
	c.RetryBaseDelay = 1
	return c
}

// TestAnthropicRouteShapes covers the endpoint normalization and the exact
// headers of the Messages wire: x-api-key and anthropic-version, never an
// Authorization header, and /v1 appended to an unversioned prefix.
func TestAnthropicRouteShapes(t *testing.T) {
	for _, tc := range []struct {
		base, wantPath string
	}{
		{"", "/v1/messages"},
		{"/v1", "/v1/messages"},
		{"/v1/messages", "/v1/messages"},
		{"/models", "/v1/messages"},
		{"/v1/models", "/v1/messages"},
		{"/anthropic", "/anthropic/v1/messages"},
		{"/anthropic/v1/messages", "/anthropic/v1/messages"},
		{"/proxy/v1beta", "/proxy/v1beta/messages"},
	} {
		t.Run(tc.base, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				sse(w, anthropicText("ok", goldenUsage)...)
			})
			c := anthropicClient(srv.URL+tc.base, anthropicTestKey)
			resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "claude-3-5-sonnet-20241022", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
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
			if h["x-api-key"] != anthropicTestKey || h["anthropic-version"] != "2023-06-01" || h["authorization"] != "" {
				t.Fatalf("headers = %v", h)
			}
			if !strings.HasPrefix(h["accept"], "text/event-stream") || !strings.Contains(h["content-type"], "application/json") {
				t.Fatalf("accept/content-type = %q / %q", h["accept"], h["content-type"])
			}
		})
	}
	t.Run("missing key sends nothing", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { t.Error("unexpected request") })
		c := anthropicClient(srv.URL, "")
		_, err := c.StreamChat(context.Background(), ChatRequest{Model: "claude-3-5-sonnet", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		if !errors.Is(err, errMissingCredential) || m.count() != 0 {
			t.Fatalf("%v after %d requests", err, m.count())
		}
	})
}

// TestAnthropicThinkingAndLimits checks the required max_tokens rule and
// the thinking block: unconfigured it is 8192 without thinking and at
// least budget+4096 with it; a configured value must exceed the budget.
func TestAnthropicThinkingAndLimits(t *testing.T) {
	hello := []Message{{Role: "user", Content: "hi"}}
	for _, tc := range []struct {
		name        string
		effort      string
		maxTokens   *int
		wantMax     int
		wantBudget  int
		temperature *float64
	}{
		{name: "off", wantMax: 8192},
		{name: "none effort", effort: "none", wantMax: 8192},
		{name: "low", effort: "low", wantMax: 8192, wantBudget: 1024},
		{name: "medium", effort: "medium", wantMax: 8192, wantBudget: 4096},
		{name: "high", effort: "high", wantMax: 12288, wantBudget: 8192},
		{name: "max", effort: "max", wantMax: 20480, wantBudget: 16384},
		{name: "configured without thinking", maxTokens: intp(2048), wantMax: 2048},
		{name: "configured above budget", effort: "medium", maxTokens: intp(5000), wantMax: 5000, wantBudget: 4096},
		{name: "thinking drops sampling", effort: "low", temperature: floatp(0.5), wantMax: 8192, wantBudget: 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sse(w, anthropicText("ok", goldenUsage)...) })
			c := anthropicClient(srv.URL, anthropicTestKey)
			if tc.maxTokens != nil {
				if err := c.Configure(Options{MaxTokens: tc.maxTokens}); err != nil {
					t.Fatal(err)
				}
			}
			req := ChatRequest{Model: "claude-3-5-sonnet", Messages: hello, ReasoningEffort: tc.effort, Temperature: tc.temperature}
			if _, err := c.StreamChat(context.Background(), req, nil); err != nil {
				t.Fatal(err)
			}
			body := m.take()[0].body
			if body["max_tokens"] != json.Number(fmt.Sprint(tc.wantMax)) {
				t.Fatalf("max_tokens = %v, want %d", body["max_tokens"], tc.wantMax)
			}
			if _, has := body["temperature"]; has {
				t.Fatalf("anthropic wire never sends temperature: %v", body)
			}
			th, has := body["thinking"].(map[string]any)
			if tc.wantBudget == 0 {
				if has {
					t.Fatalf("thinking sent without an effort: %v", th)
				}
				return
			}
			if !has || th["type"] != "enabled" || th["budget_tokens"] != json.Number(fmt.Sprint(tc.wantBudget)) {
				t.Fatalf("thinking = %v, want enabled/%d", th, tc.wantBudget)
			}
		})
	}
	t.Run("configured at or below the budget is refused", func(t *testing.T) {
		for _, n := range []int{4096, 100} {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { t.Error("unexpected request") })
			c := anthropicClient(srv.URL, anthropicTestKey)
			if err := c.Configure(Options{MaxTokens: intp(n)}); err != nil {
				t.Fatal(err)
			}
			_, err := c.StreamChat(context.Background(), ChatRequest{Model: "claude-3-5-sonnet", Messages: hello, ReasoningEffort: "medium"}, nil)
			if !errors.Is(err, ErrInvalidOptions) || m.count() != 0 {
				t.Fatalf("max_tokens %d: %v after %d requests", n, err, m.count())
			}
		}
	})
	t.Run("probe sends no thinking, tools or cache marker", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sse(w, anthropicText("OK", goldenUsage)...) })
		c := anthropicClient(srv.URL, anthropicTestKey)
		if err := c.Configure(Options{PromptCache: true}); err != nil {
			t.Fatal(err)
		}
		if err := c.Probe(context.Background(), "claude-3-5-sonnet"); err != nil {
			t.Fatal(err)
		}
		body := m.take()[0].body
		raw, _ := encodeJSON(body)
		for _, absent := range []string{"thinking", "tools", "cache_control", "system"} {
			if strings.Contains(string(raw), `"`+absent+`"`) {
				t.Fatalf("probe body carries %s: %s", absent, raw)
			}
		}
		if body["max_tokens"] != json.Number("16") {
			t.Fatalf("probe max_tokens = %v, want the 16-token floor", body["max_tokens"])
		}
	})
}

// TestAnthropicDecoderPositive feeds a real Messages stream with pings,
// thinking and signature deltas split across events, a text block split
// mid-word, and usage spread over message_start and message_delta: input
// 10/write 3/read 7 then output 5 → prompt 20, cached 7, total 25.
func TestAnthropicDecoderPositive(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		sse(w,
			event("message_start", `{"type":"message_start","message":{"id":"msg_1","role":"assistant","usage":{"input_tokens":10,"cache_creation_input_tokens":3,"cache_read_input_tokens":7,"output_tokens":1}}}`),
			event("ping", `{"type":"ping"}`),
			event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`),
			event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Let me "}}`),
			event("ping", `{"type":"ping"}`),
			event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think."}}`),
			event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-part-1-"}}`),
			event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-part-2"}}`),
			event("content_block_stop", `{"type":"content_block_stop","index":0}`),
			event("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`),
			event("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hel"}}`),
			event("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"lo"}}`),
			event("content_block_stop", `{"type":"content_block_stop","index":1}`),
			event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}`),
			event("message_stop", `{"type":"message_stop"}`),
		)
	})
	c := anthropicClient(srv.URL, anthropicTestKey)
	var events []StreamEvent
	resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "claude-3-5-sonnet", Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) { events = append(events, ev) })
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "Hello" || resp.ReasoningContent != "Let me think." {
		t.Fatalf("content = %q thinking = %q", resp.Content, resp.ReasoningContent)
	}
	wantUsage := Usage{PromptTokens: 20, CachedTokens: 7, CompletionTokens: 5, TotalTokens: 25}
	if resp.Usage != wantUsage {
		t.Fatalf("usage = %+v, want %+v", resp.Usage, wantUsage)
	}
	// Thinking precedes text; the usage is reported once at the end.
	var kinds []string
	for _, ev := range events {
		kinds = append(kinds, string(ev.Type))
		if ev.Type == StreamUsage && *ev.Usage != wantUsage {
			t.Fatalf("usage event = %+v", *ev.Usage)
		}
	}
	if got := strings.Join(kinds, ","); got != "thinking,thinking,text,text,usage" {
		t.Fatalf("event order = %s", got)
	}
	// The signed thinking seals an envelope bound to this source.
	if resp.Native == nil || resp.Native.API != "anthropic" || resp.Native.Source == "" || len(resp.Native.Parts) != 2 {
		t.Fatalf("envelope = %+v", resp.Native)
	}
	if p := resp.Native.Parts[0]; p.Kind != "thinking" || p.Thinking != "Let me think." || p.Signature != "sig-part-1-sig-part-2" {
		t.Fatalf("thinking part = %+v", p)
	}
	if p := resp.Native.Parts[1]; p.Kind != "text" || p.Text != "Hello" || p.Signature != "" {
		t.Fatalf("text part = %+v", p)
	}
	// The body carries only what the Messages wire defines.
	body := m.take()[0].body
	for _, k := range []string{"model", "stream", "max_tokens", "messages"} {
		if _, has := body[k]; !has {
			t.Fatalf("body lacks %s: %v", k, body)
		}
	}
	for _, k := range []string{"system", "tools", "thinking", "temperature", "metadata", "tool_choice", "top_p", "top_k"} {
		if _, has := body[k]; has {
			t.Fatalf("body carries %s unasked: %v", k, body)
		}
	}
	if dig(body, "messages.0.role") != "user" || dig(body, "messages.0.content.0.type") != "text" || dig(body, "messages.0.content.0.text") != "hi" {
		t.Fatalf("messages = %v", body["messages"])
	}
}

// TestAnthropicReplaysSignedBlocksInPosition verifies that thinking,
// redacted_thinking and tool_use blocks replay exactly where the provider
// put them, and that an unsigned display string never becomes a thinking
// block on the wire.
func TestAnthropicReplaysSignedBlocksInPosition(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			sse(w, append(anthropicTools()[:1],
				event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":"opaque-blob-EQ=="}}`),
				event("content_block_stop", `{"type":"content_block_stop","index":0}`),
				event("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}`),
				event("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"plan"}}`),
				event("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"sig-plan"}}`),
				event("content_block_stop", `{"type":"content_block_stop","index":1}`),
				event("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file","input":{"path":"a.txt"}}}`),
				event("content_block_stop", `{"type":"content_block_stop","index":2}`),
				event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`),
				event("message_stop", `{"type":"message_stop"}`),
			)...)
			return
		}
		sse(w, anthropicText("done", goldenUsage)...)
	})
	c := anthropicClient(srv.URL, anthropicTestKey)
	resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "claude-3-5-sonnet", Messages: []Message{{Role: "user", Content: "read"}}}, nil)
	if err != nil || resp.Native == nil || resp.ReasoningContent != "plan" {
		t.Fatalf("%+v %v", resp, err)
	}
	msgs := []Message{{Role: "user", Content: "read"}, assistantOf(resp), result("toolu_1", "a", false), {Role: "user", Content: "thanks"}}
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "claude-3-5-sonnet", Messages: msgs}, nil); err != nil {
		t.Fatal(err)
	}
	assistant := dig(m.take()[1].body, "messages.1")
	if dig(assistant, "role") != "assistant" {
		t.Fatalf("assistant turn = %v", assistant)
	}
	content := asArr(dig(assistant, "content"))
	if len(content) != 3 {
		t.Fatalf("assistant blocks = %v", content)
	}
	if dig(content[0], "type") != "redacted_thinking" || dig(content[0], "data") != "opaque-blob-EQ==" {
		t.Errorf("redacted block = %v", content[0])
	}
	if dig(content[1], "type") != "thinking" || dig(content[1], "thinking") != "plan" || dig(content[1], "signature") != "sig-plan" {
		t.Errorf("thinking block = %v", content[1])
	}
	if dig(content[2], "type") != "tool_use" || dig(content[2], "id") != "toolu_1" || dig(content[2], "input.path") != "a.txt" {
		t.Errorf("tool_use block = %v", content[2])
	}
	if _, has := asMap(content[1])["text"]; has {
		t.Errorf("thinking block carries a text field: %v", content[1])
	}

	// Without an envelope the same turn replays only its visible text and
	// calls; the reasoning shown to the user is never turned into a block.
	plain := msgs
	plain[1] = Message{Role: "assistant", Content: "", ReasoningContent: "plan", ToolCalls: resp.ToolCalls}
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "claude-3-5-sonnet", Messages: plain}, nil); err != nil {
		t.Fatal(err)
	}
	raw := string(m.take()[0].raw)
	if strings.Contains(raw, "plan") || strings.Contains(raw, "thinking") || strings.Contains(raw, "sig-") {
		t.Fatalf("unsigned display thinking reached the wire: %s", raw)
	}
	if !strings.Contains(raw, `"tool_use"`) {
		t.Fatalf("calls must still replay: %s", raw)
	}
}

// TestAnthropicCacheMarker places the single breakpoint on the last system
// block, else the last tool, else the first user text block, and nowhere
// when nothing is eligible or caching is off.
func TestAnthropicCacheMarker(t *testing.T) {
	tools := []ToolDef{{Type: "function", Function: FunctionDef{Name: "read_file", Description: "read", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}}}
	for _, tc := range []struct {
		name   string
		cache  bool
		msgs   []Message
		tools  []ToolDef
		wantAt string
	}{
		{name: "off", msgs: []Message{{Role: "system", Content: "S"}, {Role: "user", Content: "hi"}}},
		{name: "system", cache: true, msgs: []Message{{Role: "system", Content: "S1"}, {Role: "system", Content: "S2"}, {Role: "user", Content: "hi"}}, wantAt: "system.1"},
		{name: "tools", cache: true, msgs: []Message{{Role: "user", Content: "hi"}}, tools: tools, wantAt: "tools.0"},
		{name: "first user text", cache: true, msgs: []Message{{Role: "user", Content: "hi"}}, wantAt: "messages.0.content.0"},
		{name: "nothing eligible", cache: true, msgs: []Message{{Role: "user", ContentParts: []ContentPart{{Type: "image_url", ImageURL: &ImageURL{URL: goldenImage}}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sse(w, anthropicText("ok", goldenUsage)...) })
			c := anthropicClient(srv.URL, anthropicTestKey)
			if err := c.Configure(Options{PromptCache: tc.cache}); err != nil {
				t.Fatal(err)
			}
			req := ChatRequest{Model: "claude-3-5-sonnet", Messages: tc.msgs}
			if len(tc.tools) > 0 {
				req.Tools = tc.tools
			}
			if _, err := c.StreamChat(context.Background(), req, nil); err != nil {
				t.Fatal(err)
			}
			body := m.take()[0].body
			raw, _ := encodeJSON(body)
			if got := strings.Count(string(raw), `"cache_control":{"type":"ephemeral"}`); got != boolInt(tc.wantAt != "", 1) {
				t.Fatalf("%d cache markers in %s", got, raw)
			}
			if tc.wantAt == "" {
				return
			}
			var marked []string
			var walk func(v any, path string)
			walk = func(v any, path string) {
				switch x := v.(type) {
				case map[string]any:
					if _, has := x["cache_control"]; has {
						marked = append(marked, path)
					}
					var keys []string
					for k := range x {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					for _, k := range keys {
						walk(x[k], path+"."+k)
					}
				case []any:
					for i, sub := range x {
						walk(sub, fmt.Sprintf("%s.%d", path, i))
					}
				}
			}
			walk(body, "")
			if len(marked) != 1 || !strings.HasSuffix(marked[0], "."+tc.wantAt) {
				t.Fatalf("marker at %v, want ...%s", marked, tc.wantAt)
			}
		})
	}
}

// TestAnthropicWholeJSONFallback accepts a single application/json message
// through the same content and finish checks as the stream.
func TestAnthropicWholeJSONFallback(t *testing.T) {
	_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"thinking","thinking":"deep","signature":"sig-deep"},{"type":"text","text":"whole"},{"type":"tool_use","id":"toolu_9","name":"read_file","input":{"path":"x"}}],"model":"claude","stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":4}}`))
	})
	c := anthropicClient(srv.URL, anthropicTestKey)
	var events []StreamEvent
	resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "claude-3-5-sonnet", Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) { events = append(events, ev) })
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "whole" || resp.ReasoningContent != "deep" || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "toolu_9" || resp.ToolCalls[0].Function.Arguments != `{"path":"x"}` {
		t.Fatalf("%+v", resp)
	}
	if resp.Usage != (Usage{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7}) {
		t.Fatalf("usage = %+v", resp.Usage)
	}
	var kinds []string
	for _, ev := range events {
		kinds = append(kinds, string(ev.Type))
	}
	if strings.Join(kinds, ",") != "thinking,text,usage" {
		t.Fatalf("events = %v", kinds)
	}
	if resp.Native == nil || len(resp.Native.Parts) != 3 || resp.Native.Parts[2].Kind != "call" {
		t.Fatalf("envelope = %+v", resp.Native)
	}
}

// TestAnthropicNegativeStreams covers the malformed and failed replies the
// decoder must refuse, with the fixed failure class for each.
func TestAnthropicNegativeStreams(t *testing.T) {
	start := event("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":1,"output_tokens":1}}}`)
	textBlock := []string{
		event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`),
		event("content_block_stop", `{"type":"content_block_stop","index":0}`),
	}
	stop := []string{
		event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`),
		event("message_stop", `{"type":"message_stop"}`),
	}
	for _, tc := range []struct {
		name      string
		events    []string
		want      error
		wantCode  string
		malform   bool
		retry     bool
		canSwitch bool
	}{
		{name: "delta before start", events: []string{start, event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`)}, malform: true},
		{name: "second message_start", events: []string{start, start}, malform: true},
		{name: "event name disagrees with payload", events: []string{event("message_stop", `{"type":"message_start","message":{}}`)}, malform: true},
		{name: "block index out of sequence", events: []string{start, event("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`)}, malform: true},
		{name: "text delta on a thinking block", events: []string{start, event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`), event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`)}, malform: true},
		{name: "delta after stop", events: append(append([]string{start}, textBlock...), event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"late"}}`))},
		{name: "unknown block type", events: []string{start, event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"x"}}`)}, malform: true},
		{name: "thinking without signature", events: []string{start, event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"t"}}`), event("content_block_stop", `{"type":"content_block_stop","index":0}`), event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`), event("message_stop", `{"type":"message_stop"}`)}, want: errStreamMalformed, malform: true},
		{name: "nonempty initial input plus fragments", events: []string{start, event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"a","name":"read_file","input":{"path":"x"}}}`), event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"}"}}`)}, malform: true},
		{name: "incomplete tool arguments", events: []string{start, event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"a","name":"read_file","input":{}}}`), event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`), event("content_block_stop", `{"type":"content_block_stop","index":0}`), event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`), event("message_stop", `{"type":"message_stop"}`)}, want: errStreamMalformed, malform: true},
		{name: "tool_use without id or name", events: []string{start, event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"","name":"read_file","input":{}}}`), event("content_block_stop", `{"type":"content_block_stop","index":0}`), event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`), event("message_stop", `{"type":"message_stop"}`)}, want: errStreamMalformed, malform: true},
		{name: "missing message_stop", events: append(append([]string{start}, textBlock...), event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)), want: ErrTruncatedStream},
		{name: "block left open", events: []string{start, textBlock[0], textBlock[1], stop[0], stop[1]}, want: errStreamMalformed, malform: true},
		// A definitive stop reason is a failed reply in the truncation class:
		// before any output the send is worth repeating, never on another
		// model; once text was shown the attempt is committed and final.
		{name: "stop_reason max_tokens", events: []string{start, textBlock[0], textBlock[1], textBlock[2], event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`), event("message_stop", `{"type":"message_stop"}`)}, want: ErrTruncatedStream},
		{name: "stop_reason refusal", events: []string{start, event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"refusal"}}`), event("message_stop", `{"type":"message_stop"}`)}, want: ErrTruncatedStream, retry: true},
		{name: "stop_reason pause_turn", events: []string{start, event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"pause_turn"}}`), event("message_stop", `{"type":"message_stop"}`)}, want: ErrTruncatedStream, retry: true},
		{name: "stop_reason tool_use without calls", events: []string{start, textBlock[0], event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`), event("message_stop", `{"type":"message_stop"}`)}, want: errStreamMalformed, malform: true},
		{name: "end_turn with tool calls", events: []string{start, event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"a","name":"read_file","input":{}}}`), event("content_block_stop", `{"type":"content_block_stop","index":0}`), event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`), event("message_stop", `{"type":"message_stop"}`)}, want: errStreamMalformed, malform: true},
		{name: "empty reply", events: []string{start, event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`), event("message_stop", `{"type":"message_stop"}`)}, want: ErrTruncatedStream, retry: true},
		{name: "error event overloaded", events: []string{start, event("error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)}, retry: true, canSwitch: true},
		{name: "error event invalid", events: []string{event("error", `{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`)}, wantCode: "invalid_request_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sse(w, tc.events...) })
			c := anthropicClient(srv.URL, anthropicTestKey)
			c.MaxRetries = 1
			var events []StreamEvent
			resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "claude-3-5-sonnet", Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) { events = append(events, ev) })
			if err == nil || resp != nil {
				t.Fatalf("accepted: %+v", resp)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
			if tc.malform && !errors.Is(err, errStreamMalformed) {
				t.Fatalf("%v, want malformed", err)
			}
			if tc.wantCode != "" {
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.Code != tc.wantCode {
					t.Fatalf("%v, want code %s", err, tc.wantCode)
				}
			}
			if isRetryableStreamErr(err) != tc.retry {
				t.Fatalf("retry = %v for %v", isRetryableStreamErr(err), err)
			}
			if fallbackWorthy(err) != tc.canSwitch {
				t.Fatalf("switch = %v for %v", fallbackWorthy(err), err)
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
	t.Run("overloaded then success", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
			if n == 1 {
				sse(w, event("error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
				return
			}
			sse(w, anthropicText("ok", goldenUsage)...)
		})
		c := anthropicClient(srv.URL, anthropicTestKey)
		c.MaxRetries = 2
		resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "claude-3-5-sonnet", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		if err != nil || resp.Content != "ok" || m.count() != 2 {
			t.Fatalf("%+v %v after %d sends", resp, err, m.count())
		}
	})
	t.Run("HTTP 529 is transient", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
			if n == 1 {
				jsonError(w, 529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
				return
			}
			sse(w, anthropicText("ok", goldenUsage)...)
		})
		c := anthropicClient(srv.URL, anthropicTestKey)
		c.MaxRetries = 2
		resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "claude-3-5-sonnet", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		if err != nil || resp.Content != "ok" || m.count() != 2 {
			t.Fatalf("%+v %v after %d sends", resp, err, m.count())
		}
	})
	t.Run("wrong media type", func(t *testing.T) {
		_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write([]byte("{}\n"))
		})
		c := anthropicClient(srv.URL, anthropicTestKey)
		_, err := c.StreamChat(context.Background(), ChatRequest{Model: "claude-3-5-sonnet", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		if !errors.Is(err, errStreamMalformed) {
			t.Fatalf("%v", err)
		}
	})
}

// TestAnthropicListPaged walks the models listing with after_id, the same
// two headers as the Messages wire, no Authorization, and sorted deduped
// IDs. A cursor that repeats or vanishes while more pages follow fails the
// whole listing.
func TestAnthropicListPaged(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != anthropicTestKey || r.Header.Get("anthropic-version") != "2023-06-01" {
			t.Errorf("headers = %v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("after_id") {
		case "":
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-b"},{"id":"claude-a"},{"id":"claude-a"},{"id":"bad id\n"},{"id":"` + anthropicTestKey + `"}],"has_more":true,"last_id":"claude-b"}`))
		case "claude-b":
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-c"}],"has_more":false,"last_id":"claude-c"}`))
		default:
			t.Errorf("unexpected cursor %q", r.URL.RawQuery)
		}
	})
	c := anthropicClient(srv.URL, anthropicTestKey)
	// The key reflected into the listing fails the whole listing before any
	// ID is returned.
	if _, err := c.ListModels(context.Background()); !errors.Is(err, errReflectedSecret) {
		t.Fatalf("a listing that reflects the key must fail: %v", err)
	}
	if len(m.take()) != 1 {
		t.Fatal("the listing must stop at the page that reflected the key")
	}

	clean, srv2 := startMock(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("after_id") {
		case "":
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-b"},{"id":"claude-a"},{"id":"claude-a"},{"id":"bad\tid"},{"id":"  "}],"has_more":true,"last_id":"claude-b"}`))
		case "claude-b":
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-c"}],"has_more":false,"last_id":"claude-c"}`))
		}
	})
	if _, err := anthropicClient(srv2.URL, anthropicTestKey).ListModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := clean.take()
	if len(reqs) != 2 {
		t.Fatalf("%d requests", len(reqs))
	}
	for i, want := range []string{"", "after_id=claude-b"} {
		if reqs[i].method != http.MethodGet || reqs[i].query != want {
			t.Fatalf("request %d = %s %s?%s", i, reqs[i].method, reqs[i].path, reqs[i].query)
		}
		if strings.Contains(strings.ToLower(reqs[i].query), anthropicTestKey) {
			t.Fatalf("credential in query: %s", reqs[i].query)
		}
	}
	models, err := anthropicClient(srv2.URL, anthropicTestKey).ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 3 || models[0].ID != "claude-a" || models[1].ID != "claude-b" || models[2].ID != "claude-c" {
		t.Fatalf("models = %+v", models)
	}

	for _, tc := range []struct {
		name, page string
	}{
		{"repeating cursor", `{"data":[{"id":"m"}],"has_more":true,"last_id":"m"}`},
		{"missing cursor", `{"data":[{"id":"m"}],"has_more":true}`},
		{"no data array", `{"models":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.page))
			})
			_, err := anthropicClient(srv.URL, anthropicTestKey).ListModels(context.Background())
			if !errors.Is(err, errStreamMalformed) {
				t.Fatalf("%v, want malformed", err)
			}
		})
	}
	t.Run("error document is not a listing", func(t *testing.T) {
		_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			jsonError(w, http.StatusUnauthorized, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
		})
		_, err := anthropicClient(srv.URL, anthropicTestKey).ListModels(context.Background())
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%v", err)
		}
	})
	t.Run("query escapes the cursor", func(t *testing.T) {
		seen := make(chan *url.URL, 2)
		_, srv := startMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = w.Write([]byte(`{"data":[{"id":"a"}],"has_more":true,"last_id":"cursor with spaces&more=1"}`))
				return
			}
			seen <- r.URL
			_, _ = w.Write([]byte(`{"data":[],"has_more":false}`))
		})
		models, err := anthropicClient(srv.URL, anthropicTestKey).ListModels(context.Background())
		if err != nil || len(models) != 1 {
			t.Fatalf("%+v %v", models, err)
		}
		u := <-seen
		if q := u.Query(); q.Get("after_id") != "cursor with spaces&more=1" || len(q) != 1 {
			t.Fatalf("cursor query = %s", u.RawQuery)
		}
	})
}

func intp(n int) *int { return &n }

func floatp(f float64) *float64 { return &f }
