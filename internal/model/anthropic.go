package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// anthropicVersion is the only Messages API version this codec speaks.
const anthropicVersion = "2023-06-01"

const (
	anthropicDefaultMaxTokens = 8192
	anthropicThinkingSlack    = 4096
	maxBlockIndex             = 4095
)

// probeMinTokens is the smallest output limit a reachability probe asks
// for: one token may be empty or whitespace, and a probe needs positive
// text to count as reached.
const probeMinTokens = 16

var anthropicAdapter = &nativeAdapter{
	route:  anthropicRoute,
	encode: encodeAnthropic,
	decode: decodeAnthropic,
	list:   listAnthropic,
}

var versionSegment = regexp.MustCompile(`^v[0-9]+[a-z0-9]*$`)

// hasVersionSegment reports whether the root path already ends in an API
// version such as /v1 or /v1beta.
func hasVersionSegment(path string) bool {
	if path == "" {
		return false
	}
	_, last, _ := strings.Cut(path, "/")
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		last = path[i+1:]
	}
	return versionSegment.MatchString(last)
}

func anthropicRoot(c *Client) (endpointRoot, error) {
	root, err := c.nativeRoot("/messages", "/models")
	if err != nil {
		return endpointRoot{}, err
	}
	// The canonical root is https://api.anthropic.com/v1: an unversioned
	// prefix, bare host or reverse-proxy path alike, gets /v1 appended.
	if !hasVersionSegment(root.path) {
		root.path += "/v1"
	}
	return root, nil
}

func anthropicHeaders(key string) [][2]string {
	return [][2]string{{"x-api-key", key}, {"anthropic-version", anthropicVersion}}
}

// anthropicRoute builds the Messages endpoint. The key travels in x-api-key
// only; this wire sends no Authorization header at all.
func anthropicRoute(c *Client, req ChatRequest) (Route, *identity, error) {
	root, err := anthropicRoot(c)
	if err != nil {
		return Route{}, nil, err
	}
	key, err := c.requireKey()
	if err != nil {
		return Route{}, nil, err
	}
	model, err := validateModelID(req.Model, false)
	if err != nil {
		return Route{}, nil, err
	}
	id := &identity{api: APIAnthropic, root: root, model: model, auth: AuthAPIKey, key: key, profile: c.profile}
	route := Route{
		API:       APIAnthropic,
		URL:       root.String() + "/messages",
		Accept:    "text/event-stream",
		Framing:   framingSSE,
		AllowJSON: true,
		Headers:   anthropicHeaders(key),
	}
	return route, id, nil
}

// anthropicMaxTokens is the required output limit: the configured value, or
// 8192 without thinking and at least budget+4096 with it. A configured limit
// that does not leave room above the thinking budget is refused.
func anthropicMaxTokens(configured *int, budget int) (int, error) {
	if budget > 0 {
		if configured != nil {
			if *configured <= budget {
				return 0, fmt.Errorf("%w: max_tokens must exceed the thinking budget", ErrInvalidOptions)
			}
			return *configured, nil
		}
		return max(anthropicDefaultMaxTokens, budget+anthropicThinkingSlack), nil
	}
	if configured != nil {
		return *configured, nil
	}
	return anthropicDefaultMaxTokens, nil
}

// encodeAnthropic serializes the Messages request: the leading system as an
// array of text blocks, strictly alternating turns, tool definitions as
// input_schema, and thinking only when an effort was asked for. A probe
// sends no thinking, no cache marker and no tools.
func encodeAnthropic(c *Client, id *identity, h *history, req ChatRequest) ([]byte, error) {
	budget := 0
	if effort := req.reasoningEffort(); effort != "" && req.probeTokens == 0 {
		budget = thinkingBudget(effort)
	}
	maxTokens, err := anthropicMaxTokens(c.opts.MaxTokens, budget)
	if err != nil {
		return nil, err
	}
	if req.probeTokens > 0 {
		maxTokens = max(probeMinTokens, req.probeTokens)
	}
	body := map[string]any{
		"model":      id.model,
		"stream":     true,
		"max_tokens": maxTokens,
		"messages":   anthropicMessages(h),
	}
	if len(h.system) > 0 {
		sys := make([]map[string]any, 0, len(h.system))
		for _, s := range h.system {
			if s != "" {
				sys = append(sys, map[string]any{"type": "text", "text": s})
			}
		}
		body["system"] = sys
	}
	if req.probeTokens == 0 && len(req.Tools) > 0 {
		tools, err := nativeTools(req.Tools)
		if err != nil {
			return nil, err
		}
		defs := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			def := map[string]any{"name": t.Name, "input_schema": anthropicSchema(t.Parameters)}
			if t.Description != "" {
				def["description"] = t.Description
			}
			defs = append(defs, def)
		}
		body["tools"] = defs
	}
	if budget > 0 {
		body["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
	}
	if c.opts.PromptCache && req.probeTokens == 0 {
		anthropicCachePoint(body)
	}
	return encodeJSON(body)
}

// anthropicSchema is the input schema every tool carries: the parameters
// object, or an empty object for a zero-argument tool.
func anthropicSchema(params map[string]any) map[string]any {
	if params == nil {
		return map[string]any{"type": "object"}
	}
	return params
}

// anthropicCachePoint places the single ephemeral cache breakpoint: on the
// last system text block, else on the last tool definition, else on the
// first user text block. Nothing eligible means no marker.
func anthropicCachePoint(body map[string]any) {
	marker := map[string]any{"type": "ephemeral"}
	if sys, ok := body["system"].([]map[string]any); ok && len(sys) > 0 {
		sys[len(sys)-1]["cache_control"] = marker
		return
	}
	if tools, ok := body["tools"].([]map[string]any); ok && len(tools) > 0 {
		tools[len(tools)-1]["cache_control"] = marker
		return
	}
	if msgs, ok := body["messages"].([]map[string]any); ok && len(msgs) > 0 {
		for _, blk := range msgs[0]["content"].([]map[string]any) {
			if blk["type"] == "text" {
				blk["cache_control"] = marker
				return
			}
		}
	}
}

// anthropicMessages projects the turns: results lead their user turn as
// tool_result blocks, context updates and user text follow as text blocks,
// images ride as base64 sources, and an assistant turn replays its signed
// thinking in provider order when the envelope matches, else its visible
// text and calls.
func anthropicMessages(h *history) []map[string]any {
	msgs := make([]map[string]any, 0, len(h.turns))
	for _, t := range h.turns {
		var content []map[string]any
		if t.role == "assistant" {
			content = anthropicAssistant(t)
		} else {
			for _, b := range t.blocks {
				switch b.kind {
				case blockResult:
					content = append(content, map[string]any{
						"type":        "tool_result",
						"tool_use_id": b.call.id,
						"content":     b.text,
						"is_error":    b.failed,
					})
				case blockText:
					if b.text != "" {
						content = append(content, map[string]any{"type": "text", "text": b.text})
					}
				case blockContext:
					content = append(content, map[string]any{"type": "text", "text": b.text})
				case blockImage:
					content = append(content, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": b.image.MIME,
							"data":       b.image.Data,
						},
					})
				}
			}
		}
		if len(content) > 0 {
			msgs = append(msgs, map[string]any{"role": t.role, "content": content})
		}
	}
	return msgs
}

func anthropicAssistant(t histTurn) []map[string]any {
	calls := make([]*histCall, 0, len(t.blocks))
	for _, b := range t.blocks {
		if b.kind == blockCall {
			calls = append(calls, b.call)
		}
	}
	if t.replay != nil {
		out := make([]map[string]any, 0, len(t.replay.Parts))
		callIdx := 0
		for _, p := range t.replay.Parts {
			switch p.Kind {
			case "thinking":
				out = append(out, map[string]any{"type": "thinking", "thinking": p.Thinking, "signature": p.Signature})
			case "redacted_thinking":
				out = append(out, map[string]any{"type": "redacted_thinking", "data": p.Data})
			case "text":
				if p.Text != "" {
					out = append(out, map[string]any{"type": "text", "text": p.Text})
				}
			case "call":
				if callIdx < len(calls) {
					c := calls[callIdx]
					out = append(out, map[string]any{"type": "tool_use", "id": c.id, "name": c.name, "input": c.input})
				}
				callIdx++
			}
		}
		return out
	}
	out := make([]map[string]any, 0, len(t.blocks))
	for _, b := range t.blocks {
		switch b.kind {
		case blockText:
			if b.text != "" {
				out = append(out, map[string]any{"type": "text", "text": b.text})
			}
		case blockCall:
			out = append(out, map[string]any{"type": "tool_use", "id": b.call.id, "name": b.call.name, "input": b.call.input})
		}
	}
	return out
}

// ---- decoder ----

// anthropicBlock is one open content block of the streaming message.
type anthropicBlock struct {
	kind      string
	text      strings.Builder
	thinking  strings.Builder
	signature strings.Builder
	data      string
	id, name  string
	input     strings.Builder
	initial   map[string]any
	closed    bool
	frag      bool
}

type anthropicUsage struct {
	input, creation, read, output usageCounter
}

func (u *anthropicUsage) readFrom(raw any) {
	m, _ := raw.(map[string]any)
	if m == nil {
		return
	}
	u.input.from(m["input_tokens"])
	u.creation.from(m["cache_creation_input_tokens"])
	u.read.from(m["cache_read_input_tokens"])
	u.output.from(m["output_tokens"])
}

func (u *anthropicUsage) usage() Usage {
	out := Usage{
		PromptTokens:     boolInt(u.input.set, u.input.n) + boolInt(u.creation.set, u.creation.n) + boolInt(u.read.set, u.read.n),
		CachedTokens:     boolInt(u.read.set, u.read.n),
		CompletionTokens: boolInt(u.output.set, u.output.n),
	}
	out.TotalTokens = out.PromptTokens + out.CompletionTokens
	return out
}

func boolInt(set bool, n int) int {
	if set {
		return n
	}
	return 0
}

type anthropicDecoder struct {
	st       *nativeStream
	usage    anthropicUsage
	blocks   []*anthropicBlock
	started  bool
	stopped  bool
	stopDone bool
	stop     string
}

