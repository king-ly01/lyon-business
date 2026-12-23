package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestDelegateRepair(t *testing.T) {
	isolateAgentTest(t)
	for _, tc := range []struct {
		name         string
		steps, calls int
		passed       bool
	}{{"fixed", 2, 2, true}, {"spent", 1, 1, false}, {"denied", 3, 0, false}, {"timeout", 3, 2, false}} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			p, err := permissions.NewManager(ws, permissions.CLIOverrides{})
			if err != nil {
				t.Fatal(err)
			}
			st, err := store.OpenDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			path, err := st.SubagentPath("session")
			if err != nil {
				t.Fatal(err)
			}
			fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				raw, _ := os.ReadFile(path)
				if !strings.Contains(string(raw), `"status":"running"`) || strings.Contains(string(raw), "private-task") {
					t.Error(string(raw))
				}
				if tc.name == "timeout" {
					time.Sleep(600 * time.Millisecond)
				}
				writeChat(w, "first", "", nil, model.Usage{})
			}, func(w http.ResponseWriter, _ *http.Request, b []byte) {
				if !strings.Contains(string(b), "#1 regex") || strings.Contains(string(b), "secret-pattern") {
					t.Error("unsafe feedback")
				}
				if tc.name == "timeout" {
					time.Sleep(600 * time.Millisecond)
				}
				if err := os.WriteFile(filepath.Join(ws, "artifact"), []byte("secret-pattern"), 0600); err != nil {
					t.Error(err)
				}
				writeChat(w, "fixed", "", nil, model.Usage{})
			})
			e := &Engine{Perms: p, Workspace: ws, Registry: tools.NewDefaultRegistry(), Client: fs.client(), Model: "mock", Store: st, Tasks: tools.NewTaskManager(), SessionID: "session"}
			defer e.Tasks.KillAll()
			var req tools.DelegateRequest
			if err = json.Unmarshal([]byte(`{"prompt":"private-task","timeout_secs":1,"max_verify_rounds":3,"verify":[{"kind":"regex","path":"artifact","pattern":"secret-pattern"}]}`), &req); err != nil {
				t.Fatal(err)
			}
			req.MaxSteps = tc.steps
			if tc.name == "denied" {
				req.Permissions = &permissions.DelegateCap{Read: permissions.Deny}
			}
			out, err := e.delegate(t.Context(), req)
			if tc.name == "timeout" {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(out, err)
				}
			} else if (err != nil) != (tc.name == "denied") {
				t.Fatal(out, err)
			}
			var result struct {
				Verification string
				Passed       bool `json:"verify_passed"`
				Business     bool `json:"business_verified"`
				Rounds       int  `json:"verify_rounds"`
			}
			if json.Unmarshal([]byte(out), &result) != nil || result.Passed != tc.passed || result.Business != tc.passed || result.Rounds != map[string]int{"fixed": 2, "spent": 1, "timeout": 1}[tc.name] || fs.callCount() != tc.calls || result.Verification != map[bool]string{true: "PASS", false: "FAIL"}[tc.passed] {
				t.Fatalf("%s calls=%d", out, fs.callCount())
			}
			data, err := os.ReadFile(path)
			if err != nil || strings.Contains(string(data), "private-task") || strings.Contains(string(data), "secret-pattern") || strings.Contains(string(data), `"status":"running"`) {
				t.Fatal(string(data), err)
			}
		})
	}
}

func TestDelegateWritableEffectiveCapability(t *testing.T) {
	e := &Engine{}
	tool := &tools.DelegateTool{}
	for _, tc := range []struct {
		name, args string
		want       permissions.Capability
	}{
		{"read-only default", `{"prompt":"x"}`, permissions.CapRead},
		{"writable true", `{"prompt":"x","writable":true}`, permissions.CapWrite},
		{"writable true mode readonly", `{"prompt":"x","writable":true,"mode":"readonly"}`, permissions.CapWrite},
		{"writable true mode auto", `{"prompt":"x","writable":true,"mode":"auto"}`, permissions.CapRead},
		{"writable false", `{"prompt":"x","writable":false}`, permissions.CapRead},
		{"mode worktree", `{"prompt":"x","mode":"worktree"}`, permissions.CapWrite},
		{"batch any writable task", `{"tasks":[{"prompt":"a"},{"prompt":"b","writable":true}]}`, permissions.CapWrite},
		{"batch inherits writable", `{"writable":true,"tasks":[{"prompt":"a"},{"prompt":"b","writable":false}]}`, permissions.CapWrite},
		{"batch read-only ceiling", `{"writable":false,"tasks":[{"prompt":"a","writable":true},{"prompt":"b"}]}`, permissions.CapRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := e.effectiveCapability(tool, json.RawMessage(tc.args)); got != tc.want {
				t.Fatalf("effectiveCapability(%s) = %s, want %s", tc.args, got, tc.want)
			}
		})
	}

}

