package model

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
)

// bedrockEventStream is the media type the Converse Stream answers with.
const bedrockEventStream = "application/vnd.amazon.eventstream"

var bedrockAdapter = &nativeAdapter{
	route:  bedrockRoute,
	encode: encodeBedrock,
	decode: decodeBedrock,
	list:   listBedrock,
}

// ---- endpoint, region and credential ----

// bedrockRegionalPattern matches the official runtime host of one region:
// bedrock-runtime.<region>.amazonaws.com, or the .com.cn partition.
var bedrockRegionalPattern = regexp.MustCompile(`^bedrock-runtime\.([a-z]{2}(?:-[a-z0-9]+)+-[0-9])\.amazonaws\.com(\.cn)?$`)

// bedrockRegionalHost reports the region an official runtime host names.
func bedrockRegionalHost(host string) (region string, ok bool) {
	m := bedrockRegionalPattern.FindStringSubmatch(strings.ToLower(strings.TrimSpace(host)))
	if m == nil {
		return "", false
	}
	return m[1], true
}

// awsPartitionHost is the regional host of a service in its partition: the
// cn- regions live under amazonaws.com.cn, every other under amazonaws.com.
func awsPartitionHost(service, region string) string {
	suffix := ".amazonaws.com"
	if strings.HasPrefix(region, "cn-") {
		suffix = ".amazonaws.com.cn"
	}
	return service + "." + region + suffix
}

// BedrockRuntimeRoot is the official runtime root of a region: what a
// profile that selects bedrock without an endpoint of its own uses.
func BedrockRuntimeRoot(region string) string {
	return "https://" + awsPartitionHost("bedrock-runtime", strings.ToLower(strings.TrimSpace(region)))
}

// bedrockCopiedPath is a copied Converse Stream route on a configured root.
var bedrockCopiedPath = regexp.MustCompile(`^(.*)/model/[^/]+/converse-stream$`)

// bedrockRoot is the runtime root with the copied /model/{id}/converse-stream
// or /converse-stream suffix stripped, however many times it was pasted.
func bedrockRoot(c *Client) (endpointRoot, error) {
	root, err := c.nativeRoot()
	if err != nil {
		return endpointRoot{}, err
	}
	for {
		before := root.path
		if m := bedrockCopiedPath.FindStringSubmatch(root.path); m != nil {
			root.path = m[1]
		}
		root.path = stripSuffixes(root.path, "/converse-stream")
		if root.path == before {
			break
		}
	}
	return root, nil
}

// bedrockRegion resolves the region one request belongs to: the profile's
// region, then LYONEX_AWS_REGION / AWS_REGION / AWS_DEFAULT_REGION, then
// the exact regional host of the endpoint. A configured region that
// disagrees with a regional host is refused rather than signed across. A
// custom host without any region resolves to none, and reports regional as
// false so the caller decides what that means for its auth mode.
func (c *Client) bedrockRegion(host string) (region string, regional bool, err error) {
	hostRegion, regional := bedrockRegionalHost(host)
	region = strings.TrimSpace(c.opts.AWSRegion)
	if region == "" {
		region = awsRegionFromEnv(os.Getenv)
	}
	if region == "" {
		return hostRegion, regional, nil
	}
	if !ValidAWSRegion(region) {
		return "", regional, optionError("region", "an AWS region such as us-east-1")
	}
	region = strings.ToLower(region)
	if regional && hostRegion != region {
		return "", regional, fmt.Errorf("%w: the endpoint is the %s runtime but the configured region is %s", ErrInvalidOptions, hostRegion, region)
	}
	return region, regional, nil
}

// bedrockCredential is the auth one request travels with: a bearer token,
// or the SigV4 key pair the signer resolves again at the moment of each
// send.
type bedrockCredential struct {
	mode string // AuthBearer or AuthSigV4
	// token is the bearer token; empty for sigv4. access is the access key
	// ID the pair signed with when the route was built, which binds the
	// replay to the credential without keeping the secret.
	token, access string
}

// scope is the replay binding of the credential: the token, or the access ID.
func (k bedrockCredential) scope() string {
	if k.token != "" {
		return k.token
	}
	return k.access
}

var (
	errBedrockBearer = errors.New("bedrock bearer auth requires a resolved API key or AWS_BEARER_TOKEN_BEDROCK")
	errBedrockCustom = errors.New("a custom Bedrock endpoint requires a bound API key (bearer) or an explicit sigv4 region")
)

