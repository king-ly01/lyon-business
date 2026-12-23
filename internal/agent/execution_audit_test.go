//go:build unix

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
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func auditedEngine(t *testing.T, allow bool) (*Engine, string) {
	e := shellOnceEngine(t, permissions.CLIOverrides{AllowShell: allow, Sandbox: sandbox.ModeOff})
	dir := t.TempDir()
	s, err := store.OpenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := s.Create(e.Workspace, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	e.Store = s
	e.SessionID = meta.ID
	return e, filepath.Join(dir, "execution-audit")
}

func TestDelegateFinalSaveFailureKeepsResponse(t *testing.T) {
	e, _ := auditedEngine(t, false)
	path, err := e.Store.SubagentPath(e.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		if err := os.Chmod(path, 0644); err != nil {
			t.Error(err)
		}
		writeChat(w, "completed task", "", nil, model.Usage{})
	})
	e.Client, e.Model = fs.client(), "mock"
	out, err := e.delegate(t.Context(), tools.DelegateRequest{Prompt: "check"})
	if err != nil || out != "completed task" {
		t.Fatal(out, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0644 {
		t.Fatal("changed unsafe record", err)
	}
}

func TestDelegateTimeoutToolJSON(t *testing.T) {
	e, _ := auditedEngine(t, false)
	fs := newFakeServer(t, func(_ http.ResponseWriter, r *http.Request, _ []byte) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
			t.Error("child request not cancelled")
		}
	})
	e.Client, e.Model = fs.client(), "mock"
	out := shellArgsCall(t, t.Context(), e, &tools.DelegateTool{}, `{"prompt":"check","timeout_secs":1,"verify":[{"kind":"regex","path":"file","pattern":"x"}]}`)
	var report map[string]any
	if !errors.Is(out.Err, context.DeadlineExceeded) || json.Unmarshal([]byte(out.Output), &report) != nil || report["error"] != "subagent timed out" || report["verify_passed"] != false || report["business_verified"] != false {
		t.Fatal(out)
	}
}

func TestReadOnlySubagentQuery(t *testing.T) {
	for _, overrides := range []permissions.CLIOverrides{{Plan: true}, {AllowRead: true}} {
		e, _ := auditedEngine(t, false)
		p, err := permissions.NewManager(e.Workspace, overrides)
		if err != nil {
			t.Fatal(err)
		}
		e.Perms = p
		e.PlanOnly = overrides.Plan
		fs := newFakeServer(t, respondChat("", "", []model.ToolCall{makeToolCall("query", "manage_task", `{"action":"subagents"}`)}, model.Usage{}), respondChat("done", "", nil, model.Usage{}))
		e.Registry, e.Client, e.Model = tools.NewDefaultRegistry(), fs.client(), "mock"
		if _, err := e.RunTurn(t.Context(), "list subagents", Hooks{}); err != nil {
			t.Fatal(err)
		}
		if got := toolResultsByID(t, fs.requestBody(1))["query"]; got != "[]" {
			t.Errorf("plan=%t: %s", overrides.Plan, got)
		}
		out := shellArgsCall(t, t.Context(), e, &tools.ManageTaskTool{}, `{"action":"kill","task_id":"test"}`)
		if out.Status != ToolBlocked {
			t.Errorf("plan=%t: kill allowed: %+v", overrides.Plan, out)
		}
	}
}

func TestAuditFailClosed(t *testing.T) {
	e, dir := auditedEngine(t, true)
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []tools.Tool{&tools.ShellTool{}, &tools.BackgroundRunTool{}, &tools.ManageTaskTool{}, &tools.DelegateTool{}} {
		out := shellOnceCall(t, t.Context(), e, tool)
		if out.Status != ToolBlocked || !strings.Contains(out.Output, "execution audit unavailable") {
			t.Fatal(out)
		}
	}
	if _, err := os.Stat(filepath.Join(e.Workspace, "marker")); !os.IsNotExist(err) {
		t.Fatal("ran despite failed audit")
	}
	e, dir = auditedEngine(t, false)
	e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
		return ApproveOnce, os.Chmod(dir, 0755)
	}
	out := shellOnceCall(t, t.Context(), e, &tools.ShellTool{})
	if out.Status != ToolBlocked || !strings.Contains(out.Output, "execution audit unavailable") {
		t.Fatal(out)
	}
	if _, err := os.Stat(filepath.Join(e.Workspace, "marker")); !os.IsNotExist(err) {
		t.Fatal("ran after approval")
	}
}

