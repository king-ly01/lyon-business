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
	"strings"
)

// geminiDefaultVersion is appended to a root without an explicit version.
const geminiDefaultVersion = "v1beta"

var geminiAdapter = &nativeAdapter{
	route:  geminiRoute,
	encode: encodeGemini,
	decode: decodeGemini,
	list:   listGemini,
}

// geminiCopied matches the copied terminal /models, /models/{id} and
// /models/{id}:streamGenerateContent a user pastes from the AI Studio URL.
var geminiCopied = regexp.MustCompile(`^(.*?)/models(?:/([^/:]+))?(?::(?:streamGenerateContent|generateContent))?/?$`)

// errConflictingModel is the fixed text for an endpoint that names another
// model than the selected one.
var errConflictingModel = errors.New("the endpoint path names a different model than the selected one")

func geminiHeaders(key string) [][2]string {
	return [][2]string{{"x-goog-api-key", key}}
}

// geminiRoot normalizes the configured endpoint to the versioned root and
// checks a copied model segment against the selected model.
func geminiRoot(c *Client, model string) (endpointRoot, error) {
	u, err := parseEndpointURL(c.rawBase())
	if err != nil {
		return endpointRoot{}, err
	}
	if err := requireSecureURL(u); err != nil {
		return endpointRoot{}, err
	}
	root := splitRoot(u)
	if m := geminiCopied.FindStringSubmatch(root.path); m != nil {
		if m[2] != "" && m[2] != model {
			return endpointRoot{}, errConflictingModel
		}
		root.path = m[1]
	}
	if !hasVersionSegment(root.path) {
		root.path += "/" + geminiDefaultVersion
	}
	return root, nil
}

// geminiModel strips the one leading models/ Gemini's own URLs carry.
func geminiModel(raw string) (string, error) {
	return validateModelID(strings.TrimPrefix(strings.TrimSpace(raw), "models/"), false)
}

// geminiRoute builds the streamGenerateContent endpoint. The key travels in
// x-goog-api-key and never in the query, which carries only alt=sse.
func geminiRoute(c *Client, req ChatRequest) (Route, *identity, error) {
	model, err := geminiModel(req.Model)
	if err != nil {
		return Route{}, nil, err
	}
	root, err := geminiRoot(c, model)
	if err != nil {
		return Route{}, nil, err
	}
	key, err := c.requireKey()
	if err != nil {
		return Route{}, nil, err
	}
	id := &identity{api: APIGemini, root: root, model: model, auth: AuthAPIKey, key: key, profile: c.profile}
	u := &url.URL{Scheme: root.scheme, Host: root.host}
	setSegmentPath(u, root.path+"/models/", model, ":streamGenerateContent")
	u.RawQuery = url.Values{"alt": {"sse"}}.Encode()
	route := Route{
		API:       APIGemini,
		URL:       u.String(),
		Accept:    "text/event-stream",
		Framing:   framingSSE,
		AllowJSON: true,
		Headers:   geminiHeaders(key),
	}
	return route, id, nil
}

// geminiEffort is the thinkingConfig for the model family: Gemini 3 takes a
// level, earlier models a token budget.
func geminiThinking(model, effort string) map[string]any {
	if effort == "" {
		return nil
	}
	cfg := map[string]any{"includeThoughts": true}
	if strings.HasPrefix(strings.ToLower(model), "gemini-3") {
		if effort == "high" || effort == "max" {
			cfg["thinkingLevel"] = "HIGH"
		} else {
			cfg["thinkingLevel"] = "LOW"
		}
		return cfg
	}
	cfg["thinkingBudget"] = thinkingBudget(effort)
	return cfg
}

