//go:build go1.25

package tools

// rename moves oldName to newName inside the root. Both names are resolved by
// the kernel beneath the root's own directory descriptor, so a component
// swapped for a symlink after validation cannot redirect the rename.
func (w *WorkspaceRoot) rename(oldName, newName string) error {
	return w.root.Rename(oldName, newName)
}
