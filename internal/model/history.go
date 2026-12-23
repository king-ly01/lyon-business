package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// Local validation failures. Each text is fixed: none of them quotes the
// history, an ID, an argument or an endpoint, so a reflected secret cannot
// ride out through a local error.
var (
	ErrInvalidHistory = errors.New("invalid conversation history for this API protocol")
	ErrInvalidTool    = errors.New("invalid tool definition: want a function with a name and an object parameters schema")
	ErrReplayBroken   = errors.New("the saved signed tool exchange no longer matches the history; start a new turn")
)

const (
	contextUpdatePrefix   = "[Context update]\n"
	conversationContinued = "[Conversation continued]"
	priorToolExchange     = "[Prior tool exchange]\n"
)

func historyError(what string) error {
	return fmt.Errorf("%w: %s", ErrInvalidHistory, what)
}

var toolNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ---- canonical history ----

type blockKind string

const (
	blockText    blockKind = "text"
	blockImage   blockKind = "image"
	blockCall    blockKind = "call"
	blockResult  blockKind = "result"
	blockContext blockKind = "context"
)

// histCall is one tool call of an assistant group. args is the arguments
// exactly as the provider produced them (a JSON object); input is the same
// object decoded with numbers kept exact.
type histCall struct {
	id         string
	name       string
	args       string
	input      map[string]any
	ord        int // position in its assistant group
	upstreamID string
	synthetic  bool
	replay     *NativePart
	result     *histResult
}

type histResult struct {
	callID string
	name   string
	output string
	failed bool
}

type histBlock struct {
	kind   blockKind
	text   string
	image  *nativeImage
	call   *histCall
	ord    int
	failed bool
}

type histTurn struct {
	role   string // "user" or "assistant"
	blocks []histBlock
	// replay is the assistant turn's validated envelope for this wire, when
	// its source matches the request's identity.
	replay *NativeReplay
}

// history is the provider-neutral projection of a request's messages: the
// leading system prefix, then turns of ordered blocks.
type history struct {
	system []string
	turns  []histTurn
	// activeCalls is the last assistant group that made calls: the signed
	// tool continuation a native wire must replay exactly or refuse.
	activeCalls []*histCall
}

// messageText is the text of a message: the string, or the text parts in
// order when the message carries parts.
func messageText(m Message) string {
	if len(m.ContentParts) == 0 {
		return m.Content
	}
	var sb strings.Builder
	for _, cp := range m.ContentParts {
		if cp.Type != "image_url" && cp.Text != "" {
			sb.WriteString(cp.Text)
		}
	}
	return sb.String()
}

// parseCallArguments validates a tool call's argument string as one JSON
// object. An empty string on a zero-argument call is the canonical "{}".
func parseCallArguments(raw string) (string, map[string]any, error) {
	if strings.TrimSpace(raw) == "" {
		raw = "{}"
	}
	var input map[string]any
	if err := decodeJSONStrict(raw, &input); err != nil || input == nil {
		return "", nil, historyError("tool call arguments are not a JSON object")
	}
	return raw, input, nil
}

// sameJSON reports whether two JSON strings encode the same value.
func sameJSON(a, b string) bool {
	if a == b {
		return true
	}
	var va, vb any
	if decodeJSONStrict(a, &va) != nil || decodeJSONStrict(b, &vb) != nil {
		return false
	}
	ca, err1 := encodeJSON(va)
	cb, err2 := encodeJSON(vb)
	return err1 == nil && err2 == nil && bytes.Equal(ca, cb)
}

// builder assembles the canonical history with the strict grouping rules.
type historyBuilder struct {
	h        *history
	leading  bool
	deferred []histBlock // context updates waiting for pending results
}

func (b *historyBuilder) user() *histTurn {
	if n := len(b.h.turns); n > 0 && b.h.turns[n-1].role == "user" {
		return &b.h.turns[n-1]
	}
	b.h.turns = append(b.h.turns, histTurn{role: "user"})
	return &b.h.turns[len(b.h.turns)-1]
}

