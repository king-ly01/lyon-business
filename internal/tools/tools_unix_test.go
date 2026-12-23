//go:build unix

package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/sandbox"
)

// The two tests below start a grandchild that keeps the output pipe open after the
// shell is gone. The foreground shell lets a setsid grandchild leave the process group
// the timeout kills, so WaitDelay is what ends the wait; a background task fences its
// whole tree into the group, so there the grandchild must die with the task. setsid and
// negative-PID signal delivery are Unix-only, so these live here rather than in
// tools_test.go.

func TestShellTimeoutWithGrandchildHoldingPipe(t *testing.T) {
	env, realWS := newTestEnv(t)
	env.Sandbox = sandbox.ModeOff
	pidFile := filepath.Join(realWS, "detached_grandchild.pid")

	command := `setsid sh -c 'echo $$ > detached_grandchild.pid; exec sleep 30' & sleep 30`
	args := mustJSON(t, map[string]any{
		"command":         command,
		"timeout_seconds": 1,
	})

	type execResult struct {
		out     string
		err     error
		elapsed time.Duration
	}
	done := make(chan execResult, 1)
	go func() {
		start := time.Now()
		out, err := (&ShellTool{}).Execute(context.Background(), args, env)
		done <- execResult{out: out, err: err, elapsed: time.Since(start)}
	}()

	grandchildPID := waitForPIDFile(t, pidFile, 3*time.Second)
	t.Cleanup(func() {
		_ = syscall.Kill(-grandchildPID, syscall.SIGKILL)
		_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
	})

	select {
	case res := <-done:
		if res.err == nil || !strings.Contains(res.err.Error(), "timed out") {
			t.Fatalf("expected timeout error, got out=%q err=%v", res.out, res.err)
		}
		if res.elapsed >= 5*time.Second {
			t.Fatalf("1s timeout returned after %v, want well under 5s; the detached grandchild kept cmd.Wait blocked on the output pipe", res.elapsed)
		}
		if !processAlive(grandchildPID) {
			t.Fatalf("detached grandchild pid=%d did not survive the process-group kill", grandchildPID)
		}
		t.Logf("1s timeout with a pipe-holding detached grandchild returned in %v", res.elapsed)
	case <-time.After(10 * time.Second):
		t.Fatal("ShellTool.Execute did not return within 10s of a 1s timeout; the setsid grandchild holds the output pipe open")
	}
}

func TestTaskManagerWaitDelayWithGrandchildHoldingPipe(t *testing.T) {
	isolateToolDirs(t)
	ws := t.TempDir()
	tm := NewTaskManager()
	defer tm.KillAll()

	pidFile := filepath.Join(ws, "bg_grandchild.pid")
	start := time.Now()
	// A background task cannot setsid its way out of the group: the fence refuses it.
	// The grandchild stays in the group and holds the output pipe after the shell exits.
	snap, err := tm.StartWithSandbox(ws, `sh -c 'echo $$ > bg_grandchild.pid; exec sleep 30' &`, sandbox.ModeOff)
	if err != nil {
		t.Fatalf("StartWithSandbox: %v", err)
	}

	grandchildPID := waitForPIDFile(t, pidFile, 3*time.Second)
	t.Cleanup(func() { _ = syscall.Kill(grandchildPID, syscall.SIGKILL) })

	ended := waitForTaskEnd(t, tm, snap.ID)
	elapsed := time.Since(start)
	if elapsed >= 5*time.Second {
		t.Fatalf("background wait finished after %v, want under 5s via WaitDelay", elapsed)
	}
	if ended.Status == TaskRunning {
		t.Fatalf("task still running after waitForTaskEnd: %+v", ended)
	}
	assertSlots(t, tm, 0)
	// The cleanup that follows the wait kills the group, grandchild included.
	for deadline := time.Now().Add(3 * time.Second); processAlive(grandchildPID); time.Sleep(10 * time.Millisecond) {
		if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", grandchildPID)); err == nil && strings.Contains(string(stat), ") Z ") {
			break // killed; its reaper has not collected it yet
		}
		if time.Now().After(deadline) {
			t.Fatalf("grandchild pid=%d outlived the background task", grandchildPID)
		}
	}
}