func newGitDelegateEngine(t *testing.T, overrides permissions.CLIOverrides, responses ...fakeResponseFunc) (*Engine, *fakeServer, string, string) {
	t.Helper()
	isolateAgentTest(t)
	t.Setenv("TMPDIR", t.TempDir())
	ws := t.TempDir()
	initGitTestRepo(t, ws)
	perms, err := permissions.NewManager(ws, overrides)
	if err != nil {
		t.Fatalf("permissions.NewManager: %v", err)
	}
	st, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatalf("store.OpenDir: %v", err)
	}
	path, err := st.SubagentPath("session")
	if err != nil {
		t.Fatalf("SubagentPath: %v", err)
	}
	fs := newFakeServer(t, responses...)
	e := &Engine{Perms: perms, Workspace: ws, Registry: tools.NewDefaultRegistry(), Client: fs.client(), Model: "mock", Lang: "en", Store: st, Tasks: tools.NewTaskManager(), SessionID: "session"}
	t.Cleanup(e.Tasks.KillAll)
	return e, fs, ws, path
}

type delegateReport struct {
	Response     string `json:"response"`
	Verification string `json:"verification"`
	VerifyPassed *bool  `json:"verify_passed"`
	VerifyRounds int    `json:"verify_rounds"`
	Business     *bool  `json:"business_verified"`
	WorktreePath string `json:"worktree_path"`
	Error        string `json:"error"`
}

func (r delegateReport) failedVerification(t *testing.T, out string) {
	t.Helper()
	if r.VerifyPassed == nil || *r.VerifyPassed || r.Business == nil || *r.Business || r.Verification != "FAIL" || r.Error == "" {
		t.Fatalf("early exit must report verify_passed=false, business_verified=false and an error: %s", out)
	}
}

func countGitWorktrees(t *testing.T, ws string) int {
	t.Helper()
	return strings.Count(runGitTest(t, "-C", ws, "worktree", "list", "--porcelain"), "worktree ")
}

func TestDelegateWritableReadOnlyRejectedBeforeLaunch(t *testing.T) {
	yes := true
	for _, tc := range []struct {
		name      string
		plan      bool
		batch     bool
		wantErr   string
		approvals int
	}{
		{"plan mode", true, false, "delegate(worktree)", 0},
		{"plan mode batch", true, true, "delegate(worktree)", 0},
		{"approval denied", false, false, "delegate", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, fs, ws, _ := newGitDelegateEngine(t, permissions.CLIOverrides{Plan: tc.plan, AllowRead: !tc.plan})
			before := worktreeTempEntries(t)
			approvals := 0
			e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
				approvals++
				return ApproveDeny, nil
			}
			req := tools.DelegateRequest{Prompt: "write something", Writable: &yes}
			if tc.batch {
				req = tools.DelegateRequest{Tasks: []tools.DelegateTask{{Prompt: "read"}, {Prompt: "write", Writable: &yes}}}
			}
			out, err := e.delegate(t.Context(), req)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("delegate err = %v, want containing %q", err, tc.wantErr)
			}
			if out != "" {
				t.Fatalf("rejected delegate returned output %q", out)
			}
			if fs.callCount() != 0 {
				t.Fatalf("child launched before write approval: %d model calls", fs.callCount())
			}
			if approvals != tc.approvals {
				t.Fatalf("approve calls = %d, want %d", approvals, tc.approvals)
			}
			if after := worktreeTempEntries(t); len(after) != len(before) {
				t.Fatalf("rejected delegate left worktree dirs: %v", after)
			}
			if n := countGitWorktrees(t, ws); n != 1 {
				t.Fatalf("git worktree list has %d entries, want 1 (main only)", n)
			}
		})
	}
}

