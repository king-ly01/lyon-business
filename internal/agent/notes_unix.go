//go:build unix

package agent

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// O_NOFOLLOW doesn't protect against a hard link to an unrelated file.
func singleNoteLink(_ *os.File, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}

func openNotes(root string, write bool) (*os.File, error) {
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	parent, err := unix.Open(root, dirFlags, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(parent)
	if write {
		if err := unix.Mkdirat(parent, ".lyon-business", 0700); err != nil && err != unix.EEXIST {
			return nil, err
		}
	}
	dir, err := unix.Openat(parent, ".lyon-business", dirFlags, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dir)
	flags := unix.O_RDONLY
	if write {
		flags = unix.O_CREAT | unix.O_RDWR | unix.O_APPEND
	}
	fd, err := unix.Openat(dir, "notes.md", flags|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOCTTY, 0600)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "notes.md"), nil
}