func (b *historyBuilder) assistant() *histTurn {
	if n := len(b.h.turns); n > 0 && b.h.turns[n-1].role == "assistant" {
		return &b.h.turns[n-1]
	}
	b.h.turns = append(b.h.turns, histTurn{role: "assistant"})
	return &b.h.turns[len(b.h.turns)-1]
}

// flushDeferred moves waiting context updates into the current user turn,
// after any results that were pending when they arrived.
func (b *historyBuilder) flushDeferred() {
	if len(b.deferred) == 0 {
		return
	}
	u := b.user()
	u.blocks = append(u.blocks, b.deferred...)
	b.deferred = nil
}

// pending reports the calls of the active group that still lack a result.
func (b *historyBuilder) pending() int {
	n := 0
	for _, c := range b.h.activeCalls {
		if c.result == nil {
			n++
		}
	}
	return n
}

// closeGroup is called before an ordinary user block or an assistant turn:
// every call of the active group must have been answered by then.
func (b *historyBuilder) closeGroup() error {
	if n := b.pending(); n > 0 {
		return historyError(fmt.Sprintf("%d tool call(s) have no result before the next turn", n))
	}
	return nil
}

func (b *historyBuilder) addContext(text string) {
	if text == "" {
		return
	}
	b.deferred = append(b.deferred, histBlock{kind: blockContext, text: contextUpdatePrefix + text})
}

func (b *historyBuilder) addUser(m Message) error {
	if err := b.closeGroup(); err != nil {
		return err
	}
	b.flushDeferred()
	var blocks []histBlock
	if len(m.ContentParts) > 0 {
		for _, cp := range m.ContentParts {
			switch cp.Type {
			case "image_url":
				var raw string
				if cp.ImageURL != nil {
					raw = cp.ImageURL.URL
				}
				img, err := parseNativeImage(raw)
				if err != nil {
					return fmt.Errorf("%w: %w", ErrInvalidHistory, err)
				}
				blocks = append(blocks, histBlock{kind: blockImage, image: img})
			default:
				if cp.Text != "" {
					blocks = append(blocks, histBlock{kind: blockText, text: cp.Text})
				}
			}
		}
	} else if m.Content != "" {
		blocks = append(blocks, histBlock{kind: blockText, text: m.Content})
	}
	if len(blocks) == 0 {
		return nil
	}
	u := b.user()
	u.blocks = append(u.blocks, blocks...)
	return nil
}

// addAssistant projects one assistant message. active marks the assistant
// group whose results are the newest in the history: a same-source envelope
// that no longer matches there is a broken signed continuation and fails.
func (b *historyBuilder) addAssistant(m Message, source string, api API, active bool) error {
	if err := b.closeGroup(); err != nil {
		return err
	}
	b.flushDeferred()
	a := b.assistant()
	if m.Content != "" {
		a.blocks = append(a.blocks, histBlock{kind: blockText, text: m.Content})
	}
	if len(m.ToolCalls) > maxToolCalls {
		return historyError("too many tool calls in one assistant message")
	}
	replay, _ := m.Native.partsFor(source, api)
	if replay != nil {
		checked, err := replay.replayFor(m)
		if err != nil {
			if active {
				return err
			}
			replay = nil
		} else {
			replay = checked
		}
	}
	group := make([]*histCall, 0, len(m.ToolCalls))
	ids := map[string]bool{}
	for i, tc := range m.ToolCalls {
		id := strings.TrimSpace(tc.ID)
		name := strings.TrimSpace(tc.Function.Name)
		if id == "" || len(id) > maxToolCallIDLen || name == "" || strings.ContainsAny(id, "\r\n\t\x00") {
			return historyError("tool call without a usable ID or name")
		}
		if ids[id] {
			return historyError("duplicate tool call ID in one assistant message")
		}
		ids[id] = true
		args, input, err := parseCallArguments(tc.Function.Arguments)
		if err != nil {
			return err
		}
		call := &histCall{id: id, name: name, args: args, input: input, ord: i, synthetic: isSyntheticCallID(id)}
		if replay != nil {
			call.replay = replay.callPart(i)
			if call.replay != nil && call.replay.UpstreamID != nil {
				call.upstreamID = *call.replay.UpstreamID
			}
		}
		a.blocks = append(a.blocks, histBlock{kind: blockCall, call: call, ord: i})
		group = append(group, call)
	}
	if len(group) > 0 {
		b.h.activeCalls = group
	}
	a.replay = replay
	return nil
}

