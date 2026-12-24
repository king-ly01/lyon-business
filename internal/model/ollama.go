package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// ollamaCopied lists the terminal suffixes a user may copy from a tutorial
// or from the legacy /v1 picker; they are stripped only on this native route.
var ollamaCopied = []string{"/api/chat", "/api/tags", "/api", "/v1"}

var ollamaAdapter = &nativeAdapter{
	route:  ollamaRoute,
	encode: encodeOllama,
	decode: decodeOllama,
	list:   listOllama,
}

func ollamaRoot(c *Client) (endpointRoot, error) {
	return c.nativeRoot(ollamaCopied...)
}

// loopbackAuthority reports whether a host:port authority names this machine.
func loopbackAuthority(authority string) bool {
	host := authority
	if h, _, err := net.SplitHostPort(authority); err == nil {
		host = h
	}
	return isLoopbackHost(strings.Trim(host, "[]"))
}

// ollamaHeaders is the optional Bearer: a local server may run keyless, a
// remote one must be given a key explicitly, and plain http never leaves
// the loopback.
func ollamaHeaders(c *Client, root endpointRoot) ([][2]string, error) {
	key := strings.TrimSpace(c.APIKey)
	if key == "" {
		if !loopbackAuthority(root.host) {
			return nil, errMissingCredential
		}
		return nil, nil
	}
	return [][2]string{{"Authorization", "Bearer " + key}}, nil
}

// ollamaRoute builds the /api/chat endpoint. The model travels in the body,
// so a registry name with a slash or a tag is fine as long as it carries no
// controls or pre-escaped path syntax.
func ollamaRoute(c *Client, req ChatRequest) (Route, *identity, error) {
	root, err := ollamaRoot(c)
	if err != nil {
		return Route{}, nil, err
	}
	model, err := validateModelID(req.Model, true)
	if err != nil {
		return Route{}, nil, err
	}
	headers, err := ollamaHeaders(c, root)
	if err != nil {
		return Route{}, nil, err
	}
	auth := ""
	if len(headers) > 0 {
		auth = AuthBearer
	}
	id := &identity{api: APIOllama, root: root, model: model, auth: auth, key: strings.TrimSpace(c.APIKey), profile: c.profile}
	route := Route{
		API:     APIOllama,
		URL:     root.String() + "/api/chat",
		Accept:  "application/x-ndjson",
		Framing: framingNDJSON,
		Headers: headers,
	}
	return route, id, nil
}

// encodeOllama serializes the native chat request. Tools are OpenAI
// function definitions without strict; tool calls carry no ID and no
// thinking is ever replayed, since this wire has nothing to sign.
func encodeOllama(c *Client, id *identity, h *history, req ChatRequest) ([]byte, error) {
	body := map[string]any{
		"model":    id.model,
		"stream":   true,
		"messages": ollamaMessages(h),
	}
	probe := req.probeTokens > 0
	if !probe && len(req.Tools) > 0 {
		tools, err := nativeTools(req.Tools)
		if err != nil {
			return nil, err
		}
		defs := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			fn := map[string]any{"name": t.Name}
			if t.Description != "" {
				fn["description"] = t.Description
			}
			if t.Parameters != nil {
				fn["parameters"] = t.Parameters
			}
			defs = append(defs, map[string]any{"type": "function", "function": fn})
		}
		body["tools"] = defs
	}
	if effort := req.reasoningEffort(); effort != "" && !probe && DetectEffortSpec("ollama", id.model, "").IsConfigurable() {
		if strings.Contains(strings.ToLower(id.model), "gpt-oss") {
			switch effort {
			case "minimal", "low":
				body["think"] = "low"
			case "medium":
				body["think"] = "medium"
			default:
				body["think"] = "high"
			}
		} else {
			body["think"] = true
		}
	}
	opts := map[string]any{}
	if c.opts.NumCtx != nil {
		opts["num_ctx"] = *c.opts.NumCtx
	}
	if probe {
		opts["num_predict"] = max(probeMinTokens, req.probeTokens)
	}
	if len(opts) > 0 {
		body["options"] = opts
	}
	if k := c.opts.KeepAlive; k != "" {
		body["keep_alive"] = ollamaKeepAlive(k)
	}
	return encodeJSON(body)
}

// ollamaKeepAlive sends a bare number as a number and a duration as the
// string it is, which is how the server reads the two forms.
func ollamaKeepAlive(k string) any {
	if n, err := strconv.Atoi(k); err == nil {
		return n
	}
	return k
}

