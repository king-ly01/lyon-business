package model

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetryLimitWithFallback(t *testing.T) {
	const key = "LYON_MAX_RETRIES"
	for _, tc := range []struct {
		name, value string
		maxRetries  int
		wantHits    int32
	}{
		{"zero budget", "0", DefaultMaxRetries, 1},
		{"one retry", "1", DefaultMaxRetries, 2},
		{"unset preserves fallback retry", "", 0, 2},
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

			c := NewClient(srv.URL, "", "chat", "en")
			c.MaxRetries, c.RetryBaseDelay = tc.maxRetries, time.Millisecond
			c.ConfigureFallback("primary", []string{"backup"}, func(string, string) {
				t.Error("ordinary 502 should not switch models")
			}, nil)
			_, err := c.StreamChat(t.Context(), ChatRequest{Model: "primary"}, nil)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadGateway {
				t.Fatalf("want APIError 502, got %v", err)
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