// encodeGemini serializes GenerateContent: the leading system as
// systemInstruction, strictly alternating contents, function declarations
// with a sanitized schema, and a generationConfig that carries the output
// limit and, when asked, the thinking settings. No model and no stream
// flag ride in the body. A probe sends no thinking and no tools.
func encodeGemini(c *Client, id *identity, h *history, req ChatRequest) ([]byte, error) {
	body := map[string]any{
		"contents": geminiContents(h, id.model),
	}
	if len(h.system) > 0 {
		parts := make([]map[string]any, 0, len(h.system))
		for _, s := range h.system {
			if s != "" {
				parts = append(parts, map[string]any{"text": s})
			}
		}
		if len(parts) > 0 {
			body["systemInstruction"] = map[string]any{"parts": parts}
		}
	}
	gen := map[string]any{"candidateCount": 1}
	if req.probeTokens > 0 {
		gen["maxOutputTokens"] = max(probeMinTokens, req.probeTokens)
	} else if c.opts.MaxTokens != nil {
		gen["maxOutputTokens"] = *c.opts.MaxTokens
	}
	if cfg := geminiThinking(id.model, req.reasoningEffort()); cfg != nil && req.probeTokens == 0 {
		gen["thinkingConfig"] = cfg
	}
	body["generationConfig"] = gen
	if req.probeTokens == 0 && len(req.Tools) > 0 {
		tools, err := nativeTools(req.Tools)
		if err != nil {
			return nil, err
		}
		decls := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			decl := map[string]any{"name": t.Name}
			if t.Description != "" {
				decl["description"] = t.Description
			}
			params, err := geminiParameters(t.Parameters)
			if err != nil {
				return nil, err
			}
			if params != nil {
				decl["parameters"] = params
			}
			decls = append(decls, decl)
		}
		body["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}
	return encodeJSON(body)
}

// geminiContents projects the turns. Gemini 3 signs its tool calls and
// refuses foreign function calls without a signature, so a tool exchange
// this provider did not sign collapses to inert user text; everything else
// replays thought signatures in provider order when the envelope matches.
func geminiContents(h *history, model string) []map[string]any {
	collapse := strings.HasPrefix(strings.ToLower(model), "gemini-3")
	out := make([]map[string]any, 0, len(h.turns))
	add := func(role string, parts []map[string]any) {
		if len(parts) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1]["role"] == role {
			out[n-1]["parts"] = append(out[n-1]["parts"].([]map[string]any), parts...)
			return
		}
		out = append(out, map[string]any{"role": role, "parts": parts})
	}
	for i, t := range h.turns {
		if t.role == "assistant" {
			if collapse && t.replay == nil && turnHasCalls(t) {
				exchange := priorExchange(t)
				// The results of this exchange leave the following user turn.
				if i+1 < len(h.turns) && h.turns[i+1].role == "user" {
					h.turns[i+1].blocks = dropResults(h.turns[i+1].blocks, t)
				}
				add("user", []map[string]any{{"text": exchange}})
				continue
			}
			add("model", geminiModelParts(t))
			continue
		}
		add("user", geminiUserParts(t))
	}
	return out
}

func turnHasCalls(t histTurn) bool {
	for _, b := range t.blocks {
		if b.kind == blockCall {
			return true
		}
	}
	return false
}

// priorExchange renders a completed foreign tool exchange as text.
func priorExchange(t histTurn) string {
	type entry struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Output    string          `json:"output"`
		Failed    bool            `json:"failed"`
	}
	var entries []entry
	for _, b := range t.blocks {
		if b.kind == blockCall {
			e := entry{Name: b.call.name, Arguments: json.RawMessage(b.call.args)}
			if b.call.result != nil {
				e.Output, e.Failed = b.call.result.output, b.call.result.failed
			}
			entries = append(entries, e)
		}
	}
	raw, err := encodeJSON(entries)
	if err != nil {
		return priorToolExchange + "[]"
	}
	return priorToolExchange + string(raw)
}

func dropResults(blocks []histBlock, t histTurn) []histBlock {
	ids := map[string]bool{}
	for _, b := range t.blocks {
		if b.kind == blockCall {
			ids[b.call.id] = true
		}
	}
	kept := blocks[:0:0]
	for _, b := range blocks {
		if b.kind == blockResult && ids[b.call.id] {
			continue
		}
		kept = append(kept, b)
	}
	return kept
}

func geminiUserParts(t histTurn) []map[string]any {
	parts := make([]map[string]any, 0, len(t.blocks))
	for _, b := range t.blocks {
		switch b.kind {
		case blockResult:
			fr := map[string]any{"name": b.call.name}
			if b.failed {
				fr["response"] = map[string]any{"error": b.text}
			} else {
				fr["response"] = map[string]any{"output": b.text}
			}
			if b.call.upstreamID != "" && !b.call.synthetic {
				fr["id"] = b.call.upstreamID
			}
			parts = append(parts, map[string]any{"functionResponse": fr})
		case blockText:
			if b.text != "" {
				parts = append(parts, map[string]any{"text": b.text})
			}
		case blockContext:
			parts = append(parts, map[string]any{"text": b.text})
		case blockImage:
			parts = append(parts, map[string]any{"inlineData": map[string]any{"mimeType": b.image.MIME, "data": b.image.Data}})
		}
	}
	return parts
}