func asObject(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

// asIndex reads a block index: a nonnegative integer within the cap.
func asIndex(v any) (int, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(n.String())
	return i, err == nil && i >= 0 && i <= maxBlockIndex
}

func (d *anthropicDecoder) open(idx int, cb map[string]any) error {
	if idx != len(d.blocks) {
		return errors.New("block index out of sequence")
	}
	b := &anthropicBlock{kind: asString(cb["type"])}
	switch b.kind {
	case "text":
		b.text.WriteString(asString(cb["text"]))
	case "thinking":
		b.thinking.WriteString(asString(cb["thinking"]))
		b.signature.WriteString(asString(cb["signature"]))
	case "redacted_thinking":
		b.data = asString(cb["data"])
	case "tool_use":
		b.id, b.name = asString(cb["id"]), asString(cb["name"])
		in, ok := asObject(cb["input"])
		if cb["input"] != nil && !ok {
			return errors.New("tool_use input is not an object")
		}
		b.initial = in
	default:
		return errors.New("unknown content block type")
	}
	d.blocks = append(d.blocks, b)
	return nil
}

func (d *anthropicDecoder) delta(idx int, delta map[string]any) error {
	if idx >= len(d.blocks) {
		return errors.New("delta before block start")
	}
	b := d.blocks[idx]
	if b.closed {
		return errors.New("delta after block stop")
	}
	switch asString(delta["type"]) {
	case "text_delta":
		if b.kind != "text" {
			return errors.New("text delta on a non-text block")
		}
		b.text.WriteString(asString(delta["text"]))
	case "thinking_delta":
		if b.kind != "thinking" {
			return errors.New("thinking delta on a non-thinking block")
		}
		b.thinking.WriteString(asString(delta["thinking"]))
	case "signature_delta":
		if b.kind != "thinking" {
			return errors.New("signature delta on a non-thinking block")
		}
		b.signature.WriteString(asString(delta["signature"]))
	case "input_json_delta":
		if b.kind != "tool_use" {
			return errors.New("input delta on a non-tool block")
		}
		if len(b.initial) > 0 {
			return errors.New("tool_use input given both whole and in fragments")
		}
		b.frag = true
		b.input.WriteString(asString(delta["partial_json"]))
	default:
		return errors.New("unknown content delta type")
	}
	return nil
}

func (d *anthropicDecoder) closeBlock(idx int) (*anthropicBlock, error) {
	if idx >= len(d.blocks) {
		return nil, errors.New("stop before block start")
	}
	b := d.blocks[idx]
	if b.closed {
		return nil, errors.New("block stopped twice")
	}
	b.closed = true
	return b, nil
}

// event feeds one decoded event to the state machine. It reports the
// malformed-record cause; the caller maps it to the stream's failure.
func (d *anthropicDecoder) event(ev sseEvent, emit func(StreamEvent)) error {
	obj, err := parseJSONObject(ev.Data)
	if err != nil {
		return err
	}
	kind := asString(obj["type"])
	if ev.Event != "" && kind != "" && ev.Event != kind {
		return fmt.Errorf("%w: event name and payload disagree", errStreamMalformed)
	}
	switch kind {
	case "error":
		e, _ := asObject(obj["error"])
		return d.st.providerError(http.StatusOK, asString(e["type"]), asString(e["message"]))
	case "ping":
		return nil
	case "message_start":
		if d.started {
			return fmt.Errorf("%w: second message_start", errStreamMalformed)
		}
		d.started = true
		if m, _ := asObject(obj["message"]); m != nil {
			d.usage.readFrom(m["usage"])
		}
		return nil
	case "content_block_start":
		idx, ok := asIndex(obj["index"])
		cb, isObj := asObject(obj["content_block"])
		if !ok || !isObj {
			return fmt.Errorf("%w: bad content_block_start", errStreamMalformed)
		}
		if err := d.open(idx, cb); err != nil {
			return fmt.Errorf("%w: %s", errStreamMalformed, err)
		}
		b := d.blocks[idx]
		switch b.kind {
		case "tool_use":
			d.st.commit()
		case "thinking", "redacted_thinking":
			d.st.progress.advance(ProgressReasoning)
		}
		if b.kind == "text" && b.text.Len() > 0 {
			d.st.emitText(emit, b.text.String())
		}
		if b.kind == "thinking" && b.thinking.Len() > 0 {
			d.st.emitThinking(emit, b.thinking.String())
		}
		return nil
	case "content_block_delta":
		idx, ok := asIndex(obj["index"])
		delta, isObj := asObject(obj["delta"])
		if !ok || !isObj {
			return fmt.Errorf("%w: bad content_block_delta", errStreamMalformed)
		}
		if err := d.delta(idx, delta); err != nil {
			return fmt.Errorf("%w: %s", errStreamMalformed, err)
		}
		switch asString(delta["type"]) {
		case "text_delta":
			d.st.emitText(emit, asString(delta["text"]))
		case "thinking_delta":
			d.st.emitThinking(emit, asString(delta["thinking"]))
		case "input_json_delta":
			d.st.commit()
		}
		return nil
	case "content_block_stop":
		idx, ok := asIndex(obj["index"])
		if !ok {
			return fmt.Errorf("%w: bad content_block_stop", errStreamMalformed)
		}
		if _, err := d.closeBlock(idx); err != nil {
			return fmt.Errorf("%w: %s", errStreamMalformed, err)
		}
		return nil
	case "message_delta":
		if delta, ok := asObject(obj["delta"]); ok {
			if r := asString(delta["stop_reason"]); r != "" {
				d.stop = r
			}
		}
		d.usage.readFrom(obj["usage"])
		return nil
	case "message_stop":
		d.stopped = true
		return nil
	case "":
		return fmt.Errorf("%w: event without a type", errStreamMalformed)
	}
	return nil
}

// finish validates the terminal state and assembles the reply.
func (d *anthropicDecoder) finish() (*ChatResponse, error) {
	if !d.started || !d.stopped {
		return nil, d.st.truncated("message_stop")
	}
	var text, thinking strings.Builder
	var calls []ToolCall
	var parts []NativePart
	for _, b := range d.blocks {
		if !b.closed {
			return nil, d.st.corrupt("content block left open")
		}
		switch b.kind {
		case "text":
			text.WriteString(b.text.String())
			parts = append(parts, NativePart{Kind: "text", Text: b.text.String()})
		case "thinking":
			if b.signature.Len() == 0 {
				return nil, d.st.corrupt("thinking block without a signature")
			}
			thinking.WriteString(b.thinking.String())
			parts = append(parts, NativePart{Kind: "thinking", Thinking: b.thinking.String(), Signature: b.signature.String()})
		case "redacted_thinking":
			parts = append(parts, NativePart{Kind: "redacted_thinking", Data: b.data})
		case "tool_use":
			args := b.input.String()
			if !b.frag {
				if b.initial == nil {
					args = "{}"
				} else {
					raw, err := encodeJSON(b.initial)
					if err != nil {
						return nil, d.st.corrupt("tool_use input")
					}
					args = string(raw)
				}
			}
			if _, _, err := parseCallArguments(args); err != nil {
				return nil, d.st.corrupt("tool_use arguments are not a complete JSON object")
			}
			if b.id == "" || b.name == "" {
				return nil, d.st.corrupt("tool_use without an ID or name")
			}
			upstream := b.id
			calls = append(calls, ToolCall{ID: b.id, Type: "function", Function: FunctionCall{Name: b.name, Arguments: args}})
			parts = append(parts, NativePart{Kind: "call", ID: b.id, UpstreamID: &upstream, Name: b.name, Arguments: json.RawMessage(args)})
		}
	}
	probeOK := d.st.probe > 0 && strings.TrimSpace(text.String()) != ""
	switch d.stop {
	case "end_turn", "stop_sequence":
		if len(calls) > 0 {
			return nil, d.st.corrupt("text stop reason with tool calls")
		}
	case "tool_use":
		if len(calls) == 0 {
			return nil, d.st.corrupt("tool_use stop reason without tool calls")
		}
	case "max_tokens":
		if !probeOK {
			return nil, d.st.fail(fmt.Errorf("%w: %s reply stopped at max_tokens", ErrTruncatedStream, d.st.api))
		}
	default:
		return nil, d.st.fail(fmt.Errorf("%w: %s reply stopped with %s", ErrTruncatedStream, d.st.api, providerCode(d.stop)))
	}
	if err := d.st.checkVisible(text.String(), calls); err != nil {
		return nil, err
	}
	signed := false
	for _, p := range parts {
		if p.Kind == "thinking" || p.Kind == "redacted_thinking" {
			signed = true
		}
	}
	if signed {
		if err := d.st.seal(parts); err != nil {
			return nil, err
		}
	}
	return &ChatResponse{Content: text.String(), ReasoningContent: thinking.String(), ToolCalls: calls, Usage: d.usage.usage()}, nil
}

// decodeAnthropic reads a Messages stream: SSE events, or one whole JSON
// message when the provider does not stream.
func decodeAnthropic(st *nativeStream, resp *http.Response, emit func(StreamEvent)) (*ChatResponse, error) {
	d := &anthropicDecoder{st: st}
	if mediaType(resp) == "application/json" {
		if err := d.whole(resp.Body, emit); err != nil {
			return nil, err
		}
		return d.finish()
	}
	r := newSSEReader(resp.Body)
	for {
		ev, err := r.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, st.fail(err)
		}
		if err := d.event(ev, emit); err != nil {
			return nil, st.fail(err)
		}
		if d.stopped {
			break
		}
	}
	return d.finish()
}

