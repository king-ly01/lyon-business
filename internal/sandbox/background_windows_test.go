package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestBackgroundJobEndsLiveDescendant(t *testing.T) {
	dir := t.TempDir()
	cmdExe, err := systemCmd()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(cmdExe, "/d", "/c", `cmd /d /c child.cmd`)
	cmd.Dir = dir
	if err := os.WriteFile(filepath.Join(dir, "child.cmd"), []byte("@echo off\r\necho started>ready\r\n:wait\r\nif not exist stop goto wait\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	closeJob, err := StartBackground(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		closeJob()
		os.WriteFile(filepath.Join(dir, "stop"), nil, 0600)
		cmd.Wait()
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("descendant did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(snap)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snap, &entry); err == nil && entry.ParentProcessID != uint32(cmd.Process.Pid); err = windows.Process32Next(snap, &entry) {
	}
	if err != nil {
		t.Fatalf("find running descendant: %v", err)
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, entry.ProcessID)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if result, err := windows.WaitForSingleObject(h, 0); err != nil || result != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("descendant not alive before close: %d %v", result, err)
	}
	closeJob()
	if result, err := windows.WaitForSingleObject(h, 5000); err != nil || result != windows.WAIT_OBJECT_0 {
		t.Fatalf("background job survived close: %d %v", result, err)
	}
}
