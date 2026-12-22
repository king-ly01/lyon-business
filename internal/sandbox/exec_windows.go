//go:build windows

package sandbox

import (
	"os/exec"

	"github.com/king-ly01/lyonex/internal/osport"
)

// DetectABI reports why no filesystem sandbox can be selected. A restricted token only
// drops privileges: every directory the user can write stays writable and the
// workspace gets no rule of its own, so tokens are neither probed nor applied. Only
// ModeOff runs on Windows.
func DetectABI() (int, error) {
	return 0, errNoDirectoryIsolation
}

func Supported() bool {
	return EnsureSupported(ModeReadOnly) == nil
}

func buildShellCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	mode, err := ParseMode(string(mode))
	if err != nil {
		return nil, err
	}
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