// whole feeds a non-streamed message document through the same checks.
func (d *anthropicDecoder) whole(body io.Reader, emit func(StreamEvent)) error {
	raw, err := io.ReadAll(limitedBody(body))
	if err != nil {
		return d.st.fail(err)
	}
	obj, err := parseJSONObject(string(raw))
	if err != nil {
		return d.st.fail(err)
	}
	if asString(obj["type"]) == "error" {
		e, _ := asObject(obj["error"])
		return d.st.providerError(http.StatusOK, asString(e["type"]), asString(e["message"]))
	}
	if asString(obj["type"]) != "message" {
		return d.st.corrupt("not a message document")
	}
	d.started = true
	d.usage.readFrom(obj["usage"])
	d.stop = asString(obj["stop_reason"])
	blocks, _ := obj["content"].([]any)
	for _, raw := range blocks {
		cb, ok := asObject(raw)
		if !ok {
			return d.st.corrupt("content block")
		}
		if err := d.open(len(d.blocks), cb); err != nil {
			return d.st.corrupt(err.Error())
		}
		switch d.blocks[len(d.blocks)-1].kind {
		case "tool_use":
			d.st.commit()
		case "thinking", "redacted_thinking":
			d.st.progress.advance(ProgressReasoning)
		}
	}
	for i := range d.blocks {
		if _, err := d.closeBlock(i); err != nil {
			return d.st.corrupt(err.Error())
		}
	}
	var text, thinking strings.Builder
	for _, b := range d.blocks {
		if b.kind == "text" {
			text.WriteString(b.text.String())
		}
		if b.kind == "thinking" {
			thinking.WriteString(b.thinking.String())
		}
	}
	d.st.emitThinking(emit, thinking.String())
	d.st.emitText(emit, text.String())
	d.stopped = true
	return nil
}

