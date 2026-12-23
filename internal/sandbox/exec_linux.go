package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/king-ly01/lyon-business/internal/osport"
)

// InternalExecFlag is passed as argv[1] when self-execing to apply the sandbox before
// the shell:
//
//	exe __sandbox-exec <mode> <network> <root> <command> [landlock <dev:inode>] [bwrap <dev:inode> <bwrap>] [taskgroup]
//
// A filesystem backend names the workspace by the directory the parent verified, with
// its symlinks resolved, and by that directory's "<dev>:<inode>"; the bootstrap proves
// that what it opens is that directory before any rule is bound to it. The trailing
// taskgroup token fences a background task's tree into its process group. The network
// decision travels by argv because this bootstrap subprocess gets the filtered shell
// environment, in which LYON_SHELL_NETWORK is absent.
const InternalExecFlag = "__sandbox-exec"

var errBwrapMissing = errors.New("bubblewrap not found")

// buildShellCommand constructs an exec.Cmd configured to run command under mode inside
// workspace: the chosen backend's argv for a non-off mode, or the plain shell for ModeOff.
// LYON_SHELL_NETWORK=deny sends ModeOff through the same bootstrap, so the filter is
// installed before the shell; off lifts the filesystem rules only. A non-off mode no
// backend can enforce fails here, before anything is spawned; it never silently degrades
// to ModeOff.
func buildShellCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	return buildCommand(mode, workspace, command, false)
}

// buildBackgroundCommand is buildShellCommand for a task that outlives the tool call.
// ModeOff goes through the bootstrap too, with the taskgroup fence: setsid and setpgid
// are refused to the whole tree, so the process group StartBackground kills holds
// every descendant. A host without the seccomp for it refuses the task here.
func buildBackgroundCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	return buildCommand(mode, workspace, command, true)
}

func buildCommand(mode Mode, workspace, command string, background bool) (*exec.Cmd, error) {
	mode, err := ParseMode(string(mode))
	if err != nil {
		return nil, err
	}
	network, err := launchNetwork()
	if err != nil {
		return nil, err
	}
	if background {
		if err := ensureTaskGroup(); err != nil {
			return nil, err
		}
	}

	var cmd *exec.Cmd
	if mode == ModeOff && network != NetworkDeny && !background {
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
			bin := ""
			if backend == "bwrap" {
				found, ok := bwrapBinary()
				if !ok {
					return nil, unavailableError(errBwrapMissing)
				}
				bin = found
			}
			// The parent resolves the workspace once and names the directory by
			// identity; the bootstrap binds the policy to that directory only.
			root, err := filepath.EvalSymlinks(absWorkspace)
			if err != nil {
				return nil, err
			}
			id, err := directoryID(root)
			if err != nil {
				return nil, err
			}
			target = root
			if bin != "" {
				// The filter lands on this process before bwrap replaces it, so bwrap's
				// children, the shell among them, inherit the network policy too.
				tail = []string{"bwrap", id, bin}
			} else {
				tail = []string{"landlock", id}
			}
		}
		if background {
			tail = append(tail, TaskGroupFence)
		}
		args := append([]string{InternalExecFlag, string(mode), network.String(), target, command}, tail...)
		cmd = exec.Command(exe, args...)
	}
	cmd.Dir = workspace
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd, nil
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
	tail := os.Args[6:]
	taskgroup := len(tail) > 0 && tail[len(tail)-1] == TaskGroupFence
	if taskgroup {
		tail = tail[:len(tail)-1]
	}
	landlock := len(tail) == 2 && tail[0] == "landlock"
	bwrap := len(tail) == 3 && tail[0] == "bwrap"
	switch {
	case err != nil: // the mode is refused as is
	case err2 != nil:
		err = err2
	case !landlock && !bwrap && len(tail) != 0:
		err = errors.New("sandbox: malformed internal argv")
	case taskgroup:
		err = applyKeepTaskGroup()
	}
	if err == nil && network == NetworkDeny {
		err = applyNetworkDeny()
	}
	if landlock {
		id = tail[1]
	}
	if bwrap {
		id, bin = tail[1], tail[2]
	}
	if err == nil {
		switch {
		case bwrap:
			err = execBwrap(mode, workspace, command, id, bin)
		case landlock:
			// The working directory must be the directory the parent verified, and
			// the policy is bound to that directory through a verified descriptor.
			err = directoryMatches(id)
			if err == nil {
				err = ApplyLandlock(mode, workspace, id)
			}
		default:
			err = ApplyLandlock(mode, workspace, "")
		}
	}
	if err == nil {
		shell := osport.Shell(command)
		err = syscall.Exec(shell.Path, shell.Args, os.Environ())
	}
	fmt.Fprintln(os.Stderr, "sandbox: cannot start shell:", err)
	os.Exit(126)
}
