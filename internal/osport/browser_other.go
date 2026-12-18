//go:build !linux

package osport

import (
	"os/exec"
)

func BrowserLifetime(cmd *exec.Cmd) {}