// bedrockCredential picks the auth of one request on a root whose region
// resolved to region (empty on a custom host). An explicit bearer
// api-key mode needs the resolved key or the dedicated AWS bearer; an
// explicit sigv4 ignores the ambient bearer, refuses a bound key and
// needs a region to sign for. An absent mode prefers the resolved key,
// then the AWS bearer, then the SigV4 pair. Ambient credentials — the
// AWS bearer and the SigV4 pair from the environment — travel only to the
// official regional runtime: a custom endpoint must bind a key (bearer)
// or an explicit saved sigv4 region explicitly, so an ambient secret is
// never sent to a host that merely pretends to be Bedrock. Nothing
// downgrades on failure.
func (c *Client) bedrockCredential(regional bool, region string) (bedrockCredential, error) {
	key := strings.TrimSpace(c.APIKey)
	bearer := strings.TrimSpace(os.Getenv(awsBearerTokenEnv))
	ambient := regional
	switch mode := strings.TrimSpace(c.opts.AuthMode); mode {
	case AuthAPIKey, AuthBearer:
		if key != "" {
			return bedrockCredential{mode: AuthBearer, token: key}, nil
		}
		if bearer != "" && ambient {
			return bedrockCredential{mode: AuthBearer, token: bearer}, nil
		}
		return bedrockCredential{}, errBedrockBearer
	case AuthSigV4:
		if key != "" {
			return bedrockCredential{}, fmt.Errorf("%w: auth sigv4 signs with the AWS key pair and cannot carry a bound API key", ErrInvalidOptions)
		}
		if region == "" {
			return bedrockCredential{}, fmt.Errorf("%w: auth sigv4 on a custom endpoint requires an explicit region", ErrInvalidOptions)
		}
		return bedrockCredential{mode: AuthSigV4, access: c.awsCredentials().AccessKey}, nil
	}
	if key != "" {
		return bedrockCredential{mode: AuthBearer, token: key}, nil
	}
	if bearer != "" && ambient {
		return bedrockCredential{mode: AuthBearer, token: bearer}, nil
	}
	if !regional {
		return bedrockCredential{}, errBedrockCustom
	}
	return bedrockCredential{mode: AuthSigV4, access: c.awsCredentials().AccessKey}, nil
}

// bedrockSigner resolves the pair and signs at the moment of each send, so
// every attempt, retries included, carries a fresh date and never a cached
// header.
func bedrockSigner(c *Client, region string) func(*http.Request, []byte) error {
	return func(req *http.Request, body []byte) error {
		_, err := signSigV4(req, body, region, c.awsCredentials(), c.now())
		return err
	}
}

// bedrockRoute builds the Converse Stream endpoint: the runtime root, the
// escaped model ID (an ARN keeps its slashes, encoded), and either a Bearer
// header or a per-attempt SigV4 signer. No query, no model in the body.
func bedrockRoute(c *Client, req ChatRequest) (Route, *identity, error) {
	root, err := bedrockRoot(c)
	if err != nil {
		return Route{}, nil, err
	}
	region, regional, err := c.bedrockRegion(root.host)
	if err != nil {
		return Route{}, nil, err
	}
	cred, err := c.bedrockCredential(regional, region)
	if err != nil {
		return Route{}, nil, err
	}
	model, err := validateModelID(req.Model, true)
	if err != nil {
		return Route{}, nil, err
	}
	id := &identity{api: APIBedrock, root: root, model: model, region: region, auth: cred.mode, key: cred.scope(), profile: c.profile}
	route := Route{
		API:     APIBedrock,
		URL:     root.String() + "/model/" + escapeSegment(model) + "/converse-stream",
		Accept:  bedrockEventStream,
		Framing: framingEventStream,
	}
	if cred.mode == AuthSigV4 {
		route.Sign = bedrockSigner(c, region)
	} else {
		route.Headers = [][2]string{{"Authorization", "Bearer " + cred.token}}
	}
	return route, id, nil
}

// ---- encoder ----

// bedrockIsClaude reports whether the model is an Anthropic Claude on
// Bedrock: the one family that takes Anthropic-style thinking fields. Other
// models never receive that tuning, though their reasoning is still decoded.
func bedrockIsClaude(model string) bool {
	return strings.Contains(strings.ToLower(model), "anthropic.claude-")
}