func geminiModelParts(t histTurn) []map[string]any {
	calls := make([]*histCall, 0, len(t.blocks))
	for _, b := range t.blocks {
		if b.kind == blockCall {
			calls = append(calls, b.call)
		}
	}
	if t.replay != nil {
		parts := make([]map[string]any, 0, len(t.replay.Parts))
		callIdx := 0
		for _, p := range t.replay.Parts {
			switch p.Kind {
			case "thought":
				part := map[string]any{"thought": true, "text": p.Text}
				geminiSign(part, p)
				parts = append(parts, part)
			case "text":
				part := map[string]any{"text": p.Text}
				geminiSign(part, p)
				parts = append(parts, part)
			case "call":
				if callIdx < len(calls) {
					c := calls[callIdx]
					fc := map[string]any{"name": c.name, "args": c.input}
					if c.upstreamID != "" && !c.synthetic {
						fc["id"] = c.upstreamID
					}
					part := map[string]any{"functionCall": fc}
					geminiSign(part, p)
					parts = append(parts, part)
				}
				callIdx++
			}
		}
		return parts
	}
	parts := make([]map[string]any, 0, len(t.blocks))
	for _, b := range t.blocks {
		switch b.kind {
		case blockText:
			if b.text != "" {
				parts = append(parts, map[string]any{"text": b.text})
			}
		case blockCall:
			parts = append(parts, map[string]any{"functionCall": map[string]any{"name": b.call.name, "args": b.call.input}})
		}
	}
	return parts
}

func geminiSign(part map[string]any, p NativePart) {
	if p.ThoughtSignature != "" {
		part["thoughtSignature"] = p.ThoughtSignature
	}
}

// ---- schema ----

const maxSchemaDepth = 32

// geminiParameters sanitizes a tool's parameters for the Gemini Schema
// subset, or returns nil for a zero-argument tool. A schema Gemini cannot
// take (a cyclic or remote ref, allOf, not, an ambiguous oneOf, a non-object
// root) fails the request as an invalid tool instead of silently dropping
// the parameters: a tool sent without its schema would be called blind.
func geminiParameters(params map[string]any) (map[string]any, error) {
	if params == nil {
		return nil, nil
	}
	defs := map[string]any{}
	if d, ok := params["definitions"].(map[string]any); ok {
		for k, v := range d {
			defs["#/definitions/"+k] = v
		}
	}
	if d, ok := params["$defs"].(map[string]any); ok {
		for k, v := range d {
			defs["#/$defs/"+k] = v
		}
	}
	out, err := geminiSchemaNode(params, defs, 0, nil)
	if err != nil {
		return nil, err
	}
	if t, _ := out["type"].(string); t != "OBJECT" {
		return nil, fmt.Errorf("%w: tool parameters must be an object schema", ErrInvalidTool)
	}
	if _, has := out["properties"]; !has {
		return nil, fmt.Errorf("%w: tool parameters declare no properties", ErrInvalidTool)
	}
	return out, nil
}

