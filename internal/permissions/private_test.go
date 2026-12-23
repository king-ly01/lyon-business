package permissions

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/king-ly01/lyon-business/internal/config"
)

// TestPrivateWriteFailureKeepsOldContent: a private write whose temporary file cannot
// be created changes nothing. The old content stays and no temporary file is left. The
// real write then replaces the content and leaves a private file behind.
func TestPrivateWriteFailureKeepsOldContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "permissions.json")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	creatorDown := errors.New("creator down")
	failing := func(dir, pattern string) (*os.File, error) { return nil, creatorDown }
	if err := config.WriteFileSecureUnlockedWith(path, []byte("new"), failing); !errors.Is(err, creatorDown) {
		t.Fatalf("write with a failing creator: %v, want %v", err, creatorDown)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "old" {
		t.Fatalf("after the failed write: %q, %v; want the old content", data, err)
	}
	assertOnlyEntry(t, dir, "permissions.json")

	if err := writePrivateFile(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "new" {
		t.Fatalf("after the write: %q, %v; want the new content", data, err)
	}
	requirePrivateFile(t, path)
	assertOnlyEntry(t, dir, "permissions.json")
}

func assertOnlyEntry(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 1 || names[0] != name {
		t.Fatalf("%s holds %v, want only %s", dir, names, name)
	}
}
