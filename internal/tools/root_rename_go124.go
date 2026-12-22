//go:build !go1.25

package tools

import (
	"os"
	"path/filepath"
)

// rename moves oldName to newName inside the root. os.Root has no Rename before
// Go 1.25, so the move goes by the absolute path the root resolves the names
// to; the staging file itself was still created and written through the root.
func (w *WorkspaceRoot) rename(oldName, newName string) error {
	return os.Rename(filepath.Join(w.real, oldName), filepath.Join(w.real, newName))
}
