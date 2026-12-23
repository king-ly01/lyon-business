package model

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// API names a provider wire protocol. The zero value is never a resolved API:
// ResolveAPI always returns one of the constants below.
type API string

const (
	APIChat           API = "chat"
	APIResponses      API = "responses"
	APIAnthropic      API = "anthropic"
	APIGemini         API = "gemini"
	APIAzure          API = "azure"
	APIAzureResponses API = "azure-responses"
	APIOllama         API = "ollama"
	APIBedrock        API = "bedrock"
)

// APILabels lists every concrete API in its canonical order. "auto" is a
// selector value, not an API.
var APILabels = []string{
	string(APIChat), string(APIResponses), string(APIAnthropic), string(APIGemini),
	string(APIAzure), string(APIAzureResponses), string(APIOllama), string(APIBedrock),
}

const apiSelectorHelp = "want chat, responses, anthropic, gemini, azure, azure-responses, ollama, bedrock or auto"

// ErrUnknownAPI rejects a selector that names no API. The text is fixed: the
// raw input is never quoted back into an error.
var ErrUnknownAPI = errors.New("invalid API protocol (" + apiSelectorHelp + ")")

// ErrUnsupportedList reports a route whose provider exposes no model listing;
// the configured and fallback model IDs are all there is.
var ErrUnsupportedList = errors.New("this API protocol has no model listing; use the configured model ID")

// errNoNativeRoute is what a native protocol without a registered adapter
// answers; every label in APILabels has one, so it names a build fault.
var errNoNativeRoute = errors.New("no native route is registered for this API protocol")

// ParseAPI validates one concrete label. Blank and "auto" are not APIs.
func ParseAPI(raw string) (API, error) {
	api := API(strings.ToLower(strings.TrimSpace(raw)))
	switch api {
	case APIChat, APIResponses, APIAnthropic, APIGemini, APIAzure, APIAzureResponses, APIOllama, APIBedrock:
		return api, nil
	}
	return "", ErrUnknownAPI
}

// ValidSelector reports whether raw is a concrete label, "auto" or blank.
func ValidSelector(raw string) bool {
	sel := strings.ToLower(strings.TrimSpace(raw))
	if sel == "" || sel == "auto" {
		return true
	}
	_, err := ParseAPI(sel)
	return err == nil
}

// ResolveAPI picks the wire protocol for one request: an explicit selector
// wins, then the endpoint's host and path, then the OpenAI Responses model
// family, and chat otherwise. A model name never selects a native family, so
// claude-* and gemini-* served through an OpenAI-compatible gateway stay chat.
func ResolveAPI(selector, baseURL, modelID string) (API, error) {
	sel := strings.ToLower(strings.TrimSpace(selector))
	if sel != "" && sel != "auto" {
		return ParseAPI(sel)
	}
	if api, ok := detectAPI(baseURL, modelID); ok {
		return api, nil
	}
	return openAIFamily(modelID), nil
}

// CheckEndpoint validates a base URL under the rules of one protocol before
// anything is saved or sent: http(s) with a host and without userinfo,
// query, fragment, controls or backslashes; a native route also keeps its
// credential off plain http except to loopback.
func CheckEndpoint(api API, raw string) error {
	u, err := parseEndpointURL(raw)
	if err != nil {
		return err
	}
	if api.Native() {
		return requireSecureURL(u)
	}
	return nil
}

func openAIFamily(modelID string) API {
	if isOpenAIResponsesFamily(modelID) {
		return APIResponses
	}
	return APIChat
}

func isOpenAIResponsesFamily(modelID string) bool {
	id := strings.ToLower(modelID)
	for _, family := range []string{"gpt-5", "gpt-6", "astra", "o3", "o4", "codex"} {
		if strings.Contains(id, family) {
			return true
		}
	}
	return false
}

// ModelContextWindow returns the real token context window capacity for a model
// identifier, avoiding distorted byte-budget heuristics in UI context meters.
func ModelContextWindow(name string) int {
	n := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.Contains(n, "gemini-3"),
		strings.Contains(n, "gemini-2.5"),
		strings.Contains(n, "gemini-2.0"),
		strings.Contains(n, "gemini-1.5"),
		strings.Contains(n, "gpt-4.1"),
		strings.Contains(n, "qwen3-coder"):
		return 1_000_000
	case strings.Contains(n, "gpt-6"),
		strings.Contains(n, "astra"),
		strings.Contains(n, "gpt-5"):
		return 400_000
	case strings.Contains(n, "claude-"),
		strings.Contains(n, "o3"),
		strings.Contains(n, "o4-"),
		strings.Contains(n, "o1"),
		strings.Contains(n, "glm-5"),
		strings.Contains(n, "kimi-k2"):
		return 200_000
	default:
		return 128_000
	}
}