func TestAuditInterrupted(t *testing.T) {
	e, dir := auditedEngine(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
		cancel()
		return ApproveOnce, nil
	}
	args := `{"command":"echo CANARY"}`
	_, err := e.runSequentialToolCall(ctx, makeToolCall("call", "shell", args), &tools.ShellTool{}, json.RawMessage(args), Hooks{}, &[]model.Message{})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	rows, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	for _, path := range rows {
		b, _ := os.ReadFile(path)
		var row store.AuditEvent
		if json.Unmarshal(b, &row) == nil && row.Stage == "result" && row.Outcome == "interrupted" {
			return
		}
	}
	t.Fatal("missing interrupted result")
}

func TestAuditVerifyAndReadRules(t *testing.T) {
	e, dir := auditedEngine(t, true)
	call := func(id string, tool tools.Tool, args string) ToolOutcome {
		var out ToolOutcome
		_, err := e.runSequentialToolCall(t.Context(), makeToolCall(id, tool.Name(), args), tool, json.RawMessage(args), Hooks{OnToolResult: func(o ToolOutcome) { out = o }}, &[]model.Message{})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := call("start", &tools.BackgroundRunTool{}, `{"command":"echo CANARY > artifact"}`); out.Status != ToolSucceeded {
		t.Fatal(out)
	}
	manage := &tools.ManageTaskTool{}
	if out := call("wait", manage, `{"action":"wait","task_id":"task-1"}`); !strings.Contains(out.Output, `"audit_written":true`) {
		t.Fatal(out)
	}
	args := `{"action":"verify","task_id":"task-1","checks":[{"kind":"regex","path":"artifact","pattern":"CANARY"}]}`
	out := call("verify", manage, args)
	if !strings.Contains(out.Output, `"business_verified":true`) {
		t.Fatal(out)
	}
	e.Verify = "code"
	a := e.newAcceptance("verify")
	a.observe(makeToolCall("verify", "manage_task", args), activity{}, toolCallOutcome{}, out.Output)
	if a.verdict() != "PASS" {
		t.Fatal(a.checklist())
	}
	putFile(t, filepath.Join(e.Workspace, ".lyon-business", "permission-rules.json"), `{"deny":["read_file(secret)"]}`)
	for id, raw := range map[string]string{"mixed": strings.Replace(args, `}]`, `},{"kind":"file_exists","path":"secret"}]`, 1), "top": strings.Replace(args, `"checks"`, `"path":"secret","checks"`, 1)} {
		if out := call(id, manage, raw); out.Status != ToolBlocked || strings.Contains(out.Output, "business_verified") {
			t.Fatal(out)
		}
	}
	if err := e.Perms.SetRule(permissions.ScopeSession, permissions.CapRead, permissions.Deny); err != nil {
		t.Fatal(err)
	}
	if out := call("denied", manage, args); out.Status != ToolBlocked {
		t.Fatal(out)
	}
	rows, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	counts := map[string]int{}
	for _, p := range rows {
		data, _ := os.ReadFile(p)
		var row store.AuditEvent
		if json.Unmarshal(data, &row) != nil || strings.Contains(string(data), "CANARY") || strings.Contains(string(data), "artifact") || strings.Contains(string(data), e.SessionID) {
			t.Fatal(string(data))
		}
		if row.Stage == "background_final" {
			var fields map[string]any
			if json.Unmarshal(data, &fields) != nil || fields["task_id"] != "task-1" || fields["status"] != "done" || fields["exit_code"] != float64(0) || row.Outcome != "done" {
				t.Fatal(string(data))
			}
		}
		counts[row.Stage]++
		if row.Stage == "verify" && (row.BusinessVerified == nil || !*row.BusinessVerified) {
			t.Fatal(string(data))
		}
	}
	if counts["background_final"] != 1 || counts["verify"] != 1 || counts["review"] != 3 {
		t.Fatal(counts)
	}
}

func TestUnsandboxedSessionPolicy(t *testing.T) {
	defer sandbox.SetDetectABIFuncForTest(func() (int, error) { return 0, errors.New("unavailable") })()
	ctx := WithLocalTurn(t.Context(), func() bool { return true })
	e, dir := auditedEngine(t, false)
	var err error
	e.Perms, err = permissions.NewManager(e.Workspace, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	prompts := 0
	e.Approve = func(c context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
		prompts++
		if CanApproveUnsandboxedSession(c) == MandatoryShellReview(c) {
			t.Fatal("wrong session option")
		}
		return ApproveUnsandboxedSession, nil
	}
	tool := &tools.ShellTool{}
	if out := shellArgsCall(t, ctx, e, tool, escalationArgs); out.Status != ToolSucceeded {
		t.Fatal(out)
	}
	if out := shellOnceCall(t, ctx, e, tool); out.Status != ToolSucceeded || prompts != 1 {
		t.Fatal(out, prompts)
	}
	if out := shellOnceCall(t, t.Context(), e, tool); out.Status != ToolBlocked || !strings.Contains(out.Output, "backend_unavailable") {
		t.Fatal(out)
	}
	meta, err := e.Store.Create(e.Workspace, "new", "new")
	if err != nil {
		t.Fatal(err)
	}
	e.SessionID = meta.ID
	if err := e.Perms.SetGlobalAutoApprove(true); err != nil {
		t.Fatal(err)
	}
	if out := shellArgsCall(t, ctx, e, tool, escalationArgs); out.Status != ToolSucceeded || prompts != 1 {
		t.Fatal(out, prompts)
	}
	rows, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	sources := map[string]bool{}
	for _, path := range rows {
		b, _ := os.ReadFile(path)
		var r store.AuditEvent
		if json.Unmarshal(b, &r) != nil {
			t.Fatal(string(b))
		}
		if r.Stage == "authorization" && r.UnsandboxedSession && !r.UnsandboxedOnce && r.Outcome == "allowed" {
			sources[r.Source] = true
		}
	}
	for _, source := range []string{"review_unsandboxed_session", "session_unsandboxed", "global_auto_unsandboxed"} {
		if !sources[source] {
			t.Fatal(sources)
		}
	}
	blocked := func() {
		t.Helper()
		if out := shellArgsCall(t, ctx, e, tool, escalationArgs); out.Status != ToolBlocked {
			t.Fatal(out)
		}
	}
	e.Perms.PromptNextCall()
	blocked()
	e.PlanOnly = true
	blocked()
	e.PlanOnly = false
	e.DelegateDepth = 1
	blocked()
	e.DelegateDepth = 0
	t.Setenv(sandbox.NetworkEnv, "invalid")
	blocked()
	t.Setenv(sandbox.NetworkEnv, "")
	rules := filepath.Join(e.Workspace, ".lyon-business", "permission-rules.json")
	putFile(t, rules, `{"ask":["command_prefix(echo)"]}`)
	blocked()
	putFile(t, rules, `{"deny":["command_prefix(echo)"]}`)
	blocked()
	if prompts != 3 {
		t.Fatal(prompts)
	}
}

func TestWorkingSandboxGlobalAuto(t *testing.T) {
	if sandbox.EnsureSupported(sandbox.ModeWorkspaceWrite) != nil {
		t.Skip("no filesystem backend")
	}
	e := shellOnceEngine(t, permissions.CLIOverrides{})
	e.SessionID = "test"
	if err := e.Perms.SetGlobalAutoApprove(true); err != nil {
		t.Fatal(err)
	}
	ctx := WithLocalTurn(t.Context(), func() bool { return true })
	prompted := false
	e.Approve = func(c context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
		prompted = true
		if CanApproveUnsandboxedSession(c) {
			t.Fatal("session offered")
		}
		return ApproveUnsandboxedSession, nil
	}
	if out := shellArgsCall(t, ctx, e, &tools.ShellTool{}, escalationArgs); out.Status != ToolBlocked || !prompted {
		t.Fatal(out)
	}
	dir, err := os.MkdirTemp("/var/tmp", "lyon-business-outside-")
	if err != nil {
		t.Skip(err)
	}
	defer os.RemoveAll(dir)
	outside := filepath.Join(dir, "outside")
	args, _ := json.Marshal(map[string]string{"command": "echo bad > " + outside})
	if out := shellArgsCall(t, ctx, e, &tools.ShellTool{}, string(args)); out.Status == ToolSucceeded {
		t.Fatal(out)
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatal("sandbox bypassed")
	}
}
