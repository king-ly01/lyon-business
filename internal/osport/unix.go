//go:build !windows

package osport

import (
	"os"
	"os/exec"
	"syscall"
)

const (
	Exclusive = syscall.LOCK_EX
	Unlock    = syscall.LOCK_UN
	Nonblock  = syscall.LOCK_NB
)

func Lock(fd, how int) error { return syscall.Flock(fd, how) }
func Open(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}
func Group(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }
func Kill(pid int) error  { return syscall.Kill(-pid, syscall.SIGKILL) }
func Shell(command string) *exec.Cmd {
	for _, path := range []string{"/bin/bash", "/usr/bin/bash"} {
		if _, err := exec.LookPath(path); err == nil {
			return exec.Command(path, "--noprofile", "--norc", "-c", "umask 022; set -o pipefail; "+command)
		}
	}
	return exec.Command("/bin/sh", "-c", "umask 022; "+command)
}