// SupportsCacheSafeEffort reports whether changing reasoning effort for modelID
// on this client preserves server-side prompt caching (OpenAI / Azure Responses
// routes that send a stable prompt_cache_key).
func (c *Client) SupportsCacheSafeEffort(modelID string) bool {
	if c == nil {
		return isOpenAIResponsesFamily(modelID)
	}
	api, err := ResolveAPI(string(c.API), c.BaseURL, modelID)
	if err != nil {
		return false
	}
	return api == APIResponses || api == APIAzureResponses
}

// detectAPI reads the protocol off an endpoint by parsed host labels and path
// segments, never by substring. OpenAI-compatible paths on native hosts stay
// compatible unless a native API is pinned explicitly.
func detectAPI(raw string, modelID string) (API, bool) {
	u, err := parseEndpointURL(raw)
	if err != nil {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	path := strings.ToLower(strings.TrimRight(u.Path, "/"))
	switch host {
	case "api.anthropic.com":
		return APIAnthropic, true
	case "generativelanguage.googleapis.com":
		if path == "/v1beta/openai" || strings.HasPrefix(path, "/v1beta/openai/") {
			return "", false
		}
		return APIGemini, true
	}
	if bedrockRuntimeHost(host) {
		return APIBedrock, true
	}
	if isLoopbackHost(host) && u.Port() == "11434" {
		switch path {
		case "", "/api", "/api/chat", "/api/tags":
			return APIOllama, true
		}
		return "", false
	}
	if hasDNSuffix(host, "openai.azure.com") || hasDNSuffix(host, "cognitiveservices.azure.com") || hasDNSuffix(host, "services.ai.azure.com") {
		return detectAzurePath(path, modelID)
	}
	return "", false
}

func detectAzurePath(path, modelID string) (API, bool) {
	switch {
	case path == "/openai/v1", strings.HasPrefix(path, "/openai/v1/") && path != "/openai/v1/responses":
		// The v1 API is OpenAI-compatible: Bearer auth and model in the body.
		return "", false
	case path == "/openai/v1/responses", path == "/openai/responses":
		return APIAzureResponses, true
	case strings.HasPrefix(path, "/openai/deployments/"):
		return APIAzure, true
	case path == "", path == "/openai":
		if isOpenAIResponsesFamily(modelID) {
			return APIAzureResponses, true
		}
		return APIAzure, true
	}
	return "", false
}

var bedrockRuntimePattern = regexp.MustCompile(`^bedrock-runtime\.[a-z0-9-]+\.amazonaws\.com(\.cn)?$`)

func bedrockRuntimeHost(host string) bool {
	return bedrockRuntimePattern.MatchString(host)
}

func hasDNSuffix(host, suffix string) bool {
	return host == suffix || strings.HasSuffix(host, "."+suffix)
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// errInvalidEndpoint is the fixed text for an endpoint a native route cannot use.
var errInvalidEndpoint = errors.New("invalid endpoint URL (want http(s) with a host and without credentials, query or fragment)")

var errInsecureEndpoint = errors.New("remote endpoints require https; plain http is accepted for loopback only")

// parseEndpointURL accepts an http(s) URL without userinfo, query, fragment,
// backslashes or control characters, so nothing a header builder or the http
// client could reinterpret rides along. Native routes are built from it.
func parseEndpointURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "\\?#\r\n\t\x00") || strings.ContainsFunc(raw, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return nil, errInvalidEndpoint
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errInvalidEndpoint
	}
	if strings.Contains(u.Path, "//") {
		return nil, errInvalidEndpoint
	}
	return u, nil
}

// requireSecureURL keeps credentials off plain http except to loopback, where
// a local server (Ollama, a test double) is the only thing that can answer.
func requireSecureURL(u *url.URL) error {
	if u.Scheme == "https" {
		return nil
	}
	if isLoopbackHost(strings.ToLower(u.Hostname())) {
		return nil
	}
	return errInsecureEndpoint
}

// endpointRoot is the normalized root a route is built from: scheme and host
// lowercased, the effective port kept, the path trimmed of trailing slashes
// and case-sensitive as the provider mounted it.
type endpointRoot struct {
	scheme string
	host   string
	path   string
}

func (r endpointRoot) String() string {
	return r.scheme + "://" + r.host + r.path
}

// lower is the identity string of the root for replay binding.
func (r endpointRoot) lower() string {
	return strings.ToLower(r.scheme+"://"+r.host) + r.path
}

func splitRoot(u *url.URL) endpointRoot {
	return endpointRoot{scheme: u.Scheme, host: strings.ToLower(u.Host), path: strings.TrimRight(u.Path, "/")}
}

// stripSuffixes removes recognized copied terminal suffixes from the root
// path, case-insensitively, once each from the end. Every suffix carries
// its leading slash, so /myapi is never cut to /my by an /api rule.
func stripSuffixes(path string, suffixes ...string) string {
	path = strings.TrimRight(path, "/")
	for _, suf := range suffixes {
		if strings.HasSuffix(strings.ToLower(path), suf) {
			path = strings.TrimRight(path[:len(path)-len(suf)], "/")
		}
	}
	return path
}

// escapeSegment percent-encodes a raw ID for one path segment: UTF-8 bytes
// except RFC 3986 unreserved characters, uppercase hex. Query and path syntax
// can therefore never be interpolated through an ID.
func escapeSegment(id string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0xf])
	}
	return b.String()
}

func setSegmentPath(u *url.URL, before, segment, after string) {
	u.Path = before + segment + after
	u.RawPath = ""
	if escaped := escapeSegment(segment); escaped != segment {
		u.RawPath = before + escaped + after
	}
}

var errInvalidModelID = errors.New("invalid model ID for this API protocol")

// validateModelID returns the trimmed ID or fails when it could reshape a
// dynamic path: empty, dot segments, controls, pre-escaped input, over 256
// bytes and (unless allowSlash) embedded separators. Gemini may carry one
// leading models/.
func validateModelID(id string, allowSlash bool) (string, error) {
	id = strings.TrimSpace(id)
	bad := id == "" || id == "." || id == ".." || len(id) > maxModelIDLen || strings.HasPrefix(id, "./") || strings.HasPrefix(id, "../") ||
		strings.ContainsAny(id, "%?#") || strings.Contains(id, "\\") ||
		strings.ContainsFunc(id, func(r rune) bool { return r < 0x20 || r == 0x7f }) ||
		strings.Contains(id, "/../") || strings.Contains(id, "/./") || strings.HasSuffix(id, "/..") || strings.HasSuffix(id, "/.")
	if bad {
		return "", errInvalidModelID
	}
	if !allowSlash && strings.Contains(id, "/") {
		return "", errInvalidModelID
	}
	return id, nil
}

// Options are the provider tuning a profile or the command line may set. Zero
// values mean the provider default; the pointers mark fields whose presence
// matters. Nothing here is sent generically: each route uses what it knows.
type Options struct {
	APIVersion         string
	AuthMode           string
	AWSRegion          string
	AWSSecretKeyEnv    string
	AWSSessionTokenEnv string
	MaxTokens          *int
	PromptCache        bool
	NumCtx             *int
	KeepAlive          string
	// Profile names the saved selection a request was made under. It scopes
	// the native replay binding so a part sealed under another profile
	// (another account, same endpoint and key) is never replayed here.
	Profile string
}

const (
	AuthAPIKey = "api-key"
	AuthBearer = "bearer"
	AuthSigV4  = "sigv4"
)

const (
	MinMaxTokens = 1
	MaxMaxTokens = 1 << 20
	MaxNumCtx    = 1<<31 - 1
)

