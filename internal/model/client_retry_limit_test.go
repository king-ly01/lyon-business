package model

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Each model in the chain gets its own retry budget, capped by the environment.
// A transient 502 that outlasts the retries of the current model moves to the
// next one instead of failing the turn.
func TestRetryLimitWithFallback(t *testing.T) {
	const key = "LYON_MAX_RETRIES"
	for _, tc := range []struct {
		name, value string
		maxRetries  int
		wantHits    int32
	}{
		{"zero budget", "0", DefaultMaxRetries, 2},
		{"one retry", "1", DefaultMaxRetries, 4},
		{"unset preserves fallback retry", "", 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, tc.value)
			if tc.value == "" {
				if err := os.Unsetenv(key); err != nil {
					t.Fatal(err)
				}
			}

			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				http.Error(w, "bad gateway", http.StatusBadGateway)
			}))
			defer srv.Close()

			var switches []string
			c := NewClient(srv.URL, "", "chat", "en")
			c.MaxRetries, c.RetryBaseDelay = tc.maxRetries, time.Millisecond
			c.ConfigureFallback("primary", []string{"backup"}, func(from, to string) {
				switches = append(switches, from+"->"+to)
			}, nil)
			_, err := c.StreamChat(t.Context(), ChatRequest{Model: "primary"}, nil)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadGateway {
				t.Fatalf("want APIError 502, got %v", err)
			}
			if len(switches) != 1 || switches[0] != "primary->backup" {
				t.Errorf("switches = %v, want exactly one switch to the backup", switches)
			}
			if got := hits.Load(); got != tc.wantHits {
				t.Errorf("requests = %d, want %d", got, tc.wantHits)
			}
		})
	}
}

func TestRetryLimitEnv(t *testing.T) {
	const key = "LYON_MAX_RETRIES"
	t.Run("unset", func(t *testing.T) {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
		c := &Client{MaxRetries: 4}
		if got := c.retryLimit(); got != 4 {
			t.Fatalf("retryLimit() = %d, want 4", got)
		}
	})

	for _, tc := range []struct {
		name, value string
		max, want   int
	}{
		{"zero", "0", 4, 0},
		{"below client limit", "2", 4, 2},
		{"above client limit", "5", 3, 3},
		{"client retries disabled", "3", 0, 0},
		{"upper bound", "6", 8, 6},
		{"out of range", "7", 8, 8},
		{"negative", "-1", 4, 4},
		{"invalid", "bad", 4, 4},
		{"empty", "", 4, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, tc.value)
			c := &Client{MaxRetries: tc.max}
			if got := c.retryLimit(); got != tc.want {
				t.Errorf("retryLimit() = %d, want %d", got, tc.want)
			}
		})
	}
}

// A provider failure that outlasts the retries of the current model, on any of
// the transient statuses, moves the same request to the next model, which
// succeeds. A 400 would fail the same way everywhere and stays put.
func TestFallbackSwitchesAfterTransientRetriesExhausted(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var mu sync.Mutex
			var models []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Model string `json:"model"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				models = append(models, body.Model)
				mu.Unlock()
				if body.Model == "backup" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"from backup"}}]}`))
					return
				}
				http.Error(w, `{"error":{"message":"upstream broke"}}`, status)
			}))
			defer srv.Close()

			c := NewClient(srv.URL, "", "chat", "en")
			c.MaxRetries, c.RetryBaseDelay = 2, time.Millisecond
			var switches []string
			c.ConfigureFallback("primary", []string{"backup"}, func(from, to string) { switches = append(switches, from+"->"+to) }, nil)
			resp, err := c.StreamChat(t.Context(), ChatRequest{Model: "primary", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
			if err != nil || resp == nil || resp.Content != "from backup" {
				t.Fatalf("resp=%+v err=%v, want the backup to answer", resp, err)
			}
			mu.Lock()
			got := append([]string(nil), models...)
			mu.Unlock()
			// 503 says the model is out of capacity, so the request moves on at
			// once; the others are retried on the same model first.
			want := []string{"primary", "primary", "primary", "backup"}
			if limited(&APIError{StatusCode: status}) {
				want = []string{"primary", "backup"}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("models tried = %v, want %v", got, want)
			}
			if len(switches) != 1 || switches[0] != "primary->backup" {
				t.Fatalf("switches = %v", switches)
			}
		})
	}
}
