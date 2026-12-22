//go:build unix

package tools

import (
	"os"
	"syscall"
)

// singleLink reports whether info describes a file with one directory entry:
// O_NOFOLLOW stops a symlink, but a hard link inside the workspace to a file
// outside it looks like an ordinary file until its link count is read.
func singleLink(_ *os.File, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}
