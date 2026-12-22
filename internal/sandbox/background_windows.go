package sandbox

import (
	"fmt"
	"os/exec"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"
)

var resumeBackground = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

// StartBackground returns an idempotent tree cleanup. The shell must not run
// before the job is attached, even when its filesystem policy is off.
func StartBackground(cmd *exec.Cmd) (func(), error) {
	if err := resumeBackground.Find(); err != nil {
		return nil, err
	}
	job, err := newKillOnCloseJob()
	if err != nil {
		return nil, err
	}
	closeJob := sync.OnceFunc(func() { windows.CloseHandle(job) })
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err := cmd.Start(); err != nil {
		closeJob()
		return nil, err
	}
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_SUSPEND_RESUME, false, uint32(cmd.Process.Pid))
	if err == nil {
		defer windows.CloseHandle(process)
		err = windows.AssignProcessToJobObject(job, process)
	}
	if err == nil {
		status, _, _ := resumeBackground.Call(uintptr(process))
		if int32(status) >= 0 {
			return closeJob, nil
		}
		err = fmt.Errorf("resume background process: NTSTATUS %#x", uint32(status))
	}
	closeJob()
	cmd.Process.Kill()
	cmd.Wait()
	return nil, err
}
