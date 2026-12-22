//go:build unix

package store

import (
	"os"
	"strconv"
	"syscall"
)

const noFollow = syscall.O_NOFOLLOW
const ReadNoFollow = os.O_RDONLY | noFollow | syscall.O_NONBLOCK

func hostPrincipal() (string, error) { return "uid:" + strconv.Itoa(os.Geteuid()), nil }
func mkdirPrivate(path string) error { return os.Mkdir(path, 0700) }
func privateMode(_ string, info os.FileInfo, mode os.FileMode) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid()) && info.Mode()&^os.ModeDir == mode
}
func SingleLink(_ *os.File, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}
