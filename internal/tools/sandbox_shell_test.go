package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/sandbox"
)

func TestShellApprovalBinding(t *testing.T) {
	for _, tool := range []Tool{&ShellTool{}, &BackgroundRunTool{}} {
		t.Run(tool.Name(), func(t *testing.T) {
			env := &Env{Workspace: t.TempDir(), Sandbox: sandbox.ModeOff, Tasks: NewTaskManager()}
			defer env.Tasks.KillAll()
			const raw = `{"command":"echo original","sandbox_permissions":"require_escalated","justification":"test output"}`
			if _, err := tool.Execute(t.Context(), json.RawMessage(raw), env); err == nil {
				t.Fatal("accepted missing approval")
			}
			r, err := ParseShellRequest(json.RawMessage(raw))
			if err != nil {
				t.Fatal(err)
			}
			env.ApprovedShell = &r
			if _, err := tool.Execute(t.Context(), json.RawMessage(strings.Replace(raw, "original", "changed", 1)), env); err == nil {
				t.Fatal("accepted changed command")
			}
			env.ApprovedShell = nil
			out, err := tool.Execute(t.Context(), json.RawMessage(`{"command":"echo ordinary","sandbox_permissions":"use_default"}`), env)
			if err != nil || !strings.Contains(out, "ordinary") {
				t.Fatalf("ordinary: %q %v", out, err)
			}
		})
	}
}

func assertSandboxUnavailable(t *testing.T, what string, err, cause error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: error = nil, want one wrapping sandbox.ErrLandlockUnavailable", what)
	}
	if !errors.Is(err, sandbox.ErrLandlockUnavailable) {
		t.Fatalf("%s: error %v does not wrap sandbox.ErrLandlockUnavailable", what, err)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("%s: error %v does not wrap probe cause %v", what, err, cause)
	}
	for _, want := range []string{"--sandbox off", "sandbox=off"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: error %v does not mention %q", what, err, want)
		}
	}
}

func assertMarker(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if strings.TrimSpace(string(data)) != want {
		t.Fatalf("%s = %q, want %q", path, data, want)
	}
}

func assertNoFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists, want it never created (stat error = %v)", path, err)
	}
}

// waitForTaskEnd polls a task until it leaves TaskRunning.
func waitForTaskEnd(t *testing.T, tm *TaskManager, id string) TaskSnapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap, err := tm.Status(id)
		if err == nil && snap.Status != TaskRunning {
			return *snap
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s to leave %q", id, TaskRunning)
	return TaskSnapshot{}
}

// TestShellToolsRefuseUnsupportedLandlockNeverFallsBack injects a kernel without
// Landlock and proves that neither the foreground nor the background tool runs the
// command, for every non-off mode, while an explicit off still runs.
func TestShellToolsRefuseUnsupportedLandlockNeverFallsBack(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	cause := errors.New("landlock_create_ruleset (version): function not implemented")
	restore := sandbox.SetDetectABIFuncForTest(func() (int, error) { return 0, cause })
	defer restore()

	modes := []struct {
		name string
		mode sandbox.Mode
	}{
		{"workspace-write", sandbox.ModeWorkspaceWrite},
		{"read-only", sandbox.ModeReadOnly},
		{"normalized READ-ONLY", sandbox.Mode(" Read-Only ")},
		{"default empty", sandbox.Mode("")},
	}
	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			fgMarker := filepath.Join(ws, "fg.txt")
			bgMarker := filepath.Join(ws, "bg.txt")

			sh := &ShellTool{}
			env := &Env{Workspace: ws, Sandbox: tc.mode}
			out, err := sh.Execute(ctx, mustJSON(t, map[string]any{"command": "echo ran > fg.txt"}), env)
			if out != "" {
				t.Fatalf("foreground output = %q, want empty", out)
			}
			assertSandboxUnavailable(t, "shell", err, cause)
			assertNoFile(t, fgMarker)

			tm := NewTaskManager()
			defer tm.KillAll()
			bg := &BackgroundRunTool{}
			env.Tasks = tm
			out, err = bg.Execute(ctx, mustJSON(t, map[string]any{"command": "echo ran > bg.txt"}), env)
			if out != "" {
				t.Fatalf("background output = %q, want empty", out)
			}
			assertSandboxUnavailable(t, "background_run", err, cause)
			assertNoFile(t, bgMarker)
			if list := tm.List(); len(list) != 0 {
				t.Fatalf("tasks registered despite refusal: %+v", list)
			}
		})
	}

	t.Run("off still runs", func(t *testing.T) {
		ws := t.TempDir()
		sh := &ShellTool{}
		env := &Env{Workspace: ws, Sandbox: sandbox.ModeOff}
		out, err := sh.Execute(ctx, mustJSON(t, map[string]any{"command": "echo ran > fg.txt && cat fg.txt"}), env)
		if err != nil {
			t.Fatalf("foreground off: %v", err)
		}
		if strings.TrimSpace(out) != "ran" {
			t.Fatalf("foreground off output = %q, want %q", out, "ran")
		}
		assertMarker(t, filepath.Join(ws, "fg.txt"), "ran")

		tm := NewTaskManager()
		defer tm.KillAll()
		env.Tasks = tm
		bg := &BackgroundRunTool{}
		startOut, err := bg.Execute(ctx, mustJSON(t, map[string]any{"command": "echo ran > bg.txt"}), env)
		if err != nil {
			t.Fatalf("background off: %v", err)
		}
		if !strings.HasPrefix(startOut, "started task-1 ") {
			t.Fatalf("background off start output = %q", startOut)
		}
		snap := waitForTaskEnd(t, tm, "task-1")
		if snap.Status != TaskDone || snap.ExitCode != 0 {
			t.Fatalf("background off task ended %+v", snap)
		}
		assertMarker(t, filepath.Join(ws, "bg.txt"), "ran")
	})

	t.Run("unknown mode is an error, not a bypass", func(t *testing.T) {
		ws := t.TempDir()
		sh := &ShellTool{}
		env := &Env{Workspace: ws, Sandbox: sandbox.Mode("unrestricted")}
		_, err := sh.Execute(ctx, mustJSON(t, map[string]any{"command": "echo ran > fg.txt"}), env)
		if err == nil || !strings.Contains(err.Error(), `unknown sandbox mode "unrestricted"`) {
			t.Fatalf("unknown mode error = %v", err)
		}
		assertNoFile(t, filepath.Join(ws, "fg.txt"))
	})
}

