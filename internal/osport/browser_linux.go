//go:build linux

package osport

import (
	"os/exec"
	"syscall"
)

func BrowserLifetime(cmd *exec.Cmd) { cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL }
