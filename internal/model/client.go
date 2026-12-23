package model

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"

	"github.com/king-ly01/lyon-business/internal/osport"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/king-ly01/lyon-business/internal/i18n"
)

// QuotaError indicates a non-retryable quota or upstream account restriction error.
type QuotaError struct {
	Code    string
	Message string
	Advice  string
}

func (e *QuotaError) Error() string {
	if e.Advice != "" {
		return e.Advice
	}
	return fmt.Sprintf("quota error (%s): %s", e.Code, e.Message)
}

// APIError represents an HTTP error from the model provider.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("HTTP %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
}

// errStyle is what an upstream error is reported with: the interface language
// for advice, the key that must never appear in anything the error says, and
// the wider set of secrets a multi-provider attempt resolved.
type errStyle struct {
	lang    string
	apiKey  string
	secrets []string
}

func (c *Client) errStyle() errStyle {
	if c == nil {
		return errStyle{}
	}
	return errStyle{lang: c.Lang, apiKey: c.APIKey, secrets: c.secretSet()}
}

// redact strips every credential the style knows from upstream text.
func (s errStyle) redact(text string) string {
	if len(s.secrets) == 0 {
		return redactSecrets(text, s.apiKey)
	}
	return redactMany(text, s.secrets)
}

// ErrTruncatedStream indicates an upstream SSE stream ended prematurely without
// a terminal completion marker or completed status.
var ErrTruncatedStream = errors.New("upstream SSE stream truncated before completion")

const DefaultMaxRetries = 6

const (
	maxRetryDelay      = 16 * time.Second
	maxRetryAfterDelay = 30 * time.Second
)

type Client struct {
	fallback *fallbackPolicy
	// BaseURL is the legacy-normalized OpenAI root: trimmed and stripped of
	// the copied /chat/completions, /responses and /models suffixes.
	BaseURL string
	// RawBaseURL is the endpoint as configured, before suffix stripping. The
	// native routes strip only the suffixes of their own protocol from it.
	RawBaseURL        string
	APIKey            string
	API               string // selector: a label from APILabels, "auto" or blank
	Lang              string
	HTTPClient        *http.Client
	profile           string // saved profile name; scopes the native replay binding
	MaxRetries        int
	RetryBaseDelay    time.Duration
	StreamIdleTimeout time.Duration
	opts              Options

	// clock is the time a signed route dates its attempts with; nil means
	// the system clock. Tests freeze it to prove each attempt re-signs.
	clock func() time.Time

	// responsesUnsupported remembers a 404/405 from /responses so later calls
	// go straight to chat completions. It must not be copied by value, which
	// makes Client non-copyable too: clone with CloneWithMaxRetries.
	responsesUnsupported atomic.Bool
	discoveredV1         atomic.Bool
}

func NewClient(baseURL, apiKey, api, lang string) *Client {
	return &Client{
		RawBaseURL:        strings.TrimSpace(baseURL),
		BaseURL:           NormalizeBaseURL(baseURL),
		APIKey:            strings.TrimSpace(apiKey),
		API:               strings.ToLower(strings.TrimSpace(api)),
		Lang:              i18n.NormalizeLang(lang),
		HTTPClient:        &http.Client{Transport: newTransport(), CheckRedirect: refuseRedirect},
		MaxRetries:        DefaultMaxRetries,
		RetryBaseDelay:    500 * time.Millisecond,
		StreamIdleTimeout: parseIdleTimeout(osport.Getenv("MODEL_IDLE_SECS")),
	}
}

// now is the clock a signature is dated with.
func (c *Client) now() time.Time {
	if c != nil && c.clock != nil {
		return c.clock()
	}
	return time.Now()
}

// refuseRedirect keeps a credential on the endpoint it was configured for: a
// 3xx answer is reported as the failure it is, never followed.
func refuseRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// rawBase is the endpoint as configured, for clients built field by field
// as well as through NewClient.
func (c *Client) rawBase() string {
	if c == nil {
		return ""
	}
	if raw := strings.TrimSpace(c.RawBaseURL); raw != "" {
		return raw
	}
	return c.BaseURL
}

// secretSet lists the nonempty credentials this client resolved: the API
// key, and on a Bedrock route the AWS pair, the session token and the
// dedicated bearer token the route would sign or send with, read at the
// moment of the call as the signer reads them. Error text is scrubbed of
// every one of them, however short.
func (c *Client) secretSet() []string {
	if c == nil {
		return nil
	}
	var out []string
	if k := strings.TrimSpace(c.APIKey); k != "" {
		out = append(out, k)
	}
	if c.usesAWSCredentials() {
		if tok := strings.TrimSpace(os.Getenv(awsBearerTokenEnv)); tok != "" {
			out = append(out, tok)
		}
		out = append(out, c.awsCredentials().secrets()...)
	}
	return out
}

// usesAWSCredentials reports whether the client's protocol is Bedrock, the
// one route that may carry AWS credentials.
func (c *Client) usesAWSCredentials() bool {
	api, err := ResolveAPI(c.API, c.rawBase(), "")
	return err == nil && api == APIBedrock
}

// minSecretLen is the shortest credential the display and data channels
// treat as a literal: a shorter string cannot be told from prose, and
// stripping every occurrence would mangle the reply instead of protecting
// it. Error text keeps the unconditional rule above.
const minSecretLen = 8

// literalSecrets is secretSet limited to credentials long enough to match
// as literals: what the display filters hold and what a reply may not
// reflect into identifiers, arguments or signatures.
func (c *Client) literalSecrets() []string {
	var out []string
	for _, s := range c.secretSet() {
		if len(s) >= minSecretLen {
			out = append(out, s)
		}
	}
	return out
}

func parseIdleTimeout(raw string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || secs < 1 || secs > 3600 {
		return 300 * time.Second
	}
	return time.Duration(secs) * time.Second
}

