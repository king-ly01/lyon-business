//go:build unix

package sandbox

import (
	"fmt"
	"os"
	"syscall"
)

// checkSnapshotLinks refuses a regular file with more than one name: the other name
// may live outside the workspace, so the content is not workspace data. Only regular
// files are checked; a directory's link count grows with every subdirectory.
func checkSnapshotLinks(_ *os.File, info os.FileInfo, rel string) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("snapshot: %s: cannot verify the link count of a %T", rel, info.Sys())
	}
	if st.Nlink > 1 {
		return fmt.Errorf("snapshot: %s: %w (%d names)", rel, errSnapshotHardlink, st.Nlink)
	}
	return nil
}

// snapshotFileMode keeps the permission bits of the source file: a script that is
// executable in the workspace stays executable in the copy. Owner and group are
// those of the user running the copy, never copied.
func snapshotFileMode(mode os.FileMode) os.FileMode { return mode.Perm() }

// snapshotDirMode keeps the permission bits of the source directory and adds the
// owner's access, so the user can always work in the copy.
func snapshotDirMode(mode os.FileMode) os.FileMode { return mode.Perm() | 0o700 }
