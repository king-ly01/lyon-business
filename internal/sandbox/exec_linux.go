package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/king-ly01/lyonex/internal/osport"
)

// InternalExecFlag is passed as argv[1] when self-execing to apply Landlock before the shell.
const InternalExecFlag = "__sandbox-exec"

var errBwrapMissing = errors.New("bubblewrap not found")

// buildShellCommand constructs an exec.Cmd configured to run command under mode inside
// workspace: the chosen backend's argv for a non-off mode, or the plain shell for ModeOff.
// A non-off mode no backend can enforce fails here, before anything is spawned; it never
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
			bin, ok := bwrapBinary()
			if !ok {
				return nil, unavailableError(errBwrapMissing)
			}
			root, err := filepath.EvalSymlinks(absWorkspace)
			if err != nil {
				return nil, err
			}
			id, err := directoryID(root)
			if err != nil {
				return nil, err
			}
			cmd = exec.Command(exe, InternalExecFlag, string(mode), root, command, "bwrap", id, bin)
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

// execBwrap replaces the process with bubblewrap at bin, the executable the parent
// selected, after checking that the working directory is still the inode the parent
// verified (expected is "<dev>:<inode>").
func execBwrap(mode Mode, root, command, expected, bin string) error {
	if !filepath.IsAbs(bin) {
		return errors.New("sandbox: missing bubblewrap path")
	}
	if err := directoryMatches(expected); err != nil {
		return err
	}
	args := append([]string{bin}, bwrapBase()...)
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
	return syscall.Exec(bin, args, os.Environ())
}

func directoryMatches(expected string) error {
	id, err := directoryID(".")
	if err != nil {
		return err
	}
	if id != expected {
		return fmt.Errorf("workspace changed before sandbox startup")
	}
	return nil
}

func init() {
	if len(os.Args) < 5 || os.Args[1] != InternalExecFlag {
		return
	}
	// Landlock restricts the calling thread. Stay on it through exec.
	runtime.LockOSThread()
	mode, err := ParseMode(os.Args[2])
	if err == nil && len(os.Args) == 8 && os.Args[5] == "bwrap" {
		err = execBwrap(mode, os.Args[3], os.Args[4], os.Args[6], os.Args[7])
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
