//go:build unix

package tools

import (
	"errors"
	"syscall"
)

// processAlive treats EPERM as alive: the process exists but belongs to another user.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// processGone reports that pid no longer names any process, which for these
// tests means the child has been reaped.
func processGone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