// geminiSchemaNode copies one schema node keeping only what Gemini
// accepts: description, enum, nullable, properties, required, items and
// anyOf. Local refs are expanded with a cycle guard; remote refs, allOf,
// not and ambiguous oneOf are rejected. A type-less node with properties
// or items infers OBJECT or ARRAY; a nullable pair in a type union becomes
// nullable; other simple unions become anyOf.
func geminiSchemaNode(node map[string]any, defs map[string]any, depth int, stack []string) (map[string]any, error) {
	invalid := fmt.Errorf("%w: unsupported JSON schema", ErrInvalidTool)
	if depth > maxSchemaDepth {
		return nil, invalid
	}
	if ref, ok := node["$ref"].(string); ok {
		// A JSON Pointer escapes ~ as ~0 and / as ~1 inside a segment;
		// the definitions are keyed by their raw names.
		ref = unescapeJSONPointer(ref)
		target, ok := defs[ref]
		if !ok {
			return nil, invalid
		}
		for _, s := range stack {
			if s == ref {
				return nil, invalid
			}
		}
		// The definition must itself be a schema object; anything else
		// (a bare type string, a list) is not a shape Gemini can take.
		tm, ok := target.(map[string]any)
		if !ok {
			return nil, invalid
		}
		merged := map[string]any{}
		for k, v := range tm {
			merged[k] = v
		}
		for k, v := range node {
			if k != "$ref" {
				merged[k] = v
			}
		}
		return geminiSchemaNode(merged, defs, depth+1, append(stack, ref))
	}
	if _, ok := node["allOf"]; ok {
		return nil, invalid
	}
	if _, ok := node["not"]; ok {
		return nil, invalid
	}
	if oneOf, ok := node["oneOf"].([]any); ok {
		var alts []map[string]any
		hasNull := false
		for _, a := range oneOf {
			am, ok := a.(map[string]any)
			if !ok {
				return nil, invalid
			}
			if t, _ := am["type"].(string); strings.EqualFold(t, "null") && len(am) == 1 {
				hasNull = true
				continue
			}
			alts = append(alts, am)
		}
		if len(alts) != 1 {
			return nil, invalid
		}
		merged := map[string]any{}
		for k, v := range alts[0] {
			merged[k] = v
		}
		if hasNull {
			merged["nullable"] = true
		}
		return geminiSchemaNode(merged, defs, depth+1, stack)
	}
	out := map[string]any{}
	if d, ok := node["description"].(string); ok && d != "" {
		out["description"] = d
	}
	var typ string
	nullable := false
	switch t := node["type"].(type) {
	case string:
		typ = strings.ToUpper(t)
	case []any:
		var types []string
		for _, v := range t {
			s, ok := v.(string)
			if !ok {
				return nil, invalid
			}
			if s = strings.ToUpper(s); s == "NULL" {
				nullable = true
				continue
			}
			types = append(types, s)
		}
		switch len(types) {
		case 1:
			typ = types[0]
		case 0:
		default:
			alts := make([]map[string]any, 0, len(types))
			for _, s := range types {
				alts = append(alts, map[string]any{"type": s})
			}
			out["anyOf"] = alts
		}
	}
	if n, ok := node["nullable"].(bool); ok && n {
		nullable = true
	}
	if typ != "" {
		switch typ {
		case "OBJECT", "ARRAY", "STRING", "INTEGER", "NUMBER", "BOOLEAN":
			out["type"] = typ
		default:
			return nil, invalid
		}
	}
	if nullable {
		out["nullable"] = true
	}
	if e, ok := node["enum"].([]any); ok && len(e) > 0 {
		vals := make([]any, 0, len(e))
		for _, v := range e {
			s, ok := v.(string)
			if !ok {
				return nil, invalid
			}
			vals = append(vals, s)
		}
		if typ == "" {
			out["type"] = "STRING"
		}
		out["enum"] = vals
	}
	if props, ok := node["properties"].(map[string]any); ok {
		outProps := map[string]any{}
		for name, p := range props {
			pm, ok := p.(map[string]any)
			if !ok {
				return nil, invalid
			}
			sp, err := geminiSchemaNode(pm, defs, depth+1, stack)
			if err != nil {
				return nil, err
			}
			outProps[name] = sp
		}
		out["properties"] = outProps
		if typ == "" {
			out["type"] = "OBJECT"
		}
		if req, ok := node["required"].([]any); ok {
			seen := map[string]bool{}
			kept := make([]any, 0, len(req))
			for _, r := range req {
				s, ok := r.(string)
				if !ok {
					return nil, invalid
				}
				if !seen[s] && props[s] != nil {
					seen[s] = true
					kept = append(kept, s)
				}
			}
			if len(kept) > 0 {
				out["required"] = kept
			}
		}
	}
	if items := node["items"]; items != nil {
		im, ok := items.(map[string]any)
		if !ok {
			return nil, invalid
		}
		si, err := geminiSchemaNode(im, defs, depth+1, stack)
		if err != nil {
			return nil, err
		}
		out["items"] = si
		if typ == "" {
			out["type"] = "ARRAY"
		}
	}
	if anyOf, ok := node["anyOf"].([]any); ok && len(anyOf) > 0 && out["anyOf"] == nil {
		alts := make([]map[string]any, 0, len(anyOf))
		for _, a := range anyOf {
			am, ok := a.(map[string]any)
			if !ok {
				return nil, invalid
			}
			sa, err := geminiSchemaNode(am, defs, depth+1, stack)
			if err != nil {
				return nil, err
			}
			alts = append(alts, sa)
		}
		out["anyOf"] = alts
	}
	return out, nil
}

// unescapeJSONPointer decodes the two escapes a JSON Pointer segment may
// carry, in the order the specification requires (~0 last so ~01 stays ~0
// followed by 1).
func unescapeJSONPointer(ptr string) string {
	ptr = strings.ReplaceAll(ptr, "~1", "/")
	return strings.ReplaceAll(ptr, "~0", "~")
}

