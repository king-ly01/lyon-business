package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
)

const nativeTestKey = "sk-ant-native-key-0123456789"

// anthropicEvent writes one Anthropic Messages SSE event.
func anthropicEvent(w http.ResponseWriter, name, obj string) {
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, obj)
}

// anthropicTextReply is a complete Anthropic reply made of one text block.
func anthropicTextReply(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	anthropicEvent(w, "message_start", `{"type":"message_start","message":{"id":"msg_1","role":"assistant","usage":{"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}}`)
	anthropicEvent(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	anthropicEvent(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":`+mustJSON(text)+`}}`)
	anthropicEvent(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
	anthropicEvent(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`)
	anthropicEvent(w, "message_stop", `{"type":"message_stop"}`)
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// anthropicSignedReply is an Anthropic reply whose thinking block carries a
// signature: only such a reply gets a replay envelope.
func anthropicSignedReply(w http.ResponseWriter, thinking, signature, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	anthropicEvent(w, "message_start", `{"type":"message_start","message":{"id":"msg_2","role":"assistant","usage":{"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}}`)
	anthropicEvent(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)
	anthropicEvent(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":`+mustJSON(thinking)+`}}`)
	anthropicEvent(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":`+mustJSON(signature)+`}}`)
	anthropicEvent(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
	anthropicEvent(w, "content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`)
	anthropicEvent(w, "content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":`+mustJSON(text)+`}}`)
	anthropicEvent(w, "content_block_stop", `{"type":"content_block_stop","index":1}`)
	anthropicEvent(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`)
	anthropicEvent(w, "message_stop", `{"type":"message_stop"}`)
}

func nativeClient(fs *fakeServer, api string) *model.Client {
	c := model.NewClient(fs.srv.URL, nativeTestKey, api, "en")
	c.MaxRetries = 0
	c.RetryBaseDelay = 1
	return c
}

func lastAssistant(msgs []model.Message) model.Message {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			return msgs[i]
		}
	}
	return model.Message{}
}

func envelopeSignatures(n *model.NativeReplay) []string {
	var out []string
	if n != nil {
		for _, p := range n.Parts {
			if p.Kind == "thinking" {
				out = append(out, p.Signature)
			}
		}
	}
	return out
}

// TestNativeEnvelopeRidesTheAssistantTurn: a signed reply is persisted with
// its envelope on the assistant message, and the next turn on the same
// route replays the signature verbatim.
func TestNativeEnvelopeRidesTheAssistantTurn(t *testing.T) {
	isolateAgentTest(t)
	fs := newFakeServer(t,
		func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			anthropicSignedReply(w, "Weighing it.", "sig-native-1", "Hello")
		},
		func(w http.ResponseWriter, _ *http.Request, _ []byte) { anthropicTextReply(w, "Again") },
	)
	e := &Engine{Client: nativeClient(fs, "anthropic"), Model: "claude-sonnet-4-5"}
	if res, err := e.RunTurn(context.Background(), "hi", Hooks{}); err != nil || res.Response != "Hello" {
		t.Fatalf("RunTurn = %+v, %v", res, err)
	}
	first := lastAssistant(e.Messages)
	if first.Native == nil || first.Native.API != "anthropic" || first.Native.V != 1 || first.Native.Source == "" {
		t.Fatalf("assistant message carries no envelope: %+v", first)
	}
	if got := envelopeSignatures(first.Native); !reflect.DeepEqual(got, []string{"sig-native-1"}) {
		t.Fatalf("envelope signatures = %q", got)
	}
	// The envelope is persisted with the session, never shown or replayed
	// as text.
	if strings.Contains(first.Content+first.ReasoningContent, "sig-native-1") {
		t.Fatal("signature leaked into the visible reply")
	}
	if res, err := e.RunTurn(context.Background(), "again", Hooks{}); err != nil || res.Response != "Again" {
		t.Fatalf("second RunTurn = %+v, %v", res, err)
	}
	body := string(fs.requestBody(1))
	if !strings.Contains(body, `"signature":"sig-native-1"`) || !strings.Contains(body, "Weighing it.") {
		t.Fatalf("second request did not replay the signed block: %s", body)
	}
	if strings.Contains(body, "lyon_native") {
		t.Fatalf("private envelope field reached the wire: %s", body)
	}
	if second := lastAssistant(e.Messages); second.Native != nil {
		t.Fatalf("an unsigned reply was given an envelope: %+v", second.Native)
	}
}

// anthropicSignedCallReply is an Anthropic reply with a signed thinking
// block, a text block and one tool call, the shape a model may still return
// after being asked for a summary without tool calls.
func anthropicSignedCallReply(w http.ResponseWriter, thinking, signature, text, id, name, args string) {
	w.Header().Set("Content-Type", "text/event-stream")
	anthropicEvent(w, "message_start", `{"type":"message_start","message":{"id":"msg_3","role":"assistant","usage":{"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}}`)
	anthropicEvent(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)
	anthropicEvent(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":`+mustJSON(thinking)+`}}`)
	anthropicEvent(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":`+mustJSON(signature)+`}}`)
	anthropicEvent(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
	anthropicEvent(w, "content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`)
	anthropicEvent(w, "content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":`+mustJSON(text)+`}}`)
	anthropicEvent(w, "content_block_stop", `{"type":"content_block_stop","index":1}`)
	anthropicEvent(w, "content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":`+mustJSON(id)+`,"name":`+mustJSON(name)+`,"input":{}}}`)
	anthropicEvent(w, "content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":`+mustJSON(args)+`}}`)
	anthropicEvent(w, "content_block_stop", `{"type":"content_block_stop","index":2}`)
	anthropicEvent(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`)
	anthropicEvent(w, "message_stop", `{"type":"message_stop"}`)
}

// TestNativeEnvelopeDroppedWithSuppressedCalls: under acceptance, the
// summary follow-up's calls are suppressed and its reply is rewritten by
// the report; neither assistant message keeps an envelope that no longer
// matches it, so the next turn's history is accepted.
func TestNativeEnvelopeDroppedWithSuppressedCalls(t *testing.T) {
	isolateAgentTest(t)
	fs := newFakeServer(t,
		func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			anthropicSignedReply(w, "Plan first.", "sig-main", "PASS done")
		},
		func(w http.ResponseWriter, _ *http.Request, _ []byte) { anthropicTextReply(w, "nothing to flag") },
		func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			anthropicSignedCallReply(w, "One more check.", "sig-summary", "Summary", "toolu_1", "read_file", `{"path":"a.txt"}`)
		},
		func(w http.ResponseWriter, _ *http.Request, _ []byte) { anthropicTextReply(w, "Next") },
		func(w http.ResponseWriter, _ *http.Request, _ []byte) { anthropicTextReply(w, "nothing to flag") },
		func(w http.ResponseWriter, _ *http.Request, _ []byte) { anthropicTextReply(w, "Next summary") },
	)
	e := &Engine{Client: nativeClient(fs, "anthropic"), Model: "claude-sonnet-4-5", Verify: "code", ReviewModel: "reviewer", Quality: "fast"}
	if _, err := e.RunTurn(context.Background(), "fix game unit tests", Hooks{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if fs.callCount() != 3 {
		t.Fatalf("model calls = %d, want main, review and summary follow-up", fs.callCount())
	}
	var kept []model.Message
	for _, m := range e.Messages {
		if m.Role == "assistant" {
			kept = append(kept, m)
		}
	}
	if len(kept) != 2 {
		t.Fatalf("assistant messages = %d, want the reply and its summary follow-up: %+v", len(kept), e.Messages)
	}
	// The first reply was sent on untouched and keeps its envelope; the
	// follow-up's calls were suppressed and its text rewritten, so its
	// envelope would only describe a message that no longer exists.
	if !reflect.DeepEqual(envelopeSignatures(kept[0].Native), []string{"sig-main"}) || kept[0].Content != "PASS done" {
		t.Fatalf("first reply = %+v", kept[0])
	}
	if kept[1].Native != nil || len(kept[1].ToolCalls) != 0 || !strings.Contains(kept[1].Content, "Summary") {
		t.Fatalf("summary follow-up = %+v", kept[1])
	}
	// The follow-up request replays the first reply's signed block; the
	// next turn still replays it, and never the suppressed one.
	followUp := string(fs.requestBody(2))
	if !strings.Contains(followUp, `"signature":"sig-main"`) {
		t.Fatalf("the follow-up lost the signed block it should replay: %s", followUp)
	}
	if res, err := e.RunTurn(context.Background(), "next", Hooks{}); err != nil || !strings.Contains(res.Response, "Next") {
		t.Fatalf("next turn = %+v, %v", res, err)
	}
	body := string(fs.requestBody(3))
	if !strings.Contains(body, `"signature":"sig-main"`) || strings.Contains(body, "sig-summary") {
		t.Fatalf("next turn replay is wrong: %s", body)
	}
}

// signedExchange is an assistant turn with a signed envelope around one
// call and the result of that call.
func signedExchange(id, args, result string) []model.Message {
	call := makeToolCall(id, "read_file", args)
	env := &model.NativeReplay{V: 1, API: "anthropic", Source: "native-test", Parts: []model.NativePart{
		{Kind: "thinking", Thinking: "Need the file.", Signature: "sig-" + id},
		{Kind: "call", ID: call.ID, Name: call.Function.Name, Arguments: json.RawMessage(args)},
	}}
	return []model.Message{
		{Role: "assistant", ToolCalls: []model.ToolCall{call}, Native: env},
		{Role: "tool", ToolCallID: id, Name: "read_file", Content: result},
	}
}

func hasSignature(msgs []model.Message, sig string) bool {
	for _, m := range msgs {
		for _, s := range envelopeSignatures(m.Native) {
			if s == sig {
				return true
			}
		}
	}
	return false
}

// TestCompactKeepsRecentEnvelopeAndStripsOlder: the verbatim recent part
// keeps its envelopes; the summarized older part loses them before the
// transcript is built, and the originals are not mutated.
func TestCompactKeepsRecentEnvelopeAndStripsOlder(t *testing.T) {
	msgs := append([]model.Message{{Role: "user", Content: "start"}}, signedExchange("a", `{"path":"a.txt"}`, "A")...)
	msgs = append(msgs, signedExchange("b", `{"path":"b.txt"}`, "B")...)
	msgs = append(msgs, model.Message{Role: "user", Content: "continue"}, model.Message{Role: "assistant", Content: "done"})
	msgs[len(msgs)-1].Native = &model.NativeReplay{V: 1, API: "anthropic", Source: "native-test", Parts: []model.NativePart{{Kind: "text", Text: "done"}}}
	// Four recent messages from the second assistant turn on; the first
	// exchange is summarized.
	split := splitRecentIndex(msgs)
	if split != 3 {
		t.Fatalf("split = %d, want 3", split)
	}
	orig := cloneMessages(msgs)
	prepared := prepareCompactOlder(msgs[:split])
	if hasSignature(prepared, "sig-a") || prepared[1].Native != nil {
		t.Fatal("the compaction transcript carries a signed block")
	}
	if !hasSignature(msgs[:split], "sig-a") || !reflect.DeepEqual(msgs, orig) {
		t.Fatal("prepareCompactOlder mutated the caller's messages")
	}
	var transcript string
	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, body []byte) {
		transcript = string(body)
		writeChat(w, "summary", "", nil, model.Usage{})
	})
	e := &Engine{Client: fs.client(), Model: "mock-model", Messages: cloneMessages(msgs)}
	if _, _, err := e.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fs.callCount() != 1 || strings.Contains(transcript, "sig-a") || strings.Contains(transcript, "sig-b") || strings.Contains(transcript, "Need the file.") {
		t.Fatalf("summary request carries signed data: %s", transcript)
	}
	if len(e.Messages) != 5 || e.Messages[0].Role != "system" || e.Messages[0].Content != "summary" {
		t.Fatalf("unexpected compacted history: %+v", e.Messages)
	}
	if !hasSignature(e.Messages, "sig-b") || hasSignature(e.Messages, "sig-a") {
		t.Fatalf("recent envelope lost or older envelope kept: %+v", e.Messages)
	}
	if !reflect.DeepEqual(e.Messages[1:], msgs[split:]) {
		t.Errorf("recent messages = %+v, want %+v", e.Messages[1:], msgs[split:])
	}
}

// TestCompactFallbackSplitKeepsToolGroup: with too few messages for the
// recent window, the fallback split still backs off a tool result so the
// kept part starts at the assistant turn whose calls and envelope it
// belongs to.
func TestCompactFallbackSplitKeepsToolGroup(t *testing.T) {
	msgs := append([]model.Message{{Role: "user", Content: "start"}}, signedExchange("a", `{"path":"a.txt"}`, "A")...)
	msgs = append(msgs, model.Message{Role: "assistant", Content: "done"})
	if len(msgs) != 4 {
		t.Fatalf("fixture = %d messages", len(msgs))
	}
	if got := splitRecentIndex(msgs); got != 0 {
		t.Fatalf("splitRecentIndex = %d, want the fallback case", got)
	}
	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeChat(w, "summary", "", nil, model.Usage{})
	})
	e := &Engine{Client: fs.client(), Model: "mock-model", Messages: cloneMessages(msgs)}
	if _, _, err := e.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(e.Messages) != 4 || e.Messages[0].Role != "system" || !reflect.DeepEqual(e.Messages[1:], msgs[1:]) {
		t.Fatalf("fallback split cut the tool group: %+v", e.Messages)
	}
	if !hasSignature(e.Messages, "sig-a") {
		t.Fatal("the kept assistant turn lost its envelope")
	}
	// The next request on the same route is accepted: the tool result is
	// preceded by its assistant turn.
	var rejected bool
	fs2 := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, body []byte) {
		var req struct {
			Messages []model.Message `json:"messages"`
		}
		if err := json.Unmarshal(body, &req); err != nil || len(req.Messages) < 2 || req.Messages[1].Role != "assistant" || len(req.Messages[1].ToolCalls) != 1 || req.Messages[2].Role != "tool" {
			rejected = true
		}
		writeChat(w, "ok", "", nil, model.Usage{})
	})
	e.Client = fs2.client()
	if _, err := e.RunTurn(context.Background(), "next", Hooks{}); err != nil || rejected {
		t.Fatalf("history after fallback compaction = %v (rejected=%v)", err, rejected)
	}
}
