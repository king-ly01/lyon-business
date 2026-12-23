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

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/tools"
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
	return shellArgsCall(t, ctx, e, tool, `{"command":"echo ran >> marker"}`)
}

func shellArgsCall(t *testing.T, ctx context.Context, e *Engine, tool tools.Tool, args string) ToolOutcome {
	t.Helper()
	var out ToolOutcome
	_, err := e.runSequentialToolCall(ctx, makeToolCall("test", tool.Name(), args), tool, json.RawMessage(args), Hooks{OnToolResult: func(o ToolOutcome) { out = o }}, &[]model.Message{})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

const escalationArgs = `{"command":"echo ran >> marker","sandbox_permissions":"require_escalated","justification":"write output outside workspace"}`

func TestMandatoryCommandReview(t *testing.T) {
	e := shellOnceEngine(t, permissions.CLIOverrides{})
	dir := filepath.Join(e.Workspace, ".lyon-business")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	put := func(level string) {
		if err := os.WriteFile(filepath.Join(dir, "permission-rules.json"), []byte(`{"`+level+`":["command_prefix(echo)"]}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put("ask")
	for _, choice := range []ApprovalChoice{ApproveSession, ApproveUnsandboxedOnce} {
		e.Approve = func(ctx context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
			if !MandatoryShellReview(ctx) {
				t.Fatal("not mandatory")
			}
			if choice == ApproveUnsandboxedOnce {
				put("deny")
			}
			return choice, nil
		}
		out := shellOnceCall(t, WithLocalTurn(t.Context(), func() bool { return true }), e, &tools.ShellTool{})
		if out.Status != ToolBlocked || e.Perms.EffectiveRule(permissions.CapShell) != permissions.Ask {
			t.Fatalf("unexpected grant: %+v", out)
		}
	}
	if _, err := os.Stat(filepath.Join(e.Workspace, "marker")); !os.IsNotExist(err) {
		t.Fatal("side effect")
	}
}

func TestRequestedEscalation(t *testing.T) {
	defer sandbox.SetDetectABIFuncForTest(func() (int, error) { return 0, errors.New("unavailable") })()
	ctx := WithLocalTurn(t.Context(), func() bool { return true })
	for _, tool := range []tools.Tool{&tools.ShellTool{}, &tools.BackgroundRunTool{}} {
		for _, policy := range []string{"ask", "allow", "global", "remembered"} {
			t.Run(tool.Name()+"/"+policy, func(t *testing.T) {
				e := shellOnceEngine(t, permissions.CLIOverrides{AllowShell: policy == "allow"})
				switch policy {
				case "global":
					if err := e.Perms.SetGlobalAutoApprove(true); err != nil {
						t.Fatal(err)
					}
					if out := shellArgsCall(t, ctx, e, tool, escalationArgs); out.Status != ToolSucceeded {
						t.Fatal(out)
					}
					return
				case "remembered":
					e.Perms.GrantSession(permissions.CapShell, tool.Name())
				}
				for _, choice := range []ApprovalChoice{ApproveOnce, ApproveSession, ApproveDeny, ApproveUnsandboxedOnce, ApproveDeny} {
					prompts := 0
					e.Approve = func(c context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
						prompts++
						r := ShellApprovalRequest(c)
						if !CanApproveUnsandboxed(c) || r.Command != "echo ran >> marker" || r.Justification != "write output outside workspace" {
							t.Fatalf("review: %+v", r)
						}
						return choice, nil
					}
					want := ToolBlocked
					if choice == ApproveUnsandboxedOnce {
						want = ToolSucceeded
					}
					out := shellArgsCall(t, ctx, e, tool, escalationArgs)
					if prompts != 1 || out.Status != want {
						t.Fatalf("choice=%v prompts=%d out=%+v", choice, prompts, out)
					}
				}
				e.Approve = nil
				want := ToolBlocked
				if out := shellArgsCall(t, ctx, e, tool, `{"command":"echo ordinary","sandbox_permissions":"use_default"}`); out.Status != want {
					t.Fatalf("ordinary: %+v", out)
				}
			})
		}
	}
}

func TestInvalidShellRequestBeforeApproval(t *testing.T) {
	e := shellOnceEngine(t, permissions.CLIOverrides{})
	e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
		t.Fatal("unexpected approval")
		return ApproveDeny, nil
	}
	ctx := WithLocalTurn(t.Context(), func() bool { return true })
	for _, tool := range []tools.Tool{&tools.ShellTool{}, &tools.BackgroundRunTool{}} {
		for _, fields := range []string{`"sandbox_permissions":""`, `"sandbox_permissions":null`, `"sandbox_permissions":true`, `"sandbox_permissions":"off"`, `"sandbox_permissions":"require_escalated"`, `"sandbox_permissions":"require_escalated","justification":" \t"`, `"justification":42`, `"justification":null`} {
			if out := shellArgsCall(t, ctx, e, tool, `{"command":"echo bad",`+fields+`}`); out.Status != ToolFailed {
				t.Fatalf("%s: %+v", fields, out)
			}
		}
	}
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
			for _, choice = range []ApprovalChoice{ApproveOnce, ApproveSession, ApproveUnsandboxedSession} {
				if out := shellOnceCall(t, ctx, e, tool); out.Status != ToolBlocked {
					t.Fatalf("ordinary approval: %+v", out)
				}
			}
			e.Perms.PromptNextCall()
			choice = ApproveDeny
			if out := shellOnceCall(t, ctx, e, tool); out.Status != ToolBlocked {
				t.Fatalf("forced prompt: %+v", out)
			}
			if out := shellOnceCall(t, ctx, e, tool); out.Status != ToolBlocked || prompts != 6 {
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
			e.Perms.PromptNextCall()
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
			if name != "manage_task" {
				active = name != "parked" && name != "park-during-prompt"
				e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
					t.Fatal("unexpected approval")
					return ApproveDeny, nil
				}
				if out := shellArgsCall(t, ctx, e, tool, escalationArgs); out.Status != ToolBlocked {
					t.Fatalf("unexpected escalation: %+v", out)
				}
			}
		})
	}
}

func TestAutoSafeHardBlock(t *testing.T) {
	e := shellOnceEngine(t, permissions.CLIOverrides{AllowShell: true})
	if err := e.Perms.SetPreset(permissions.PresetAutoSafe, false); err != nil {
		t.Fatal(err)
	}
	e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
		t.Fatal("unexpected approval prompt")
		return ApproveSession, nil
	}
	for _, tool := range []tools.Tool{&tools.ShellTool{}, &tools.BackgroundRunTool{}} {
		out := shellArgsCall(t, t.Context(), e, tool, `{"command":"false && git push --force origin main"}`)
		if out.Status != ToolBlocked || !strings.Contains(out.Output, "AutoSafe [git-force]") {
			t.Errorf("%+v", out)
		}
	}
}
