//go:build linux

package sandbox

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
)

// StartBackground runs cmd in a process group whose only other member is a watcher
// that kills the group when the host lets go of its pipe, so the tree dies with the
// host. The cleanup kills that group and returns once nothing in it runs any more.
// The command itself must come from BuildBackgroundCommand, whose fence keeps every
// descendant in the group; without it a setsid would outlive the kill.
func StartBackground(cmd *exec.Cmd) (func(), error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	// Only the host holds the writer. Even SIGKILL delivers EOF to the group leader.
	watcher := exec.Command("/bin/sh", "-c", "read -r ignored; kill -KILL 0")
	watcher.Env = []string{}
	watcher.Dir = "/"
	watcher.Stdin = r
	watcher.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = watcher.Start()
	_ = r.Close()
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	pgid := watcher.Process.Pid
	cleanup := sync.OnceFunc(func() {
		_ = w.Close()
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		_ = watcher.Wait()
		confirmGroupFreed(pgid)
	})
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.SysProcAttr.Pgid = pgid
	// The task itself dies with the host even before the watcher acts; the group kill
	// is what takes the descendants, and the fence is what keeps them in the group.
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	if err := cmd.Start(); err != nil {
		cleanup()
		return nil, err
	}
	return cleanup, nil
}
