package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// goldenImage is the smallest valid PNG the validator accepts.
var goldenImage = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

func call(id, name, args string) Message {
	return Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Type: "function", Function: FunctionCall{Name: name, Arguments: args}}}}
}

func result(id, output string, failed bool) Message {
	return Message{Role: "tool", ToolCallID: id, Content: output, ToolFailed: failed}
}

func TestBuildHistoryGolden(t *testing.T) {
	img := Message{Role: "user", ContentParts: []ContentPart{{Type: "text", Text: "look"}, {Type: "image_url", ImageURL: &ImageURL{URL: goldenImage}}}}
	msgs := []Message{
		{Role: "system", Content: "S1"}, {Role: "system", Content: "S2"},
		img,
		{Role: "assistant", Content: "reading", ToolCalls: []ToolCall{
			{ID: "call_a", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"a.txt"}`}},
			{ID: "call_b", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"b.txt","n":12345678901234567890}`}},
		}},
		result("call_b", "b failed", true), result("call_a", "a ok", false),
		{Role: "system", Content: "S3"},
		{Role: "user", Content: "U2"},
	}
	h, err := buildHistory(msgs, "src", APIAnthropic)
	if err != nil {
		t.Fatalf("buildHistory: %v", err)
	}
	if strings.Join(h.system, "|") != "S1|S2" {
		t.Fatalf("system = %v", h.system)
	}
	if len(h.turns) != 3 {
		t.Fatalf("turns = %d, want user/assistant/user", len(h.turns))
	}
	u, a, u2 := h.turns[0], h.turns[1], h.turns[2]
	if u.role != "user" || len(u.blocks) != 2 || u.blocks[0].kind != blockText || u.blocks[1].kind != blockImage || u.blocks[1].image.MIME != "image/png" {
		t.Fatalf("first user turn = %+v", u.blocks)
	}
	if a.role != "assistant" || len(a.blocks) != 3 || a.blocks[0].kind != blockText || a.blocks[1].call.id != "call_a" || a.blocks[2].call.id != "call_b" || a.replay != nil {
		t.Fatalf("assistant turn = %+v", a.blocks)
	}
	if n := a.blocks[2].call.input["n"]; fmt.Sprint(n) != "12345678901234567890" {
		t.Fatalf("big integer lost precision: %v (%T)", n, n)
	}
	// Results lead the user turn in call order regardless of arrival order,
	// the same-name calls stay associated by ID, the context update that
	// arrived between them follows the last result, then the user text.
	want := []struct {
		kind blockKind
		id   string
		text string
	}{
		{blockResult, "call_a", "a ok"}, {blockResult, "call_b", "b failed"}, {blockContext, "", contextUpdatePrefix + "S3"}, {blockText, "", "U2"},
	}
	if len(u2.blocks) != len(want) {
		t.Fatalf("user turn blocks = %+v", u2.blocks)
	}
	for i, w := range want {
		b := u2.blocks[i]
		if b.kind != w.kind || b.text != w.text {
			t.Errorf("block %d = %s %q, want %s %q", i, b.kind, b.text, w.kind, w.text)
		}
		if b.kind == blockResult && (b.call.id != w.id || b.failed != (w.id == "call_b")) {
			t.Errorf("result %d associated with %s", i, b.call.id)
		}
	}
	// The source messages are never mutated.
	if msgs[3].Content != "reading" || len(msgs[3].ToolCalls) != 2 {
		t.Fatal("source assistant message mutated")
	}
}

