package cli

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
)

func TestHeadlessBudgetStop(t *testing.T) {
	for _, tc := range []struct{ flag, value, reason string }{
		{"--max-tool-calls", "1", "tool_limit"},
		{"--max-steps", "1", "step_limit"},
		{"--max-read-calls", "0", "budget_guard"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			ws, _, _ := setupEnv(t, "en")
			calls := []model.ToolCall{toolCall("a", "list_dir", `{"path":"."}`), toolCall("b", "list_dir", `{"path":"."}`)}
			srv := newCLIChatServer(t, sseHandler("", "", calls), sseHandler("done", "", nil))
			configureProfile(t, srv.URL(), "mock-model")
			code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "-p", "inspect files", "--output-format", "json", tc.flag, tc.value})
			var result map[string]any
			if json.Unmarshal([]byte(out), &result) != nil || code != 1 || result["ok"] != false || result["stop_reason"] != tc.reason {
				t.Fatalf("code=%d out=%s stderr=%s", code, out, stderr)
			}
		})
	}
}

func TestHeadlessToolOutcomes(t *testing.T) {
	for _, format := range []string{"json", "stream-json"} {
		t.Run(format, func(t *testing.T) {
			ws, _, _ := setupEnv(t, "en")
			if err := os.WriteFile(filepath.Join(ws, "exists.txt"), []byte("content"), 0600); err != nil {
				t.Fatal(err)
			}
			calls := []model.ToolCall{
				toolCall("r:1", "read_file", `{"path":"exists.txt"}`),
				toolCall("r:2", "read_file", `{"path":"missing.txt"}`),
				toolCall("w:3", "write_file", `{"path":"blocked.txt","content":"no"}`),
			}
			srv := newCLIChatServer(t, sseHandler("", "", calls), sseHandler("done", "", nil))
			configureProfile(t, srv.URL(), "mock-model")
			code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "-p", "inspect files", "--output-format", format})
			if code != 0 {
				t.Fatalf("code=%d out=%s stderr=%s", code, out, stderr)
			}
			var events []string
			for line := range strings.Lines(out) {
				var ev struct {
					Type, Status, Text string
					CallID             string `json:"call_id"`
					Elapsed            *int64 `json:"elapsed_ms"`
					OK                 *bool
					Tools              map[string]int
				}
				if err := json.Unmarshal([]byte(line), &ev); err != nil {
					t.Fatal(err)
				}
				switch ev.Type {
				case "tool_call":
					events = append(events, "+"+ev.CallID)
				case "tool_result":
					events = append(events, ev.CallID+":"+ev.Status)
					if ev.OK == nil || *ev.OK != (ev.Status == "succeeded") || ev.Elapsed == nil || *ev.Elapsed < 0 {
						t.Fatalf("bad tool result: %s", line)
					}
				case "result":
					events = append(events, "result")
					want := map[string]int{"succeeded": 1, "failed": 1, "blocked": 1, "unknown": 0}
					if ev.OK == nil || !*ev.OK || ev.Text != "done" || !maps.Equal(ev.Tools, want) {
						t.Fatalf("bad turn result: %s", line)
					}
				}
			}
			want := []string{"result"}
			if format == "stream-json" {
				want = []string{"+r:1", "+r:2", "r:1:succeeded", "r:2:failed", "+w:3", "w:3:blocked", "result"}
			}
			if !slices.Equal(events, want) {
				t.Fatalf("events=%v want=%v\n%s", events, want, out)
			}
		})
	}
}
