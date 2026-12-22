//go:build !windows && !linux

package sandbox

import "os/exec"

func StartBackground(cmd *exec.Cmd) (func(), error) {
	return nil, cmd.Start()
}
