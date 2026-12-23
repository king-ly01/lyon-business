package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestReadBudgetWithinBatch(t *testing.T) {
	for _, limit := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			isolateAgentTest(t)
			ws := t.TempDir()
			perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
			if err != nil {
				t.Fatal(err)
			}
			calls := []model.ToolCall{
				makeToolCall("1", "read_file", `{"path":"a"}`),
				makeToolCall("2", "read_file", `{"path":"b"}`),
				makeToolCall("3", "read_file", `{"path":"c"}`),
				makeToolCall("4", "shell", `{"command":"cat a"}`),
				makeToolCall("5", "write_file", `{"path":"out","content":"saved"}`),
			}
			fs := newFakeServer(t, respondChat("", "", calls, model.Usage{}), respondChat("done", "", nil, model.Usage{}))
			e := &Engine{Client: fs.client(), Workspace: ws, Model: "mock", Registry: tools.NewRegistry(), Perms: perms, MaxReadCalls: &limit, MaxToolCallsOverride: limit + 1}
			e.Registry.Register(waveProbe{name: "read_file", capability: permissions.CapRead, run: func(args json.RawMessage) tools.RichOutput { return tools.RichOutput{Text: string(args)} }})
			e.Registry.Register(&tools.WriteFileTool{})
			var started []string
			res, err := e.RunTurn(context.Background(), "use tools", Hooks{OnToolStart: func(name string, _ json.RawMessage) { started = append(started, name) }})
			if err != nil || res.Response != "done" || res.StopReason != "" {
				t.Fatalf("turn=%+v err=%v", res, err)
			}
			if len(started) != limit+1 || started[limit] != "write_file" {
				t.Fatalf("started %v", started)
			}
			msgs := toolMessages(e)
			if len(msgs) != len(calls) {
				t.Fatalf("tool messages: %+v", msgs)
			}
			for i, m := range msgs {
				if m.ToolCallID != calls[i].ID || strings.Contains(m.Content, "Read budget exhausted") != (i >= limit && i < 4) {
					t.Errorf("call %d: %+v", i, m)
				}
			}
			if b, err := os.ReadFile(filepath.Join(ws, "out")); err != nil || string(b) != "saved" {
				t.Fatalf("write: %q %v", b, err)
			}
			if !strings.Contains(string(fs.requestBody(1)), fmt.Sprintf("Read calls: %d/%d", limit, limit)) {
				t.Error("missing updated read budget")
			}
		})
	}
}

func TestShellLedgerBudget(t *testing.T) {
	zero := 0
	l := (&Engine{MaxReadCalls: &zero}).newLedger(40)
	for _, tc := range []struct {
		command            string
		read, write, check bool
	}{
		{"env LANG=C /bin/cat a", true, false, false},
		{"sh -lc 'git -C src show HEAD:a'", true, false, false},
		{"rg 'x > y' src", true, false, false},
		{"sed -i 's/a/b/' x", false, true, false},
		{"printf 'abc; cat x' >out", false, true, false},
		{"cat input >out", true, true, false},
		{"cat <<'EOF' >out\ncontent\nEOF", false, true, false},
		{"go test ./... 2>&1 | tail -n 20", false, false, true},
		{"git diff --check", false, false, true},
		{"go test ./... && cat file", true, false, true},
	} {
		raw, _ := json.Marshal(map[string]string{"command": tc.command})
		a := classify(makeToolCall("s", "shell", string(raw)))
		if a.read != tc.read || a.write != tc.write || a.check != tc.check || (l.block(a, 0, 0) != "") != tc.read {
			t.Errorf("%q: %+v", tc.command, a)
		}
	}
}

