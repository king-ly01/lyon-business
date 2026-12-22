//go:build windows

package tools

import (
	"errors"
	"regexp"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getWindowText = windows.NewLazySystemDLL("user32.dll").NewProc("GetWindowTextW")

// processRunning reports whether a process runs under the exact executable name, as the
// process snapshot lists it ("notepad.exe"), case-insensitively. ok is false only when
// the snapshot cannot be taken or walked.
func processRunning(name string) (running, ok bool) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false, false
	}
	defer windows.CloseHandle(snapshot)
	want := strings.ToLower(name)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if strings.ToLower(windows.UTF16ToString(entry.ExeFile[:])) == want {
			return true, true
		}
	}
	if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return false, true
	}
	return false, false
}

// titleSearch is one enumeration's state: the pattern, what was found and the buffer
// every title is read into.
type titleSearch struct {
	pattern *regexp.Regexp
	found   bool
	text    []uint16
}

// EnumWindows runs its callback synchronously on the calling thread, so the callback
// reads the state the caller installed instead of receiving a pointer through lparam;
// the mutex keeps one enumeration at a time.
var (
	titleMu    sync.Mutex
	titleState *titleSearch
	titleVisit = windows.NewCallback(func(window windows.HWND, _ uintptr) uintptr {
		s := titleState
		if s == nil || !windows.IsWindowVisible(window) {
			return 1
		}
		n, _, _ := getWindowText.Call(uintptr(window), uintptr(unsafe.Pointer(&s.text[0])), uintptr(len(s.text)))
		if n == 0 || n >= uintptr(len(s.text)-1) { // no title, or one too long to be judged whole
			return 1
		}
		if s.pattern.MatchString(windows.UTF16ToString(s.text[:n])) {
			s.found = true
			return 0
		}
		return 1
	})
)

// windowTitle reports whether a visible top-level window's title matches. ok is false
// when the desktop could not be enumerated, so a window_title check never passes on a
// host where nobody looked.
func windowTitle(pattern *regexp.Regexp) (found, ok bool) {
	titleMu.Lock()
	defer titleMu.Unlock()
	titleState = &titleSearch{pattern: pattern, text: make([]uint16, 32769)}
	defer func() { titleState = nil }()
	if err := windows.EnumWindows(titleVisit, nil); err != nil && !titleState.found {
		return false, false
	}
	return titleState.found, true
}
