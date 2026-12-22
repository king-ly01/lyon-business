//go:build !linux && !darwin

package sandbox

import (
	"fmt"
	"runtime"
)

// networkBackend: nothing here confines a child's sockets, so NetworkDeny fails closed
// instead of running a command that was promised no network.
func networkBackend() error {
	return fmt.Errorf("%s has no network isolation backend", runtime.GOOS)
}
