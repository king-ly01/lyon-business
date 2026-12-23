package sandbox

import (
	"errors"
	"github.com/king-ly01/lyon-business/internal/osport"
	"os"
	"os/exec"
	"path/filepath"
)

const seatbelt = "/usr/bin/sandbox-exec"

func DetectABI() (int, error) { _, err := os.Stat(seatbelt); return 0, err }
func Supported() bool         { return ActiveBackend() == "seatbelt" }

// The platform's background tree is the group osport.Group gives the command; there is
// no fence to add, so a background command is an ordinary one.
func buildBackgroundCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	return buildShellCommand(mode, workspace, command)
}
func buildShellCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	mode, err := ParseMode(string(mode))
	if err != nil {
		return nil, err
	}
	network, err := launchNetwork()
	if err != nil {
		return nil, err
	}
	if err := EnsureSupported(mode); err != nil {
		return nil, err
	}
	cmd := osport.Shell(command)
	// LYON_SHELL_NETWORK=deny wraps ModeOff too, with the network rule alone: off lifts the
	// filesystem rules only. Seatbelt is inherited by every child of the command.
	if mode != ModeOff || network == NetworkDeny {
		profile, head := `(version 1)(allow default)`, []string{"-p"}
		if mode != ModeOff {
			if !filepath.IsAbs(workspace) {
				return nil, errors.New("absolute workspace required")
			}
			root, err := filepath.EvalSymlinks(workspace)
			if err != nil {
				return nil, err
			}
			head = []string{"-D", "ROOT=" + root, "-p"}
			profile += `(deny file-write*)(allow file-write* (literal "/dev/null"))`
			if mode == ModeWorkspaceWrite {
				profile += `(allow file-write* (subpath (param "ROOT")) (subpath "/private/tmp"))`
			}
		}
		if network == NetworkDeny {
			profile += `(deny network*)`
		}
		cmd = exec.Command(seatbelt, append(append(head, profile), cmd.Args...)...)
	}
	cmd.Dir = workspace
	osport.Group(cmd)
	return cmd, nil
}
