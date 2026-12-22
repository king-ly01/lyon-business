package model

import (
	"context"
	"errors"
	"sync"
)

var (
	ErrRequestLimit = errors.New("shared HTTP request budget exhausted")
	ErrTokenLimit   = errors.New("shared usage token budget exhausted")
)

// outputReserve is what an admitted request holds against the token cap for
// its reply, on top of a third of the request body's bytes for the prompt.
const outputReserve = 8192

// EstimateTokens bounds what one request may cost before the provider reports
// the actual usage: a third of the body's bytes for the prompt, plus the
// reserve for the reply.
func EstimateTokens(bodyBytes int64) int {
	if bodyBytes < 0 {
		bodyBytes = 0
	}
	return int(bodyBytes)/3 + outputReserve
}

type budgetKey struct{}
type TurnBudget struct {
	mu               sync.Mutex
	requests, tokens int
	inFlight         int // held by admitted requests not yet answered
	limited          bool
	exceeded         bool
	denied           error
}

// reservation is one admitted request's hold on the token cap. It is settled
// with the usage the provider reported; released without settling, as on a
// failed attempt, it only gives the estimate back.
type reservation struct {
	budget   *TurnBudget
	estimate int
	held     bool
}

// Child engines and retries inherit the same counters through their contexts.
func WithTurnBudget(ctx context.Context, requests, tokens int) (context.Context, *TurnBudget) {
	if b := turnBudget(ctx); b != nil {
		return ctx, b
	}
	b := &TurnBudget{requests: requests, tokens: tokens, limited: tokens > 0}
	return context.WithValue(ctx, budgetKey{}, b), b
}

func turnBudget(ctx context.Context) *TurnBudget {
	b, _ := ctx.Value(budgetKey{}).(*TurnBudget)
	return b
}

// admit counts one request and reserves estimate tokens against the cap,
// together with everything spent and everything the requests still in flight
// hold: requests that run at the same time cannot each pass a check none of
// the others has reached yet. The returned hold must be settled with the
// usage the provider reports or released. A budget that has denied a request
// denies the next one too: the turn it belongs to is over.
func (b *TurnBudget) admit(estimate int) (*reservation, error) {
	if b == nil {
		return nil, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.denied != nil:
	case b.limited && b.inFlight+estimate > b.tokens:
		b.denied = ErrTokenLimit
	case b.requests <= 0:
		b.denied = ErrRequestLimit
	default:
		b.requests--
		b.inFlight += estimate
		return &reservation{budget: b, estimate: estimate, held: true}, nil
	}
	return nil, b.denied
}

// settle records usage as spent and gives the estimate back. The usage of a
// stream that failed before completion counts too, once per attempt.
func (r *reservation) settle(usage Usage) {
	if r == nil || !r.held {
		return
	}
	r.held = false
	b := r.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	b.inFlight -= r.estimate
	if b.limited {
		b.debit(usage)
	}
}

// release gives the estimate back without spending anything.
func (r *reservation) release() {
	if r == nil || !r.held {
		return
	}
	r.held = false
	b := r.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	b.inFlight -= r.estimate
}

// charge records usage the provider reported outside an admitted attempt.
func (b *TurnBudget) charge(u Usage) {
	if b == nil || !b.limited {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.debit(u)
}

// debit subtracts usage from the remaining tokens; b.mu must be held.
func (b *TurnBudget) debit(u Usage) {
	sub := func(n int) {
		if n > b.tokens {
			b.exceeded = true
			b.tokens = 0
		} else if n > 0 {
			b.tokens -= n
		}
	}
	if u.TotalTokens > 0 {
		sub(u.TotalTokens)
	} else {
		sub(u.PromptTokens)
		sub(u.CompletionTokens)
	}
}

func (b *TurnBudget) StopReason(needsFollowup bool) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.exceeded || b.denied == ErrTokenLimit || (needsFollowup && b.limited && b.tokens == 0) {
		return "token_limit"
	}
	if b.denied == ErrRequestLimit || (needsFollowup && b.requests == 0) {
		return "request_limit"
	}
	return ""
}
