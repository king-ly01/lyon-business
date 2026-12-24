package osport

import (
	"golang.org/x/sys/windows"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

const (
	Exclusive = 2
	Unlock    = 8
	Nonblock  = 4
)

func Lock(fd, how int) error {
	h := windows.Handle(fd)
	var ov windows.Overlapped
	if how == Unlock {
		return windows.UnlockFileEx(h, 0, 1, 0, &ov)
	}
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK)
	if how&Nonblock != 0 {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	err := windows.LockFileEx(h, flags, 0, 1, 0, &ov)
	if err == windows.ERROR_LOCK_VIOLATION {
		return syscall.EWOULDBLOCK
	}
	return err
}
func Open(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(h, &info)
	if err != nil || info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		windows.CloseHandle(h)
		if err != nil {
			return nil, err
		}
		return nil, os.ErrPermission
	}
	return os.NewFile(uintptr(h), path), nil
}
func Group(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW}
}
func system(name string) string {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, name)
}
func Kill(pid int) error {
	c := exec.Command(system("taskkill.exe"), "/PID", strconv.Itoa(pid), "/T", "/F")
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := c.Run(); err == nil {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer p.Release()
	return p.Kill()
}
func Shell(command string) *exec.Cmd {
	return exec.Command(system("cmd.exe"), "/d", "/s", "/c", command)
}