func TestDelegateWritableIsolatedWrite(t *testing.T) {
	yes := true
	for _, tc := range []struct {
		name       string
		verify     []tools.Assertion
		wantStatus string
	}{
		{"writable without verify", nil, "completed"},
		{"writable with verify", []tools.Assertion{{Kind: "file_exists", Path: "feature.txt"}}, "verified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, fs, ws, recordPath := newGitDelegateEngine(t, permissions.CLIOverrides{AllowWrite: true},
				respondChat("", "", []model.ToolCall{makeToolCall("w1", "write_file", `{"path":"feature.txt","content":"feature-body-marker"}`)}, model.Usage{}),
				respondChat("child created feature", "", nil, model.Usage{}),
			)
			out, err := e.delegate(t.Context(), tools.DelegateRequest{Prompt: "create feature", Writable: &yes, Verify: tc.verify})
			if err != nil {
				t.Fatalf("delegate: %v\n%s", err, out)
			}
			var report delegateReport
			if err := json.Unmarshal([]byte(out), &report); err != nil {
				t.Fatalf("writable delegate output is not JSON: %v\n%s", err, out)
			}
			if !strings.Contains(report.Response, "child created feature") || !strings.Contains(report.Response, "Worktree preserved:") {
				t.Fatalf("response missing child summary or preservation notice: %s", out)
			}
			if report.WorktreePath == "" || strings.HasPrefix(report.WorktreePath, ws) {
				t.Fatalf("worktree_path = %q, want an isolated directory outside %s", report.WorktreePath, ws)
			}
			if data, err := os.ReadFile(filepath.Join(report.WorktreePath, "feature.txt")); err != nil || string(data) != "feature-body-marker" {
				t.Fatalf("preserved worktree feature.txt = %q, err=%v", string(data), err)
			}
			if _, err := os.Stat(filepath.Join(ws, "feature.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("writable delegate leaked feature.txt into the main workspace (stat err = %v)", err)
			}
			if fs.callCount() != 2 {
				t.Fatalf("model calls = %d, want 2", fs.callCount())
			}
			if n := countGitWorktrees(t, ws); n != 2 {
				t.Fatalf("git worktree list has %d entries, want 2 (main + preserved)", n)
			}
			if tc.verify == nil {
				if report.VerifyPassed != nil || report.Business != nil || report.Verification != "" {
					t.Fatalf("unverified delegate must not claim verification fields: %s", out)
				}
			} else if report.VerifyPassed == nil || !*report.VerifyPassed || report.Business == nil || !*report.Business || report.Verification != "PASS" || report.Error != "" {
				t.Fatalf("verified delegate report = %s", out)
			}
			raw, err := os.ReadFile(recordPath)
			if err != nil {
				t.Fatalf("read subagent record: %v", err)
			}
			var rows []tools.SubagentRecord
			if err := json.Unmarshal(raw, &rows); err != nil || len(rows) != 1 {
				t.Fatalf("subagent records = %d, err=%v\n%s", len(rows), err, raw)
			}
			if rows[0].WorktreePath != report.WorktreePath || !strings.HasPrefix(rows[0].Branch, "lyon-business-wt-") || rows[0].Status != tc.wantStatus {
				t.Fatalf("subagent record = %+v, want worktree_path %q status %q", rows[0], report.WorktreePath, tc.wantStatus)
			}
		})
	}
}