// ollamaMessages projects the turns: one leading system message, tool
// results as separate tool messages that lead their user turn, and one
// user or assistant message per turn with text joined by a blank line and
// images as raw base64 payloads.
func ollamaMessages(h *history) []map[string]any {
	out := make([]map[string]any, 0, len(h.turns)+1)
	if sys := joinTexts(h.system); sys != "" {
		out = append(out, map[string]any{"role": "system", "content": sys})
	}
	for _, t := range h.turns {
		if t.role == "assistant" {
			m := map[string]any{"role": "assistant"}
			if text := turnText(t); text != "" {
				m["content"] = text
			}
			calls := turnCalls(t)
			if len(calls) > 0 {
				tcs := make([]map[string]any, 0, len(calls))
				for _, c := range calls {
					tcs = append(tcs, map[string]any{"function": map[string]any{"name": c.name, "arguments": c.input}})
				}
				m["tool_calls"] = tcs
			}
			out = append(out, m)
			continue
		}
		for _, b := range t.blocks {
			if b.kind == blockResult {
				out = append(out, map[string]any{"role": "tool", "tool_name": b.call.name, "content": b.text})
			}
		}
		m := map[string]any{"role": "user"}
		var images []string
		var texts []string
		for _, b := range t.blocks {
			switch b.kind {
			case blockText, blockContext:
				if b.text != "" {
					texts = append(texts, b.text)
				}
			case blockImage:
				images = append(images, b.image.Data)
			}
		}
		if len(texts) > 0 {
			m["content"] = strings.Join(texts, "\n\n")
		}
		if len(images) > 0 {
			m["images"] = images
		}
		if len(m) > 1 {
			out = append(out, m)
		}
	}
	return out
}

func joinTexts(parts []string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n\n")
}