var (
	apiVersionPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(-preview)?$`)
	awsRegionPattern  = regexp.MustCompile(`^[a-z]{2}(-[a-z0-9]+)+-[0-9]+$`)
	keepAlivePattern  = regexp.MustCompile(`^(-1|0|[1-9]\d{0,9}(?:[smh])?)$`)
)

// ErrInvalidOptions is the fixed text for a tuning value that fails validation.
var ErrInvalidOptions = errors.New("invalid provider option")

func optionError(field, want string) error {
	return fmt.Errorf("%w: %s must be %s", ErrInvalidOptions, field, want)
}

// ValidAPIVersion accepts a real YYYY-MM-DD, optionally -preview.
func ValidAPIVersion(raw string) bool {
	raw = strings.TrimSpace(raw)
	if !apiVersionPattern.MatchString(raw) {
		return false
	}
	t, err := time.Parse("2006-01-02", strings.TrimSuffix(raw, "-preview"))
	return err == nil && t.Year() >= 1000
}

// ValidAWSRegion accepts the anchored region shape us-east-1 / cn-north-1.
func ValidAWSRegion(raw string) bool {
	return awsRegionPattern.MatchString(strings.ToLower(strings.TrimSpace(raw)))
}

func ValidKeepAlive(raw string) bool {
	raw = strings.TrimSpace(raw)
	return len(raw) <= 32 && keepAlivePattern.MatchString(raw)
}

// Validate checks value formats and ranges only; which options a protocol
// understands is decided per route.
func (o Options) Validate() error {
	if v := o.APIVersion; v != "" && !ValidAPIVersion(v) {
		return optionError("api_version", "a date YYYY-MM-DD with an optional -preview suffix")
	}
	switch o.AuthMode {
	case "", AuthAPIKey, AuthBearer, AuthSigV4:
	default:
		return optionError("auth", "api-key, bearer or sigv4")
	}
	if r := o.AWSRegion; r != "" && !ValidAWSRegion(r) {
		return optionError("region", "an AWS region such as us-east-1")
	}
	for _, name := range []string{o.AWSSecretKeyEnv, o.AWSSessionTokenEnv} {
		if name != "" && !envNamePattern.MatchString(name) {
			return optionError("AWS credential environment names", "environment variable names")
		}
	}
	if o.MaxTokens != nil && (*o.MaxTokens < MinMaxTokens || *o.MaxTokens > MaxMaxTokens) {
		return optionError("max_tokens", fmt.Sprintf("an integer from %d to %d", MinMaxTokens, MaxMaxTokens))
	}
	if o.NumCtx != nil && (*o.NumCtx < 1 || *o.NumCtx > MaxNumCtx) {
		return optionError("num_ctx", fmt.Sprintf("an integer from 1 to %d", MaxNumCtx))
	}
	if k := o.KeepAlive; k != "" && !ValidKeepAlive(k) {
		return optionError("keep_alive", "0, -1, or a positive integer with an optional s, m or h suffix")
	}
	return nil
}

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func copyInt(p *int) *int {
	if p == nil {
		return nil
	}
	n := *p
	return &n
}

func (o Options) clone() Options {
	o.MaxTokens = copyInt(o.MaxTokens)
	o.NumCtx = copyInt(o.NumCtx)
	return o
}

// checkFor rejects options the resolved protocol cannot honor when they name a
// credential family: an auth mode or AWS binding on a protocol without one.
// Tuning a protocol simply does not have (num_ctx off Ollama, max_tokens on
// chat) is ignored, so a transient protocol switch keeps the saved profile.
func (o Options) checkFor(api API) error {
	aws := api == APIBedrock
	azure := api == APIAzure || api == APIAzureResponses
	switch o.AuthMode {
	case "":
	case AuthAPIKey, AuthBearer:
		if !azure && !aws {
			return fmt.Errorf("%w: auth %s requires azure, azure-responses or bedrock", ErrInvalidOptions, o.AuthMode)
		}
	case AuthSigV4:
		if !aws {
			return fmt.Errorf("%w: auth sigv4 requires bedrock", ErrInvalidOptions)
		}
	}
	if !aws && (o.AWSRegion != "" || o.AWSSecretKeyEnv != "" || o.AWSSessionTokenEnv != "") {
		return fmt.Errorf("%w: region and AWS credential bindings require bedrock", ErrInvalidOptions)
	}
	return nil
}

// CheckOptions is the saved-profile rule: the tuning must be well-formed
// and the protocol it was saved with must be able to honor its credential
// family. A transient switch to another protocol keeps ignoring tuning it
// does not have, which is what Configure applies to a pinned client.
func CheckOptions(api API, o Options) error {
	if err := o.Validate(); err != nil {
		return err
	}
	return o.checkFor(api)
}

// Configure validates and installs provider tuning on the client.
func (c *Client) Configure(o Options) error {
	if c == nil {
		return errors.New("nil client")
	}
	if err := o.Validate(); err != nil {
		return err
	}
	if sel := strings.ToLower(strings.TrimSpace(c.API)); sel != "" && sel != "auto" {
		api, err := ParseAPI(sel)
		if err != nil {
			return err
		}
		if err := o.checkFor(api); err != nil {
			return err
		}
	}
	o = o.clone()
	o.Profile = strings.ToLower(strings.TrimSpace(o.Profile))
	c.opts = o
	c.profile = o.Profile
	return nil
}

// Options returns the installed tuning.
func (c *Client) Options() Options {
	if c == nil {
		return Options{}
	}
	return c.opts.clone()
}

// ResolvedAPI is the protocol one request on this client would use.
func (c *Client) ResolvedAPI(modelID string) (API, error) {
	api, err := ResolveAPI(c.API, c.rawBase(), modelID)
	if err != nil {
		return "", err
	}
	return api, c.opts.checkFor(api)
}

// Route is everything one attempt needs to reach a provider besides the body.
type Route struct {
	API     API
	URL     string
	Accept  string
	Framing string
	// AllowJSON lets an SSE route answer with one whole application/json
	// document instead of an event stream.
	AllowJSON bool
	// Headers are applied in order after Content-Type; each attempt rebuilds
	// its request so a signed route could re-sign per send.
	Headers [][2]string
	// Sign, when set, stamps the attempt's authorization after the static
	// headers with a signature over the exact body being sent, resolved
	// and dated at the moment of the send: a retry is signed anew.
	Sign func(req *http.Request, body []byte) error
}

const (
	framingSSE         = "sse"
	framingJSON        = "json"
	framingNDJSON      = "ndjson"
	framingEventStream = "eventstream"
)

// Prepared is a serialized request bound to its route. The bytes are exact and
// immutable; every retry posts the same body from a fresh reader.
type Prepared struct {
	Route Route
	Body  []byte
}

func (p Prepared) newAttempt(ctx context.Context) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Route.URL, bytes.NewReader(p.Body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.Route.Accept != "" {
		req.Header.Set("Accept", p.Route.Accept)
	}
	for _, h := range p.Route.Headers {
		req.Header.Set(h[0], h[1])
	}
	if p.Route.Sign != nil {
		if err := p.Route.Sign(req, p.Body); err != nil {
			return nil, err
		}
	}
	return req, nil
}

// errReflectedSecret fails a reply that carried the request's own credential
// in a place that cannot be rewritten, such as a tool call.
var errReflectedSecret = errors.New("upstream reply reflected the request credential; rejected")

// rejectReflected fails when any resolved secret appears in an identifier
// or argument that must reach the provider or the transcript verbatim. The
// check runs on the decoded text after control removal as well as raw.
func (c *Client) rejectReflected(values ...string) error {
	secrets := c.literalSecrets()
	if len(secrets) == 0 {
		return nil
	}
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		plain := strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, v)
		for _, s := range secrets {
			if strings.Contains(v, s) || strings.Contains(plain, s) {
				return errReflectedSecret
			}
		}
	}
	return nil
}

// replaySource binds a replay envelope to one provider identity: SHA-256 over
// the NUL-separated API, normalized root, model, effective version, region,
// auth mode and credential scope. No credential is stored; only its hash.
func replaySource(api API, root, model, version, region, auth, credential, profile string) string {
	h := sha256.New()
	for i, field := range []string{"v2", string(api), root, model, version, region, auth, credentialScope(credential), strings.ToLower(strings.TrimSpace(profile))} {
		if i > 0 {
			h.Write([]byte{0})
		}
		h.Write([]byte(field))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func credentialScope(key string) string {
	if key == "" {
		return "anonymous"
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// transport limits for the native routes, kept at or below the legacy ones.
const (
	maxDecodedBody    = 32 << 20
	maxStreamRecord   = 8 << 20
	maxErrorBody      = 8 << 10
	maxDiscoveryBody  = 2 << 20
	maxToolCalls      = 256
	maxToolCallIDLen  = 256
	maxModelIDLen     = 256
	maxDiscoveryPages = 8
	maxDiscoveryIDs   = 512
)

var errStreamRecordTooLarge = errors.New("upstream stream record exceeds the size limit")

var errStreamMalformed = errors.New("upstream stream is malformed")

// ErrResponseTooLarge reports a decoded response body past the transport cap;
// the stream ends with it instead of a silent EOF that reads as a truncated
// but clean answer.
var ErrResponseTooLarge = errors.New("upstream response exceeds the 32 MiB decoded size limit")

// limitedBody caps the decoded bytes read from a response body per attempt;
// one byte past the cap fails with ErrResponseTooLarge, so an oversized body
// is an error and not an EOF the decoder would take for a clean end.
func limitedBody(r io.Reader) io.Reader {
	return &overflowReader{r: r, remaining: maxDecodedBody}
}

// overflowReader reads at most limit bytes and answers ErrResponseTooLarge
// when the source has more.
type overflowReader struct {
	r         io.Reader
	remaining int
	err       error
}

func (o *overflowReader) Read(p []byte) (int, error) {
	if o.err != nil {
		return 0, o.err
	}
	if o.remaining == 0 {
		var probe [1]byte
		if n, err := o.r.Read(probe[:]); n > 0 {
			o.err = ErrResponseTooLarge
			return 0, o.err
		} else if err != nil {
			o.err = err
			return 0, err
		}
		return 0, nil
	}
	if len(p) > o.remaining {
		p = p[:o.remaining]
	}
	n, err := o.r.Read(p)
	o.remaining -= n
	if err == io.EOF && o.remaining == 0 {
		var probe [1]byte
		if m, perr := o.r.Read(probe[:]); m > 0 {
			o.err = ErrResponseTooLarge
			return n, o.err
		} else if perr != nil && perr != io.EOF {
			o.err = perr
			return n, perr
		}
	}
	return n, err
}

// lineReader yields text lines of any of CR, LF or CRLF, with bounded memory,
// so a record larger than the cap fails instead of growing without limit.
type lineReader struct {
	r       *bufio.Reader
	maxLine int
	buf     []byte
	eof     bool
}

func newLineReader(r io.Reader) *lineReader {
	return &lineReader{r: bufio.NewReaderSize(r, 64*1024), maxLine: maxStreamRecord}
}

// readLine returns the next line without its terminator. A final line that is
// not terminated is returned with a nil error; the call after it returns
// io.EOF.
func (l *lineReader) readLine() (string, error) {
	if l.eof {
		return "", io.EOF
	}
	l.buf = l.buf[:0]
	for {
		b, err := l.r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) && len(l.buf) > 0 {
				l.eof = true
				return string(l.buf), nil
			}
			return "", err
		}
		switch b {
		case '\n':
			return string(bytes.TrimSuffix(l.buf, []byte{'\r'})), nil
		case '\r':
			// Peek tells CRLF from a lone CR even when the LF lands in a later
			// TCP segment; it waits for that byte exactly as Read would.
			if nb, perr := l.r.Peek(1); perr == nil && nb[0] == '\n' {
				_, _ = l.r.ReadByte()
			} else if perr != nil && !errors.Is(perr, io.EOF) {
				return "", perr
			}
			return string(l.buf), nil
		default:
			if len(l.buf) >= l.maxLine {
				return "", errStreamRecordTooLarge
			}
			l.buf = append(l.buf, b)
		}
	}
}

type sseEvent struct {
	Event string
	Data  string
}

// sseReader splits a byte stream into server-sent events: one leading BOM,
// comments, event names, and data lines joined with LF per blank-delimited
// event. A buffered record at EOF is delivered, then io.EOF.
type sseReader struct {
	lines    *lineReader
	maxEvent int
	event    string
	data     []string
	dataLen  int
	started  bool
}

func (st *nativeStream) consumeSSE(body io.Reader, consume func(sseEvent) (bool, error), finish func() (*ChatResponse, error)) (*ChatResponse, error) {
	r := newSSEReader(body)
	for {
		ev, err := r.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, st.fail(err)
		}
		stop, err := consume(ev)
		if err != nil {
			return nil, err
		}
		if stop {
			break
		}
	}
	return finish()
}

func newSSEReader(r io.Reader) *sseReader {
	return &sseReader{lines: newLineReader(r), maxEvent: maxStreamRecord}
}

// next returns the next event with data, or io.EOF at a clean end. An
// event buffered at EOF without its blank line is delivered on its own
// call, and the call after it returns io.EOF.
func (s *sseReader) next() (sseEvent, error) {
	for {
		line, err := s.lines.readLine()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if ev := s.take(); ev.Data != "" {
					return ev, nil
				}
				return sseEvent{}, io.EOF
			}
			return sseEvent{}, err
		}
		if !s.started {
			s.started = true
			line = strings.TrimPrefix(line, "\ufeff")
		}
		if line == "" {
			if ev := s.take(); ev.Data != "" {
				return ev, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			s.event = value
		case "data":
			s.dataLen += len(value) + 1
			if s.dataLen > s.maxEvent {
				return sseEvent{}, errStreamRecordTooLarge
			}
			s.data = append(s.data, value)
		}
	}
}

// take returns the buffered event and resets it; one without data is a
// keepalive and reads as empty.
func (s *sseReader) take() sseEvent {
	ev := sseEvent{Event: s.event}
	if len(s.data) > 0 {
		ev.Data = strings.Join(s.data, "\n")
	}
	s.event, s.data, s.dataLen = "", nil, 0
	return ev
}

// ndjsonReader yields one JSON value per line (LF or CRLF), skipping blank
// lines; a final unterminated line is read at EOF.
type ndjsonReader struct {
	lines *lineReader
}

func newNDJSONReader(r io.Reader) *ndjsonReader {
	return &ndjsonReader{lines: newLineReader(r)}
}

func (n *ndjsonReader) next() (string, error) {
	for {
		line, err := n.lines.readLine()
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		return line, nil
	}
}

// decodeJSONStrict decodes exactly one JSON value with numbers kept as
// json.Number so large integers and precise decimals survive re-encoding.
func decodeJSONStrict(data string, dst any) error {
	dec := json.NewDecoder(strings.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: %v", errStreamMalformed, err)
	}
	if dec.More() {
		return fmt.Errorf("%w: trailing data after JSON value", errStreamMalformed)
	}
	return nil
}

// parseJSONObject decodes data into a fresh map, requiring one JSON object.
func parseJSONObject(raw string) (map[string]any, error) {
	var m map[string]any
	if err := decodeJSONStrict(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("%w: expected a JSON object", errStreamMalformed)
	}
	return m, nil
}

// encodeJSON marshals without HTML escaping so arguments and schemas the
// model produced ride exactly as validated; the wire is JSON either way.
func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// displayFilter holds back, from each streamed delta, the longest suffix that
// is still a proper prefix of a resolved secret, so a credential split over
// two deltas is redacted whole instead of leaking its pieces. The held tail
// is only flushed on a verified terminal; a failed stream discards it.
type displayFilter struct {
	secrets []string
	held    string
}

func newDisplayFilter(secrets []string) *displayFilter {
	return &displayFilter{secrets: secrets}
}

func (f *displayFilter) push(delta string) string {
	if f == nil {
		return delta
	}
	text := redactLiterals(f.held+delta, f.secrets)
	hold := 0
	for _, s := range f.secrets {
		for n := min(len(s)-1, len(text)); n > hold; n-- {
			if strings.HasSuffix(text, s[:n]) {
				hold = n
				break
			}
		}
	}
	for hold > 0 && !utf8.RuneStart(text[len(text)-hold]) {
		hold--
	}
	f.held = text[len(text)-hold:]
	return text[:len(text)-hold]
}

func (f *displayFilter) flush() string {
	if f == nil {
		return ""
	}
	out := f.held
	f.held = ""
	return out
}

// nativeImage is a validated inline image ready for a native wire.
type nativeImage struct {
	MIME string
	Data string // standard base64 payload without the data: prefix
}

var errInvalidImage = errors.New("invalid image: want data:image/{png,jpeg,gif,webp};base64 with canonical base64")

// parseNativeImage validates a data URL image locally; remote URLs are never
// fetched, only rejected.
func parseNativeImage(raw string) (*nativeImage, error) {
	media, payload, ok := strings.Cut(strings.TrimSpace(raw), ",")
	if !ok || !strings.HasPrefix(media, "data:image/") || !strings.HasSuffix(media, ";base64") {
		return nil, errInvalidImage
	}
	mime := strings.TrimPrefix(strings.TrimSuffix(media, ";base64"), "data:")
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return nil, errInvalidImage
	}
	if payload == "" || strings.ContainsAny(payload, " \t\r\n") || len(payload)%4 != 0 {
		return nil, errInvalidImage
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(payload)
	if err != nil || len(decoded) == 0 {
		return nil, errInvalidImage
	}
	if base64.StdEncoding.EncodeToString(decoded) != payload {
		return nil, errInvalidImage
	}
	if !matchesImageMagic(mime, decoded) {
		return nil, errInvalidImage
	}
	return &nativeImage{MIME: mime, Data: payload}, nil
}

func matchesImageMagic(mime string, b []byte) bool {
	switch mime {
	case "image/png":
		return len(b) >= 4 && bytes.Equal(b[:4], []byte{0x89, 'P', 'N', 'G'})
	case "image/jpeg":
		return len(b) >= 3 && b[0] == 0xff && b[1] == 0xd8 && b[2] == 0xff
	case "image/gif":
		return len(b) >= 4 && bytes.Equal(b[:4], []byte("GIF8"))
	case "image/webp":
		return len(b) >= 12 && bytes.Equal(b[:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP"))
	}
	return false
}

// thinkingBudget maps an effort to the thinking token budget native APIs use.
func thinkingBudget(effort string) int {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low":
		return 1024
	case "medium":
		return 4096
	case "high":
		return 8192
	case "max":
		return 16384
	}
	return 0
}

// providerCode keeps only an allowlisted error code for diagnostics.
var providerCodePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

func providerCode(raw string) string {
	raw = strings.TrimSpace(raw)
	if providerCodePattern.MatchString(raw) {
		return raw
	}
	return ""
}

// retryableStreamError wraps a provider error that is a capacity signal on a
// native protocol: worth sending again, and worth a fallback model.
type retryableStreamError struct{ *APIError }

func (e *retryableStreamError) Error() string { return e.APIError.Error() }

// Unwrap exposes the APIError so callers matching on it still see the
// status and code under the retry marker.
func (e *retryableStreamError) Unwrap() error { return e.APIError }

// transportError prepares a net/http failure for the caller: the URL a
// *url.Error echoes is cut to scheme://host/path (no userinfo, query or
// fragment, where a key or a signature may ride) and every credential the
// client knows is cut from the message. The original stays reachable to
// errors.Is/As through Unwrap.
func transportError(err error, redact func(string) string) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue != nil {
		// The caller keeps its error. The copy it gets back carries only
		// scheme, host and path of the URL: a url.Error echoes its URL on
		// every render, so userinfo and query never reach the transcript.
		// When the redactor found a credential in the original text, the
		// nested message names that with the redactor's own marker and
		// still unwraps to the cause for timeout and cancellation checks.
		trimmed := *ue
		if u, perr := url.Parse(trimmed.URL); perr == nil {
			trimmed.URL = u.Scheme + "://" + u.Host + u.EscapedPath()
		}
		if redact != nil {
			if msg := redact(err.Error()); msg != err.Error() {
				trimmed.Err = &redactedError{msg: credentialMarker(redact), err: ue.Err}
			}
		}
		return &trimmed
	}
	if redact != nil {
		if msg := redact(err.Error()); msg != err.Error() {
			return &redactedError{msg: msg, err: err}
		}
	}
	return err
}

// credentialMarker is the text a redactor writes in place of a secret,
// probed on a value it must rewrite; unknown, it is the generic marker.
func credentialMarker(redact func(string) string) string {
	const probe = "Bearer sk-secret"
	if r := redact(probe); r != probe {
		if i := strings.IndexByte(r, ' '); i >= 0 && i+1 < len(r) {
			return r[i+1:]
		}
	}
	return redactedMarker
}

// redactedError is a transport failure whose message had a credential
// cut out; the cause is unwrapped so timeout and cancellation checks still
// see the original.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// awsRegionFromEnv is the ambient region order for bedrock: the Lyon Business
// override, then the two standard AWS variables.
func awsRegionFromEnv(getenv func(string) string) string {
	for _, name := range []string{"LYON_BUSINESS_AWS_REGION", "AWS_REGION", "AWS_DEFAULT_REGION"} {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			return v
		}
	}
	return ""
}

// usageCounter reads a nonnegative integer field of a provider payload;
// absent stays absent so cumulative snapshots merge field by field.
type usageCounter struct {
	set bool
	n   int
}

func (u *usageCounter) from(raw any) {
	switch v := raw.(type) {
	case json.Number:
		if n, err := strconv.ParseInt(v.String(), 10, 64); err == nil && n >= 0 {
			u.set, u.n = true, int(min(n, 1<<62))
		}
	case float64:
		if v >= 0 && v == float64(int64(v)) {
			u.set, u.n = true, int(v)
		}
	}
}

func boolInt(set bool, n int) int {
	if set {
		return n
	}
	return 0
}

// normalizeUsage receives inclusive prompt tokens. Providers handle cache
// accounting and authoritative wire totals before or after this step.
func normalizeUsage(prompt, output, cached, reasoning int) Usage {
	completion := output + reasoning
	return Usage{
		PromptTokens:     prompt,
		CompletionTokens: completion,
		CachedTokens:     cached,
		ReasoningTokens:  reasoning,
		TotalTokens:      prompt + completion,
	}
}

func scanSSELines(data []byte, atEOF bool) (advance int, token []byte, err error) {
	i := bytes.IndexAny(data, "\r\n")
	if i < 0 {
		if atEOF && len(data) > 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	}
	advance = i + 1
	if data[i] == '\r' {
		if advance == len(data) && !atEOF {
			return 0, nil, nil
		}
		if advance < len(data) && data[advance] == '\n' {
			advance++
		}
	}
	return advance, data[:i], nil
}

func sseData(line string) string {
	line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "\ufeff"))
	data, ok := strings.CutPrefix(line, "data:")
	if !ok {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(data), "\ufeff"))
}

// Chat, Responses and Azure use one data record per line, unlike the
// multi-line events consumed by sseReader.
type openAIStream struct {
	*bufio.Scanner
	data string
	done bool
}

func newOpenAIStream(r io.Reader) *openAIStream {
	scanner := bufio.NewScanner(r)
	scanner.Split(scanSSELines)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	return &openAIStream{Scanner: scanner}
}
func (s *openAIStream) next() bool {
	for s.Scan() {
		switch s.data = sseData(s.Text()); s.data {
		case "":
			continue
		case "[DONE]":
			s.done = true
			return false
		default:
			return true
		}
	}
	return false
}
