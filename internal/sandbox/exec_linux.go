package sandbox

import (
	"fmt"
	"github.com/king-ly01/lyonex/internal/osport"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
)

// InternalExecFlag is passed as argv[1] when self-execing to apply Landlock before the shell.
const InternalExecFlag = "__sandbox-exec"

// buildShellCommand constructs an exec.Cmd configured to run command under mode inside workspace.
// A non-off mode the kernel cannot enforce fails here, before anything is spawned; it never
// silently degrades to ModeOff.
func buildShellCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	mode, err := ParseMode(string(mode))
	if err != nil {
		return nil, err
	}

	var cmd *exec.Cmd
	if mode == ModeOff {
		cmd = osport.Shell(command)
	} else {
		backend, err := selectBackend()
		if err != nil {
			return nil, err
		}
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		absWorkspace, err := filepath.Abs(workspace)
		if err != nil {
			return nil, err
		}
		cmd = exec.Command(exe, InternalExecFlag, string(mode), absWorkspace, command)
		if backend == "bwrap" {
			root, err := filepath.EvalSymlinks(absWorkspace)
			if err != nil {
				return nil, err
			}
			id, err := directoryID(root)
			if err != nil {
				return nil, err
			}
			cmd = exec.Command(exe, InternalExecFlag, string(mode), root, command, "bwrap", id)
		}
	}
	cmd.Dir = workspace
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd, nil
}

func directoryID(path string) (string, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), nil
}

func execBwrap(mode Mode, root, command, expected string) error {
	id, err := directoryID(".")
	if err != nil {
		return err
	}
	if id != expected {
		return fmt.Errorf("workspace changed before sandbox startup")
	}
	args := []string{bwrapPath, "--die-with-parent", "--unshare-pid", "--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev"}
	if mode == ModeWorkspaceWrite {
		// The process cwd pins the verified inode even if the workspace is renamed.
		fd, err := syscall.Open(".", linuxOPath|syscall.O_DIRECTORY, 0)
		if err != nil {
			return err
		}
		defer syscall.Close(fd)
		args = append(args, "--bind-fd", fmt.Sprint(fd), root)
	}
	args = append(args, "--chdir", root, "--")
	args = append(args, osport.Shell(command).Args...)
	return syscall.Exec(bwrapPath, args, os.Environ())
}

func init() {
	if len(os.Args) < 5 || os.Args[1] != InternalExecFlag {
		return
	}
	// Landlock restricts the calling thread. Stay on it through exec.
	runtime.LockOSThread()
	mode, err := ParseMode(os.Args[2])
	if err == nil && len(os.Args) == 7 && os.Args[5] == "bwrap" {
		err = execBwrap(mode, os.Args[3], os.Args[4], os.Args[6])
	} else if err == nil {
		err = ApplyLandlock(mode, os.Args[3])
	}
	if err == nil {
		shell := osport.Shell(os.Args[4])
		err = syscall.Exec(shell.Path, shell.Args, os.Environ())
	}
	fmt.Fprintln(os.Stderr, "sandbox: cannot start shell:", err)
	os.Exit(126)
}