// encodeBedrock serializes the Converse Stream request: the leading system
// as text blocks, the turns as content blocks, tool definitions as
// toolSpec, the output limit under the Anthropic policy, and thinking only
// for Claude when an effort was asked for. A probe sends no thinking, no
// cache point and no tools.
func encodeBedrock(c *Client, id *identity, h *history, req ChatRequest) ([]byte, error) {
	budget := 0
	if effort := req.reasoningEffort(); effort != "" && bedrockIsClaude(id.model) && req.probeTokens == 0 {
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
		"messages":        bedrockMessages(h, bedrockIsClaude(id.model)),
		"inferenceConfig": map[string]any{"maxTokens": maxTokens},
	}
	// One cache breakpoint, at the system/user boundary: the last system
	// block when there is system text, else the last tool spec in
	// toolConfig (a sibling of toolSpec, never inside it), else the first
	// user text block. A probe never marks.
	cache := c.opts.PromptCache && req.probeTokens == 0
	if len(h.system) > 0 {
		sys := make([]map[string]any, 0, len(h.system)+1)
		for _, s := range h.system {
			if s != "" {
				sys = append(sys, map[string]any{"text": s})
			}
		}
		if len(sys) > 0 {
			if cache {
				sys = append(sys, map[string]any{"cachePoint": map[string]any{"type": "default"}})
				cache = false
			}
			body["system"] = sys
		}
	}
	if req.probeTokens == 0 && len(req.Tools) > 0 {
		tools, err := nativeTools(req.Tools)
		if err != nil {
			return nil, err
		}
		defs := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			spec := map[string]any{"name": t.Name, "inputSchema": map[string]any{"json": anthropicSchema(t.Parameters)}}
			if t.Description != "" {
				spec["description"] = t.Description
			}
			entry := map[string]any{"toolSpec": spec}
			defs = append(defs, entry)
		}
		if cache && len(h.system) == 0 {
			// Only when no system text took the breakpoint: the marker is a
			// sibling key of toolSpec on the last tool entry, which is the
			// shape Converse accepts.
			defs[len(defs)-1]["cachePoint"] = map[string]any{"type": "default"}
			cache = false
		}
		body["toolConfig"] = map[string]any{"tools": defs}
	}
	if cache {
		bedrockCacheFirstUser(body)
	}
	if budget > 0 {
		body["additionalModelRequestFields"] = map[string]any{
			"thinking": map[string]any{"type": "enabled", "budget_tokens": budget},
		}
	}
	return encodeJSON(body)
}

// bedrockCacheFirstUser places the cache breakpoint after the first user
// text block when no system text took it; a first user turn without text
// means no marker.
func bedrockCacheFirstUser(body map[string]any) {
	msgs, _ := body["messages"].([]map[string]any)
	for _, m := range msgs {
		if m["role"] != "user" {
			continue
		}
		blocks, _ := m["content"].([]map[string]any)
		for i, blk := range blocks {
			if _, isText := blk["text"]; !isText {
				continue
			}
			rest := append([]map[string]any{{"cachePoint": map[string]any{"type": "default"}}}, blocks[i+1:]...)
			m["content"] = append(blocks[:i+1:i+1], rest...)
			return
		}
		return
	}
}

// bedrockMessages projects the turns: results lead their user turn as
// toolResult blocks, context updates and user text follow as text blocks,
// images ride as bytes, and an assistant turn replays its signed reasoning
// in provider order when the envelope matches, else its visible text and
// calls.
func bedrockMessages(h *history, claude bool) []map[string]any {
	msgs := make([]map[string]any, 0, len(h.turns))
	for _, t := range h.turns {
		var content []map[string]any
		if t.role == "assistant" {
			content = bedrockAssistant(t)
		} else {
			for _, b := range t.blocks {
				switch b.kind {
				case blockResult:
					text := b.text
					result := map[string]any{"toolUseId": b.call.id}
					if claude {
						result["status"] = "success"
						if b.failed {
							result["status"] = "error"
						}
					} else if b.failed && !strings.HasPrefix(text, "Error: ") {
						// Other families have no status field; the failure
						// is said once, in the text itself.
						text = "Error: " + text
					}
					if strings.TrimSpace(text) == "" {
						// Converse rejects an empty toolResult text block; a
						// blank result is stated as empty output.
						text = "(no output)"
					}
					result["content"] = []map[string]any{{"text": text}}
					content = append(content, map[string]any{"toolResult": result})
				case blockText:
					if b.text != "" {
						content = append(content, map[string]any{"text": b.text})
					}
				case blockContext:
					content = append(content, map[string]any{"text": b.text})
				case blockImage:
					content = append(content, map[string]any{"image": map[string]any{
						"format": strings.TrimPrefix(b.image.MIME, "image/"),
						"source": map[string]any{"bytes": b.image.Data},
					}})
				}
			}
		}
		if len(content) > 0 {
			msgs = append(msgs, map[string]any{"role": t.role, "content": content})
		}
	}
	return msgs
}

