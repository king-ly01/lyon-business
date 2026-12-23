//go:build !unix

package agent

import (
	"os"
	"path/filepath"
)

func openNotes(workspace string, write bool) (*os.File, error) {
	if info, err := os.Lstat(workspace); err != nil || !info.IsDir() {
		return nil, os.ErrInvalid
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if write {
		if err := root.Mkdir(".lyon-business", 0700); err != nil && !os.IsExist(err) {
			return nil, err
		}
	}
	if info, err := root.Lstat(".lyon-business"); err != nil || !info.IsDir() {
		return nil, os.ErrInvalid
	}
	path := filepath.Join(".lyon-business", "notes.md")
	info, err := root.Lstat(path)
	flags := os.O_RDONLY
	if write {
		flags = os.O_RDWR | os.O_APPEND
	}
	if os.IsNotExist(err) && write {
		return root.OpenFile(path, flags|os.O_CREATE|os.O_EXCL, 0600)
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	f, err := root.OpenFile(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		f.Close()
		return nil, os.ErrInvalid
	}
	return f, nil
}
