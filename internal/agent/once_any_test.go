package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func onceAnyEngine(t *testing.T) *Engine {
	t.Helper()
	e := shellOnceEngine(t, permissions.CLIOverrides{})
	reg := tools.NewRegistry()
	for _, tool := range []tools.Tool{&tools.ReadFileTool{}, &tools.ShellTool{}} {
		reg.Register(tool)
	}
	e.Registry = reg
	putFile(t, filepath.Join(e.Workspace, "note.txt"), "hello\n")
	return e
}

func readCall(t *testing.T, ctx context.Context, e *Engine) ToolOutcome {
	t.Helper()
	return shellArgsCall(t, ctx, e, &tools.ReadFileTool{}, `{"path":"note.txt"}`)
}

// /permissions once asks for a review of the next local tool call, whatever its
// capability: a call a rule would allow is prompted with once or deny only, the
// request is spent by that one call, a denied call leaves it pending, and a
// context that cannot review does not spend it.
func TestPermissionsOnceCoversAnyToolCall(t *testing.T) {
	e := onceAnyEngine(t)
	active := true
	ctx := WithLocalTurn(t.Context(), func() bool { return active })
	prompts := 0
	e.Approve = func(c context.Context, name string, cap permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
		prompts++
		if name != "read_file" || cap != permissions.CapRead {
			t.Errorf("prompted for %s (%s)", name, cap)
		}
		if !MandatoryCallReview(c) || MandatoryShellReview(c) || CanRememberAlways(c) || CanApproveUnsandboxed(c) {
			t.Errorf("a one-time review must offer once or deny only")
		}
		return ApproveOnce, nil
	}
	// read_file is allowed by default; the request forces the review all the same.
	e.Perms.PromptNextCall()
	if out := readCall(t, ctx, e); out.Status != ToolSucceeded || prompts != 1 {
		t.Fatalf("first call: %+v prompts=%d", out, prompts)
	}
	if out := readCall(t, ctx, e); out.Status != ToolSucceeded || prompts != 1 {
		t.Fatalf("the request must be spent: %+v prompts=%d", out, prompts)
	}

	// A denied call leaves the request pending for the next one.
	if err := e.Perms.SetRule(permissions.ScopeSession, permissions.CapRead, permissions.Deny); err != nil {
		t.Fatal(err)
	}
	e.Perms.PromptNextCall()
	if out := readCall(t, ctx, e); out.Status != ToolBlocked || prompts != 1 {
		t.Fatalf("denied call: %+v prompts=%d", out, prompts)
	}
	if err := e.Perms.SetRule(permissions.ScopeSession, permissions.CapRead, permissions.Allow); err != nil {
		t.Fatal(err)
	}
	if out := readCall(t, ctx, e); out.Status != ToolSucceeded || prompts != 2 {
		t.Fatalf("pending request must reach the next call: %+v prompts=%d", out, prompts)
	}

	// A session grant is no answer to a one-time review.
	e.Perms.PromptNextCall()
	e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
		return ApproveSession, nil
	}
	if out := readCall(t, ctx, e); out.Status != ToolBlocked {
		t.Fatalf("session grant answered a one-time review: %+v", out)
	}
	if _, _ = e.Perms.EvaluateTool(permissions.CapRead, "read_file"); e.Perms.RuleBeforeAutoApprove(permissions.CapRead) != permissions.Allow {
		t.Fatal("the refused session grant was kept")
	}

	// A delegate or a parked turn cannot review, so it does not spend the request.
	e.Perms.PromptNextCall()
	e.DelegateDepth = 1
	if out := readCall(t, ctx, e); out.Status != ToolSucceeded {
		t.Fatalf("delegate call: %+v", out)
	}
	e.DelegateDepth = 0
	active = false
	if out := readCall(t, ctx, e); out.Status != ToolSucceeded {
		t.Fatalf("parked call: %+v", out)
	}
	active = true
	e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
		prompts++
		return ApproveOnce, nil
	}
	if out := readCall(t, ctx, e); out.Status != ToolSucceeded || prompts != 3 {
		t.Fatalf("local call after delegate and park: %+v prompts=%d", out, prompts)
	}

	// Cancelling clears the request; a shell command still spends it as before.
	e.Perms.PromptNextCall()
	e.Perms.TakeCallPrompt()
	if out := readCall(t, ctx, e); out.Status != ToolSucceeded || prompts != 3 {
		t.Fatalf("cancelled request: %+v prompts=%d", out, prompts)
	}
	e.Perms.PromptNextCall()
	e.Approve = func(c context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
		if !MandatoryShellReview(c) || !CanApproveUnsandboxed(c) {
			t.Error("shell review must keep the unsandboxed choice")
		}
		return ApproveOnce, nil
	}
	if out := shellOnceCall(t, ctx, e, &tools.ShellTool{}); out.Status != ToolSucceeded {
		t.Fatalf("shell call: %+v", out)
	}
}