func bedrockAssistant(t histTurn) []map[string]any {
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
			case "text":
				if p.Text != "" {
					out = append(out, map[string]any{"text": p.Text})
				}
			case "reasoning":
				out = append(out, map[string]any{"reasoningContent": bedrockReasoningText(p.Thinking, p.Signature)})
			case "redacted":
				out = append(out, map[string]any{"reasoningContent": map[string]any{"redactedContent": p.Data}})
			case "call":
				if callIdx < len(calls) {
					out = append(out, bedrockToolUse(calls[callIdx]))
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
				out = append(out, map[string]any{"text": b.text})
			}
		case blockCall:
			out = append(out, bedrockToolUse(b.call))
		}
	}
	return out
}

func bedrockToolUse(c *histCall) map[string]any {
	input := c.input
	if input == nil {
		input = map[string]any{}
	}
	return map[string]any{"toolUse": map[string]any{"toolUseId": c.id, "name": c.name, "input": input}}
}

// bedrockReasoningText is the signed reasoning shape; a signature that was
// never issued is simply absent.
func bedrockReasoningText(text, signature string) map[string]any {
	rt := map[string]any{"text": text}
	if signature != "" {
		rt["signature"] = signature
	}
	return map[string]any{"reasoningText": rt}
}

// ---- decoder ----

// bedrockBlock is one open content block of the streaming message.
type bedrockBlock struct {
	kind      string // text, toolUse or reasoning
	text      strings.Builder
	signature strings.Builder
	id, name  string
	// input is the streamed argument text; initial is the input object the
	// start carried, used only when no delta followed it.
	input   strings.Builder
	initial map[string]any
	// redacted is the decoded redacted reasoning: every chunk is decoded
	// and appended as raw bytes, encoded once on close.
	redacted []byte
	closed   bool
}

type bedrockUsage struct {
	input, output, read, write, total usageCounter
}

// readFrom merges a usage snapshot: the tokens are counted field by field,
// so the messageStart input and the trailing metadata output add up.
func (u *bedrockUsage) readFrom(raw any) {
	m, _ := raw.(map[string]any)
	if m == nil {
		return
	}
	u.input.from(m["inputTokens"])
	u.output.from(m["outputTokens"])
	u.read.from(m["cacheReadInputTokens"])
	u.write.from(m["cacheWriteInputTokens"])
	u.total.from(m["totalTokens"])
}

// usage is the inclusive count. The Converse wire's inputTokens excludes the
// cache counters, so the prompt is input plus both of them; when the wire
// also states its inclusive totalTokens, that total is honoured and the
// prompt is taken as total minus output, so a runtime whose inputTokens
// already contains the cached tokens is not counted twice.
func (u *bedrockUsage) usage() Usage {
	prompt := boolInt(u.input.set, u.input.n) + boolInt(u.read.set, u.read.n) + boolInt(u.write.set, u.write.n)
	out := Usage{
		CachedTokens:     boolInt(u.read.set, u.read.n),
		CompletionTokens: boolInt(u.output.set, u.output.n),
	}
	if u.total.set {
		out.TotalTokens = u.total.n
		prompt = max(u.total.n-out.CompletionTokens, boolInt(u.input.set, u.input.n))
	}
	out.PromptTokens = prompt
	if !u.total.set {
		out.TotalTokens = prompt + out.CompletionTokens
	}
	return out
}

type bedrockDecoder struct {
	st       *nativeStream
	usage    bedrockUsage
	blocks   []*bedrockBlock
	started  bool
	stopped  bool
	metadata bool
	stop     string
}