// addResult places a result at the head of the user turn, after the results
// of lower call ordinal, so results lead in call order and the context
// updates that arrived meanwhile follow the last one.
func (b *historyBuilder) addResult(m Message) error {
	if b.pending() == 0 {
		return historyError("tool result without a pending tool call")
	}
	var call *histCall
	for _, c := range b.h.activeCalls {
		if c.id == m.ToolCallID {
			call = c
			break
		}
	}
	if call == nil {
		return historyError("tool result does not match a pending tool call")
	}
	if call.result != nil {
		return historyError("duplicate tool result for one tool call")
	}
	call.result = &histResult{callID: call.id, name: call.name, output: messageText(m), failed: m.ToolFailed}
	u := b.user()
	pos := 0
	for pos < len(u.blocks) && u.blocks[pos].kind == blockResult && u.blocks[pos].ord <= call.ord {
		pos++
	}
	u.blocks = append(u.blocks, histBlock{})
	copy(u.blocks[pos+1:], u.blocks[pos:])
	u.blocks[pos] = histBlock{kind: blockResult, text: call.result.output, call: call, ord: call.ord, failed: m.ToolFailed}
	return nil
}

// buildHistory projects messages onto the canonical shape. Only the
// contiguous leading system messages form the prefix; a later system or
// developer message is a context update that stays in place as user text.
// Adjacent same-role turns merge, tool results pair with the calls of the
// group that precedes them, and a history that opens with the assistant is
// prefixed so the first turn is the user's.
func buildHistory(msgs []Message, source string, api API) (*history, error) {
	lastCalls := -1
	for i, m := range msgs {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			lastCalls = i
		}
	}
	b := &historyBuilder{h: &history{}, leading: true}
	for i, m := range msgs {
		switch m.Role {
		case "system", "developer":
			text := messageText(m)
			if b.leading && m.Role == "system" {
				if text != "" {
					b.h.system = append(b.h.system, text)
				}
				continue
			}
			b.leading = false
			b.addContext(text)
		case "user":
			b.leading = false
			if err := b.addUser(m); err != nil {
				return nil, err
			}
		case "assistant":
			b.leading = false
			if err := b.addAssistant(m, source, api, i == lastCalls); err != nil {
				return nil, err
			}
		case "tool":
			b.leading = false
			if err := b.addResult(m); err != nil {
				return nil, err
			}
		default:
			return nil, historyError("unknown message role")
		}
	}
	if err := b.closeGroup(); err != nil {
		return nil, err
	}
	b.flushDeferred()
	if len(b.h.turns) == 0 {
		return nil, historyError("empty inference history")
	}
	if b.h.turns[0].role == "assistant" {
		b.h.turns = append([]histTurn{{role: "user", blocks: []histBlock{{kind: blockText, text: conversationContinued}}}}, b.h.turns...)
	}
	return b.h, nil
}

// ---- synthetic IDs ----

// syntheticCallID allocates the ID for a call whose provider sent none:
// call_<api>_<assistantOrdinal>_<callOrdinal>, zero-based, suffixed until it
// is free in the history the engine retained.
func syntheticCallID(api API, assistantOrdinal, callOrdinal int, used map[string]bool) string {
	base := fmt.Sprintf("call_%s_%d_%d", api, assistantOrdinal, callOrdinal)
	id := base
	for n := 1; used[id]; n++ {
		id = fmt.Sprintf("%s_%d", base, n)
	}
	used[id] = true
	return id
}