// "4. Always allow globally" saves one exact allow rule in the user's rule file
// and the approved call runs; the same command then runs without a prompt. An
// approval that cannot be pinned down, or one a stricter rule overtakes while
// it is pending, is refused and nothing runs.
func TestApproveAlwaysSavesExactGlobalRule(t *testing.T) {
	e := shellOnceEngine(t, permissions.CLIOverrides{})
	e.Lang = "en"
	ctx := WithLocalTurn(t.Context(), func() bool { return true })
	rulesPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "lyon-business", "permission-rules.json")
	if _, err := os.Stat(rulesPath); !os.IsNotExist(err) {
		t.Fatalf("rule file exists before any approval: %v", err)
	}
	e.Approve = func(c context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
		if !CanRememberAlways(c) {
			t.Error("an ordinary command must be rememberable")
		}
		return ApproveAlways, nil
	}
	var out ToolOutcome
	var notices []string
	hooks := Hooks{OnToolResult: func(o ToolOutcome) { out = o }, OnNotice: func(line string) { notices = append(notices, line) }}
	rawArgs := json.RawMessage(`{"command":"echo ran >> marker"}`)
	if _, err := e.runSequentialToolCall(ctx, makeToolCall("test", "shell", string(rawArgs)), &tools.ShellTool{}, rawArgs, hooks, &[]model.Message{}); err != nil {
		t.Fatal(err)
	}
	if out.Status != ToolSucceeded {
		t.Fatalf("approved call: %+v", out)
	}
	if len(notices) != 1 || notices[0] != "☑ Global approval saved" {
		t.Fatalf("notices = %q", notices)
	}
	data, err := os.ReadFile(rulesPath)
	if err != nil || string(data) != "{\n  \"allow\": [\n    \"command(echo ran >> marker)\"\n  ]\n}\n" {
		t.Fatalf("rule file = %q, %v", data, err)
	}
	e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
		t.Error("the remembered command was prompted again")
		return ApproveDeny, nil
	}
	if out := shellOnceCall(t, ctx, e, &tools.ShellTool{}); out.Status != ToolSucceeded {
		t.Fatalf("remembered call: %+v", out)
	}
	if d, _, _ := e.Perms.EvaluateCommand("shell", "echo other >> marker"); d != permissions.Ask {
		t.Fatalf("the rule is not exact: %s", d)
	}

	// A command carrying inline credentials cannot be remembered, so the
	// choice is refused even if a reviewer returns it.
	args := `{"command":"curl -u admin:secret https://example.invalid/"}`
	e.Approve = func(c context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
		if CanRememberAlways(c) {
			t.Error("a credential-bearing command must not be rememberable")
		}
		return ApproveAlways, nil
	}
	if out := shellArgsCall(t, ctx, e, &tools.ShellTool{}, args); out.Status != ToolBlocked {
		t.Fatalf("unrememberable approval ran: %+v", out)
	}
	// A mandatory review or a one-time review offers no save.
	putFile(t, filepath.Join(e.Workspace, ".lyon-business", "permission-rules.json"), `{"ask":["command(echo ran >> marker)"]}`)
	if out := shellOnceCall(t, ctx, e, &tools.ShellTool{}); out.Status != ToolBlocked {
		t.Fatalf("ask rule: %+v", out)
	}
	e.Approve = func(c context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
		if CanRememberAlways(c) {
			t.Error("a mandatory review must not be rememberable")
		}
		return ApproveAlways, nil
	}
	if out := shellOnceCall(t, ctx, e, &tools.ShellTool{}); out.Status != ToolBlocked {
		t.Fatalf("mandatory review accepted a save: %+v", out)
	}
	// A deny rule added while the approval is pending wins: no save, no run.
	args = `{"command":"printf ran >> marker2"}`
	e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
		putFile(t, filepath.Join(e.Workspace, ".lyon-business", "permission-rules.json"), `{"deny":["command_prefix(printf)"]}`)
		return ApproveAlways, nil
	}
	if out := shellArgsCall(t, ctx, e, &tools.ShellTool{}, args); out.Status != ToolBlocked {
		t.Fatalf("denied while pending: %+v", out)
	}
	if _, err := os.Stat(filepath.Join(e.Workspace, "marker2")); err == nil {
		t.Fatal("the denied command ran")
	}
	if data, _ := os.ReadFile(rulesPath); string(data) != "{\n  \"allow\": [\n    \"command(echo ran >> marker)\"\n  ]\n}\n" {
		t.Fatalf("rule file changed by a refused save: %q", data)
	}
	// The pending one-time request leaves no room for a save either.
	e.Perms.PromptNextCall()
	e.Approve = func(c context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
		if CanRememberAlways(c) || !MandatoryCallReview(c) && !MandatoryShellReview(c) {
			t.Error("a one-time review must not be rememberable")
		}
		return ApproveAlways, nil
	}
	if out := shellArgsCall(t, ctx, e, &tools.ShellTool{}, args); out.Status != ToolBlocked {
		t.Fatalf("one-time review accepted a save: %+v", out)
	}
}