// mediaType is the response's media type without parameters, lowercased.
func mediaType(resp *http.Response) string {
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	return ct
}

// ---- listing ----

// listAnthropic pages through <root>/models with the same key and version
// headers the Messages wire uses.
func listAnthropic(c *Client, ctx context.Context) ([]ModelInfo, error) {
	root, err := anthropicRoot(c)
	if err != nil {
		return nil, err
	}
	key, err := c.requireKey()
	if err != nil {
		return nil, err
	}
	endpoint, err := url.Parse(root.String() + "/models")
	if err != nil {
		return nil, err
	}
	return c.listPaged(ctx, endpoint, anthropicHeaders(key), "after_id", nil, func(page map[string]any) ([]ModelInfo, string, bool, error) {
		ids, err := dataIDs(page)
		if err != nil {
			return nil, "", false, err
		}
		more, _ := page["has_more"].(bool)
		return ids, asString(page["last_id"]), more, nil
	})
}

// dataIDs reads the data[].id shape the Anthropic and OpenAI lists share.
func dataIDs(page map[string]any) ([]ModelInfo, error) {
	raw, ok := page["data"].([]any)
	if !ok {
		return nil, fmt.Errorf("%w: models document has no data array", errStreamMalformed)
	}
	ids := make([]ModelInfo, 0, len(raw))
	for _, item := range raw {
		m, ok := asObject(item)
		if !ok {
			return nil, fmt.Errorf("%w: models document has a non-object entry", errStreamMalformed)
		}
		ids = append(ids, ModelInfo{ID: asString(m["id"])})
	}
	return ids, nil
}