// newTransport builds the connection pool every client dials through: the
// stdlib tuning with a wider per-host idle pool and TCP_NODELAY set explicitly,
// so streamed deltas never wait in the kernel on Nagle's algorithm.
func newTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetNoDelay(true)
			}
			return conn, nil
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: parseIdleTimeout(osport.Getenv("MODEL_IDLE_SECS")),
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// CloneWithMaxRetries returns a client for the same endpoint that retries at
// most maxRetries times, sharing the HTTP pool, the backoff base, the
// provider options and the remembered /responses availability. The fields
// are copied one by one because Client holds atomic flags and must not be
// copied by value.
func (c *Client) CloneWithMaxRetries(maxRetries int) *Client {
	if c == nil {
		return nil
	}
	clone := &Client{
		BaseURL:           c.BaseURL,
		RawBaseURL:        c.RawBaseURL,
		APIKey:            c.APIKey,
		API:               c.API,
		Lang:              c.Lang,
		HTTPClient:        c.HTTPClient,
		MaxRetries:        maxRetries,
		RetryBaseDelay:    c.RetryBaseDelay,
		StreamIdleTimeout: c.StreamIdleTimeout,
		opts:              c.opts.clone(),
		profile:           c.profile,
		clock:             c.clock,
	}
	clone.discoveredV1.Store(c.discoveredV1.Load())
	if c.responsesUnsupported.Load() {
		clone.responsesUnsupported.Store(true)
	}
	return clone
}

// NormalizeBaseURL trims whitespace/slashes and strips accidental endpoint suffixes.
func NormalizeBaseURL(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimRight(s, "/")
	suffixes := []string{
		"/chat/completions",
		"/responses",
		"/models",
	}
	for _, suf := range suffixes {
		if strings.HasSuffix(strings.ToLower(s), suf) {
			s = s[:len(s)-len(suf)]
			s = strings.TrimRight(s, "/")
		}
	}
	return s
}

func (c *Client) ReasoningSource(modelName string) string {
	if c == nil {
		return ""
	}
	u, err := url.Parse(c.ModelBase())
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	api, err := ResolveAPI(c.API, c.rawBase(), modelName)
	if err != nil {
		api = API(Protocol(c.API, modelName))
	}
	base := strings.ToLower(u.Scheme + "://" + u.Host + u.EscapedPath())
	return base + "|" + string(api) + "|" + strings.ToLower(strings.TrimSpace(modelName))
}

func isBareHostPath(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	p := strings.Trim(u.Path, "/")
	return p == ""
}

func (c *Client) retryLimit() int {
	return c.retryLimitForAttempt(false)
}

func (c *Client) retryLimitForAttempt(switching bool) int {
	if c == nil {
		return 0
	}
	retries := max(c.MaxRetries, 0)
	if switching {
		// Allow a second connection failure for fallback, subject to the env cap.
		retries = max(retries, 1)
	}
	limit, err := strconv.Atoi(strings.TrimSpace(os.Getenv("LYON_MAX_RETRIES")))
	if err == nil && limit >= 0 && limit <= DefaultMaxRetries {
		return min(retries, limit)
	}
	return retries
}

func (c *Client) retryDelay(attempt int, retryAfterHeader string) time.Duration {
	baseDelay := c.RetryBaseDelay
	if baseDelay <= 0 {
		baseDelay = 500 * time.Millisecond
	}
	return retryBackoff(baseDelay, attempt, retryAfterHeader)
}

type rateLimitKey struct{}

// WithRateLimitObserver sees even 429 responses absorbed by the retry loop.
func WithRateLimitObserver(ctx context.Context, notify func()) context.Context {
	return context.WithValue(ctx, rateLimitKey{}, notify)
}

func (c *Client) doAttemptWithRetry(
	ctx context.Context,
	buildReq func() (*http.Request, error),
	// consume reports the usage the attempt produced, if any, which settles
	// the hold the attempt has on the token budget.
	consume func(resp *http.Response) (retry bool, usage Usage, err error),
) error {
	switching, _ := ctx.Value(fallbackKey{}).(bool)
	waitForRetry := func(delay time.Duration) error {
		if b := turnBudget(ctx); b != nil {
			switch b.StopReason(true) {
			case "request_limit":
				return ErrRequestLimit
			case "token_limit":
				return ErrTokenLimit
			}
		}
		return sleepCtx(ctx, delay)
	}
	retries := c.retryLimitForAttempt(switching)
	failures := 0
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		req, err := buildReq()
		if err != nil {
			return err
		}
		// The attempt holds an estimate against the token cap until it is
		// answered, so requests running side by side cannot each spend what
		// the others have only reserved.
		held, err := turnBudget(ctx).admit(EstimateTokens(req.ContentLength))
		if err != nil {
			return err
		}
		resp, err := c.HTTPClient.Do(req)
		if err != nil {
			held.release()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var quota *QuotaError
			if errors.As(err, &quota) {
				return err
			}
			if switching && connectionError(err) {
				failures++
				if failures >= 2 {
					return &repeatedFailure{err}
				}

			} else {
				failures = 0
			}
			lastErr = err
			if attempt < retries {
				if err := waitForRetry(c.retryDelay(attempt, "")); err != nil {
					return err
				}
				continue
			}
			return transportError(lastErr, c.errStyle().redact)
		}
		// From here every read of the body, the error body of a non-2xx answer
		// included, waits no longer than the idle timeout for its next bytes: a
		// server that sends the headers and then stalls is answered with the
		// status's own retry or error, not held here for as long as it keeps the
		// connection open.
		resp.Body = &idleTimeoutReadCloser{body: resp.Body, timeout: c.idleTimeout()}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if resp.StatusCode == http.StatusTooManyRequests {
				if notify, ok := ctx.Value(rateLimitKey{}).(func()); ok {
					notify()
				}
			}
			bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
			_ = resp.Body.Close()
			held.release()

			parsedErr := c.parseHTTPError(resp.StatusCode, bodyBytes, resp.Header.Get("x-amzn-errortype"))
			var qErr *QuotaError
			if errors.As(parsedErr, &qErr) || (switching && limited(parsedErr)) {
				return parsedErr
			}

			failures = 0
			// A provider that names a capacity failure by code rather than
			// by status (AWS throttlingException) is retried like one.
			var retryable *retryableStreamError
			if (isTransientStatus(resp.StatusCode) || errors.As(parsedErr, &retryable)) && attempt < retries {
				lastErr = parsedErr
				if err := waitForRetry(c.retryDelay(attempt, resp.Header.Get("Retry-After"))); err != nil {
					return err
				}
				continue
			}
			return parsedErr
		}

		retry, usage, err := consume(resp)
		_ = resp.Body.Close()
		held.settle(usage)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if switching && retry && connectionError(err) {
			failures++
			if failures >= 2 {
				return &repeatedFailure{err}
			}

		} else {
			failures = 0
		}
		if retry && attempt < retries {
			lastErr = err
			if err := waitForRetry(c.retryDelay(attempt, "")); err != nil {
				return err
			}
			continue
		}
		return err
	}
	return transportError(lastErr, c.errStyle().redact)
}

