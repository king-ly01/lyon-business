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

type budgetKey struct{}
type TurnBudget struct {
	mu               sync.Mutex
	requests, tokens int
	limited          bool
	exceeded         bool
	denied           error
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

func (b *TurnBudget) beforeAttempt() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limited && b.tokens == 0 {
		b.denied = ErrTokenLimit
	} else if b.requests <= 0 {
		b.denied = ErrRequestLimit
	} else {
		b.requests--
	}
	return b.denied
}

// Usage is reported after dispatch. Count each attempt once, including any
// usage already reported by a stream which later failed before completion.
func (b *TurnBudget) charge(u Usage) {
	if b == nil || !b.limited {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	debit := func(n int) {
		if n > b.tokens {
			b.exceeded = true
			b.tokens = 0
		} else if n > 0 {
			b.tokens -= n
		}
	}
	if u.TotalTokens > 0 {
		debit(u.TotalTokens)
	} else {
		debit(u.PromptTokens)
		debit(u.CompletionTokens)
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
