package model

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEstimateTokens(t *testing.T) {
	for _, tc := range []struct {
		body int64
		want int
	}{
		{-1, outputReserve}, {0, outputReserve}, {3000, outputReserve + 1000}, {3999, outputReserve + 1333},
	} {
		if got := EstimateTokens(tc.body); got != tc.want {
			t.Errorf("EstimateTokens(%d) = %d, want %d", tc.body, got, tc.want)
		}
	}
}

// An admitted request holds its estimate against the cap until it is answered,
// so requests that run side by side cannot each spend what the others have
// only reserved; a failure gives the estimate back, a reply replaces it.
func TestTurnBudgetReservesInFlight(t *testing.T) {
	_, b := WithTurnBudget(context.Background(), 10, 20_000)
	if _, err := b.admit(12_000); err != nil {
		t.Fatalf("first admit: %v", err)
	}
	// 12,000 held, 8,000 free: the second request does not fit beside the first.
	if _, err := b.admit(9_000); !errors.Is(err, ErrTokenLimit) {
		t.Fatalf("second admit = %v, want ErrTokenLimit", err)
	}
	// Once denied, the budget stays denied for the turn.
	if _, err := b.admit(1); !errors.Is(err, ErrTokenLimit) || b.StopReason(false) != "token_limit" {
		t.Fatalf("denied budget admitted again: %v, %q", err, b.StopReason(false))
	}

	_, b = WithTurnBudget(context.Background(), 10, 20_000)
	held, _ := b.admit(12_000)
	other, _ := b.admit(8_000)
	if other == nil {
		t.Fatal("exactly the remainder must still fit")
	}
	// A failed attempt releases its hold whole.
	held.release()
	if b.tokens != 20_000 || b.inFlight != 8_000 || b.requests != 8 {
		t.Fatalf("after release: tokens=%d inFlight=%d requests=%d", b.tokens, b.inFlight, b.requests)
	}
	// Settling twice counts once.
	other.settle(Usage{PromptTokens: 1000, CompletionTokens: 500})
	other.settle(Usage{PromptTokens: 1000})
	if b.tokens != 18_500 || b.inFlight != 0 {
		t.Fatalf("after settle: tokens=%d inFlight=%d", b.tokens, b.inFlight)
	}
	// Usage above the hold still spends, and trips the exceeded flag when it
	// passes what is left.
	last, _ := b.admit(18_000)
	last.settle(Usage{TotalTokens: 19_000})
	if b.tokens != 0 || !b.exceeded || b.StopReason(false) != "token_limit" {
		t.Fatalf("overspend: tokens=%d exceeded=%v stop=%q", b.tokens, b.exceeded, b.StopReason(false))
	}
}

// Under concurrency, spent plus held never passes the cap and every hold is
// given back exactly once. Run with -race.
func TestTurnBudgetConcurrentAdmissionStaysUnderCap(t *testing.T) {
	const cap = 60_000
	_, b := WithTurnBudget(context.Background(), 1000, cap)
	var wg sync.WaitGroup
	var admitted, denied atomic.Int32
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				estimate := 1500 + ((seed*7+i)%11)*1000
				held, err := b.admit(estimate)
				if err != nil {
					if !errors.Is(err, ErrTokenLimit) && !errors.Is(err, ErrRequestLimit) {
						t.Errorf("admit: %v", err)
					}
					denied.Add(1)
					return
				}
				admitted.Add(1)
				b.mu.Lock()
				// Spent plus held never passes the cap: the remainder is
				// never below what the requests in flight hold.
				if b.inFlight < 0 || b.tokens < 0 || b.inFlight > b.tokens {
					t.Errorf("invariant broken: tokens=%d inFlight=%d cap=%d", b.tokens, b.inFlight, cap)
				}
				b.mu.Unlock()
				usage := Usage{PromptTokens: estimate / 2, CompletionTokens: (seed + i) % 700}
				held.settle(usage)
				if held.held {
					t.Error("hold still held after settle")
				}
			}
		}(g)
	}
	wg.Wait()
	if admitted.Load() == 0 || denied.Load() == 0 {
		t.Fatalf("expected the cap to bite: admitted=%d denied=%d", admitted.Load(), denied.Load())
	}
	b.mu.Lock()
	inFlight := b.inFlight
	b.mu.Unlock()
	if inFlight != 0 {
		t.Fatalf("%d tokens still held at the end", inFlight)
	}
	if stop := b.StopReason(false); stop != "token_limit" && stop != "" {
		t.Fatalf("stop = %q", stop)
	}
}

// Two requests share a budget that fits one of them. While the first is in
// flight the second is refused before it is sent; the first still completes,
// and its reported usage replaces the estimate it held.
func TestSharedBudgetRefusesSecondInFlightRequest(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	var bodyLen atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		default:
			t.Error("a second request reached the provider")
		}
		bodyLen.Store(r.ContentLength)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "", "chat", "en")
	c.MaxRetries, c.RetryBaseDelay = 0, time.Millisecond
	req := ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}
	budgetCtx, budget := WithTurnBudget(context.Background(), 5, 1<<30)

	done := make(chan error, 1)
	go func() {
		_, err := c.StreamChat(budgetCtx, req, nil)
		done <- err
	}()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("first request never reached the provider")
	}
	// Shrink the cap to exactly what the request in flight holds: a second
	// one does not fit beside it, and is refused before it is sent.
	held := EstimateTokens(bodyLen.Load())
	budget.mu.Lock()
	budget.tokens = held
	budget.mu.Unlock()
	if _, err := c.StreamChat(budgetCtx, req, nil); !errors.Is(err, ErrTokenLimit) {
		t.Fatalf("second request = %v, want ErrTokenLimit", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first request: %v", err)
	}
	budget.mu.Lock()
	tokens, inFlight := budget.tokens, budget.inFlight
	budget.mu.Unlock()
	if tokens != held-12 || inFlight != 0 {
		t.Fatalf("after the reply: tokens=%d inFlight=%d, want the usage spent and the hold released", tokens, inFlight)
	}
}