// StreamProgress describes a single SSE attempt, independently of event delivery.
type StreamProgress uint8

const (
	ProgressReasoning StreamProgress = iota + 1
	ProgressOutput                   // first text or tool call
	ProgressEnd                      // disarm before flushing or waiting to retry
)

type streamProgress struct {
	notify func(StreamProgress)
	phase  StreamProgress
}

func (p *streamProgress) advance(phase StreamProgress) {
	if p != nil && p.notify != nil && phase > p.phase {
		p.phase = phase
		p.notify(phase)
	}
}

// streamEventGate buffers pre-text thinking/usage events during an attempt so
// retrying a truncated stream never leaks partial thinking into onEvent. Once
// text arrives (or the stream finishes cleanly), buffered events flush in order.
type streamEventGate struct {
	emitFn  func(StreamEvent)
	pending []StreamEvent
	flushed bool
}

func newStreamEventGate(onEvent func(StreamEvent)) *streamEventGate {
	return &streamEventGate{emitFn: onEvent}
}

func (g *streamEventGate) emit(ev StreamEvent) {
	if g.flushed || ev.Type == StreamText {
		g.flush()
		g.emitFn(ev)
		return
	}
	g.pending = append(g.pending, ev)
}

func (g *streamEventGate) flush() {
	if g.flushed {
		return
	}
	g.flushed = true
	for _, ev := range g.pending {
		g.emitFn(ev)
	}
	g.pending = nil
}

func isRetryableStreamErr(err error) bool {
	if err == nil {
		return false
	}
	var quota *QuotaError
	if errors.As(err, &quota) {
		return false
	}
	var committed *committedError
	if errors.As(err, &committed) {
		// Output was already shown from this attempt: a retry would repeat it.
		return false
	}
	var retryable *retryableStreamError
	if errors.As(err, &retryable) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, ErrTruncatedStream) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func checkTruncatedStream(sawTerminal bool, content, reasoning string, toolCalls []ToolCall, markerDesc string) error {
	if sawTerminal {
		return nil
	}
	toolCallBytes := 0
	for _, tc := range toolCalls {
		toolCallBytes += len(tc.Function.Name) + len(tc.Function.Arguments)
	}
	if content != "" || reasoning != "" || len(toolCalls) > 0 {
		return fmt.Errorf(
			"%w: received %d bytes of content, %d bytes of reasoning, and %d tool_calls (%d bytes) without %s",
			ErrTruncatedStream, len(content), len(reasoning), len(toolCalls), toolCallBytes, markerDesc,
		)
	}
	return fmt.Errorf("%w: stream ended without %s", ErrTruncatedStream, markerDesc)
}

// decodeSSEJSON parses one non-empty SSE data frame into dst.
// Wrapping ErrTruncatedStream lets mid-frame disconnects retry when unflushed.
func decodeSSEJSON(data string, dst any) error {
	if err := json.Unmarshal([]byte(data), dst); err != nil {
		return fmt.Errorf("%w: malformed SSE event JSON: %v", ErrTruncatedStream, err)
	}
	return nil
}

