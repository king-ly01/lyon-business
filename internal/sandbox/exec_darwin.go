package sandbox

import (
	"errors"
	"github.com/king-ly01/lyonex/internal/osport"
	"os"
	"os/exec"
	"path/filepath"
)

const seatbelt = "/usr/bin/sandbox-exec"

func DetectABI() (int, error) { _, err := os.Stat(seatbelt); return 0, err }
func Supported() bool         { _, err := DetectABI(); return err == nil }
func buildShellCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	mode, err := ParseMode(string(mode))
	if err != nil {
		return nil, err
	}
	if err := EnsureSupported(mode); err != nil {
		return nil, err
	}
	cmd := osport.Shell(command)
	if mode != ModeOff {
		if !filepath.IsAbs(workspace) {
			return nil, errors.New("absolute workspace required")
		}
		root, err := filepath.EvalSymlinks(workspace)
		if err != nil {
			return nil, err
		}
		profile := `(version 1)(allow default)(deny file-write*)(allow file-write* (literal "/dev/null"))`
		if mode == ModeWorkspaceWrite {
			profile += `(allow file-write* (subpath (param "ROOT")) (subpath "/private/tmp"))`
		}
		cmd = exec.Command(seatbelt, append([]string{"-D", "ROOT=" + root, "-p", profile}, cmd.Args...)...)
	}
	cmd.Dir = workspace
	osport.Group(cmd)
	return cmd, nil
}