// frame feeds one verified frame to the state machine and reports the
// failure, already marked for the transport.
func (d *bedrockDecoder) frame(f eventFrame, emit func(StreamEvent)) error {
	if kind, _ := f.string(eventMessageType); kind == "exception" {
		code, _ := f.string(eventExceptionType)
		var payload struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(f.Payload, &payload)
		return d.st.providerError(http.StatusOK, awsExceptionType(code), payload.Message)
	}
	event, ok := f.string(eventEventType)
	if !ok {
		return d.st.corrupt("event frame without an event type")
	}
	obj := map[string]any{}
	if len(f.Payload) > 0 {
		var err error
		if obj, err = parseJSONObject(string(f.Payload)); err != nil {
			return d.st.corrupt("event payload is not a JSON object")
		}
	}
	if d.stopped && event != "metadata" {
		return d.st.corrupt("event after messageStop")
	}
	switch event {
	case "messageStart":
		if d.started {
			return d.st.corrupt("second messageStart")
		}
		d.started = true
		d.usage.readFrom(obj["usage"])
		if m, ok := asObject(obj["message"]); ok {
			d.usage.readFrom(m["usage"])
		}
	case "contentBlockStart":
		idx, ok := asIndex(obj["contentBlockIndex"])
		if !ok {
			return d.st.corrupt("bad contentBlockStart")
		}
		// A start without a discriminating key (an absent or empty object)
		// opens no block yet: the first delta for this index declares the
		// kind, exactly as a delta with no start at all does.
		start, isObj := asObject(obj["start"])
		if isObj && len(start) > 0 {
			if err := d.open(idx, start); err != nil {
				return d.st.corrupt(err.Error())
			}
		} else if err := d.reserve(idx); err != nil {
			return d.st.corrupt(err.Error())
		}
		b := d.blocks[idx]
		switch b.kind {
		case "toolUse":
			d.st.commit()
		case "reasoning":
			d.st.progress.advance(ProgressReasoning)
		}
		if b.kind == "text" && b.text.Len() > 0 {
			d.st.emitText(emit, b.text.String())
		}
		if b.kind == "reasoning" && b.text.Len() > 0 {
			d.st.emitThinking(emit, b.text.String())
		}
	case "contentBlockDelta":
		idx, ok := asIndex(obj["contentBlockIndex"])
		delta, isObj := asObject(obj["delta"])
		if !ok || !isObj {
			return d.st.corrupt("bad contentBlockDelta")
		}
		text, thinking, err := d.delta(idx, delta)
		if err != nil {
			return d.st.corrupt(err.Error())
		}
		d.st.emitText(emit, text)
		d.st.emitThinking(emit, thinking)
	case "contentBlockStop":
		idx, ok := asIndex(obj["contentBlockIndex"])
		if !ok {
			return d.st.corrupt("bad contentBlockStop")
		}
		if _, err := d.closeBlock(idx); err != nil {
			return d.st.corrupt(err.Error())
		}
	case "messageStop":
		if d.stopped {
			return d.st.corrupt("second messageStop")
		}
		d.stopped = true
		d.stop = asString(obj["stopReason"])
	case "metadata":
		if d.metadata {
			return d.st.corrupt("second metadata")
		}
		d.metadata = true
		if u, ok := asObject(obj["usage"]); ok {
			d.usage.readFrom(u)
		}
	default:
		// A frame this codec does not know carries no content: the runtime
		// may add one without breaking the stream.
	}
	return nil
}

// maxBedrockBlocks bounds the content block index a stream may name, so a
// hostile index cannot grow the table without limit.
const maxBedrockBlocks = 4096

// reserve makes sure slot idx exists (an empty placeholder) when a start
// object carried no kind; the first delta for the index opens the block.
func (d *bedrockDecoder) reserve(idx int) error {
	if idx < 0 || idx >= maxBedrockBlocks {
		return errors.New("content block index out of range")
	}
	for len(d.blocks) <= idx {
		d.blocks = append(d.blocks, nil)
	}
	if d.blocks[idx] != nil {
		return errors.New("content block started twice")
	}
	return nil
}