func isSyntheticCallID(id string) bool {
	return strings.HasPrefix(id, "call_"+string(APIAnthropic)+"_") || strings.HasPrefix(id, "call_"+string(APIGemini)+"_") ||
		strings.HasPrefix(id, "call_"+string(APIOllama)+"_") || strings.HasPrefix(id, "call_"+string(APIBedrock)+"_")
}

// usedCallIDs lists every tool call ID in the history, so a synthetic ID is
// never allocated twice across a session.
func usedCallIDs(msgs []Message) map[string]bool {
	used := map[string]bool{}
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			if id := strings.TrimSpace(tc.ID); id != "" {
				used[id] = true
			}
		}
	}
	return used
}

// assistantOrdinal counts the assistant messages retained before the reply
// being built, so the first synthetic index is stable across the session.
func assistantOrdinal(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == "assistant" {
			n++
		}
	}
	return n
}

// ---- private replay envelope ----

// NativeReplay is the private envelope a native reply carries: the ordered
// provider parts, with signatures intact, bound to the identity that
// produced them. It is persisted with the assistant message and rebuilt
// only for the same provider, protocol, model and credential.
type NativeReplay struct {
	V      int          `json:"v"`
	API    string       `json:"api"`
	Source string       `json:"source"`
	Parts  []NativePart `json:"parts"`
}

// NativePart is one provider block in exact provider order.
type NativePart struct {
	Kind             string          `json:"kind"`
	Text             string          `json:"text,omitempty"`
	ID               string          `json:"id,omitempty"`
	UpstreamID       *string         `json:"upstream_id,omitempty"`
	ThoughtSignature string          `json:"thoughtSignature,omitempty"`
	Thinking         string          `json:"thinking,omitempty"`
	Signature        string          `json:"signature,omitempty"`
	Data             string          `json:"data,omitempty"`
	Name             string          `json:"name,omitempty"`
	Arguments        json.RawMessage `json:"arguments,omitempty"`
	Synthetic        bool            `json:"synthetic,omitempty"`
}

// maxReplayBytes caps the envelope; signed data is never truncated to fit.
const maxReplayBytes = 8 << 20

// replayFor validates the envelope against the message it is stored on:
// the text parts must concatenate to the content and every call must match
// its ID, name and arguments.
func (n *NativeReplay) replayFor(m Message) (*NativeReplay, error) {
	if n == nil {
		return nil, nil
	}
	var text strings.Builder
	calls := 0
	for _, p := range n.Parts {
		switch p.Kind {
		case "text":
			text.WriteString(p.Text)
		case "call":
			if calls >= len(m.ToolCalls) {
				return nil, ErrReplayBroken
			}
			tc := m.ToolCalls[calls]
			upstream := ""
			if p.UpstreamID != nil {
				upstream = *p.UpstreamID
			}
			if (p.ID != tc.ID && upstream != tc.ID) || p.Name != tc.Function.Name || !sameJSON(string(p.Arguments), tc.Function.Arguments) {
				return nil, ErrReplayBroken
			}
			calls++
		}
	}
	if calls != len(m.ToolCalls) || text.String() != m.Content {
		return nil, ErrReplayBroken
	}
	return n, nil
}

func (n *NativeReplay) callPart(i int) *NativePart {
	if n == nil {
		return nil
	}
	calls := 0
	for idx := range n.Parts {
		if n.Parts[idx].Kind == "call" {
			if calls == i {
				return &n.Parts[idx]
			}
			calls++
		}
	}
	return nil
}

// partsFor decides what an assistant turn may replay on this wire: the
// envelope when its source is this request's, otherwise nothing.
func (n *NativeReplay) partsFor(source string, api API) (*NativeReplay, error) {
	if n == nil || n.Source != source || n.API != string(api) || n.V != 1 {
		return nil, nil
	}
	return n, nil
}