// ---- decoder ----

type geminiUsage struct {
	prompt, cached, candidates, thoughts, total usageCounter
}

func (u *geminiUsage) readFrom(raw any) {
	m, _ := asObject(raw)
	if m == nil {
		return
	}
	u.prompt.from(m["promptTokenCount"])
	u.cached.from(m["cachedContentTokenCount"])
	u.candidates.from(m["candidatesTokenCount"])
	u.thoughts.from(m["thoughtsTokenCount"])
	u.total.from(m["totalTokenCount"])
}

func (u *geminiUsage) usage() Usage {
	out := Usage{
		PromptTokens:     u.prompt.n,
		CachedTokens:     u.cached.n,
		CompletionTokens: u.candidates.n + u.thoughts.n,
		ReasoningTokens:  u.thoughts.n,
	}
	out.TotalTokens = out.PromptTokens + out.CompletionTokens
	if u.total.set && u.total.n > 0 {
		out.TotalTokens = u.total.n
	}
	return out
}

type geminiDecoder struct {
	st            *nativeStream
	usage         geminiUsage
	text          strings.Builder
	thinking      strings.Builder
	calls         []ToolCall
	parts         []NativePart
	upstreamCalls bool
	signed        bool
	finished      bool
	used          map[string]bool
	ordinal       int
}

// chunk feeds one GenerateContentResponse, streamed or whole.
func (d *geminiDecoder) chunk(obj map[string]any, emit func(StreamEvent)) error {
	if e, ok := asObject(obj["error"]); ok {
		code := asString(e["status"])
		status := http.StatusOK
		if n, ok := e["code"].(json.Number); ok {
			if s, err := parseInt(n); err == nil && s >= 400 && s < 600 {
				status = s
			}
		}
		return d.st.providerError(status, code, asString(e["message"]))
	}
	if fb, ok := asObject(obj["promptFeedback"]); ok {
		if reason := asString(fb["blockReason"]); reason != "" {
			return d.st.fail(&APIError{StatusCode: http.StatusOK, Code: providerCode(reason), Message: "the prompt was blocked by the provider safety filters"})
		}
	}
	if um := obj["usageMetadata"]; um != nil {
		d.usage.readFrom(um)
	}
	cands, _ := obj["candidates"].([]any)
	for _, raw := range cands {
		cand, ok := asObject(raw)
		if !ok {
			return d.st.corrupt("candidate")
		}
		if idx, ok := cand["index"].(json.Number); ok && idx.String() != "0" {
			continue
		}
		if content, ok := asObject(cand["content"]); ok {
			parts, _ := content["parts"].([]any)
			for _, p := range parts {
				if d.finished {
					return d.st.corrupt("candidate output after the finish reason")
				}
				if err := d.part(p, emit); err != nil {
					return err
				}
			}
		}
		if r := asString(cand["finishReason"]); r != "" && !d.finished {
			d.finished = true
			if r != "STOP" && !(d.st.probe > 0 && r == "MAX_TOKENS" && strings.TrimSpace(d.text.String()) != "") {
				return d.st.fail(&APIError{StatusCode: http.StatusOK, Code: providerCode(r), Message: "the candidate finished with " + providerCode(r)})
			}
		}
	}
	return nil
}

func parseInt(n json.Number) (int, error) {
	i, err := n.Int64()
	return int(i), err
}