// open starts the block at idx from its start object: a text or reasoning
// block opens implicitly by its key, a tool call by its ID and name. The
// index must be new; gaps before it are placeholders a delta may fill.
func (d *bedrockDecoder) open(idx int, start map[string]any) error {
	if err := d.reserve(idx); err != nil {
		return err
	}
	b := &bedrockBlock{}
	switch {
	case start["toolUse"] != nil:
		tu, ok := asObject(start["toolUse"])
		if !ok {
			return errors.New("toolUse start is not an object")
		}
		b.kind = "toolUse"
		b.id, b.name = asString(tu["toolUseId"]), asString(tu["name"])
		if raw, has := tu["input"]; has {
			if init, isObj := asObject(raw); isObj && len(init) > 0 {
				b.initial = init
			} else if !isObj && raw != nil {
				return errors.New("toolUse input is not an object")
			}
		}
	case start["reasoningContent"] != nil:
		rc, ok := asObject(start["reasoningContent"])
		if !ok {
			return errors.New("reasoningContent start is not an object")
		}
		b.kind = "reasoning"
		if err := b.reasoning(rc); err != nil {
			return err
		}
	case start["text"] != nil:
		b.kind = "text"
		b.text.WriteString(asString(start["text"]))
	default:
		return errors.New("unknown content block")
	}
	d.blocks[idx] = b
	return nil
}

// reasoning reads the reasoning shapes into the block: the flat delta form
// (text / signature at the top level, the AWS event stream encoding), the
// nested reasoningText form some runtimes and the replay envelope use, or a
// redactedContent chunk, which is base64-decoded and appended as raw bytes
// so a chunk split across a base64 padding boundary survives concatenation.
func (b *bedrockBlock) reasoning(rc map[string]any) error {
	if raw, has := rc["redactedContent"]; has {
		s, isStr := raw.(string)
		if !isStr {
			return errors.New("redactedContent is not a string")
		}
		if chunk, err := base64.StdEncoding.DecodeString(s); err == nil {
			b.redacted = append(b.redacted, chunk...)
		} else {
			// Not base64 (an opaque blob from a compatible runtime): kept
			// verbatim and re-encoded once, so nothing is dropped.
			b.redacted = append(b.redacted, s...)
		}
		return nil
	}
	text, signature := asString(rc["text"]), asString(rc["signature"])
	_, nested := asObject(rc["reasoningText"])
	if nested {
		if _, flat := rc["text"]; !flat {
			text = asString(rc["reasoningText"].(map[string]any)["text"])
		}
		if _, flat := rc["signature"]; !flat {
			signature = asString(rc["reasoningText"].(map[string]any)["signature"])
		}
	}
	if text == "" && signature == "" {
		// A start frame only declares the kind: an empty object, or an
		// empty nested reasoningText, opens the block and carries nothing.
		if len(rc) == 0 || nested && len(rc) == 1 {
			return nil
		}
		return errors.New("reasoningContent without text, signature or redactedContent")
	}
	b.text.WriteString(text)
	b.signature.WriteString(signature)
	return nil
}

// delta applies one content delta and returns what to display. A text or
// reasoning delta whose index has no open block yet (no start frame, or an
// empty start) opens the block itself from the delta's key, so the real
// AWS ConverseStream wire, which may omit the start, decodes; a tool delta
// still needs the start that names the tool.
func (d *bedrockDecoder) delta(idx int, delta map[string]any) (text, thinking string, err error) {
	if idx < 0 || idx >= maxBedrockBlocks {
		return "", "", errors.New("content block index out of range")
	}
	if idx >= len(d.blocks) || d.blocks[idx] == nil {
		kind := ""
		switch {
		case delta["text"] != nil:
			kind = "text"
		case delta["reasoningContent"] != nil:
			kind = "reasoning"
		default:
			return "", "", errors.New("delta before block start")
		}
		for len(d.blocks) <= idx {
			d.blocks = append(d.blocks, nil)
		}
		d.blocks[idx] = &bedrockBlock{kind: kind}
		if kind == "reasoning" {
			d.st.progress.advance(ProgressReasoning)
		}
	}
	b := d.blocks[idx]
	if b.closed {
		return "", "", errors.New("delta after block stop")
	}
	switch {
	case delta["toolUse"] != nil:
		tu, ok := asObject(delta["toolUse"])
		if !ok {
			return "", "", errors.New("toolUse delta is not an object")
		}
		if b.kind != "toolUse" {
			return "", "", errors.New("toolUse delta on a non-tool block")
		}
		b.input.WriteString(asString(tu["input"]))
		d.st.commit()
	case delta["reasoningContent"] != nil:
		rc, ok := asObject(delta["reasoningContent"])
		if !ok {
			return "", "", errors.New("reasoningContent delta is not an object")
		}
		if b.kind != "reasoning" {
			return "", "", errors.New("reasoning delta on a non-reasoning block")
		}
		before := b.text.Len()
		if err := b.reasoning(rc); err != nil {
			return "", "", err
		}
		thinking = b.text.String()[before:]
	case delta["text"] != nil:
		if b.kind != "text" {
			return "", "", errors.New("text delta on a non-text block")
		}
		text = asString(delta["text"])
		b.text.WriteString(text)
	default:
		return "", "", errors.New("unknown content delta")
	}
	return text, thinking, nil
}