func TestBuildHistoryVariants(t *testing.T) {
	// Context update between results is deferred behind the last result.
	h, err := buildHistory([]Message{
		{Role: "system", Content: "S"}, {Role: "user", Content: "q"},
		call("a", "f", `{}`), result("a", "one", false), {Role: "system", Content: "mid"}, {Role: "user", Content: "next"},
	}, "s", APIGemini)
	if err != nil {
		t.Fatal(err)
	}
	last := h.turns[len(h.turns)-1].blocks
	if len(last) != 3 || last[0].kind != blockResult || last[1].kind != blockContext || last[2].kind != blockText {
		t.Fatalf("deferred context = %+v", last)
	}
	// A developer message is a context update, never a second system.
	h, err = buildHistory([]Message{
		{Role: "system", Content: "S"}, {Role: "user", Content: "q"}, {Role: "developer", Content: "D"},
	}, "s", APIAnthropic)
	if err != nil || len(h.system) != 1 || h.system[0] != "S" || h.turns[0].blocks[1].text != contextUpdatePrefix+"D" {
		t.Fatalf("developer = %+v %v", h, err)
	}
	// An empty leading system string is still part of the prefix: it adds
	// nothing, and the system after it stays leading too.
	h, _ = buildHistory([]Message{{Role: "system", Content: ""}, {Role: "system", Content: "late"}, {Role: "user", Content: "q"}}, "s", APIAnthropic)
	if strings.Join(h.system, "|") != "late" || len(h.turns[0].blocks) != 1 || h.turns[0].blocks[0].kind != blockText {
		t.Fatalf("empty system = %+v", h)
	}
	// The first non-system message ends the prefix even when it is empty.
	h, _ = buildHistory([]Message{{Role: "system", Content: "S"}, {Role: "user"}, {Role: "system", Content: "late"}, {Role: "user", Content: "q"}}, "s", APIAnthropic)
	if strings.Join(h.system, "|") != "S" || h.turns[0].blocks[0].kind != blockContext || h.turns[0].blocks[1].text != "q" {
		t.Fatalf("empty user ends prefix = %+v", h)
	}
	// Assistant-first history is prefixed so the first turn is the user's.
	h, err = buildHistory([]Message{{Role: "assistant", Content: "hello"}, {Role: "user", Content: "hi"}}, "s", APIGemini)
	if err != nil || h.turns[0].role != "user" || h.turns[0].blocks[0].text != conversationContinued || len(h.turns) != 3 || h.turns[1].role != "assistant" {
		t.Fatalf("assistant-first = %+v %v", h, err)
	}
	// Adjacent user messages merge; adjacent assistant messages merge.
	h, _ = buildHistory([]Message{{Role: "user", Content: "a"}, {Role: "user", Content: "b"}, {Role: "assistant", Content: "x"}, {Role: "assistant", Content: "y"}, {Role: "user", Content: "c"}}, "s", APIAnthropic)
	if len(h.turns) != 3 || len(h.turns[0].blocks) != 2 || len(h.turns[1].blocks) != 2 {
		t.Fatalf("merge = %+v", h.turns)
	}
	// Tool results with images or parts carry their text.
	h, _ = buildHistory([]Message{
		{Role: "user", Content: "q"}, call("a", "f", `{}`),
		{Role: "tool", ToolCallID: "a", ContentParts: []ContentPart{{Type: "text", Text: "part"}}},
	}, "s", APIOllama)
	if h.turns[2].blocks[0].text != "part" {
		t.Fatalf("part result = %+v", h.turns[2].blocks)
	}
}

