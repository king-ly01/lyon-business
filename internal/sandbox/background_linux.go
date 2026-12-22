//go:build linux

package sandbox

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
)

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
	})
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.SysProcAttr.Pgid = pgid
	if err := cmd.Start(); err != nil {
		cleanup()
		return nil, err
	}
	return cleanup, nil
}
