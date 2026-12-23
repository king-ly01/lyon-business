//go:build !linux && !darwin && !windows

package sandbox

import (
	"errors"
	"os/exec"

	"github.com/king-ly01/lyon-business/internal/osport"
)

func DetectABI() (int, error) { return 0, errors.New("Landlock requires Linux") }
func Supported() bool         { return false }

// No tree fence exists here; StartBackground only starts the command.
func buildBackgroundCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	return buildShellCommand(mode, workspace, command)
}

func buildShellCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	if err := EnsureSupported(mode); err != nil {
		return nil, err
	}
	if _, err := launchNetwork(); err != nil {
		return nil, err
	}
	cmd := osport.Shell(command)
	cmd.Dir = workspace
	osport.Group(cmd)
	return cmd, nil
}
