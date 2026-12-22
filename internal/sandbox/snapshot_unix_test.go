//go:build unix

package sandbox

import (
	"path/filepath"
	"syscall"
	"testing"
)

// TestCopySnapshotRefusesSpecialFile copies a workspace holding a FIFO: a special
// file has no content to copy and would behave differently in the copy, so the whole
// copy is refused and names it.
func TestCopySnapshotRefusesSpecialFile(t *testing.T) {
	ws := t.TempDir()
	snapshotWriteTree(t, ws, map[string]string{"main.go": "package main\n"})
	if err := syscall.Mkfifo(filepath.Join(ws, "pipe"), 0o600); err != nil {
		t.Skipf("FIFOs unsupported here: %v", err)
	}
	dst := t.TempDir()
	err := copySnapshot(t.Context(), ws, dst, defaultSnapshotLimits())
	snapshotAssertRefused(t, err, errSnapshotSpecial, "pipe")
	_, err = buildApplyDiff(t.Context(), ws, nil)
	snapshotAssertRefused(t, err, errSnapshotSpecial, "pipe")
}