// seal attaches the envelope to the reply once it passed the terminal and
// reflected-secret checks.
func (st *nativeStream) seal(parts []NativePart) error {
	if st == nil || len(parts) == 0 {
		return nil
	}
	for _, p := range parts {
		upstream := ""
		if p.UpstreamID != nil {
			upstream = *p.UpstreamID
		}
		if st.c.rejectReflected(p.Text, p.Thinking, p.Signature, p.Data, p.ThoughtSignature, p.ID, upstream, p.Name, string(p.Arguments)) != nil {
			return errReflectedSecret
		}
	}
	env := &NativeReplay{V: 1, API: string(st.api), Source: st.source, Parts: parts}
	raw, err := encodeJSON(env)
	if err != nil {
		return err
	}
	if len(raw) > maxReplayBytes {
		return historyError("signed replay envelope exceeds the size limit")
	}
	st.native = env
	return nil
}

// ---- tools ----

// nativeTool is a validated function definition for a native wire.
type nativeTool struct {
	Name        string
	Description string
	Parameters  map[string]any // nil when the schema is absent or empty
}

// nativeTools validates the request's tool definitions. The wire receives
// only name, description and parameters: no strict or routing fields.
func nativeTools(defs []ToolDef) ([]nativeTool, error) {
	out := make([]nativeTool, 0, len(defs))
	for _, d := range defs {
		if d.Type != "" && d.Type != "function" {
			return nil, ErrInvalidTool
		}
		name := strings.TrimSpace(d.Function.Name)
		if name == "" || !toolNamePattern.MatchString(name) {
			return nil, ErrInvalidTool
		}
		var params map[string]any
		raw := bytes.TrimSpace(d.Function.Parameters)
		if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
			if err := decodeJSONStrict(string(raw), &params); err != nil || params == nil {
				return nil, ErrInvalidTool
			}
		}
		out = append(out, nativeTool{Name: name, Description: d.Function.Description, Parameters: params})
	}
	return out, nil
}

// ---- native stream state ----

// nativeStream is the per-attempt state a native decoder shares with the
// transport: redaction of display channels, commit tracking, the replay
// identity and the sealed envelope.
type nativeStream struct {
	c         *Client
	api       API
	source    string
	msgs      []Message
	progress  *streamProgress
	text      *displayFilter
	thinking  *displayFilter
	committed bool
	probe     int // probeTokens of the request: a reachability probe, not a turn
	native    *NativeReplay
}

func (c *Client) newNativeStream(api API, source string, progress func(StreamProgress)) *nativeStream {
	secrets := c.literalSecrets()
	return &nativeStream{c: c, api: api, source: source, progress: &streamProgress{notify: progress}, text: newDisplayFilter(secrets), thinking: newDisplayFilter(secrets)}
}

// redact strips every resolved secret from an error or diagnostic string.
func (st *nativeStream) redact(s string) string { return redactMany(s, st.c.secretSet()) }

// emitText releases a text delta through the display filter. The filter
// holds back a tail that might be the start of a secret; that tail is
// released by flush once the terminal is verified.
func (st *nativeStream) emitText(emit func(StreamEvent), delta string) {
	if delta == "" {
		return
	}
	st.progress.advance(ProgressOutput)
	st.committed = true
	if out := st.text.push(delta); out != "" && emit != nil {
		emit(StreamEvent{Type: StreamText, Delta: out})
	}
}

// emitThinking releases a thinking delta through its own filter.
func (st *nativeStream) emitThinking(emit func(StreamEvent), delta string) {
	if delta == "" {
		return
	}
	st.progress.advance(ProgressReasoning)
	st.committed = true
	if out := st.thinking.push(delta); out != "" && emit != nil {
		emit(StreamEvent{Type: StreamThinking, Delta: out})
	}
}