// part processes one content part in provider order: a thought is progress,
// text is the answer, a functionCall is one complete structured call.
func (d *geminiDecoder) part(raw any, emit func(StreamEvent)) error {
	p, ok := asObject(raw)
	if !ok {
		return d.st.corrupt("content part")
	}
	sig := asString(p["thoughtSignature"])
	thought, _ := p["thought"].(bool)
	if fc, ok := asObject(p["functionCall"]); ok {
		name := strings.TrimSpace(asString(fc["name"]))
		if name == "" || len(name) > 64 || !toolNamePattern.MatchString(name) {
			return d.st.corrupt("functionCall without a valid name")
		}
		input, err := geminiArgs(fc["args"])
		if err != nil {
			return d.st.corrupt("functionCall args are not a complete JSON object")
		}
		args, err := encodeJSON(input)
		if err != nil {
			return d.st.corrupt("functionCall args")
		}
		d.st.commit()
		var upstream *string
		if id := strings.TrimSpace(asString(fc["id"])); id != "" {
			if len(id) > maxToolCallIDLen {
				return d.st.corrupt("functionCall id too long")
			}
			upstream = &id
		}
		id := ""
		if upstream != nil {
			id = *upstream
			d.upstreamCalls = true
		} else {
			id = syntheticCallID(APIGemini, d.ordinal, len(d.calls), d.used)
		}
		d.calls = append(d.calls, ToolCall{ID: id, Type: "function", Function: FunctionCall{Name: name, Arguments: string(args)}})
		d.parts = append(d.parts, NativePart{Kind: "call", ID: id, UpstreamID: upstream, Name: name, Arguments: args, ThoughtSignature: sig, Synthetic: upstream == nil})
	} else if text, ok := p["text"].(string); ok {
		if thought {
			d.st.emitThinking(emit, text)
			d.thinking.WriteString(text)
			d.parts = append(d.parts, NativePart{Kind: "thought", Text: text, ThoughtSignature: sig})
		} else {
			d.st.emitText(emit, text)
			d.text.WriteString(text)
			d.parts = append(d.parts, NativePart{Kind: "text", Text: text, ThoughtSignature: sig})
		}
	} else if sig != "" {
		// A signature on a part that carries nothing else is still a part
		// of the signed transcript.
		d.parts = append(d.parts, NativePart{Kind: "thought", ThoughtSignature: sig})
	}
	if sig != "" {
		d.signed = true
	}
	return nil
}

// geminiArgs accepts an args object, a missing args on a zero-argument
// call, or a complete JSON object given as a string; nothing partial.
func geminiArgs(raw any) (map[string]any, error) {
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

func (d *geminiDecoder) finish() (*ChatResponse, error) {
	if !d.finished {
		return nil, d.st.truncated("the STOP finish reason")
	}
	if err := d.st.checkVisible(d.text.String(), d.calls); err != nil {
		return nil, err
	}
	// A signed reply always seals. An unsigned one seals when a call
	// carried a provider id, so the next turn replays that id instead of
	// a synthetic one; an unsigned text-only reply has nothing to keep.
	if d.signed || d.upstreamCalls {
		if err := d.st.seal(d.parts); err != nil {
			return nil, err
		}
	}
	return &ChatResponse{Content: d.text.String(), ReasoningContent: d.thinking.String(), ToolCalls: d.calls, Usage: d.usage.usage()}, nil
}

// decodeGemini reads a streamGenerateContent answer: SSE JSON chunks, or one
// whole JSON response when the provider does not stream.
func decodeGemini(st *nativeStream, resp *http.Response, emit func(StreamEvent)) (*ChatResponse, error) {
	d := &geminiDecoder{st: st, used: usedCallIDs(st.msgs), ordinal: assistantOrdinal(st.msgs)}
	if mediaType(resp) == "application/json" {
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, st.fail(err)
		}
		obj, err := parseJSONObject(string(raw))
		if err != nil {
			return nil, st.fail(err)
		}
		if err := d.chunk(obj, emit); err != nil {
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
		obj, err := parseJSONObject(ev.Data)
		if err != nil {
			return nil, st.fail(err)
		}
		if err := d.chunk(obj, emit); err != nil {
			return nil, err
		}
	}
	return d.finish()
}

// ---- listing ----

// listGemini pages through <root>/models with the key header, keeping the
// models that can generate content and stripping one leading models/.
func listGemini(c *Client, ctx context.Context) ([]ModelInfo, error) {
	root, err := geminiRoot(c, "")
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
	return c.listPaged(ctx, endpoint, geminiHeaders(key), "pageToken", nil, func(page map[string]any) ([]ModelInfo, string, bool, error) {
		raw, ok := page["models"].([]any)
		if !ok {
			return nil, "", false, fmt.Errorf("%w: model listing has no models array", errStreamMalformed)
		}
		ids := make([]ModelInfo, 0, len(raw))
		for _, item := range raw {
			m, ok := asObject(item)
			if !ok {
				return nil, "", false, fmt.Errorf("%w: model listing has a non-object entry", errStreamMalformed)
			}
			if methods, ok := m["supportedGenerationMethods"].([]any); ok {
				capable := false
				for _, method := range methods {
					if s := asString(method); s == "generateContent" || s == "streamGenerateContent" {
						capable = true
					}
				}
				if !capable {
					continue
				}
			}
			ids = append(ids, ModelInfo{ID: strings.TrimPrefix(asString(m["name"]), "models/")})
		}
		return ids, asString(page["nextPageToken"]), asString(page["nextPageToken"]) != "", nil
	})
}
