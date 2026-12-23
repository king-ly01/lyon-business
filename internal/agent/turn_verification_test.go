package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestTurnVerificationEvidence(t *testing.T) {
	for _, tc := range []struct {
		verify string
		limit  int
		want   string
	}{
		{"auto", 0, "UNVERIFIED"},
		{"code", 0, "PASS"},
		{"code", 1, "BLOCKED"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			e := walEngine(t, makeToolCall("check", "shell", `{"command":"go test ./..."}`))
			e.Verify, e.MaxStepOverride = tc.verify, tc.limit
			e.Registry.Register(waveProbe{name: "shell", capability: permissions.CapRead, run: func(json.RawMessage) tools.RichOutput {
				return tools.RichOutput{Text: "ok"}
			}})
			res, err := e.RunTurn(t.Context(), "run", Hooks{})
			if err != nil || res == nil || res.Verification != tc.want {
				t.Fatalf("result=%+v err=%v, want %s", res, err, tc.want)
			}
		})
	}
}

func TestUnknownOutcomeWALRecovery(t *testing.T) {
	e := walEngine(t, makeToolCall("wait", "echo", `{}`))
	e.Registry = tools.NewRegistry()
	e.Registry.Register(interruptedProbe{err: context.DeadlineExceeded})
	crashTurn(t, e, Hooks{OnToolEnd: func(string, string, error) { panic("interrupt") }})
	entry := walEntries(t, e, 1)[0]
	if entry.Status != store.WALStatusUnknown || entry.ToolCallID != "wait" || entry.Output != "partial" || entry.Error == "" {
		t.Fatalf("WAL=%+v", entry)
	}
	msgs, _, err := e.Store.RecoverWAL(e.SessionID)
	if err != nil || len(msgs) != 4 || msgs[2].ToolCallID != "wait" {
		t.Fatalf("recovery: %+v, %v", msgs, err)
	}
	for _, msg := range msgs[2:] {
		if !strings.Contains(msg.Content, "unknown") || !strings.Contains(msg.Content, "side effects") || !strings.Contains(msg.Content, "Do not retry automatically") {
			t.Errorf("missing recovery warning: %s", msg.Content)
		}
	}
}
