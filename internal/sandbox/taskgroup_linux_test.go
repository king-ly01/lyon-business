//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestGroupCallProbe doubles as the probe the fence tests run inside a sandboxed tree:
// with LYON_TEST_GROUP_CALL_PROBE=<call> set it tries that one way out of a process
// group and prints the outcome on a line of its own, in the process the caller fenced.
func TestGroupCallProbe(t *testing.T) {
	call := os.Getenv("LYON_TEST_GROUP_CALL_PROBE")
	var err error
	switch call {
	case "":
		return
	case "setsid":
		_, err = syscall.Setsid()
	case "setpgid":
		err = syscall.Setpgid(0, 0)
	default:
		os.Exit(2)
	}
	fmt.Printf("PROBE %s=%v\n", call, err)
}

// TestBackgroundFenceKeepsTreeInGroup proves the two halves of the orphan fix. A
// descendant of an unfenced command leaves the process group with setsid or setpgid;
// the same calls are refused, down to a grandchild, in a tree built by
// BuildBackgroundCommand, whatever the sandbox mode.
func TestBackgroundFenceKeepsTreeInGroup(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	probe := func(call string) string {
		return fmt.Sprintf("LYON_TEST_GROUP_CALL_PROBE=%s %s -test.run=^TestGroupCallProbe$", call, os.Args[0])
	}
	// Each probe runs forked from the shell, so neither is a group leader and the
	// calls would succeed without the fence; the second one is a great-grandchild.
	command := probe("setsid") + " & sh -c " + shellQuote(probe("setpgid")+" & wait") + " & wait"
	run := func(t *testing.T, cmd *exec.Cmd) string {
		t.Helper()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		var lines []string
		for _, line := range strings.Split(string(out), "\n") {
			if after, ok := strings.CutPrefix(line, "PROBE "); ok {
				lines = append(lines, after)
			}
		}
		slices.Sort(lines) // the probes run concurrently, so their order is not fixed
		return strings.Join(lines, "\n")
	}

	// Without the fence the probes escape the group: the calls succeed.
	plain, err := BuildShellCommand(ModeOff, t.TempDir(), command)
	if err != nil {
		t.Fatal(err)
	}
	if got := run(t, plain); got != "setpgid=<nil>\nsetsid=<nil>" {
		t.Fatalf("unfenced probes reported %q", got)
	}

	for _, tc := range []struct {
		mode Mode
		skip string
	}{{ModeOff, ""}, {ModeWorkspaceWrite, "Landlock LSM not supported by running kernel"}, {ModeReadOnly, "Landlock LSM not supported by running kernel"}} {
		t.Run(string(tc.mode), func(t *testing.T) {
			if tc.mode != ModeOff {
				requireLandlock(t)
			}
			fenced, err := BuildBackgroundCommand(tc.mode, t.TempDir(), command)
			if err != nil {
				t.Fatal(err)
			}
			if fenced.Args[1] != InternalExecFlag || fenced.Args[len(fenced.Args)-1] != TaskGroupFence {
				t.Fatalf("background command is not fenced: %v", fenced.Args)
			}
			if got := run(t, fenced); got != "setpgid=operation not permitted\nsetsid=operation not permitted" {
				t.Fatalf("fenced probes reported %q", got)
			}
		})
	}
}

