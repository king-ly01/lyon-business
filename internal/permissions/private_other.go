//go:build !windows

package permissions

import (
	"os"

	"github.com/king-ly01/lyon-business/internal/config"
)

func openPolicyFile(path string) (*os.File, error) { return os.Open(path) }

// writePrivateFile persists data as a file only its owner may read or change, atomically:
// the 0600 mode config sets is what keeps it private here. Callers hold
// config.WithTargetLock for path.
func writePrivateFile(path string, data []byte) error {
	return config.WriteFileSecureUnlocked(path, data)
}
