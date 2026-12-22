//go:build !windows

package permissions

import (
	"os"
	"testing"
)

// requirePrivateFile checks the mode of a file the package wrote: 0600, owner only.
func requirePrivateFile(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("%s mode = %o, want 600", path, got)
	}
}

// requirePrivateDir checks the mode of the config directory: 0700, owner only.
func requirePrivateDir(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("%s mode = %o, want 700", path, got)
	}
}

// permissionBypass reports whether the test process reads through file permissions.
func permissionBypass(*testing.T) bool {
	return os.Geteuid() == 0
}

// makeUnreadable takes every permission on path away from its owner, the test included.
func makeUnreadable(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
}
