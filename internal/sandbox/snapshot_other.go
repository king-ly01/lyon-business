//go:build !unix && !windows

package sandbox

import (
	"fmt"
	"os"
	"runtime"
)

// checkSnapshotLinks: this platform offers no way to count a file's names, so every
// file is refused rather than copied without the hard-link check.
func checkSnapshotLinks(_ *os.File, _ os.FileInfo, rel string) error {
	return fmt.Errorf("snapshot: %s: %w (%s cannot verify hard links)", rel, errSnapshotHardlink, runtime.GOOS)
}

func snapshotFileMode(os.FileMode) os.FileMode { return 0o600 }

func snapshotDirMode(os.FileMode) os.FileMode { return 0o700 }