type responsesEventResponse struct {
	Status            string          `json:"status"`
	Error             json.RawMessage `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Usage *Usage `json:"usage"`
}

func (r *responsesEventResponse) nonTerminalDetails() (status, reason string, failed bool) {
	if r == nil {
		return "", "", false
	}
	status = strings.ToLower(strings.TrimSpace(r.Status))
	if r.IncompleteDetails != nil {
		reason = strings.TrimSpace(r.IncompleteDetails.Reason)
	}
	switch status {
	case "incomplete", "failed", "canceled", "cancelled":
		failed = true
	}
	return status, reason, failed
}

func responsesTruncatedEventError(style errStyle, eventType, status, reason, code, msg string) error {
	detail := eventType
	if status != "" && !strings.Contains(detail, status) {
		detail += " (" + status + ")"
	}
	// The reason is upstream text like code and message: a provider that
	// echoes the request would otherwise put the key into the error.
	reason = style.redact(strings.TrimSpace(reason))
	if reason != "" {
		detail += ": " + reason
	}
	code = style.redact(strings.TrimSpace(code))
	msg = style.redact(strings.TrimSpace(msg))
	switch {
	case code != "" && msg != "":
		detail += " (" + code + ": " + msg + ")"
	case code != "":
		detail += " (" + code + ")"
	case msg != "":
		detail += " (" + msg + ")"
	}
	return fmt.Errorf("%w: responses stream ended with %s", ErrTruncatedStream, detail)
}

type idleTimeoutReadCloser struct {
	body            io.ReadCloser
	timeout         time.Duration
	mu              sync.Mutex
	timer           *time.Timer
	closed, expired bool
}

func (r *idleTimeoutReadCloser) Read(p []byte) (int, error) {
	r.mu.Lock()
	// The timer closes the body after it expires, so a read that lands after
	// both must report the deadline rather than the close it caused.
	if r.expired {
		r.mu.Unlock()
		return 0, os.ErrDeadlineExceeded
	}
	if r.closed {
		r.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	var timer *time.Timer
	timer = time.AfterFunc(r.timeout, func() {
		r.mu.Lock()
		if r.timer != timer {
			r.mu.Unlock()
			return
		}
		r.expired = true
		r.mu.Unlock()
		_ = r.Close()
	})
	r.timer = timer
	r.mu.Unlock()
	n, err := r.body.Read(p)
	r.mu.Lock()
	timer.Stop()
	r.timer = nil
	if r.expired {
		err = os.ErrDeadlineExceeded
	}
	r.mu.Unlock()
	return n, err
}

func (r *idleTimeoutReadCloser) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	r.mu.Unlock()
	return r.body.Close()
}

// idleTimeout is how long a read of a response body may wait for its next bytes:
// the stream setting, or for a client built without one the environment, whose
// default is five minutes.
func (c *Client) idleTimeout() time.Duration {
	if c.StreamIdleTimeout > 0 {
		return c.StreamIdleTimeout
	}
	return parseIdleTimeout(osport.Getenv("MODEL_IDLE_SECS"))
}

func (c *Client) doStreamWithRetry(
	ctx context.Context,
	buildReq func() (*http.Request, error),
	parseResp func(resp *http.Response, onEvent func(StreamEvent)) (*ChatResponse, error),
	onEvent func(StreamEvent),
	source string,
) (*ChatResponse, error) {
	var result *ChatResponse
	err := c.doAttemptWithRetry(ctx, buildReq, func(resp *http.Response) (bool, Usage, error) {
		var gate *streamEventGate
		// base is where a filtered event lands: the gate, or nothing when
		// the caller takes no events. Tails and the usage event go there
		// directly, so nothing passes the display filter twice.
		var base func(StreamEvent)
		if onEvent != nil {
			gate = newStreamEventGate(onEvent)
			base = gate.emit
		}
		// Every route releases text and thinking through a display filter
		// that holds back a tail which may be the start of a credential
		// split over two deltas; only a verified terminal releases it. The
		// usage event waits behind that tail so it stays the last event.
		secrets := c.literalSecrets()
		var text, thinking *displayFilter
		var deferred *StreamEvent
		emit := base
		if base != nil && len(secrets) > 0 {
			text, thinking = newDisplayFilter(secrets), newDisplayFilter(secrets)
			emit = func(ev StreamEvent) {
				var out string
				switch ev.Type {
				case StreamText:
					out = text.push(ev.Delta)
				case StreamThinking:
					out = thinking.push(ev.Delta)
				case StreamUsage:
					copied := ev
					deferred = &copied
					return
				default:
					base(ev)
					return
				}
				if out != "" {
					base(StreamEvent{Type: ev.Type, Delta: out})
				}
			}
		}
		budget := turnBudget(ctx)
		var reported Usage
		if budget != nil && budget.limited {
			forward := emit
			emit = func(ev StreamEvent) {
				if ev.Usage != nil {
					reported = *ev.Usage
				}
				if forward != nil {
					forward(ev)
				}
			}
		}
		res, err := parseResp(resp, emit)
		if res != nil && res.Usage != (Usage{}) {
			reported = res.Usage
		}
		if err != nil {
			retry := isRetryableStreamErr(err) && (gate == nil || !gate.flushed)
			return retry, reported, err
		}
		if res != nil {
			// A credential reflected into a call would run or persist
			// verbatim: the reply is refused, never rewritten.
			if err := rejectReflectedCalls(c, res.ToolCalls); err != nil {
				return false, reported, err
			}
			res.Content = redactLiterals(res.Content, secrets)
			res.ReasoningContent = redactLiterals(res.ReasoningContent, secrets)
		}
		if text != nil {
			// The held tails bypass the filter, which would hold them again.
			if tail := text.flush(); tail != "" {
				base(StreamEvent{Type: StreamText, Delta: tail})
			}
			if tail := thinking.flush(); tail != "" {
				base(StreamEvent{Type: StreamThinking, Delta: tail})
			}
			// A failed stream never reports usage; the gate drops it with
			// the other pending events, so it is only released here.
			if deferred != nil {
				if budget != nil && budget.limited {
					reported = *deferred.Usage
				}
				base(*deferred)
			}
		}
		if gate != nil {
			gate.flush()
		}
		if res != nil {
			res.ReasoningSource = source
		}
		result = res
		return false, reported, nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func retryBackoff(base time.Duration, attempt int, retryAfterHeader string) time.Duration {
	d := max(base, 0)
	for ; attempt > 0 && d > 0 && d < maxRetryDelay; attempt-- {
		d *= 2
	}
	d = min(d, maxRetryDelay)
	header := strings.TrimSpace(retryAfterHeader)
	if header == "" {
		return d
	}
	if secs, err := strconv.ParseUint(header, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		secs = min(secs, uint64(maxRetryAfterDelay/time.Second))
		return max(d, time.Duration(secs)*time.Second)
	}
	if at, err := http.ParseTime(header); err == nil {
		return max(d, min(time.Until(at), maxRetryAfterDelay))
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// isTransientStatus reports the statuses a provider fails with and recovers
// from by itself, so the same request is worth sending again. 529 is the
// Anthropic overloaded answer.
func isTransientStatus(code int) bool {
	switch code {
	case http.StatusInternalServerError, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, 529:
		return true
	default:
		return false
	}
}

// parseHTTPError reads the provider's error document: OpenAI's error object,
// a bare string, Anthropic's top-level type, Gemini's status, Azure's
// innererror, or the AWS type (__type after the last #, or the
// x-amzn-errortype header before the first :). Whatever it says about the
// request comes back without a credential; a body that is not an error
// document yields at most a short plain sentence, never itself.
func (c *Client) parseHTTPError(status int, body []byte, awsErrType string) error {
	style := c.errStyle()
	var payload struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
		Code    json.RawMessage `json:"code"`
		Type    string          `json:"type"`
		Status  string          `json:"status"`
		AWSType string          `json:"__type"`
	}
	_ = json.Unmarshal(body, &payload)
	if payload.Message == "" && len(payload.Error) == 0 {
		payload.Message = safeLegacyMessage(string(body), style.secrets)
	}
	err := classifyError(status, payload.Error, errorCode(payload.Code), payload.Message, style)
	// The AWS type names the failure behind a coral namespace (__type
	// after the last #) or in the x-amzn-errortype header (before the
	// first :); it fills an otherwise unnamed code.
	awsCode := awsExceptionType(payload.AWSType)
	if awsCode == "" {
		awsCode = awsExceptionType(awsErrType)
	}
	if apiErr, ok := err.(*APIError); ok && apiErr.Code == "" {
		switch {
		case awsCode != "":
			apiErr.Code = style.redact(awsCode)
		case payload.Type != "" && payload.Type != "error":
			// A provider that names the failure only at the top level:
			// Anthropic's type or Gemini's status.
			apiErr.Code = redactSecrets(payload.Type, style.apiKey)
		case payload.Status != "":
			apiErr.Code = redactSecrets(payload.Status, style.apiKey)
		}
	}
	// An AWS capacity failure named by code is worth sending again whatever
	// status it arrived with: the classification an in-stream exception
	// frame receives.
	if apiErr, ok := err.(*APIError); ok && awsRetryableException(awsCode) {
		return &retryableStreamError{APIError: apiErr}
	}
	return err
}

func errorCode(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	var code string
	if len(raw) > 0 && json.Unmarshal(raw, &code) != nil {
		return string(raw)
	}
	return code
}

func parseStreamError(raw json.RawMessage, style errStyle) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	return classifyError(http.StatusOK, raw, "", string(raw), style)
}

// classifyError turns an upstream error payload into an APIError or, when it
// names a quota problem, a QuotaError with localized advice. Whatever it says
// about the request comes back without the key or any other credential: an
// upstream that echoes the request must not put them into the error.
func classifyError(status int, raw json.RawMessage, code, msg string, style errStyle) error {
	var detail struct {
		Message    string          `json:"message"`
		Type       string          `json:"type"`
		Code       json.RawMessage `json:"code"`
		Status     string          `json:"status"`
		InnerError *struct {
			Code string `json:"code"`
		} `json:"innererror"`
	}
	if len(raw) > 0 && raw[0] == '"' {
		_ = json.Unmarshal(raw, &msg)
	} else if len(raw) > 0 {
		_ = json.Unmarshal(raw, &detail)
		if value := errorCode(detail.Code); value != "" && detail.Status == "" {
			code = value
		} else if detail.Status != "" {
			// Gemini names the failure in status; its code only repeats
			// the HTTP status.
			code = detail.Status
		} else if detail.Type != "" {
			code = detail.Type
		} else if detail.InnerError != nil && detail.InnerError.Code != "" {
			code = detail.InnerError.Code
		}
		if detail.Message != "" {
			msg = detail.Message
		}
	}
	code = style.redact(code)
	msg = style.redact(msg)

	lowerAll := strings.ToLower(code + " " + detail.Type + " " + msg)
	quotaTokens := []string{
		"upstream_account_restricted",
		"quota_exhausted", "quota exceeded", "quota_exceeded", "insufficient quota", "insufficient balance", "额度不足", "余额不足", "配额耗尽",
		"insufficient_quota",
		"insufficient_balance",
		"billing_hard_limit_reached",
		"exceeded your current quota",
	}
	for _, tok := range quotaTokens {
		if strings.Contains(lowerAll, tok) {
			reason := code
			if reason == "" {
				reason = tok
			}
			return &QuotaError{Code: reason, Message: msg, Advice: i18n.T(style.lang, "quota_error_advice", reason)}
		}
	}

	return &APIError{
		StatusCode: status,
		Code:       code,
		Message:    msg,
	}
}

func (c *Client) setHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
}

// Protocol is the legacy selector helper for callers that only know the
// OpenAI protocols: an explicit chat/responses wins, else the model family.
// Native families are resolved by ResolveAPI, never from a model name.
func Protocol(api, id string) string {
	if api = strings.ToLower(strings.TrimSpace(api)); api != "" && api != "auto" {
		return api
	}
	return string(openAIFamily(id))
}

// AdoptV1 records only a path decision; discovery cannot override the origin.
func (c *Client) AdoptV1(v1 bool) {
	c.discoveredV1.Store(v1 && isBareHostPath(NormalizeBaseURL(c.BaseURL)))
}
func (c *Client) ModelBase() string {
	base := NormalizeBaseURL(c.BaseURL)
	if c.discoveredV1.Load() {
		return base + "/v1"
	}
	return base
}

// ListModels discovers available models on the client's route: the OpenAI
// protocols list <base>/models, retrying <base>/v1/models on 404 for bare
// hosts; the native protocols page through their own endpoint; Azure has
// no listing and says so without any HTTP.
func (c *Client) ListModels(ctx context.Context) ([]ModelInfo, error) {
	api, err := ResolveAPI(c.API, c.rawBase(), "")
	if err != nil {
		return nil, err
	}
	switch api {
	case APIAnthropic, APIGemini, APIOllama, APIBedrock:
		return nativeAdapters[api].list(c, ctx)
	case APIAzure, APIAzureResponses:
		return nil, ErrUnsupportedList
	}
	base := NormalizeBaseURL(c.BaseURL)
	models, err := c.fetchModelsURL(ctx, base+"/models")
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound && isBareHostPath(base) {
			models, err = c.fetchModelsURL(ctx, base+"/v1/models")
			if err == nil && len(models) > 0 {
				c.AdoptV1(true)
			}
			return models, err
		}
		return nil, err
	}
	if len(models) > 0 {
		c.AdoptV1(false)
	}
	return models, nil
}

func (c *Client) fetchModelsURL(ctx context.Context, endpoint string) ([]ModelInfo, error) {
	var models []ModelInfo
	err := c.doAttemptWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		c.setHeaders(req)
		return req, nil
	}, func(resp *http.Response) (bool, Usage, error) {
		var out struct {
			Data []ModelInfo `json:"data"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&out); err != nil {
			return false, Usage{}, fmt.Errorf("decode models response: %w", err)
		}
		sort.Slice(out.Data, func(i, j int) bool {
			return out.Data[i].ID < out.Data[j].ID
		})
		models = out.Data
		return false, Usage{}, nil
	})
	if err != nil {
		return nil, err
	}
	return models, nil
}

