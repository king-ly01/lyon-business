//go:build unix

package cli

import (
	"fmt"
	"os"
	"syscall"
)

// privateDirCreatedLabel completes "both are <label> on first use".
const privateDirCreatedLabel = "created 0700"

// privateDirLabel is how a healthy directory appears in a PASS summary.
func privateDirLabel(info os.FileInfo) string { return fmt.Sprintf("%04o", info.Mode().Perm()) }

// privateDirProblem mirrors what the store refuses: the directory must be a
// real directory (not a link), owned by the effective user, and exactly 0700.
// It returns the problem plus a one-line fix, or two empty strings. Nothing is
// changed here; the fix is only ever printed.
func privateDirProblem(_ string, info os.FileInfo, expr string) (string, string) {
	moveAside := fmt.Sprintf("mv %s %s.bak", doctorQuote(expr), doctorQuote(expr))
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		return "is a symbolic link", "rm " + doctorQuote(expr)
	case !info.IsDir():
		return "is not a directory", moveAside
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != uint32(os.Geteuid()) {
		return "is owned by another user", moveAside
	}
	if info.Mode()&^os.ModeDir != 0o700 {
		if perm := info.Mode().Perm(); perm != 0o700 {
			return fmt.Sprintf("has mode %04o instead of 0700", perm), "chmod 700 " + doctorQuote(expr)
		}
		return "has setuid, setgid or sticky bits set", "chmod 700 " + doctorQuote(expr)
	}
	return "", ""
}