// flush releases what the display filters held back once the terminal
// event proved the stream complete.
func (st *nativeStream) flush(emit func(StreamEvent)) {
	if tail := st.text.flush(); tail != "" && emit != nil {
		emit(StreamEvent{Type: StreamText, Delta: tail})
	}
	if tail := st.thinking.flush(); tail != "" && emit != nil {
		emit(StreamEvent{Type: StreamThinking, Delta: tail})
	}
}

func (st *nativeStream) emitUsage(emit func(StreamEvent), u Usage) {
	if u == (Usage{}) || emit == nil {
		return
	}
	uc := u
	emit(StreamEvent{Type: StreamUsage, Usage: &uc})
}

// commit records that the attempt produced output the user could act on,
// such as an open tool call, even when nothing is displayed yet.
func (st *nativeStream) commit() { st.committed = true }

// fail wraps an upstream or framing failure so the transport neither
// retries nor switches models once this attempt showed output.
func (st *nativeStream) fail(err error) error {
	if err == nil || !st.committed {
		return err
	}
	return &committedError{err}
}

// committedError marks a failure that happened after output was shown.
type committedError struct{ error }

func (e *committedError) Unwrap() error { return e.error }

// corrupt reports a malformed upstream record. The text is fixed and never
// includes the record itself.
func (st *nativeStream) corrupt(what string) error {
	return st.fail(fmt.Errorf("%w: %s", errStreamMalformed, what))
}

// truncated reports a stream that ended before its terminal record.
func (st *nativeStream) truncated(what string) error {
	return st.fail(fmt.Errorf("%w: %s stream ended without %s", ErrTruncatedStream, st.api, what))
}

// providerError builds the APIError for an error record inside a 2xx stream
// or an HTTP error document, with the code kept only when allowlisted.
func (st *nativeStream) providerError(status int, code, msg string) error {
	err := &APIError{StatusCode: status, Code: providerCode(code), Message: st.redact(msg)}
	if isRetryableProviderCode(code) || isTransientStatus(status) {
		return st.fail(&retryableStreamError{APIError: err})
	}
	return st.fail(err)
}

// isRetryableProviderCode lists the capacity signals the native providers
// name by code rather than by status; the AWS exception types have their
// own classifier, shared with the HTTP error document.
func isRetryableProviderCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "overloaded_error", "unavailable", "resource_exhausted", "rate_limit_exceeded", "ratelimitexceeded":
		return true
	}
	return awsRetryableException(code)
}

// ---- stream record checks ----

// framingOK inspects the response media type against what the route
// declared, ignoring parameters and case. SSE routes take text/event-stream
// and, when allowJSON is set, a whole application/json document; the AWS
// event stream takes its own binary type.
func framingOK(resp *http.Response, framing string, allowJSON bool) error {
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	switch framing {
	case framingSSE:
		if ct == "text/event-stream" || (allowJSON && ct == "application/json") {
			return nil
		}
	case framingNDJSON:
		switch ct {
		case "", "application/x-ndjson", "application/ndjson", "application/json":
			return nil
		}
	case framingEventStream:
		if ct == "application/vnd.amazon.eventstream" {
			return nil
		}
	}
	return fmt.Errorf("%w: unexpected response media type for %s", errStreamMalformed, framing)
}

// checkVisible requires a terminal reply to carry text or valid calls, so
// an empty or refusal-only reply never reads as success.
func (st *nativeStream) checkVisible(content string, calls []ToolCall) error {
	if strings.TrimSpace(content) == "" && len(calls) == 0 {
		return st.fail(fmt.Errorf("%w: %s reply ended without text or tool calls", ErrTruncatedStream, st.api))
	}
	return nil
}