// streamOnce streams one completion on the protocol the client resolves for
// req.Model: the explicit selector, else the endpoint and model family.
//
// OpenAI-compatible providers without a /responses endpoint answer it with
// 404 or 405. On the OpenAI protocols such an answer is remembered on the
// client and falls back to chat completions at once; every later call on
// this client skips /responses. A native or Azure route never falls through
// to another protocol: its errors are final.
func (c *Client) streamOnce(ctx context.Context, req ChatRequest, onEvent func(StreamEvent), progress func(StreamProgress)) (*ChatResponse, error) {
	api, err := c.ResolvedAPI(req.Model)
	if err != nil {
		return nil, err
	}
	switch api {
	case APIResponses:
		if !c.responsesUnsupported.Load() {
			resp, err := c.streamResponses(ctx, req, onEvent, progress)
			if !isResponsesUnsupported(err) {
				return resp, err
			}
			c.responsesUnsupported.Store(true)
		}
		return c.streamChatCompletions(ctx, req, onEvent, progress)
	case APIChat:
		return c.streamChatCompletions(ctx, req, onEvent, progress)
	case APIAzure:
		return c.streamAzure(ctx, req, APIAzure, onEvent, progress)
	case APIAzureResponses:
		return c.streamAzure(ctx, req, APIAzureResponses, onEvent, progress)
	case APIAnthropic, APIGemini, APIOllama, APIBedrock:
		return c.streamNative(ctx, req, api, onEvent, progress)
	}
	return nil, errNoNativeRoute
}

// postStream sends one serialized body through the shared retry pipeline and
// decodes the answer with parse. Every attempt posts the same bytes from a
// fresh reader with the client's OpenAI-compatible headers.
func (c *Client) postStream(ctx context.Context, endpoint string, payload []byte, parse func(resp *http.Response, emit func(StreamEvent)) (*ChatResponse, error), onEvent func(StreamEvent), source string) (*ChatResponse, error) {
	return c.doStreamWithRetry(ctx, func() (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		c.setHeaders(httpReq)
		return httpReq, nil
	}, parse, onEvent, source)
}