// TestShellToolsReportSandboxStartupFailure covers the two ways a sandboxed shell
// fails to start. A workspace the parent cannot resolve is refused before anything is
// spawned. A workspace the parent resolves, but whose working directory is not the
// directory the parent verified, makes the bootstrap exit 126 with a "sandbox:" line,
// which the tools report together with the way out.
func TestShellToolsReportSandboxStartupFailure(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if !sandbox.Supported() {
		t.Skip("Landlock LSM not supported by running kernel")
	}
	ctx := context.Background()
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	linkDir := filepath.Join(base, "link")
	// link/b -> real/dir, so link/b/../c is entered physically as real/c while the
	// lexically cleaned path link/c is a different directory that exists as well.
	for _, d := range []string{filepath.Join(realDir, "dir"), filepath.Join(realDir, "c"), filepath.Join(linkDir, "c")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", d, err)
		}
	}
	if err := os.Symlink(filepath.Join(realDir, "dir"), filepath.Join(linkDir, "b")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	ws := linkDir + "/b/../c" // filepath.Join would clean it; the parent and the child must see the raw form
	marker := filepath.Join(realDir, "c", "never.txt")
	const command = "echo ran > never.txt"

	// Refused in the parent: a workspace that cannot be resolved names nothing the
	// rule could be bound to, so no shell is spawned at all.
	sh := &ShellTool{}
	env := &Env{Workspace: filepath.Join(linkDir, "missing"), Sandbox: sandbox.ModeWorkspaceWrite}
	if _, err := sh.Execute(ctx, mustJSON(t, map[string]any{"command": command}), env); err == nil || !strings.Contains(err.Error(), "build sandbox shell:") {
		t.Fatalf("unresolvable workspace error = %v, want the parent's refusal", err)
	}
	assertNoFile(t, marker)

	// Refused in the child: the parent verified link/c, the shell's working
	// directory is real/c, and the bootstrap binds nothing to a directory other than
	// the one the parent verified.
	env = &Env{Workspace: ws, Sandbox: sandbox.ModeWorkspaceWrite}
	out, err := sh.Execute(ctx, mustJSON(t, map[string]any{"command": command}), env)
	if err == nil {
		t.Fatalf("shell returned nil error on sandbox start failure, out=%q", out)
	}
	for _, want := range []string{"126", "sandbox: cannot start shell:", "--sandbox off", "sandbox=off"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("shell error %q does not mention %q", err, want)
		}
	}
	assertNoFile(t, marker)

	tm := NewTaskManager()
	defer tm.KillAll()
	env.Tasks = tm
	bg := &BackgroundRunTool{}
	if _, err := bg.Execute(ctx, mustJSON(t, map[string]any{"command": command}), env); err != nil {
		t.Fatalf("background_run start error = %v, want a started task that fails", err)
	}
	snap := waitForTaskEnd(t, tm, "task-1")
	if snap.Status != TaskFailed || snap.ExitCode != 126 || !strings.Contains(snap.Output, "sandbox: cannot start shell:") {
		t.Fatalf("background task ended %+v, want failed exit 126 with the wrapper message", snap)
	}
	assertNoFile(t, marker)

	// The same workspace is runnable unsandboxed; only the sandbox start failed.
	env.Sandbox = sandbox.ModeOff
	out, err = sh.Execute(ctx, mustJSON(t, map[string]any{"command": command}), env)
	if err != nil {
		t.Fatalf("ModeOff on the same workspace: %v", err)
	}
	assertMarker(t, marker, "ran")

	// A 126 from the command itself, unsandboxed, is an ordinary exit and not a sandbox failure.
	out, err = sh.Execute(ctx, mustJSON(t, map[string]any{"command": "echo 'sandbox: lookalike' >&2; exit 126"}), env)
	if err != nil {
		t.Fatalf("ModeOff exit 126 returned error %v, want a plain exit report", err)
	}
	if !strings.HasPrefix(out, "exit code 126\n") || !strings.Contains(out, "sandbox: lookalike") {
		t.Fatalf("ModeOff exit 126 output = %q, want a plain exit report carrying the command's own output", out)
	}
	if strings.Contains(out, "sandbox=off") {
		t.Fatalf("ModeOff exit 126 must not advise sandbox=off: %q", out)
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestShellToolLandlockSandboxKernelEnforcement(t *testing.T) {
	if !sandbox.Supported() {
		t.Skip("Landlock LSM not supported by running kernel")
	}

	ws := t.TempDir()
	outsideDir, err := os.MkdirTemp("/var/tmp", "lyon-business-tools-ll-*")
	if err != nil {
		t.Fatalf("MkdirTemp /var/tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(outsideDir) })

	sh := &ShellTool{}
	ctx := context.Background()

	t.Run("workspace-write allows workspace and blocks outside write", func(t *testing.T) {
		env := &Env{Workspace: ws, Sandbox: sandbox.ModeWorkspaceWrite}

		argsOK, _ := json.Marshal(map[string]any{"command": "echo inside > inside.txt && cat inside.txt"})
		out, err := sh.Execute(ctx, argsOK, env)
		if err != nil {
			t.Fatalf("workspace write execute err: %v", err)
		}
		if strings.TrimSpace(out) != "inside" {
			t.Fatalf("unexpected workspace write out = %q", out)
		}

		blockedFile := filepath.Join(outsideDir, "escaped.txt")
		argsBlock, _ := json.Marshal(map[string]any{"command": "echo pwn > " + blockedFile})
		outBlock, err := sh.Execute(ctx, argsBlock, env)
		if err != nil {
			t.Fatalf("shell returned unexpected transport error: %v", err)
		}
		if !strings.HasPrefix(outBlock, "exit code ") || strings.HasPrefix(outBlock, "exit code 0") {
			t.Fatalf("expected non-zero exit when kernel blocked outside write, got: %q", outBlock)
		}
		if _, statErr := os.Stat(blockedFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("escaped file was created despite Landlock sandbox! stat=%v", statErr)
		}
	})

	t.Run("read-only blocks workspace write", func(t *testing.T) {
		env := &Env{Workspace: ws, Sandbox: sandbox.ModeReadOnly}
		roFile := filepath.Join(ws, "ro-denied.txt")
		argsRO, _ := json.Marshal(map[string]any{"command": "echo nope > " + roFile})
		out, err := sh.Execute(ctx, argsRO, env)
		if err != nil {
			t.Fatalf("shell returned unexpected transport error: %v", err)
		}
		if !strings.HasPrefix(out, "exit code ") || strings.HasPrefix(out, "exit code 0") {
			t.Fatalf("expected non-zero exit in read-only sandbox, got: %q", out)
		}
		if _, statErr := os.Stat(roFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("read-only file was created despite Landlock sandbox! stat=%v", statErr)
		}
	})

	t.Run("background_run enforces workspace-write sandbox", func(t *testing.T) {
		tm := NewTaskManager()
		defer tm.KillAll()

		bg := &BackgroundRunTool{}
		env := &Env{Workspace: ws, Tasks: tm, Sandbox: sandbox.ModeWorkspaceWrite}
		blockedFile := filepath.Join(outsideDir, "bg-escaped.txt")
		argsBG, _ := json.Marshal(map[string]any{"command": "echo bg > " + blockedFile})
		if _, err := bg.Execute(ctx, argsBG, env); err != nil {
			t.Fatalf("background_run execute err: %v", err)
		}

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			snap, err := tm.Status("task-1")
			if err == nil && snap.Status != TaskRunning {
				if snap.Status != TaskFailed || snap.ExitCode == 0 {
					t.Fatalf("expected background task to fail under Landlock, got status=%s exit=%d out=%q", snap.Status, snap.ExitCode, snap.Output)
				}
				if _, statErr := os.Stat(blockedFile); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("background task bypassed Landlock! stat=%v", statErr)
				}
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatal("timed out waiting for background task")
	})
}
