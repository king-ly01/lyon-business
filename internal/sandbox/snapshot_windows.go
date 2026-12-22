//go:build windows

package sandbox

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// checkSnapshotLinks refuses a regular file with more than one name: the other name
// may live outside the workspace, so the content is not workspace data. The stat data
// Go exposes carries no link count, so it is read from the open handle. Only regular
// files are checked; a directory cannot be hard-linked on NTFS.
func checkSnapshotLinks(f *os.File, _ os.FileInfo, rel string) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return fmt.Errorf("snapshot: %s: %w", rel, err)
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_ENCRYPTED) != 0 {
		return fmt.Errorf("snapshot: %s: %w", rel, errSnapshotSpecial)
	}
	if info.NumberOfLinks != 1 {
		return fmt.Errorf("snapshot: %s: %w (%d names)", rel, errSnapshotHardlink, info.NumberOfLinks)
	}
	return nil
}

// Windows copies are created writable: the read-only attribute would only make the
// private copy harder to run in and to remove. Only the attribute, not an ACL, is
// carried by the permission bits, and ACLs are not copied at all.
func snapshotFileMode(os.FileMode) os.FileMode { return 0o666 }

func snapshotDirMode(os.FileMode) os.FileMode { return 0o777 }
