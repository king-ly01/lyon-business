package tools

import (
	"encoding/json"
	"slices"
	"testing"
)

// Delegate verification is judged by what the delegate produced. Signals
// alone, a process being alive or a window title, pass or fail as they may,
// are never business_verified: with no artifact check among them the
// verification fails however well every signal passed.
func TestVerifyDelegateRequiresAnArtifactAssertion(t *testing.T) {
	ws := t.TempDir()
	parse := func(checks ...string) []Assertion {
		t.Helper()
		var out []Assertion
		for _, c := range checks {
			var a Assertion
			if err := json.Unmarshal([]byte(c), &a); err != nil {
				t.Fatal(c, err)
			}
			out = append(out, a)
		}
		return out
	}
	const noArtifact = "delegate verification requires at least one artifact assertion"
	for _, tc := range []struct {
		name   string
		checks []string
	}{
		{"process_running only", []string{`{"kind":"process_running","name":"lyon-business-no-such-process-9f3a","expected":false}`}},
		{"window_title only", []string{`{"kind":"window_title","pattern":"."}`}},
		{"both signals", []string{`{"kind":"process_running","name":"lyon-business-no-such-process-9f3a","expected":false}`, `{"kind":"window_title","pattern":"."}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failures, err := VerifyDelegate(ws, parse(tc.checks...))
			if err != nil {
				t.Fatalf("VerifyDelegate: %v", err)
			}
			if !slices.Contains(failures, noArtifact) {
				t.Fatalf("signal-only delegate verification = %v, want it to fail with %q", failures, noArtifact)
			}
		})
	}

	// Beside an artifact check the signals count for what they are: one that
	// passes adds no failure, and the artifact check closes the requirement.
	failures, err := VerifyDelegate(ws, parse(
		`{"kind":"process_running","name":"lyon-business-no-such-process-9f3a","expected":false}`,
		`{"kind":"file_exists","path":"out.txt","expected":false}`,
	))
	if err != nil || len(failures) != 0 {
		t.Fatalf("VerifyDelegate with an artifact check = %v, %v, want no failures", failures, err)
	}
}