func TestLedgerReport(t *testing.T) {
	const base = "stop"
	e := &Engine{}
	l := e.newLedger(40)
	for range 2 {
		l.observe(activity{read: true}, toolCallOutcome{sig: "extension"}, "ok")
	}
	if got := l.report(base); got != base {
		t.Errorf("pathless reads: got %q, want %q", got, base)
	}

	read := activity{read: true, paths: []string{"a.go"}}
	l.observe(read, toolCallOutcome{failed: true}, "")
	if got := l.report(base); got != base {
		t.Errorf("failed read: got %q, want %q", got, base)
	}
	l.observe(read, toolCallOutcome{}, "content")
	if got := l.report(base); !strings.Contains(got, `Reads: 4 "a.go"; changes: 0`) {
		t.Errorf("successful read: %q", got)
	}

	l = e.newLedger(40)
	l.observe(activity{write: true}, toolCallOutcome{}, "")
	if got := l.report(base); !strings.Contains(got, "changes: 1") {
		t.Errorf("pathless write: %q", got)
	}
}

func TestSmallBudgetReservesWriteAndVerification(t *testing.T) {
	l := &turnLedger{limit: 8, enforce: true, canVerify: true, acceptance: &acceptance{mode: "code"}}
	if !strings.Contains(l.guidance(4), "Half the tool budget") || l.block(activity{read: true}, 6, 6) == "" {
		t.Fatal("missing early exploration guard")
	}
	if l.block(activity{write: true}, 6, 6) != "" {
		t.Fatal("cannot save the first edit")
	}
	l.writes++
	if l.block(activity{write: true}, 7, 6) == "" || l.block(activity{check: true}, 7, 6) != "" {
		t.Fatal("last slot must remain available for verification")
	}
	l.canVerify = false
	if l.block(activity{write: true}, 7, 6) != "" {
		t.Fatal("reserved an unusable shell slot")
	}
}

func TestLedgerStateAndReservations(t *testing.T) {
	e := &Engine{Registry: tools.NewRegistry()}
	e.Registry.Register(&tools.WriteFileTool{})
	l := e.newLedger(40)
	read := classify(makeToolCall("r", "read_file", `{"path":"./a.go"}`))
	edit := classify(makeToolCall("w", "edit_file", `{"path":"a.go","target":"x","replacement":"y"}`))
	undo := classify(makeToolCall("u", "edit_file", `{"path":"a.go","target":"y","replacement":"x"}`))
	check := classify(makeToolCall("t", "shell", `{"command":"go test ./... 2>&1"}`))
	if l.block(read, 29, 0) != "" || l.block(read, 30, 0) == "" || l.block(edit, 39, 0) != "" || l.block(check, 39, 0) != "" {
		t.Fatal("wrong budget reservation")
	}
	for range 3 {
		l.observe(read, toolCallOutcome{sig: "r"}, "same")
	}
	if !strings.Contains(l.guidance(20), "unchanged") || strings.Contains(l.guidance(21), "unchanged") {
		t.Error("unchanged hint not one-shot")
	}
	l.observe(edit, toolCallOutcome{failed: true}, "")
	if l.writes != 0 || l.block(read, 30, 3) == "" {
		t.Fatal("failed edit unlocked reads")
	}
	l.observe(edit, toolCallOutcome{}, "")
	if len(l.seen) != 0 || l.block(read, 31, 3) != "" || l.block(read, 38, 3) == "" {
		t.Fatal("read state after write")
	}
	l.observe(check, toolCallOutcome{name: "shell"}, "")
	if !l.verified {
		t.Fatal("successful foreground check not recorded")
	}
	l.observe(check, toolCallOutcome{name: "shell", failed: true}, "")
	if l.verified {
		t.Fatal("failed check left verified set")
	}
	l.observe(check, toolCallOutcome{name: "background_run"}, "")
	if l.verified {
		t.Fatal("starting background job is not verification")
	}
	l.observe(undo, toolCallOutcome{}, "")
	if !strings.Contains(l.guidance(35), "reversed") || !slices.Equal(l.changed, []string{"a.go"}) || !strings.Contains(l.report("stop"), "changes: 2") {
		t.Fatalf("ledger: %+v", l)
	}
	e.PlanOnly = true
	plan := e.newLedger(40)
	if plan.block(read, 39, 3) != "" || plan.block(check, 0, 0) == "" || plan.block(edit, 0, 0) == "" {
		t.Fatal("plan mode must allow reads and deny execution")
	}
}
