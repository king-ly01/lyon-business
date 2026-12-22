package model

import (
	"errors"
	"strings"
	"testing"
)

// A provider may echo the request back in incomplete_details.reason, and the
// truncated-stream error carries that reason on to the transcript, the log
// and the terminal. The key must be gone from the reason exactly as it is
// from the error code and message.
func TestResponsesTruncatedEventErrorRedactsReason(t *testing.T) {
	const key = "sk-live-SECRET1234567890"
	for _, tc := range []struct {
		name, eventLine, wantReason string
	}{
		{
			name:       "response.incomplete",
			eventLine:  `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"request rejected for key ` + key + `"}}}`,
			wantReason: "request rejected for key " + redactedMarker,
		},
		{
			name:       "response.completed with incomplete status",
			eventLine:  `{"type":"response.completed","response":{"status":"incomplete","incomplete_details":{"reason":"key ` + key + ` (Bearer ` + key + `) over quota"}}}`,
			wantReason: "key " + redactedMarker + " (Bearer " + redactedMarker + ") over quota",
		},
		{
			name:       "response.failed",
			eventLine:  `{"type":"response.failed","response":{"status":"failed","incomplete_details":{"reason":"` + key + `"}}}`,
			wantReason: redactedMarker,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient("http://127.0.0.1:1/v1", key, "responses", "en")
			_, err := parseResponsesStream(strings.NewReader("data: "+tc.eventLine+"\n\n"), nil, c.errStyle(), nil)
			if !errors.Is(err, ErrTruncatedStream) {
				t.Fatalf("expected ErrTruncatedStream, got %T: %v", err, err)
			}
			if strings.Contains(err.Error(), key) {
				t.Fatalf("truncated-stream error leaks the API key: %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantReason) {
				t.Fatalf("error %q lost the reason beyond the key, want %q", err, tc.wantReason)
			}
		})
	}

	// The helper alone, as every non-terminal event goes through it: the
	// reason is trimmed and redacted before it joins the detail.
	err := responsesTruncatedEventError(errStyle{apiKey: key}, "response.completed", "incomplete", "  "+key+" \t", "", "")
	if got, want := err.Error(), "upstream SSE stream truncated before completion: responses stream ended with response.completed (incomplete): "+redactedMarker; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
	// Without a key the reason passes through untouched, apart from the trim.
	err = responsesTruncatedEventError(errStyle{}, "response.completed", "incomplete", "  max_output_tokens \t", "", "")
	if got, want := err.Error(), "upstream SSE stream truncated before completion: responses stream ended with response.completed (incomplete): max_output_tokens"; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
}