func turnText(t histTurn) string {
	parts := make([]string, 0, len(t.blocks))
	for _, b := range t.blocks {
		if b.kind == blockText && b.text != "" {
			parts = append(parts, b.text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func turnCalls(t histTurn) []*histCall {
	var calls []*histCall
	for _, b := range t.blocks {
		if b.kind == blockCall {
			calls = append(calls, b.call)
		}
	}
	return calls
}

// ---- decoder ----

type ollamaDecoder struct {
	st         *nativeStream
	text       strings.Builder
	thinking   strings.Builder
	calls      []ToolCall
	used       map[string]bool
	ordinal    int
	prompt     usageCounter
	eval       usageCounter
	done       bool
	doneReason string
}

// line feeds one NDJSON record. Blank lines never reach it; the done record
// must be last and anything after it is a corrupt stream.
func (d *ollamaDecoder) line(raw string, emit func(StreamEvent)) error {
	obj, err := parseJSONObject(raw)
	if err != nil {
		return d.st.corrupt("record is not a JSON object")
	}
	if d.done {
		return d.st.corrupt("record after the done record")
	}
	if e, ok := obj["error"].(string); ok && e != "" {
		return d.st.providerError(http.StatusOK, "", e)
	}
	if m, ok := asObject(obj["message"]); ok {
		if th, ok := m["thinking"].(string); ok && th != "" {
			d.st.emitThinking(emit, th)
			d.thinking.WriteString(th)
		}
		if txt, ok := m["content"].(string); ok && txt != "" {
			d.st.emitText(emit, txt)
			d.text.WriteString(txt)
		}
		if tcs, ok := m["tool_calls"].([]any); ok {
			for _, tc := range tcs {
				if err := d.toolCall(tc); err != nil {
					return err
				}
			}
		}
	}
	d.prompt.from(obj["prompt_eval_count"])
	d.eval.from(obj["eval_count"])
	if done, ok := obj["done"].(bool); ok && done {
		d.done = true
		d.doneReason = strings.TrimSpace(asString(obj["done_reason"]))
	}
	return nil
}

// toolCall reads one complete structured call. An explicit index names the
// ordinal: a repeat with the same name and arguments is the final snapshot
// the server sends after streaming and is ignored, a different one is a
// conflict, and a gap is corrupt. A real ID is kept unless it duplicates
// one already in the history or this reply; otherwise a synthetic ID is
// allocated that is free across both.
func (d *ollamaDecoder) toolCall(raw any) error {
	tc, ok := asObject(raw)
	if !ok {
		return d.st.corrupt("tool_calls entry is not an object")
	}
	fn, ok := asObject(tc["function"])
	if !ok {
		return d.st.corrupt("tool call without a function")
	}
	name := strings.TrimSpace(asString(fn["name"]))
	if !toolNamePattern.MatchString(name) {
		return d.st.corrupt("tool call without a valid name")
	}
	input, err := ollamaArgs(fn["arguments"])
	if err != nil {
		return d.st.corrupt("tool call arguments are not a complete JSON object")
	}
	encoded, err := encodeJSON(input)
	if err != nil {
		return d.st.corrupt("tool call arguments")
	}
	args := string(encoded)
	if idx, hasIdx := toolCallIndex(tc, fn); hasIdx {
		switch {
		case idx < 0 || idx > len(d.calls):
			return d.st.corrupt("tool call index is out of sequence")
		case idx < len(d.calls):
			prev := d.calls[idx]
			if prev.Function.Name != name || !sameJSON(prev.Function.Arguments, args) {
				return d.st.corrupt("tool call index repeated with different content")
			}
			return nil
		}
	}
	d.st.commit()
	if len(d.calls) >= maxToolCalls {
		return d.st.fail(errors.New("upstream reply exceeds the tool call limit"))
	}
	id := strings.TrimSpace(asString(tc["id"]))
	if id != "" {
		if len(id) > maxToolCallIDLen || d.used[id] {
			return d.st.corrupt("tool call ID is too long or already used")
		}
		d.used[id] = true
	} else {
		id = syntheticCallID(APIOllama, d.ordinal, len(d.calls), d.used)
	}
	d.calls = append(d.calls, ToolCall{ID: id, Type: "function", Function: FunctionCall{Name: name, Arguments: args}})
	return nil
}

// toolCallIndex reads an explicit ordinal from the call or its function.
func toolCallIndex(tc, fn map[string]any) (int, bool) {
	for _, m := range []map[string]any{tc, fn} {
		if n, ok := m["index"].(json.Number); ok {
			i, err := strconv.Atoi(n.String())
			if err != nil || i < 0 || i > maxToolCalls {
				return -1, true
			}
			return i, true
		}
	}
	return 0, false
}

// ollamaArgs accepts an arguments object, a missing field on a zero-
// argument call, or a complete JSON object given as a string.
func ollamaArgs(raw any) (map[string]any, error) {
	switch v := raw.(type) {
	case nil:
		return map[string]any{}, nil
	case map[string]any:
		return v, nil
	case string:
		var m map[string]any
		if err := decodeJSONStrict(v, &m); err != nil || m == nil {
			return nil, errStreamMalformed
		}
		return m, nil
	}
	return nil, errStreamMalformed
}

func (d *ollamaDecoder) finish() (*ChatResponse, error) {
	if !d.done {
		return nil, d.st.truncated("NDJSON stream ended without the done record")
	}
	probeLen := d.st.probe > 0 && strings.TrimSpace(d.text.String()) != ""
	switch d.doneReason {
	case "", "stop", "tool_calls":
		if d.doneReason == "tool_calls" && len(d.calls) == 0 {
			return nil, d.st.corrupt("tool_calls done reason without tool calls")
		}
	case "length":
		if !probeLen {
			return nil, d.st.fail(fmt.Errorf("%w: %s reply stopped at the output limit", ErrTruncatedStream, d.st.api))
		}
	default:
		return nil, d.st.fail(fmt.Errorf("%w: %s reply stopped with %s", ErrTruncatedStream, d.st.api, providerCode(d.doneReason)))
	}
	if err := d.st.checkVisible(d.text.String(), d.calls); err != nil {
		return nil, err
	}
	return &ChatResponse{Content: d.text.String(), ReasoningContent: d.thinking.String(), ToolCalls: d.calls, Usage: d.usage()}, nil
}

// usage reports the server's own counters only; nothing is inferred from
// timings, and cached and reasoning counts stay at zero on this wire.
func (d *ollamaDecoder) usage() Usage {
	return normalizeUsage(d.prompt.n, d.eval.n, 0, 0)
}

// decodeOllama reads newline-delimited JSON records: CRLF allowed, blank
// lines skipped, a final unterminated line parsed. SSE framing is refused
// before any byte is read.
func decodeOllama(st *nativeStream, resp *http.Response, emit func(StreamEvent)) (*ChatResponse, error) {
	d := &ollamaDecoder{st: st, used: usedCallIDs(st.msgs), ordinal: assistantOrdinal(st.msgs)}
	r := newNDJSONReader(resp.Body)
	for {
		line, err := r.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, st.fail(err)
		}
		if err := d.line(line, emit); err != nil {
			return nil, err
		}
	}
	return d.finish()
}

// ---- listing ----

// listOllama reads the whole /api/tags document: models[].name, or the
// older models[].model when that is all the server sends.
func listOllama(c *Client, ctx context.Context) ([]ModelInfo, error) {
	root, err := ollamaRoot(c)
	if err != nil {
		return nil, err
	}
	headers, err := ollamaHeaders(c, root)
	if err != nil {
		return nil, err
	}
	endpoint, err := url.Parse(root.String() + "/api/tags")
	if err != nil {
		return nil, err
	}
	doc, _, err := c.fetchListDocument(ctx, endpoint.String(), headers, nil, maxDiscoveryBody)
	if err != nil {
		return nil, err
	}
	raw, ok := doc["models"].([]any)
	if !ok {
		return nil, fmt.Errorf("%w: model listing has no models array", errStreamMalformed)
	}
	var out []ModelInfo
	for _, item := range raw {
		m, ok := asObject(item)
		if !ok {
			return nil, fmt.Errorf("%w: model listing has a non-object entry", errStreamMalformed)
		}
		id := asString(m["name"])
		if id == "" {
			id = asString(m["model"])
		}
		id, safe := safeListID(id)
		if !safe {
			continue
		}
		if c.rejectReflected(id) != nil {
			return nil, errReflectedSecret
		}
		out = append(out, ModelInfo{ID: id})
	}
	return out, nil
}