func TestBuildHistoryRejectsBrokenToolFlows(t *testing.T) {
	cases := map[string][]Message{
		"orphan result":       {{Role: "user", Content: "q"}, result("a", "x", false)},
		"unknown id":          {{Role: "user", Content: "q"}, call("a", "f", `{}`), result("b", "x", false)},
		"duplicate result":    {{Role: "user", Content: "q"}, call("a", "f", `{}`), result("a", "x", false), result("a", "y", false)},
		"missing result":      {{Role: "user", Content: "q"}, call("a", "f", `{}`), {Role: "user", Content: "next"}},
		"missing then result": {{Role: "user", Content: "q"}, call("a", "f", `{}`), {Role: "user", Content: "next"}, result("a", "x", false)},
		"duplicate id":        {{Role: "user", Content: "q"}, {Role: "assistant", ToolCalls: []ToolCall{{ID: "a", Function: FunctionCall{Name: "f", Arguments: "{}"}}, {ID: "a", Function: FunctionCall{Name: "g", Arguments: "{}"}}}}},
		"no id":               {{Role: "user", Content: "q"}, {Role: "assistant", ToolCalls: []ToolCall{{Function: FunctionCall{Name: "f", Arguments: "{}"}}}}},
		"no name":             {{Role: "user", Content: "q"}, call("a", "", `{}`)},
		"bad args":            {{Role: "user", Content: "q"}, call("a", "f", `{"a":`)},
		"array args":          {{Role: "user", Content: "q"}, call("a", "f", `[1]`)},
		"string args":         {{Role: "user", Content: "q"}, call("a", "f", `"x"`)},
		"bad image":           {{Role: "user", ContentParts: []ContentPart{{Type: "image_url", ImageURL: &ImageURL{URL: "https://x/a.png"}}}}},
		"remote image":        {{Role: "user", ContentParts: []ContentPart{{Type: "image_url", ImageURL: &ImageURL{URL: "data:image/png;base64,AAAA"}}}}},
		"empty":               {},
		"only system":         {{Role: "system", Content: "S"}},
		"unknown role":        {{Role: "robot", Content: "x"}},
		"too many calls":      {{Role: "user", Content: "q"}, {Role: "assistant", ToolCalls: make([]ToolCall, maxToolCalls+1)}},
		"long id":             {{Role: "user", Content: "q"}, call(strings.Repeat("a", maxToolCallIDLen+1), "f", `{}`)},
	}
	for name, msgs := range cases {
		if _, err := buildHistory(msgs, "s", APIAnthropic); !errors.Is(err, ErrInvalidHistory) {
			t.Errorf("%s: %v", name, err)
		} else if strings.Contains(err.Error(), "robot") || strings.Contains(err.Error(), "https://x") {
			t.Errorf("%s quotes the input: %v", name, err)
		}
	}
	// An empty argument string on a zero-argument call is the canonical {}.
	h, err := buildHistory([]Message{{Role: "user", Content: "q"}, call("a", "f", ""), result("a", "ok", false)}, "s", APIAnthropic)
	if err != nil || h.turns[1].blocks[0].call.args != "{}" || len(h.turns[1].blocks[0].call.input) != 0 {
		t.Fatalf("empty args = %+v %v", h, err)
	}
}

func TestSyntheticCallIDsAreStableAndUnique(t *testing.T) {
	used := usedCallIDs([]Message{call("call_gemini_0_0", "f", `{}`), call("call_gemini_1_0", "f", `{}`)})
	if got := syntheticCallID(APIGemini, 2, 0, used); got != "call_gemini_2_0" {
		t.Fatalf("fresh id = %q", got)
	}
	if got := syntheticCallID(APIGemini, 0, 0, used); got != "call_gemini_0_0_1" {
		t.Fatalf("collision = %q", got)
	}
	if syntheticCallID(APIGemini, 0, 0, used) != "call_gemini_0_0_2" {
		t.Fatal("second collision")
	}
	if n := assistantOrdinal([]Message{{Role: "user"}, {Role: "assistant"}, {Role: "assistant"}}); n != 2 {
		t.Fatalf("ordinal = %d", n)
	}
	if !isSyntheticCallID("call_ollama_3_1") || isSyntheticCallID("call_azure_0_0") || isSyntheticCallID("toolu_01") {
		t.Fatal("isSyntheticCallID")
	}
}