func (d *bedrockDecoder) closeBlock(idx int) (*bedrockBlock, error) {
	if idx >= len(d.blocks) || d.blocks[idx] == nil {
		return nil, errors.New("stop before block start")
	}
	b := d.blocks[idx]
	if b.closed {
		return nil, errors.New("block stopped twice")
	}
	b.closed = true
	return b, nil
}

// finish validates the terminal state and assembles the reply.
func (d *bedrockDecoder) finish() (*ChatResponse, error) {
	if !d.stopped {
		return nil, d.st.truncated("messageStop")
	}
	if !d.started {
		return nil, d.st.corrupt("messageStop without messageStart")
	}
	var text, thinking strings.Builder
	var calls []ToolCall
	var parts []NativePart
	for _, b := range d.blocks {
		if b == nil {
			continue
		}
		if !b.closed {
			return nil, d.st.corrupt("content block left open")
		}
		switch b.kind {
		case "text":
			text.WriteString(b.text.String())
			parts = append(parts, NativePart{Kind: "text", Text: b.text.String()})
		case "reasoning":
			if len(b.redacted) > 0 {
				parts = append(parts, NativePart{Kind: "redacted", Data: base64.StdEncoding.EncodeToString(b.redacted)})
			}
			if b.text.Len() > 0 || b.signature.Len() > 0 {
				thinking.WriteString(b.text.String())
				parts = append(parts, NativePart{Kind: "reasoning", Thinking: b.text.String(), Signature: b.signature.String()})
			}
		case "toolUse":
			args := strings.TrimSpace(b.input.String())
			switch {
			case args != "":
				args = b.input.String()
			case b.initial != nil:
				raw, err := encodeJSON(b.initial)
				if err != nil {
					return nil, d.st.corrupt("toolUse input")
				}
				args = string(raw)
			default:
				args = "{}"
			}
			if _, _, err := parseCallArguments(args); err != nil {
				return nil, d.st.corrupt("toolUse arguments are not a complete JSON object")
			}
			if b.id == "" || b.name == "" {
				return nil, d.st.corrupt("toolUse without an ID or name")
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
	for _, p := range parts {
		if p.Kind == "reasoning" || p.Kind == "redacted" {
			if err := d.st.seal(parts); err != nil {
				return nil, err
			}
			break
		}
	}
	return &ChatResponse{Content: text.String(), ReasoningContent: thinking.String(), ToolCalls: calls, Usage: d.usage.usage()}, nil
}

// decodeBedrock reads the AWS event stream: frames until the body ends,
// the trailing metadata after messageStop included. A frame cut short is a
// truncation; a malformed frame is final; any other read failure (a
// cancelled context, a dropped connection, the idle timeout) passes
// through as it is so the caller's own classification still applies.
func decodeBedrock(st *nativeStream, resp *http.Response, emit func(StreamEvent)) (*ChatResponse, error) {
	d := &bedrockDecoder{st: st}
	for {
		f, err := readEventFrame(resp.Body)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var bad *eventMalformedError
			switch {
			case errors.As(err, &bad):
				return nil, st.corrupt(bad.what)
			case errors.Is(err, io.ErrUnexpectedEOF):
				return nil, st.truncated("a complete frame")
			default:
				return nil, st.fail(err)
			}
		}
		if err := d.frame(f, emit); err != nil {
			return nil, err
		}
	}
	return d.finish()
}

// ---- listing ----

// listBedrock answers the listing before any credential is resolved or any HTTP
// is sent: the runtime host has no model inventory, and the control plane is
// not bound per profile (r48-protocols-plan.md:129), matching Azure.
func listBedrock(c *Client, ctx context.Context) ([]ModelInfo, error) {
	return nil, ErrUnsupportedList
}
