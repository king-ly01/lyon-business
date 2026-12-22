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

// InternalExecFlag is passed as argv[1] when self-execing to apply the sandbox before
// the shell:
//
//	exe __sandbox-exec <mode> <network> <workspace> <command> [bwrap <dev:inode> <bwrap>]
//
// The network decision travels by argv because this bootstrap subprocess gets the
// filtered shell environment, in which LYON_SHELL_NETWORK is absent.
const InternalExecFlag = "__sandbox-exec"

var errBwrapMissing = errors.New("bubblewrap not found")

// buildShellCommand constructs an exec.Cmd configured to run command under mode inside
// workspace: the chosen backend's argv for a non-off mode, or the plain shell for ModeOff.
// LYON_SHELL_NETWORK=deny sends ModeOff through the same bootstrap, so the filter is
// installed before the shell; off lifts the filesystem rules only. A non-off mode no
// backend can enforce fails here, before anything is spawned; it never silently degrades
// to ModeOff.
func buildShellCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	mode, err := ParseMode(string(mode))
	if err != nil {
		return nil, err
	}
	network, err := launchNetwork()
	if err != nil {
		return nil, err
	}

	var cmd *exec.Cmd
	if mode == ModeOff && network != NetworkDeny {
		cmd = osport.Shell(command)
	} else {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		absWorkspace, err := filepath.Abs(workspace)
		if err != nil {
			return nil, err
		}
		target, tail := absWorkspace, []string(nil)
		if mode != ModeOff {
			backend, err := selectBackend()
			if err != nil {
				return nil, err
			}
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
				// The filter lands on this process before bwrap replaces it, so bwrap's
				// children, the shell among them, inherit the network policy too.
				target, tail = root, []string{"bwrap", id, bin}
			}
		}
		args := append([]string{InternalExecFlag, string(mode), network.String(), target, command}, tail...)
		cmd = exec.Command(exe, args...)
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
	if len(os.Args) < 6 || os.Args[1] != InternalExecFlag {
		return
	}
	// Landlock and seccomp restrict the calling thread. Stay on it through exec.
	runtime.LockOSThread()
	mode, err := ParseMode(os.Args[2])
	network, err2 := ParseNetwork(os.Args[3])
	workspace, command, id, bin := os.Args[4], os.Args[5], "", ""
	bwrap := len(os.Args) == 9 && os.Args[6] == "bwrap"
	switch {
	case err != nil: // the mode is refused as is
	case err2 != nil:
		err = err2
	case !bwrap && len(os.Args) != 6:
		err = errors.New("sandbox: malformed internal argv")
	case network == NetworkDeny:
		err = applyNetworkDeny()
	}
	if bwrap {
		id, bin = os.Args[7], os.Args[8]
	}
	if err == nil {
		if bwrap {
			err = execBwrap(mode, workspace, command, id, bin)
		} else {
			err = ApplyLandlock(mode, workspace)
		}
	}
	if err == nil {
		shell := osport.Shell(command)
		err = syscall.Exec(shell.Path, shell.Args, os.Environ())
	}
	fmt.Fprintln(os.Stderr, "sandbox: cannot start shell:", err)
	os.Exit(126)
}