// parseChatAnswer decodes a Chat Completions answer: SSE by default, or the
// whole JSON message a non-streaming provider returns.
func (c *Client) parseChatAnswer(resp *http.Response, emit func(StreamEvent), progress func(StreamProgress)) (*ChatResponse, error) {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") && !strings.Contains(ct, "text/event-stream") {
		return parseNonStreamingChatWith(limitedBody(resp.Body), emit, c.errStyle())
	}
	return parseChatStream(resp.Body, emit, c.errStyle(), &streamProgress{notify: progress})
}

// isResponsesUnsupported reports whether err is the APIError a provider
// returns when it does not implement /responses.
func isResponsesUnsupported(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusMethodNotAllowed
}

// reasoningEffort returns the effort to send on the wire, or "" when the
// request leaves it unset or asks for none.
func (r ChatRequest) reasoningEffort() string {
	effort := strings.ToLower(strings.TrimSpace(r.ReasoningEffort))
	if effort == "none" {
		return ""
	}
	return effort
}

func (c *Client) streamChatCompletions(ctx context.Context, req ChatRequest, onEvent func(StreamEvent), progress func(StreamProgress)) (*ChatResponse, error) {
	source := c.ReasoningSource(req.Model)
	payload, err := buildChatBody(req, source)
	if err != nil {
		return nil, err
	}
	return c.postStream(ctx, c.ModelBase()+"/chat/completions", payload, func(resp *http.Response, emit func(StreamEvent)) (*ChatResponse, error) {
		return c.parseChatAnswer(resp, emit, progress)
	}, onEvent, source)
}

// chatBodyMap builds the Chat Completions request as a map, so the Azure
// chat route can drop the model the deployment path already names. source
// is the identity reasoning_content is replayed to.
//
// Wire messages are built field by field: lyon_thinking, lyon_elapsed_ms,
// lyon_native and reasoning_source are local bookkeeping and never leave the
// process. Only reasoning_content is replayed, and only to the source that
// produced it.
func chatBodyMap(req ChatRequest, source string) (map[string]any, error) {
	wireMsgs := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		wm := map[string]any{
			"role": m.Role,
		}
		if len(m.ContentParts) > 0 {
			wm["content"] = m.ContentParts
		} else if m.Content != "" || len(m.ToolCalls) == 0 {
			wm["content"] = m.Content
		}
		if m.ReasoningContent != "" && m.ReasoningSource != "" && m.ReasoningSource == source {
			wm["reasoning_content"] = m.ReasoningContent
		}
		if len(m.ToolCalls) > 0 {
			wm["tool_calls"] = m.ToolCalls
		}
		if m.ToolCallID != "" {
			wm["tool_call_id"] = m.ToolCallID
		}
		if m.Name != "" && m.Role != "tool" {
			wm["name"] = m.Name
		}
		wireMsgs = append(wireMsgs, wm)
	}

	bodyMap := map[string]any{
		"model":    req.Model,
		"messages": wireMsgs,
		"stream":   true,
		"stream_options": map[string]any{
			"include_usage": true,
		},
	}
	if req.probeTokens > 0 {
		bodyMap["max_tokens"] = req.probeTokens
	}
	if len(req.Tools) > 0 {
		bodyMap["tools"] = req.Tools
	}
	if req.Temperature != nil {
		bodyMap["temperature"] = *req.Temperature
	}
	if effort := req.reasoningEffort(); effort != "" {
		bodyMap["reasoning_effort"] = effort
	}
	return bodyMap, nil
}

// buildChatBody serializes the Chat Completions request.
func buildChatBody(req ChatRequest, source string) ([]byte, error) {
	bodyMap, err := chatBodyMap(req, source)
	if err != nil {
		return nil, err
	}
	return json.Marshal(bodyMap)
}

func parseNonStreamingChat(r io.Reader, onEvent func(StreamEvent)) (*ChatResponse, error) {
	return parseNonStreamingChatWith(r, onEvent, errStyle{})
}

func parseNonStreamingChatWith(r io.Reader, onEvent func(StreamEvent), style errStyle) (*ChatResponse, error) {
	var raw struct {
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			Message Message `json:"message"`
		} `json:"choices"`
		Usage Usage `json:"usage"`
	}
	br := bufio.NewReader(r)
	if prefix, _ := br.Peek(3); string(prefix) == "\ufeff" {
		_, _ = br.Discard(3)
	}
	if err := json.NewDecoder(br).Decode(&raw); err != nil {
		return nil, err
	}
	if err := parseStreamError(raw.Error, style); err != nil {
		return nil, err
	}
	res := &ChatResponse{Usage: raw.Usage}
	if len(raw.Choices) > 0 {
		m := raw.Choices[0].Message
		res.Content = m.Content
		res.ReasoningContent = m.ReasoningContent
		res.ToolCalls = m.ToolCalls
		if onEvent != nil {
			if m.ReasoningContent != "" {
				onEvent(StreamEvent{Type: StreamThinking, Delta: m.ReasoningContent})
			}
			if m.Content != "" {
				onEvent(StreamEvent{Type: StreamText, Delta: m.Content})
			}
		}
	}
	if onEvent != nil && res.Usage.TotalTokens > 0 {
		u := res.Usage
		onEvent(StreamEvent{Type: StreamUsage, Usage: &u})
	}
	return res, nil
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

func parseChatSSE(r io.Reader, onEvent func(StreamEvent)) (*ChatResponse, error) {
	return parseChatSSEWithLang(r, onEvent, "")
}

func parseChatSSEWithLang(r io.Reader, onEvent func(StreamEvent), lang string) (*ChatResponse, error) {
	return parseChatStream(r, onEvent, errStyle{lang: lang}, nil)
}

