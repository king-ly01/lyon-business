package model

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
)

type fallbackPolicy struct {
	chain    []string
	switched func(string, string)
	suggest  func()
	started  atomic.Bool
}

type fallbackKey struct{}
type repeatedFailure struct{ error }

func (e *repeatedFailure) Unwrap() error { return e.error }

func connectionError(err error) bool {
	var op *net.OpError
	var dns *net.DNSError
	var ne net.Error
	return errors.As(err, &op) || errors.As(err, &dns) || (errors.As(err, &ne) && ne.Timeout()) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, ErrTruncatedStream)
}

func limited(err error) bool {
	var q *QuotaError
	var api *APIError
	if errors.As(err, &q) {
		return true
	}
	if !errors.As(err, &api) {
		return false
	}
	// A validation error is not a capacity signal, even if a gateway wraps
	// it in a transient status or mentions a quota parameter.
	text := strings.ToLower(api.Code + " " + api.Message)
	if strings.Contains(text, "insufficient parameters") || strings.Contains(text, "insufficient_parameters") {
		return false
	}
	switch api.StatusCode {
	case 429, 503, 402:
		return true
	}
	for _, token := range []string{"quota", "rate_limit", "rate limit", "credit balance", "限额", "配额", "额度已用尽"} {
		if strings.Contains(text, token) {
			return true
		}
	}
	return false
}

// fallbackWorthy reports whether an attempt that failed on the current model is
// worth repeating on the next one: the model is out of capacity (quota, rate
// limit), the provider failed transiently and did not recover within the
// retries, or the connection kept failing. Validation and authentication
// failures would fail the same way everywhere, so they stay put, and so does
// a failure after output was shown: the turn already moved.
func fallbackWorthy(err error) bool {
	var committed *committedError
	if errors.As(err, &committed) {
		return false
	}
	var retryable *retryableStreamError
	if errors.As(err, &retryable) {
		return true
	}
	var repeated *repeatedFailure
	if errors.As(err, &repeated) {
		return true
	}
	if limited(err) {
		return true
	}
	var api *APIError
	return errors.As(err, &api) && isTransientStatus(api.StatusCode)
}

// ConfigureFallback is called before starting a headless turn. Only the current
// inference is retried; the engine keeps its tool results and budget counters.
func (c *Client) ConfigureFallback(primary string, ids []string, switched func(string, string), suggest func()) {
	p := &fallbackPolicy{chain: []string{primary}, switched: switched, suggest: suggest}
	seen := map[string]bool{primary: true}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			p.chain = append(p.chain, id)
			seen[id] = true
		}
	}
	c.fallback = p
}

func (c *Client) StreamChat(ctx context.Context, req ChatRequest, onEvent func(StreamEvent)) (*ChatResponse, error) {
	return c.StreamChatWithProgress(ctx, req, onEvent, nil)
}

// StreamChatWithProgress reports synchronous pre-buffer transitions, including
// attempts discarded by transport retries. Only onEvent carries committed data.
func (c *Client) StreamChatWithProgress(ctx context.Context, req ChatRequest, onEvent func(StreamEvent), progress func(StreamProgress)) (*ChatResponse, error) {
	p := c.fallback
	if p == nil {
		return c.streamOnce(ctx, req, onEvent, progress)
	}
	i := 0
	for i < len(p.chain) && p.chain[i] != req.Model {
		i++
	}
	first := !p.started.Swap(true)
	for {
		more := i+1 < len(p.chain)
		attempt := ctx
		if more {
			attempt = context.WithValue(ctx, fallbackKey{}, true)
		}
		emitted := false
		var emit func(StreamEvent)
		if onEvent != nil {
			emit = func(ev StreamEvent) { emitted = true; onEvent(ev) }
		}
		resp, err := c.streamOnce(attempt, req, emit, progress)
		if err == nil || ctx.Err() != nil {
			return resp, err
		}
		if !more || emitted || !fallbackWorthy(err) {
			var api *APIError
			if first && p.suggest != nil && (limited(err) || errors.As(err, &api) && (api.StatusCode == 401 || api.StatusCode == 403)) {
				p.suggest()
			}
			return resp, err
		}
		i++
		if p.switched != nil {
			p.switched(req.Model, p.chain[i])
		}
		req.Model = p.chain[i]
	}
}
