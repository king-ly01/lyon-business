//go:build !linux && !darwin && !windows

package sandbox

import (
	"errors"
	"github.com/king-ly01/lyonex/internal/osport"
	"os/exec"
)

func DetectABI() (int, error) { return 0, errors.New("Landlock requires Linux") }
func Supported() bool         { return false }
func BuildShellCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	if err := EnsureSupported(mode); err != nil {
		return nil, err
	}
	cmd := osport.Shell(command)
	cmd.Dir = workspace
	osport.Group(cmd)
	return cmd, nil
}