func TestNativeReplayRoundTripAndStripping(t *testing.T) {
	msg := Message{Role: "assistant", Content: "he", ToolCalls: []ToolCall{{ID: "call_gemini_0_0", Type: "function", Function: FunctionCall{Name: "f", Arguments: `{"a":1}`}}}}
	env := &NativeReplay{V: 1, API: "gemini", Source: "src", Parts: []NativePart{
		{Kind: "thought", Text: "hm", ThoughtSignature: "sig-thought"},
		{Kind: "text", Text: "he", ThoughtSignature: "sig-text"},
		{Kind: "call", ID: "call_gemini_0_0", UpstreamID: nil, Name: "f", Arguments: json.RawMessage(`{"a":1}`), ThoughtSignature: "sig-call", Synthetic: true},
	}}
	msg.Native = env
	raw, err := encodeJSON(msg)
	if err != nil || !strings.Contains(string(raw), `"lyon_native"`) || !strings.Contains(string(raw), "sig-thought") {
		t.Fatalf("persist: %s %v", raw, err)
	}
	var back Message
	if err := json.Unmarshal(raw, &back); err != nil || back.Native == nil || len(back.Native.Parts) != 3 {
		t.Fatalf("load: %+v %v", back.Native, err)
	}
	// Same source: replayed; a different API, model or credential: stripped.
	if r, _ := back.Native.partsFor("src", APIGemini); r == nil {
		t.Fatal("same source must replay")
	}
	for _, tc := range [][2]string{{"src", "anthropic"}, {"other", "gemini"}} {
		if r, _ := back.Native.partsFor(tc[0], API(tc[1])); r != nil {
			t.Fatalf("foreign %v replayed", tc)
		}
	}
	h, err := buildHistory([]Message{{Role: "user", Content: "q"}, msg, result("call_gemini_0_0", "ok", false)}, "src", APIGemini)
	if err != nil || h.turns[1].replay == nil {
		t.Fatalf("same-source history must carry the envelope: %v", err)
	}
	if c := h.turns[1].blocks[1].call; c.replay == nil || c.replay.ThoughtSignature != "sig-call" {
		t.Fatalf("call part = %+v", c)
	}
	h, err = buildHistory([]Message{{Role: "user", Content: "q"}, msg, result("call_gemini_0_0", "ok", false)}, "other", APIGemini)
	if err != nil || h.turns[1].replay != nil || h.turns[1].blocks[1].call.replay != nil {
		t.Fatalf("foreign source must strip the envelope: %v", err)
	}
	// The stored message never carries signatures into an OpenAI wire.
	wire, _ := buildChatBody(ChatRequest{Model: "m", Messages: []Message{msg}}, "src")
	if strings.Contains(string(wire), "sig-") || strings.Contains(string(wire), "lyon_native") {
		t.Fatalf("signature leaked into the chat wire: %s", wire)
	}
	// A corrupted continuation on the active turn fails closed.
	broken := msg
	broken.ToolCalls = []ToolCall{{ID: "call_gemini_0_0", Type: "function", Function: FunctionCall{Name: "f", Arguments: `{"a":2}`}}}
	broken.Native = env
	if _, err := buildHistory([]Message{{Role: "user", Content: "q"}, broken, result("call_gemini_0_0", "ok", false)}, "src", APIGemini); !errors.Is(err, ErrReplayBroken) {
		t.Fatalf("active mismatch = %v", err)
	}
	// The same corruption on an older turn is simply not replayed.
	older := []Message{{Role: "user", Content: "q"}, broken, result("call_gemini_0_0", "ok", false), {Role: "user", Content: "more"}, call("call_gemini_1_0", "g", `{}`), result("call_gemini_1_0", "ok", false), {Role: "user", Content: "even more"}}
	h2, err := buildHistory(older, "src", APIGemini)
	if err != nil || h2.turns[1].replay != nil {
		t.Fatalf("inactive mismatch must be tolerated without replay: %v", err)
	}
	// Text parts must concatenate to the content exactly.
	brokenText := msg
	brokenText.Content = "hex"
	if _, err := env.replayFor(brokenText); !errors.Is(err, ErrReplayBroken) {
		t.Fatal("text mismatch accepted")
	}
	// Sealing fails rather than truncating an oversized envelope.
	st := &nativeStream{api: APIGemini, source: "s", c: &Client{}}
	if err := st.seal([]NativePart{{Kind: "text", Text: strings.Repeat("x", maxReplayBytes)}}); !errors.Is(err, ErrInvalidHistory) {
		t.Fatalf("oversized envelope: %v", err)
	}
	// A sealed envelope is refused when it carries the request credential.
	st = &nativeStream{api: APIGemini, source: "s", c: &Client{APIKey: "sk-canary-0123456789"}}
	if err := st.seal([]NativePart{{Kind: "call", ID: "x", Name: "f", Arguments: json.RawMessage(`{"p":"sk-canary-0123456789"}`)}}); !errors.Is(err, errReflectedSecret) {
		t.Fatalf("reflected secret sealed: %v", err)
	}
	if st.native != nil {
		t.Fatal("rejected envelope was attached")
	}
	if err := st.seal([]NativePart{{Kind: "call", ID: "x", Name: "f", Arguments: json.RawMessage(`{"p":1}`)}}); err != nil || st.native == nil || st.native.V != 1 {
		t.Fatalf("seal: %v %+v", err, st.native)
	}
}

