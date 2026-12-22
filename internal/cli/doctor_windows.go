//go:build windows

package cli

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// privateDirCreatedLabel completes "both are <label> on first use".
const privateDirCreatedLabel = "created with an ACL for the current user only"

// privateDirLabel is how a healthy directory appears in a PASS summary.
func privateDirLabel(os.FileInfo) string { return "limited by ACL" }

// privateDirProblem mirrors what the store refuses on Windows: a plain
// directory (no link or reparse point) whose DACL grants only the current
// user. Mode bits carry no access information here, so they are not read.
// Nothing is changed; the fix is only ever printed.
func privateDirProblem(path string, info os.FileInfo, expr string) (string, string) {
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "is not a plain directory", "Remove-Item " + doctorQuote(expr)
	}
	if attr, ok := info.Sys().(*syscall.Win32FileAttributeData); ok && attr.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return "is a reparse point", "Remove-Item " + doctorQuote(expr)
	}
	if !privateDirACL(path) {
		return "is not limited to the current user", fmt.Sprintf(`icacls %s /inheritance:r /grant:r "%%USERNAME%%:(OI)(CI)F"`, doctorQuote(expr))
	}
	return "", ""
}

// privateDirACL mirrors the store's own check: a DACL holding exactly one ACE
// that grants only the current user, inheritable by files and subdirectories.
func privateDirACL(path string) bool {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount != 1 {
		return false
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if windows.GetAce(acl, 0, &ace) != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
		return false
	}
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	return sid.String() == user.User.Sid.String() && ace.Header.AceFlags&3 == 3
}
