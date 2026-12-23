//go:build windows

package sandbox_test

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
	"github.com/king-ly01/lyon-business/internal/tools"
)

// TestWindowsShellToolsNeverStartRestrictedCommands drives the real foreground and
// background shell tools the agent uses, with the default policy and no injected
// probe. On Windows no backend confines writes to the workspace, so both must refuse
// before anything is spawned: no marker file, no registered task, and an error that
// names the explicit way out. Only --sandbox off runs them.
func TestWindowsShellToolsNeverStartRestrictedCommands(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	command := func(text string) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"command": text})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	refused := func(what string, out string, err error) {
		t.Helper()
		if out != "" {
			t.Fatalf("%s output = %q, want empty", what, out)
		}
		if !errors.Is(err, sandbox.ErrLandlockUnavailable) {
			t.Fatalf("%s error = %v, want one wrapping sandbox.ErrLandlockUnavailable", what, err)
		}
		for _, want := range []string{"--sandbox off", "sandbox=off"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s error %v does not mention %q", what, err, want)
			}
		}
	}

	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeReadOnly, ""} {
		t.Run("default "+string(mode), func(t *testing.T) {
			ws := t.TempDir()
			fgMarker, bgMarker := filepath.Join(ws, "fg.txt"), filepath.Join(ws, "bg.txt")

			out, err := (&tools.ShellTool{}).Execute(ctx, command("echo ran > fg.txt"), &tools.Env{Workspace: ws, Sandbox: mode})
			refused("shell", out, err)
			if _, statErr := os.Stat(fgMarker); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("foreground command started without a sandbox: fg.txt stat error = %v", statErr)
			}

			tm := tools.NewTaskManager()
			defer tm.KillAll()
			out, err = (&tools.BackgroundRunTool{}).Execute(ctx, command("echo ran > bg.txt"), &tools.Env{Workspace: ws, Sandbox: mode, Tasks: tm})
			refused("background_run", out, err)
			if _, statErr := os.Stat(bgMarker); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("background command started without a sandbox: bg.txt stat error = %v", statErr)
			}
			if tasks := tm.List(); len(tasks) != 0 {
				t.Fatalf("tasks registered despite refusal: %+v", tasks)
			}
		})
	}

	t.Run("off still runs", func(t *testing.T) {
		ws := t.TempDir()
		out, err := (&tools.ShellTool{}).Execute(ctx, command("echo ran > fg.txt && type fg.txt"), &tools.Env{Workspace: ws, Sandbox: sandbox.ModeOff})
		if err != nil {
			t.Fatalf("foreground off: %v", err)
		}
		if strings.TrimSpace(out) != "ran" {
			t.Fatalf("foreground off output = %q, want %q", out, "ran")
		}

		tm := tools.NewTaskManager()
		defer tm.KillAll()
		out, err = (&tools.BackgroundRunTool{}).Execute(ctx, command("echo ran > bg.txt"), &tools.Env{Workspace: ws, Sandbox: sandbox.ModeOff, Tasks: tm})
		if err != nil || !strings.HasPrefix(out, "started task-1 ") {
			t.Fatalf("background off: output = %q err = %v", out, err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			snap, err := tm.Status("task-1")
			if err == nil && snap.Status != tools.TaskRunning {
				if snap.Status != tools.TaskDone || snap.ExitCode != 0 {
					t.Fatalf("background off task ended %+v", snap)
				}
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		data, err := os.ReadFile(filepath.Join(ws, "bg.txt"))
		if err != nil || strings.TrimSpace(string(data)) != "ran" {
			t.Fatalf("bg.txt = %q %v, want %q", data, err, "ran")
		}
	})
}