// TestBackgroundCleanupTakesWholeTree covers the cleanup that follows: a descendant
// still in the group is gone when the cleanup returns, whether the shell was waited
// for first or the task is stopped while it runs.
func TestBackgroundCleanupTakesWholeTree(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, waitFirst := range []bool{true, false} {
		t.Run(fmt.Sprint("waitFirst=", waitFirst), func(t *testing.T) {
			ws := t.TempDir()
			pidFile := filepath.Join(ws, "pid")
			cmd, err := BuildBackgroundCommand(ModeOff, ws, "sleep 30 & echo $! > "+pidFile+"; wait")
			if err != nil {
				t.Fatal(err)
			}
			cleanup, err := StartBackground(cmd)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			sleeper := waitForInt(t, pidFile)
			pgid, err := syscall.Getpgid(cmd.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			if group, err := syscall.Getpgid(sleeper); err != nil || group != pgid {
				t.Fatalf("sleeper %d is in group %d, not the task group %d: %v", sleeper, group, pgid, err)
			}
			if waitFirst {
				// The shell ends on its own; its child keeps the group alive.
				if err := syscall.Kill(cmd.Process.Pid, syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
				if err := cmd.Wait(); err == nil {
					t.Fatal("killed shell exited cleanly")
				}
			}
			started := time.Now()
			cleanup()
			if live, err := LiveGroupMembers(pgid); err != nil || live != 0 {
				t.Fatalf("%d process(es) of group %d still run after the cleanup: %v", live, pgid, err)
			}
			if err := syscall.Kill(sleeper, 0); err == nil {
				if !processGone(sleeper) {
					t.Fatalf("sleeper %d survived the cleanup", sleeper)
				}
			}
			if elapsed := time.Since(started); elapsed > groupExitWait {
				t.Fatalf("cleanup took %s, the group was not confirmed gone but timed out", elapsed)
			}
			if !waitFirst {
				_, _ = cmd.Process.Wait()
			}
		})
	}
}

// TestConfirmGroupFreed is the contract of the wait itself: a group with nothing
// live is confirmed at once, a zombie does not hold it (the reaper may never come in a
// container), and a member the kill did not take is waited for up to the bound, never
// forever.
func TestConfirmGroupFreed(t *testing.T) {
	sleeper := exec.Command("sleep", "30")
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sleeper.Process.Kill(); _, _ = sleeper.Process.Wait() }()
	pgid := sleeper.Process.Pid

	started := time.Now()
	confirmGroupFreed(pgid)
	if elapsed := time.Since(started); elapsed < groupExitWait-500*time.Millisecond {
		t.Fatalf("confirmed a group whose member %d still runs after %s", pgid, elapsed)
	}

	if err := syscall.Kill(pgid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	// Not waited for: the zombie keeps the group, and must not keep the confirmation.
	if err := syscall.Kill(-pgid, 0); err != nil {
		t.Fatalf("the group is gone before its member was waited for: %v", err)
	}
	started = time.Now()
	confirmGroupFreed(pgid)
	if elapsed := time.Since(started); elapsed > groupExitWait/2 {
		t.Fatalf("a group of zombies was not confirmed for %s", elapsed)
	}
	if err := sleeper.Wait(); err == nil {
		t.Fatal("killed sleeper exited cleanly")
	}
	started = time.Now()
	confirmGroupFreed(pgid)
	if elapsed := time.Since(started); elapsed > groupExitWait/2 {
		t.Fatalf("an empty group was not confirmed for %s", elapsed)
	}
}

func waitForInt(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if data, err := os.ReadFile(path); err == nil {
			var pid int
			if _, err := fmt.Sscanln(string(data), &pid); err == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the task did not report its child")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func processGone(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		return false
	}
	state := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
	return len(state) == 0 || state[0] == "Z" || state[0] == "X"
}

// BuildBackgroundCommand routes ModeOff through the bootstrap with the fence as the
// last token, while BuildShellCommand keeps the plain shell for off; a host without the
// seccomp for the fence refuses the background command before anything is spawned and
// leaves foreground shells alone.
func TestBuildBackgroundCommandArgvAndBackend(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	plain, err := BuildShellCommand(ModeOff, ws, "echo hi")
	if err != nil {
		t.Fatal(err)
	}
	if plain.Args[1] == InternalExecFlag {
		t.Fatalf("foreground off command went through the bootstrap: %v", plain.Args)
	}
	off, err := BuildBackgroundCommand(ModeOff, ws, "echo hi")
	if err != nil {
		t.Fatal(err)
	}
	if len(off.Args) != 7 || off.Args[1] != InternalExecFlag || off.Args[2] != string(ModeOff) || off.Args[3] != "allow" || off.Args[4] != ws || off.Args[5] != "echo hi" || off.Args[6] != TaskGroupFence {
		t.Fatalf("unexpected background off args: %v", off.Args)
	}
	if out, err := off.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "hi" {
		t.Fatalf("background off command: %v %q", err, out)
	}
	if !Supported() {
		t.Skip("Landlock LSM not supported by running kernel")
	}
	fenced, err := BuildBackgroundCommand(ModeWorkspaceWrite, ws, "echo hi")
	if err != nil {
		t.Fatal(err)
	}
	if len(fenced.Args) != 9 || fenced.Args[6] != "landlock" || fenced.Args[8] != TaskGroupFence {
		t.Fatalf("unexpected background landlock args: %v", fenced.Args)
	}

	restore := SetSeccompProbeForTest(func() error { return errors.New("seccomp: operation not permitted") })
	defer restore()
	if cmd, err := BuildBackgroundCommand(ModeOff, ws, "echo hi"); !errors.Is(err, ErrTaskGroupUnavailable) || cmd != nil || !strings.Contains(err.Error(), "operation not permitted") {
		t.Fatalf("background command without seccomp = %v, %v", cmd, err)
	}
	if _, err := BuildShellCommand(ModeOff, ws, "echo hi"); err != nil {
		t.Fatalf("foreground off command needs no fence: %v", err)
	}
}
