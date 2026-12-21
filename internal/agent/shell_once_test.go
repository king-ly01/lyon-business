package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/king-ly01/lyonex/internal/model"
	"github.com/king-ly01/lyonex/internal/permissions"
	"github.com/king-ly01/lyonex/internal/sandbox"
	"github.com/king-ly01/lyonex/internal/tools"
)

func shellOnceEngine(t *testing.T, opts permissions.CLIOverrides) *Engine {
	isolateAgentTest(t)
	ws := t.TempDir()
	p, err := permissions.NewManager(ws, opts)
	if err != nil {
		t.Fatal(err)
	}
	tm := tools.NewTaskManager()
	t.Cleanup(tm.KillAll)
	return &Engine{Workspace: ws, Perms: p, Tasks: tm}
}

func shellOnceCall(t *testing.T, ctx context.Context, e *Engine, tool tools.Tool) ToolOutcome {
	t.Helper()
	const args = `{"command":"echo ran >> marker"}`
	var out ToolOutcome
	_, err := e.runSequentialToolCall(ctx, makeToolCall("test", tool.Name(), args), tool, json.RawMessage(args), Hooks{OnToolResult: func(o ToolOutcome) { out = o }}, &[]model.Message{})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestUnsandboxedOnce(t *testing.T) {
	// With no backend, any accidental fallback or leaked grant is observable on every OS.
	defer sandbox.SetDetectABIFuncForTest(func() (int, error) { return 0, errors.New("unavailable") })()
	ctx := WithLocalTurn(t.Context(), func() bool { return true })
	for _, tool := range []tools.Tool{&tools.ShellTool{}, &tools.BackgroundRunTool{}} {
		t.Run(tool.Name(), func(t *testing.T) {
			e := shellOnceEngine(t, permissions.CLIOverrides{})
			prompts := 0
			choice := ApproveUnsandboxedOnce
			e.Approve = func(c context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
				prompts++
				if !CanApproveUnsandboxed(c) {
					t.Fatal("missing choice 5")
				}
				return choice, nil
			}
			if out := shellOnceCall(t, ctx, e, tool); out.Status != ToolSucceeded {
				t.Fatalf("explicit: %+v", out)
			}
			if e.Perms.EffectiveSandbox() != sandbox.ModeWorkspaceWrite || e.Perms.EffectiveRule(permissions.CapShell) != permissions.Ask {
				t.Fatal("approval persisted")
			}
			for _, choice = range []ApprovalChoice{ApproveOnce, ApproveSession, ApproveUnsandboxedOnce} {
				if out := shellOnceCall(t, ctx, e, tool); out.Status != ToolFailed {
					t.Fatalf("ordinary approval: %+v", out)
				}
			}
			e.Perms.PromptNextShell()
			choice = ApproveDeny
			if out := shellOnceCall(t, ctx, e, tool); out.Status != ToolBlocked {
				t.Fatalf("forced prompt: %+v", out)
			}
			if out := shellOnceCall(t, ctx, e, tool); out.Status != ToolFailed || prompts != 4 {
				t.Fatalf("after review: %+v, prompts=%d", out, prompts)
			}
			if tool.Name() == "background_run" {
				deadline := time.Now().Add(5 * time.Second)
				for tasks := e.Tasks.List(); ; tasks = e.Tasks.List() {
					if len(tasks) != 1 || time.Now().After(deadline) {
						t.Fatalf("tasks=%+v", tasks)
					}
					if tasks[0].Status != tools.TaskRunning {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			data, err := os.ReadFile(filepath.Join(e.Workspace, "marker"))
			if err != nil || strings.TrimSpace(string(data)) != "ran" {
				t.Fatalf("marker=%q err=%v", data, err)
			}
		})
	}
}

func TestUnsandboxedOnceGuards(t *testing.T) {
	for _, name := range []string{"deny", "plan", "read-only", "delegate", "noninteractive", "parked", "park-during-prompt", "manage_task"} {
		t.Run(name, func(t *testing.T) {
			e := shellOnceEngine(t, permissions.CLIOverrides{Plan: name == "plan"})
			active := name != "parked"
			ctx := WithLocalTurn(t.Context(), func() bool { return active })
			var tool tools.Tool = &tools.ShellTool{}
			switch name {
			case "deny":
				if err := e.Perms.SetRule(permissions.ScopeSession, permissions.CapShell, permissions.Deny); err != nil {
					t.Fatal(err)
				}
			case "read-only":
				if err := e.Perms.SetSandbox(permissions.ScopeSession, sandbox.ModeReadOnly); err != nil {
					t.Fatal(err)
				}
			case "delegate":
				e.DelegateDepth = 1
			case "noninteractive":
				ctx = t.Context()
			case "manage_task":
				tool = &tools.ManageTaskTool{}
			}
			e.Perms.PromptNextShell()
			e.Approve = func(c context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
				if name == "deny" || name == "plan" || CanApproveUnsandboxed(c) != (name == "park-during-prompt") {
					t.Fatal("incorrect approval availability")
				}
				active = false
				return ApproveUnsandboxedOnce, nil
			}
			if out := shellOnceCall(t, ctx, e, tool); out.Status != ToolBlocked {
				t.Fatalf("unexpected execution: %+v", out)
			}
		})
	}
}
