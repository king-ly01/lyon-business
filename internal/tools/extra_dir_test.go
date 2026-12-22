package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAttachedReadBoundary(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "extra")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{dir, base} {
		if err := os.WriteFile(filepath.Join(p, "note"), []byte(p), 0600); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	env := Env{Workspace: t.TempDir(), ExtraDirs: []ExtraDir{{Alias: "docs", Path: dir, Identity: info}}}
	check := func(path string, allowed bool) {
		t.Helper()
		f, err := env.openRead(path)
		if f != nil {
			f.Close()
		}
		if (err == nil) != allowed {
			t.Fatalf("%s: allowed=%v, err=%v", path, allowed, err)
		}
	}
	check("@docs/note", true)
	check("@docs/../note", false)
	if os.Symlink(base, filepath.Join(dir, "link")) == nil {
		check("@docs/link/note", false)
	}
	env.ExtraDirs[0].Path = base
	check("@docs/note", false)
	env.ExtraDirs = nil
	check("@docs/note", false)
}