func TestNativeToolsValidation(t *testing.T) {
	tools, err := nativeTools([]ToolDef{
		{Type: "function", Function: FunctionDef{Name: "read_file", Description: "d", Parameters: json.RawMessage(`{"type":"object","properties":{"p":{"type":"string"}}}`)}},
		{Function: FunctionDef{Name: "no_args"}},
	})
	if err != nil || len(tools) != 2 || tools[0].Parameters["type"] != "object" || tools[1].Parameters != nil {
		t.Fatalf("nativeTools = %+v %v", tools, err)
	}
	bad := [][]ToolDef{
		{{Type: "builtin", Function: FunctionDef{Name: "f"}}},
		{{Function: FunctionDef{Name: "bad name"}}},
		{{Function: FunctionDef{Name: ""}}},
		{{Function: FunctionDef{Name: strings.Repeat("n", 65)}}},
		{{Function: FunctionDef{Name: "f", Parameters: json.RawMessage(`{`)}}},
		{{Function: FunctionDef{Name: "f", Parameters: json.RawMessage(`[]`)}}},
	}
	for i, defs := range bad {
		if _, err := nativeTools(defs); !errors.Is(err, ErrInvalidTool) {
			t.Errorf("case %d accepted: %v", i, err)
		}
	}
}

func TestCommittedFailuresNeverRetryOrSwitch(t *testing.T) {
	st := &nativeStream{api: APIAnthropic, c: &Client{}}
	plain := &APIError{StatusCode: 529, Message: "overloaded"}
	if got := st.fail(plain); got != plain {
		t.Fatalf("before any output the error must pass through unchanged: %v", got)
	}
	st.committed = true
	err := st.fail(&APIError{StatusCode: 529, Message: "overloaded"})
	var committed *committedError
	if !errors.As(err, &committed) || isRetryableStreamErr(err) || fallbackWorthy(err) {
		t.Fatalf("committed failure retries: %v", err)
	}
	if err := st.truncated("message_stop"); !errors.Is(err, ErrTruncatedStream) || !strings.Contains(err.Error(), "anthropic") {
		t.Fatalf("truncated text: %v", err)
	}
	if err := st.corrupt("bad record"); !errors.Is(err, errStreamMalformed) {
		t.Fatalf("corrupt: %v", err)
	}
	// A retryable provider code before any output is a retry signal; after
	// output it is committed like everything else.
	fresh := &nativeStream{api: APIAnthropic, c: &Client{}}
	if err := fresh.providerError(http.StatusOK, "overloaded_error", "busy"); !isRetryableStreamErr(err) || !fallbackWorthy(err) {
		t.Fatalf("overloaded_error must be retryable: %v", err)
	}
	if err := fresh.providerError(http.StatusOK, "invalid_request_error", "bad"); isRetryableStreamErr(err) {
		t.Fatalf("invalid request retried: %v", err)
	}
	if err := fresh.providerError(529, "", "overloaded"); !isRetryableStreamErr(err) {
		t.Fatalf("529 must be retryable: %v", err)
	}
	fresh.committed = true
	if err := fresh.providerError(http.StatusOK, "overloaded_error", "busy"); isRetryableStreamErr(err) || fallbackWorthy(err) {
		t.Fatalf("committed overloaded retried: %v", err)
	}
	fresh.c = &Client{APIKey: "sk-canary-0123456789"}
	if err := fresh.providerError(http.StatusOK, "overloaded_error", "busy sk-canary-0123456789"); strings.Contains(err.Error(), "sk-canary") {
		t.Fatalf("provider message not redacted: %v", err)
	}
	if fallbackWorthy(&APIError{StatusCode: http.StatusServiceUnavailable}) != true || fallbackWorthy(&APIError{StatusCode: http.StatusUnauthorized}) {
		t.Fatal("legacy fallback classification changed")
	}
}

func TestParseCallArgumentsKeepsNumbersExact(t *testing.T) {
	raw, input, err := parseCallArguments(`{"a":1.5000000000000000001,"b":9007199254740993,"c":"\"é","d":{"nested":[[1],{"k":null}]},"e":"\\u003c"}`)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := encodeJSON(input)
	if !sameJSON(raw, string(out)) || fmt.Sprint(input["b"]) != "9007199254740993" || fmt.Sprint(input["a"]) != "1.5000000000000000001" {
		t.Fatalf("precision lost: %s", out)
	}
	if sameJSON(`{"a":1}`, `{"a":2}`) || !sameJSON(`{"a":1}`, `{ "a" : 1 }`) {
		t.Fatal("sameJSON")
	}
}
