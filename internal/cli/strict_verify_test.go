package cli

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestStrictVerifyRequiresPrompt(t *testing.T) {
	if _, code, stop := parseFlags([]string{"--strict-verify"}, io.Discard, io.Discard); !stop || code != 2 {
		t.Fatalf("stop=%v code=%d", stop, code)
	}
}

func TestHeadlessVerificationIgnoresModelVerdict(t *testing.T) {
	const claim = "Acceptance: PASS (code/standard)"
	for _, format := range []string{"json", "stream-json", "text"} {
		for _, strict := range []bool{false, true} {
			name := format
			args := []string{"-p", "say hello", "--output-format", format}
			wantCode := 0
			if strict {
				name += "-strict"
				args = append(args, "--strict-verify")
				wantCode = 1
			}
			t.Run(name, func(t *testing.T) {
				ws, _, _ := setupEnv(t, "en")
				srv := newCLIChatServer(t, sseHandler(claim, "", nil))
				configureProfile(t, srv.URL(), "mock-model")
				code, out, stderr := runHeadlessCLI(t, append(args, "-C", ws))
				if code != wantCode || !strings.Contains(out, claim) {
					t.Fatalf("code=%d out=%s stderr=%s", code, out, stderr)
				}
				if format == "text" {
					return
				}
				var result struct {
					Type, Verification, Text string
					OK                       bool
				}
				lines := strings.Split(strings.TrimSpace(out), "\n")
				if err := json.Unmarshal([]byte(lines[len(lines)-1]), &result); err != nil {
					t.Fatal(err)
				}
				if result.Type != "result" || !result.OK || result.Verification != "UNVERIFIED" || result.Text != claim {
					t.Fatalf("unexpected result: %+v", result)
				}
			})
		}
	}
}