func parseChatStream(r io.Reader, onEvent func(StreamEvent), style errStyle, progress *streamProgress) (*ChatResponse, error) {
	defer progress.advance(ProgressEnd)
	scanner := bufio.NewScanner(r)
	scanner.Split(scanSSELines)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)

	var contentBuf strings.Builder
	var reasonBuf strings.Builder
	toolMap := make(map[int]*ToolCall)
	var usage Usage
	sawDone := false
	sawFinishReason := false

	for scanner.Scan() {
		data := sseData(scanner.Text())
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			sawDone = true
			break
		}

		var chunk struct {
			Error   json.RawMessage `json:"error"`
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					FinishReason     string `json:"finish_reason"`
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *Usage `json:"usage"`
		}
		if err := decodeSSEJSON(data, &chunk); err != nil {
			return nil, err
		}
		if err := parseStreamError(chunk.Error, style); err != nil {
			return nil, err
		}
		if chunk.Usage != nil {
			usage = *chunk.Usage
			if onEvent != nil {
				u := usage
				onEvent(StreamEvent{Type: StreamUsage, Usage: &u})
			}
		}
		for _, ch := range chunk.Choices {
			if strings.TrimSpace(ch.FinishReason) != "" || strings.TrimSpace(ch.Delta.FinishReason) != "" {
				sawFinishReason = true
			}
			reason := ch.Delta.ReasoningContent
			if reason == "" {
				reason = ch.Delta.Reasoning
			}
			if reason != "" {
				progress.advance(ProgressReasoning)
				reasonBuf.WriteString(reason)
				if onEvent != nil {
					onEvent(StreamEvent{Type: StreamThinking, Delta: reason})
				}
			}
			if ch.Delta.Content != "" || len(ch.Delta.ToolCalls) > 0 {
				progress.advance(ProgressOutput)
			}
			if ch.Delta.Content != "" {
				contentBuf.WriteString(ch.Delta.Content)
				if onEvent != nil {
					onEvent(StreamEvent{Type: StreamText, Delta: ch.Delta.Content})
				}
			}
			for _, tc := range ch.Delta.ToolCalls {
				existing, ok := toolMap[tc.Index]
				if !ok {
					existing = &ToolCall{Type: "function"}
					toolMap[tc.Index] = existing
				}
				if tc.ID != "" {
					existing.ID = tc.ID
				}
				if tc.Type != "" {
					existing.Type = tc.Type
				}
				if tc.Function.Name != "" {
					existing.Function.Name += tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					existing.Function.Arguments += tc.Function.Arguments
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	indices := make([]int, 0, len(toolMap))
	for idx := range toolMap {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	toolCalls := make([]ToolCall, 0, len(indices))
	for _, idx := range indices {
		tc := *toolMap[idx]
		if tc.ID == "" {
			tc.ID = fmt.Sprintf("call_%d", idx)
		}
		toolCalls = append(toolCalls, tc)
	}

	content := contentBuf.String()
	reasoning := reasonBuf.String()
	if err := checkTruncatedStream(sawDone || sawFinishReason, content, reasoning, toolCalls, "finish_reason or [DONE]"); err != nil {
		return nil, err
	}

	return &ChatResponse{
		Content:          content,
		ReasoningContent: reasoning,
		ToolCalls:        toolCalls,
		Usage:            usage,
	}, nil
}

// streamResponses implements OpenAI Responses API (/responses) SSE streaming.
// Like the chat wire, the input is built field by field so the local-only
// message fields (lyon_thinking, lyon_elapsed_ms, lyon_native,
// reasoning_source) stay home; previous reasoning is not replayed on this
// API at all.
func (c *Client) streamResponses(ctx context.Context, req ChatRequest, onEvent func(StreamEvent), progress func(StreamProgress)) (*ChatResponse, error) {
	payload, err := buildResponsesBody(req)
	if err != nil {
		return nil, err
	}
	return c.postStream(ctx, c.ModelBase()+"/responses", payload, func(resp *http.Response, emit func(StreamEvent)) (*ChatResponse, error) {
		return parseResponsesStream(resp.Body, emit, c.errStyle(), &streamProgress{notify: progress})
	}, onEvent, c.ReasoningSource(req.Model))
}

// responsesBodyMap builds the Responses API request as a map, so the Azure
// Responses route can carry it with its own model field. Only the contiguous
// leading system messages ride as instructions: the first message of another
// role ends the prefix, and a system message later in the history (a
// compaction summary) keeps its place as a developer item. input[] never
// carries role "system".
func responsesBodyMap(req ChatRequest) (map[string]any, error) {
	inputItems := make([]map[string]any, 0, len(req.Messages))
	var instructions []string
	leading := true
	for _, m := range req.Messages {
		if leading && m.Role == "system" {
			if m.Content != "" {
				instructions = append(instructions, m.Content)
			}
			continue
		}
		leading = false
		switch m.Role {
		case "system":
			if strings.TrimSpace(m.Content) != "" {
				inputItems = append(inputItems, map[string]any{
					"role":    "developer",
					"content": m.Content,
				})
			}
		case "tool":
			inputItems = append(inputItems, map[string]any{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  m.Content,
			})
		case "assistant":
			if m.Content != "" {
				inputItems = append(inputItems, map[string]any{
					"role":    "assistant",
					"content": m.Content,
				})
			}
			for _, tc := range m.ToolCalls {
				inputItems = append(inputItems, map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Function.Name,
					"arguments": tc.Function.Arguments,
				})
			}
		default:
			if len(m.ContentParts) > 0 {
				parts := make([]map[string]any, 0, len(m.ContentParts))
				for _, cp := range m.ContentParts {
					switch cp.Type {
					case "image_url":
						if cp.ImageURL != nil && cp.ImageURL.URL != "" {
							parts = append(parts, map[string]any{
								"type":      "input_image",
								"image_url": cp.ImageURL.URL,
							})
						}
					default:
						if cp.Text != "" {
							parts = append(parts, map[string]any{
								"type": "input_text",
								"text": cp.Text,
							})
						}
					}
				}
				inputItems = append(inputItems, map[string]any{
					"role":    m.Role,
					"content": parts,
				})
			} else {
				inputItems = append(inputItems, map[string]any{
					"role":    m.Role,
					"content": m.Content,
				})
			}
		}
	}

	respTools := make([]map[string]any, 0, len(req.Tools))
	for _, t := range req.Tools {
		respTools = append(respTools, map[string]any{
			"type":        "function",
			"name":        t.Function.Name,
			"description": t.Function.Description,
			"parameters":  t.Function.Parameters,
		})
	}

	bodyMap := map[string]any{
		"model":  req.Model,
		"input":  inputItems,
		"store":  false,
		"stream": true,
	}
	if req.probeTokens > 0 {
		bodyMap["max_output_tokens"] = max(16, req.probeTokens)
	}
	if len(instructions) > 0 {
		bodyMap["instructions"] = strings.Join(instructions, "\n\n")
	}
	if len(respTools) > 0 {
		bodyMap["tools"] = respTools
	}
	if effort := req.reasoningEffort(); effort != "" {
		bodyMap["reasoning"] = map[string]any{"effort": effort, "summary": "auto"}
	}
	if sessionID := strings.TrimSpace(req.SessionID); sessionID != "" {
		bodyMap["prompt_cache_key"] = "lyon-business:" + sessionID
	}
	return bodyMap, nil
}

func buildResponsesBody(req ChatRequest) ([]byte, error) {
	bodyMap, err := responsesBodyMap(req)
	if err != nil {
		return nil, err
	}
	return json.Marshal(bodyMap)
}

func parseResponsesSSE(r io.Reader, onEvent func(StreamEvent)) (*ChatResponse, error) {
	return parseResponsesSSEWithLang(r, onEvent, "")
}

func parseResponsesSSEWithLang(r io.Reader, onEvent func(StreamEvent), lang string) (*ChatResponse, error) {
	return parseResponsesStream(r, onEvent, errStyle{lang: lang}, nil)
}

func parseResponsesStream(r io.Reader, onEvent func(StreamEvent), style errStyle, progress *streamProgress) (*ChatResponse, error) {
	defer progress.advance(ProgressEnd)
	scanner := bufio.NewScanner(r)
	scanner.Split(scanSSELines)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)

	var contentBuf strings.Builder
	var reasonBuf strings.Builder
	toolByItemID := make(map[string]*ToolCall)
	toolByIndex := make(map[int]*ToolCall)
	var toolOrder []string
	var usage Usage
	sawDone := false
	sawCompleted := false

	for scanner.Scan() {
		data := sseData(scanner.Text())
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			sawDone = true
			break
		}

		var ev struct {
			Error       json.RawMessage `json:"error"`
			Type        string          `json:"type"`
			Code        string          `json:"code"`
			Message     string          `json:"message"`
			Delta       string          `json:"delta"`
			OutputIndex *int            `json:"output_index"`
			Arguments   string          `json:"arguments"`
			ItemID      string          `json:"item_id"`
			Item        *struct {
				ID        string `json:"id"`
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"item"`
			Response *responsesEventResponse `json:"response"`
		}
		if err := decodeSSEJSON(data, &ev); err != nil {
			return nil, err
		}
		if err := parseStreamError(ev.Error, style); err != nil {
			return nil, err
		}
		if ev.Response != nil {
			if err := parseStreamError(ev.Response.Error, style); err != nil {
				return nil, err
			}
		}

		switch ev.Type {
		case "response.output_text.delta":
			if ev.Delta != "" {
				progress.advance(ProgressOutput)
			}
			contentBuf.WriteString(ev.Delta)
			if onEvent != nil && ev.Delta != "" {
				onEvent(StreamEvent{Type: StreamText, Delta: ev.Delta})
			}
		case "response.reasoning_summary_text.delta", "response.reasoning.delta", "response.reasoning_text.delta":
			if ev.Delta != "" {
				progress.advance(ProgressReasoning)
			}
			reasonBuf.WriteString(ev.Delta)
			if onEvent != nil && ev.Delta != "" {
				onEvent(StreamEvent{Type: StreamThinking, Delta: ev.Delta})
			}
		case "response.output_item.added", "response.output_item.done":
			if ev.Item != nil && ev.Item.Type == "function_call" {
				progress.advance(ProgressOutput)
				id := ev.Item.CallID
				if id == "" {
					id = ev.Item.ID
				}
				tc := &ToolCall{
					ID:   id,
					Type: "function",
					Function: FunctionCall{
						Name:      ev.Item.Name,
						Arguments: ev.Item.Arguments,
					},
				}
				key := ev.Item.ID
				if key == "" {
					key = id
				}
				existing := toolByItemID[key]
				if existing == nil && ev.OutputIndex != nil && ev.Type == "response.output_item.done" {
					existing = toolByIndex[*ev.OutputIndex]
				}
				if existing != nil {
					if ev.Item.Arguments != "" {
						existing.Function.Arguments = ev.Item.Arguments
					}
					if ev.Item.Name != "" {
						existing.Function.Name = ev.Item.Name
					}
					if ev.Item.CallID != "" {
						existing.ID = ev.Item.CallID
					}
					continue
				}
				if key == "" {
					return nil, errors.New("missing response tool ID")
				}
				toolByItemID[key] = tc
				if ev.OutputIndex != nil {
					toolByIndex[*ev.OutputIndex] = tc
				}
				toolOrder = append(toolOrder, key)
			}
		case "response.function_call_arguments.delta", "response.function_call_arguments.done":
			tc := toolByItemID[ev.ItemID]
			if tc == nil && ev.OutputIndex != nil {
				tc = toolByIndex[*ev.OutputIndex]
			}
			if tc == nil {
				return nil, errors.New("missing response tool for arguments")
			}
			if ev.Type == "response.function_call_arguments.delta" {
				tc.Function.Arguments += ev.Delta
			} else if ev.Arguments != "" {
				tc.Function.Arguments = ev.Arguments
			}
		case "response.incomplete", "response.failed", "response.canceled", "response.cancelled", "error":
			status, reason, _ := ev.Response.nonTerminalDetails()
			return nil, responsesTruncatedEventError(style, ev.Type, status, reason, ev.Code, ev.Message)
		case "response.completed", "response.done":
			if status, reason, failed := ev.Response.nonTerminalDetails(); failed {
				return nil, responsesTruncatedEventError(style, ev.Type, status, reason, ev.Code, ev.Message)
			}
			sawCompleted = true
			if ev.Response != nil && ev.Response.Usage != nil {
				u := ev.Response.Usage
				usage = *u
				if onEvent != nil {
					uc := usage
					onEvent(StreamEvent{Type: StreamUsage, Usage: &uc})
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	toolCalls := make([]ToolCall, 0, len(toolOrder))
	for _, k := range toolOrder {
		toolCalls = append(toolCalls, *toolByItemID[k])
	}

	content := contentBuf.String()
	reasoning := reasonBuf.String()
	if err := checkTruncatedStream(sawDone || sawCompleted, content, reasoning, toolCalls, "completion event"); err != nil {
		return nil, err
	}

	return &ChatResponse{
		Content:          content,
		ReasoningContent: reasoning,
		ToolCalls:        toolCalls,
		Usage:            usage,
	}, nil
}

func (c *Client) Probe(ctx context.Context, id string) error {
	_, err := c.streamOnce(ctx, ChatRequest{Model: id, Messages: []Message{{Role: "user", Content: "Reply OK"}}, probeTokens: 1}, nil, nil)
	return err
}
