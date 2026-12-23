//go:build windows

package permissions

import (
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/osport"
)

// Policy reads must honor deny ACLs even when the caller holds SeBackupPrivilege.
func openPolicyFile(path string) (*os.File, error) {
	f, err := osport.Open(longPath(path))
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			if info, statErr := os.Lstat(path); statErr == nil && info.IsDir() {
				err = syscall.EISDIR
			}
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return f, nil
}

// writePrivateFile persists data as a file only its owner may read or change, atomically.
// The 0600 mode config sets means nothing here, so the temporary file is created with an
// access list of its own instead, before any content is written and before it replaces
// path; nothing is changed on path after publication. Callers hold config.WithTargetLock
// for path.
func writePrivateFile(path string, data []byte) error {
	return config.WriteFileSecureUnlockedWith(path, data, createPrivateTemp)
}

// createPrivateTemp creates an empty, uniquely named temporary file in dir with the
// contract of os.CreateTemp, with an access list that only its owner, SYSTEM and
// Administrators may use and that takes nothing from the directory: the Windows form
// of 0600. A new file would otherwise inherit whatever the directory grants, however
// wide that is, and os.Chmod only toggles the read-only attribute. The list goes in
// through the creating handle, so the file never exists with a wider one, and the
// handle returned is the one the content is written through.
func createPrivateTemp(dir, pattern string) (*os.File, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	// Protected (P) so nothing flows in from the directory; SYSTEM and Administrators
	// stand in for root, which mode bits never keep out. The descriptor is a copy on
	// the Go heap; x/sys frees the Windows original itself.
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return nil, err
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	prefix, suffix := pattern, ""
	if pos := strings.LastIndex(pattern, "*"); pos != -1 {
		prefix, suffix = pattern[:pos], pattern[pos+1:]
	}
	for try := 0; try < 10000; try++ {
		name := filepath.Join(dir, prefix+strconv.FormatUint(rand.Uint64(), 36)+suffix)
		p, err := windows.UTF16PtrFromString(longPath(name))
		if err != nil {
			return nil, err
		}
		h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, sa, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: name, Err: err}
		}
		return os.NewFile(uintptr(h), name), nil
	}
	return nil, &os.PathError{Op: "createtemp", Path: dir, Err: os.ErrNotExist}
}

// longPath adds the prefix CreateFile needs for an absolute path past MAX_PATH, which
// os functions add themselves and a direct CreateFile call does not.
func longPath(s string) string {
	if len(s) < 260 || !filepath.IsAbs(s) || strings.HasPrefix(s, `\\?\`) {
		return s
	}
	if strings.HasPrefix(s, `\\`) {
		return `\\?\UNC\` + s[2:]
	}
	return `\\?\` + s
}
