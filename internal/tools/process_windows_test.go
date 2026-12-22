//go:build windows

package tools

import "golang.org/x/sys/windows"

// stillActive is the exit code Windows reports for a process that has not exited.
const stillActive = 259

// processAlive opens the pid for query access. A reaped pid cannot be opened at
// all; a process some handle still references reports its final exit code
// instead of stillActive.
func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	return windows.GetExitCodeProcess(h, &code) == nil && code == stillActive
}

func processGone(pid int) bool { return !processAlive(pid) }
