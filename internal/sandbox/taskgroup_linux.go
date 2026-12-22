//go:build linux

package sandbox

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// ErrTaskGroupUnavailable is returned when the host cannot keep a background task's
// tree inside the process group the host kills; the task is then refused, not started
// with descendants that could outlive its cleanup.
var ErrTaskGroupUnavailable = errors.New("background tasks unavailable")

// groupCalls are refused to a background task's whole tree. setsid and setpgid are the
// only ways out of the process group the host kills; with both answered EPERM, every
// descendant stays in that group, whatever it spawns, until the kill reaches it.
var groupCalls = []uintptr{unix.SYS_SETSID, unix.SYS_SETPGID}

// TaskGroupFence is the argv token that marks a bootstrap run for a background task.
const TaskGroupFence = "taskgroup"

// keepTaskGroupFilter is the seccomp program behind a background task: the same ABI
// fence as the network filter, then the group calls refused.
func keepTaskGroupFilter() ([]unix.SockFilter, error) {
	arch, err := auditArch()
	if err != nil {
		return nil, err
	}
	f := []unix.SockFilter{
		bpfStmt(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, seccompDataArch),
		bpfJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, arch, 1, 0),
		bpfStmt(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_KILL_PROCESS),
		bpfStmt(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, seccompDataNr),
		bpfJump(unix.BPF_JMP|unix.BPF_JGE|unix.BPF_K, x32SyscallBit, 0, 1),
		bpfStmt(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_KILL_PROCESS),
	}
	for _, nr := range groupCalls {
		f = append(f,
			bpfJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, uint32(nr), 0, 1),
			bpfStmt(unix.BPF_RET|unix.BPF_K, retErrno),
		)
	}
	return append(f, bpfStmt(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_ALLOW)), nil
}

// ensureTaskGroup reports, before anything is spawned, whether the host can fence a
// background task's tree: it needs the same seccomp the network policy uses.
func ensureTaskGroup() error {
	if err := networkBackend(); err != nil {
		return fmt.Errorf("%w: %w", ErrTaskGroupUnavailable, err)
	}
	return nil
}

// applyKeepTaskGroup installs the filter on the calling thread for good. It must run on
// the locked thread that then execs the task: exec keeps the filter and PR_SET_NO_NEW_PRIVS,
// and every descendant inherits both, which is what holds for the whole tree.
func applyKeepTaskGroup() error {
	program, err := keepTaskGroupFilter()
	if err != nil {
		return err
	}
	return installSeccomp(program)
}

// groupExitWait bounds how long a cleanup waits for a killed group to run dry.
const groupExitWait = 2 * time.Second

// LiveGroupMembers counts the processes in process group pgid that still run. A zombie
// keeps its group until reaped, and in a container the reaper may never come, so only
// live states count: a group of zombies is empty for the caller's purpose.
func LiveGroupMembers(pgid int) (int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	want := strconv.Itoa(pgid)
	live := 0
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.Trim(name, "0123456789") != "" {
			continue
		}
		raw, err := os.ReadFile("/proc/" + name + "/stat")
		if err != nil {
			continue // exited between the listing and the read
		}
		end := bytes.LastIndexByte(raw, ')')
		if end < 0 {
			continue
		}
		fields := strings.Fields(string(raw[end+1:]))
		if len(fields) > 2 && fields[2] == want && fields[0] != "Z" && fields[0] != "X" {
			live++
		}
	}
	return live, nil
}

// confirmGroupFreed waits until nothing in process group pgid still runs. The kill that
// precedes it is a request: a descendant in uninterruptible sleep, or still to be
// scheduled, is not gone when the signal is sent. The wait is bounded; by then the
// group has been killed and nothing further can be done for it here.
func confirmGroupFreed(pgid int) {
	deadline := time.Now().Add(groupExitWait)
	for {
		if err := unix.Kill(-pgid, 0); err == unix.ESRCH {
			return
		}
		if live, err := LiveGroupMembers(pgid); err == nil && live == 0 {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}
