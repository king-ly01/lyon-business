package ui

import (
	"golang.org/x/sys/windows"
	"time"
)

func waitReadableFD(fd uintptr, timeout time.Duration) (bool, error) {
	if timeout <= 0 {
		return false, nil
	}
	result, err := windows.WaitForSingleObject(windows.Handle(fd), uint32(timeout.Milliseconds()))
	return result == windows.WAIT_OBJECT_0, err
}