// finalize runs the checks every native reply passes before it is returned:
// no reflected secret in identifiers or arguments, no oversized ID list.
func (st *nativeStream) finalize(res *ChatResponse) error {
	if len(res.ToolCalls) > maxToolCalls {
		return st.fail(errors.New("upstream reply exceeds the tool call limit"))
	}
	for _, tc := range res.ToolCalls {
		if len(tc.ID) > maxToolCallIDLen || strings.ContainsAny(tc.ID, "\r\n\t\x00") || tc.Function.Name == "" {
			return st.fail(errors.New("upstream reply carries an invalid tool call ID or name"))
		}
	}
	if err := rejectReflectedCalls(st.c, res.ToolCalls); err != nil {
		return st.fail(err)
	}
	res.Content = redactLiterals(res.Content, st.secrets())
	res.ReasoningContent = redactLiterals(res.ReasoningContent, st.secrets())
	return nil
}

func (st *nativeStream) secrets() []string { return st.c.literalSecrets() }

// rejectReflectedCalls fails a reply whose tool call ID, name or arguments
// carry a resolved credential: those reach the provider and the transcript
// verbatim, so they are refused rather than rewritten.
func rejectReflectedCalls(c *Client, calls []ToolCall) error {
	for _, tc := range calls {
		if c.rejectReflected(tc.ID, tc.Function.Name, tc.Function.Arguments) != nil {
			return errReflectedSecret
		}
	}
	return nil
}

func (t histTurn) calls() []*histCall {
	calls := make([]*histCall, 0, len(t.blocks))
	for _, b := range t.blocks {
		if b.kind == blockCall {
			calls = append(calls, b.call)
		}
	}
	return calls
}

// Anthropic Messages and Bedrock Converse agree on block ordering, tool
// arguments and terminal reasons. Signatures remain provider-specific.
type blockReply struct {
	text, thinking strings.Builder
	calls          []ToolCall
	parts          []NativePart
}

func (r *blockReply) addCall(st *nativeStream, kind, id, name, args string, fragmented bool, initial map[string]any) error {
	if !fragmented {
		args = "{}"
		if initial != nil {
			raw, err := encodeJSON(initial)
			if err != nil {
				return st.corrupt(kind + " input")
			}
			args = string(raw)
		}
	}
	if _, _, err := parseCallArguments(args); err != nil {
		return st.corrupt(kind + " arguments are not a complete JSON object")
	}
	if id == "" || name == "" {
		return st.corrupt(kind + " without an ID or name")
	}
	r.calls = append(r.calls, ToolCall{ID: id, Type: "function", Function: FunctionCall{Name: name, Arguments: args}})
	r.parts = append(r.parts, NativePart{Kind: "call", ID: id, UpstreamID: &id, Name: name, Arguments: json.RawMessage(args)})
	return nil
}
func (r *blockReply) finish(st *nativeStream, stop string, usage Usage) (*ChatResponse, error) {
	probeOK := st.probe > 0 && strings.TrimSpace(r.text.String()) != ""
	switch stop {
	case "end_turn", "stop_sequence":
		if len(r.calls) > 0 {
			return nil, st.corrupt("text stop reason with tool calls")
		}
	case "tool_use":
		if len(r.calls) == 0 {
			return nil, st.corrupt("tool_use stop reason without tool calls")
		}
	case "max_tokens":
		if !probeOK {
			return nil, st.fail(fmt.Errorf("%w: %s reply stopped at max_tokens", ErrTruncatedStream, st.api))
		}
	default:
		return nil, st.fail(fmt.Errorf("%w: %s reply stopped with %s", ErrTruncatedStream, st.api, providerCode(stop)))
	}
	if err := st.checkVisible(r.text.String(), r.calls); err != nil {
		return nil, err
	}
	for _, part := range r.parts {
		switch part.Kind {
		case "reasoning", "redacted", "thinking", "redacted_thinking":
			if err := st.seal(r.parts); err != nil {
				return nil, err
			}
		default:
			continue
		}
		break
	}
	return &ChatResponse{Content: r.text.String(), ReasoningContent: r.thinking.String(), ToolCalls: r.calls, Usage: usage}, nil
}
