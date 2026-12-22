//go:build linux

package tools

import (
	"os"
	"regexp"
	"strings"
	"syscall"
)

// processRunning reports whether a process of the effective user runs under the exact
// executable name, as /proc names it (comm, 15 characters at most). ok is false only
// when the host cannot be looked at, and a zombie does not count as running.
func processRunning(name string) (running, ok bool) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, false
	}
	euid := os.Geteuid()
	for _, entry := range entries {
		pid := entry.Name()
		if !entry.IsDir() || strings.Trim(pid, "0123456789") != "" {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Sys().(*syscall.Stat_t).Uid != uint32(euid) {
			continue
		}
		comm, err := os.ReadFile("/proc/" + pid + "/comm")
		if err != nil || strings.TrimSuffix(string(comm), "\n") != name {
			continue
		}
		stat, err := os.ReadFile("/proc/" + pid + "/stat")
		if err != nil {
			continue
		}
		if end := strings.LastIndexByte(string(stat), ')'); end >= 0 {
			if state := string(stat[end+2 : end+3]); state != "Z" && state != "X" {
				return true, true
			}
		}
	}
	return false, true
}

// windowTitle is unavailable on Linux: there is no window system to ask, so a
// window_title check fails closed rather than pass on an unseen desktop.
func windowTitle(*regexp.Regexp) (found, ok bool) {
	return false, false
}