func TestDelegateVerificationEarlyExitJSON(t *testing.T) {
	const verify = `,"max_verify_rounds":3,"verify":[{"kind":"file_exists","path":"artifact"}]`
	const writeNotes = `{"path":"notes.txt","content":"partial"}`
	slow := func(text string) fakeResponseFunc {
		return func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			time.Sleep(600 * time.Millisecond)
			writeChat(w, text, "", nil, model.Usage{})
		}
	}
	for _, tc := range []struct {
		name       string
		req        string
		writable   bool
		responses  []fakeResponseFunc
		wantErr    string
		wantReport string
		rounds     int
	}{
		{"max_steps budget exhausted", `{"prompt":"partial","max_steps":1` + verify + `}`, false,
			[]fakeResponseFunc{respondChat("partial", "", nil, model.Usage{})}, "", "max_steps budget exhausted", 1},
		{"max_tool_calls budget exhausted", `{"prompt":"partial","max_tool_calls":1` + verify + `}`, false,
			[]fakeResponseFunc{respondChat("", "", []model.ToolCall{makeToolCall("w1", "write_file", writeNotes)}, model.Usage{}), respondChat("done", "", nil, model.Usage{})}, "", "max_tool_calls budget exhausted", 1},
		{"max_steps limit stops child", `{"prompt":"partial","max_steps":1` + verify + `}`, false,
			[]fakeResponseFunc{respondChat("", "", []model.ToolCall{makeToolCall("w1", "write_file", writeNotes)}, model.Usage{})}, "child stopped: step_limit", "max_steps budget exhausted", 0},
		{"max_steps limit stops child in worktree", `{"prompt":"partial","max_steps":1` + verify + `}`, true,
			[]fakeResponseFunc{respondChat("", "", []model.ToolCall{makeToolCall("w1", "write_file", writeNotes)}, model.Usage{})}, "child stopped: step_limit", "max_steps budget exhausted", 0},
		{"max_tool_calls limit stops child", `{"prompt":"partial","max_tool_calls":1` + verify + `}`, false,
			[]fakeResponseFunc{respondChat("", "", []model.ToolCall{makeToolCall("w1", "write_file", writeNotes), makeToolCall("w2", "write_file", `{"path":"more.txt","content":"partial"}`)}, model.Usage{})}, "child stopped: tool_limit", "max_tool_calls budget exhausted", 0},
		{"subagent timed out", `{"prompt":"partial","timeout_secs":1` + verify + `}`, false,
			[]fakeResponseFunc{slow("partial"), slow("fixed")}, "deadline", "subagent timed out", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _, ws, _ := newGitDelegateEngine(t, permissions.CLIOverrides{AllowWrite: true}, tc.responses...)
			var req tools.DelegateRequest
			if err := json.Unmarshal([]byte(tc.req), &req); err != nil {
				t.Fatal(err)
			}
			if tc.writable {
				yes := true
				req.Writable = &yes
			}
			out, err := e.delegate(t.Context(), req)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("delegate err = %v, want nil (existing semantics)\n%s", err, out)
			case tc.wantErr == "deadline" && !errors.Is(err, context.DeadlineExceeded):
				t.Fatalf("delegate err = %v, want context.DeadlineExceeded\n%s", err, out)
			case tc.wantErr != "" && tc.wantErr != "deadline" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("delegate err = %v, want containing %q\n%s", err, tc.wantErr, out)
			}
			var report delegateReport
			if err := json.Unmarshal([]byte(out), &report); err != nil {
				t.Fatalf("early exit output is not JSON: %v\n%s", err, out)
			}
			report.failedVerification(t, out)
			if report.Error != tc.wantReport {
				t.Fatalf("error = %q, want %q: %s", report.Error, tc.wantReport, out)
			}
			if report.VerifyRounds != tc.rounds {
				t.Fatalf("verify_rounds = %d, want %d: %s", report.VerifyRounds, tc.rounds, out)
			}
			if tc.writable {
				if report.WorktreePath == "" || strings.HasPrefix(report.WorktreePath, ws) {
					t.Fatalf("worktree_path = %q, want the preserved isolated worktree: %s", report.WorktreePath, out)
				}
				if data, err := os.ReadFile(filepath.Join(report.WorktreePath, "notes.txt")); err != nil || string(data) != "partial" {
					t.Fatalf("preserved worktree notes.txt = %q, err=%v", string(data), err)
				}
				if !strings.Contains(err.Error(), "worktree preserved") {
					t.Fatalf("error must point at the preserved worktree: %v", err)
				}
				if _, err := os.Stat(filepath.Join(ws, "notes.txt")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("child write leaked into the main workspace (stat err = %v)", err)
				}
			} else if report.WorktreePath != "" {
				t.Fatalf("in-place delegate must not report worktree_path: %s", out)
			}
		})
	}
}

func TestDelegateUnsafeStorageNoLaunch(t *testing.T) {
	e, fs, ws, recordPath := newGitDelegateEngine(t, permissions.CLIOverrides{AllowWrite: true})
	if err := os.WriteFile(recordPath, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(recordPath, 0644); err != nil {
		t.Fatal(err)
	}
	yes := true
	for _, req := range []tools.DelegateRequest{{Prompt: "read only"}, {Prompt: "write", Writable: &yes}} {
		out, err := e.delegate(t.Context(), req)
		if err == nil || !strings.Contains(err.Error(), "unsafe subagent storage") {
			t.Fatalf("delegate %+v err = %v, want unsafe subagent storage\n%s", req, err, out)
		}
		if out != "" {
			t.Fatalf("unsafe storage returned output %q", out)
		}
	}
	if fs.callCount() != 0 {
		t.Fatalf("child launched with unsafe subagent storage: %d model calls", fs.callCount())
	}
	if n := countGitWorktrees(t, ws); n != 1 {
		t.Fatalf("git worktree list has %d entries, want 1 (main only)", n)
	}
	if info, err := os.Stat(recordPath); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("unsafe ledger was modified: info=%v err=%v", info, err)
	}
}

func TestDelegateEscalationBlocked(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	p, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowShell: true})
	if err != nil {
		t.Fatal(err)
	}
	fs := newFakeServer(t, respondChat("", "", []model.ToolCall{makeToolCall("sh", "shell", `{"command":"true","sandbox_permissions":"require_escalated","justification":"test"}`)}, model.Usage{}), respondChat("done", "", nil, model.Usage{}))
	e := &Engine{Perms: p, Workspace: ws, Client: fs.client(), Model: "mock", Registry: tools.NewDefaultRegistry(), Approve: func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
		t.Error("asked for escalation")
		return ApproveDeny, nil
	}}
	_, err = e.delegate(t.Context(), tools.DelegateRequest{Mode: "auto", Prompt: "check"})
	if err != nil {
		t.Fatal(err)
	}
	if got := toolResultsByID(t, fs.requestBody(1))["sh"]; !strings.Contains(got, "Escalated shell execution is denied in subagent context.") {
		t.Fatal(got)
	}
}
