//go:build !linux && !windows

package tools

import "regexp"

// Neither inspection exists on this platform; both checks fail closed.
func processRunning(string) (running, ok bool) { return false, false }

func windowTitle(*regexp.Regexp) (found, ok bool) { return false, false }
