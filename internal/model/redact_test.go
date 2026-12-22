package model

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A provider that echoes the request in its error body must not put the key
// into the error the client returns, whichever status it fails with, on the
// primary model or on the fallback, in a header-status error or in an error
// event inside a 200 stream.
func TestEchoRedactedOn429And503(t *testing.T) {
	const key = "sk-live-SECRET1234567890abcdef"
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				auth := r.Header.Get("Authorization")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				// The key raw, in a bearer scheme, in a token scheme, and inside the code.
				_, _ = w.Write([]byte(`{"error":{"message":"rejected ` + auth + ` for key ` + key + ` (Token ` + key + `)","code":"bad_key_` + key + `"}}`))
			}))
			defer srv.Close()

			var switches atomic.Int32
			c := NewClient(srv.URL, key, "chat", "en")
			c.MaxRetries, c.RetryBaseDelay = 1, time.Millisecond
			c.ConfigureFallback("primary", []string{"backup"}, func(string, string) { switches.Add(1) }, nil)
			_, err := c.StreamChat(t.Context(), ChatRequest{Model: "primary", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != status {
				t.Fatalf("want APIError %d, got %T: %v", status, err, err)
			}
			// 429 and 503 are capacity signals, 500 a transient failure the
			// retries did not clear: each moves to the backup. A 400 stays.
			transient := isTransientStatus(status)
			if (switches.Load() == 1) != transient {
				t.Fatalf("switches = %d, transient=%v", switches.Load(), transient)
			}
			for _, text := range []string{err.Error(), apiErr.Message, apiErr.Code} {
				if strings.Contains(text, key) || strings.Contains(strings.ToLower(text), "bearer sk-") || strings.Contains(strings.ToLower(text), "token sk-") {
					t.Fatalf("error leaks the credential: %q", text)
				}
			}
			if !strings.Contains(apiErr.Message, "Bearer "+redactedMarker) || !strings.Contains(apiErr.Message, "Token "+redactedMarker) || apiErr.Code != "bad_key_"+redactedMarker {
				t.Fatalf("redaction lost the shape of the message: code=%q msg=%q", apiErr.Code, apiErr.Message)
			}
			if transient && hits.Load() < 2 {
				t.Fatalf("expected the fallback to be tried, hits=%d", hits.Load())
			}
		})
	}

	t.Run("stream error event", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"error\":{\"message\":\"token " + r.Header.Get("Authorization") + " revoked\",\"code\":\"revoked_" + key + "\"}}\n\n"))
		}))
		defer srv.Close()
		c := NewClient(srv.URL, key, "chat", "en")
		c.MaxRetries, c.RetryBaseDelay = 0, time.Millisecond
		_, err := c.StreamChat(t.Context(), ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "token "+redactedMarker) {
			t.Fatalf("stream error event leaks the credential: %v", err)
		}
	})

	t.Run("quota advice", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"quota exceeded for Bearer ` + key + `","code":"insufficient_quota"}}`))
		}))
		defer srv.Close()
		c := NewClient(srv.URL, key, "chat", "en")
		c.MaxRetries, c.RetryBaseDelay = 0, time.Millisecond
		_, err := c.StreamChat(t.Context(), ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		var quotaErr *QuotaError
		if !errors.As(err, &quotaErr) || strings.Contains(quotaErr.Message, key) || !strings.Contains(quotaErr.Message, "Bearer "+redactedMarker) {
			t.Fatalf("quota error leaks the credential: %+v", quotaErr)
		}
	})
}

func TestRedactSecrets(t *testing.T) {
	for _, tc := range []struct{ text, key, want string }{
		{"", "k", ""},
		// Prose after a scheme word is redacted too: the next word cannot be told apart from a credential.
		{"max tokens and bearer tokens", "sk-live-SECRET1234567890", "max tokens and bearer " + redactedMarker},
		{"the key twice: secret-test-key and secret-test-key", "secret-test-key", "the key twice: " + redactedMarker + " and " + redactedMarker},
		{"bad key secret-test-key here", "secret-test-key", "bad key " + redactedMarker + " here"},
		{"Authorization: Bearer abc.DEF-123 rejected", "", "Authorization: Bearer " + redactedMarker + " rejected"},
		{"Authorization: Token abc123, retry", "", "Authorization: Token " + redactedMarker + ", retry"},
		{"Proxy-Authorization: Basic dXNlcjpwYXNz", "", "Proxy-Authorization: Basic " + redactedMarker},
		{"Bearer " + redactedMarker + " stays", "", "Bearer " + redactedMarker + " stays"},
		{"quoted \"password\" is a word, token_count is a field", "", "quoted \"password\" is a word, token_count is a field"},
		{"Bearer", "", "Bearer"},
	} {
		if got := redactSecrets(tc.text, tc.key); got != tc.want {
			t.Errorf("redactSecrets(%q, %q) = %q, want %q", tc.text, tc.key, got, tc.want)
		}
	}
}
