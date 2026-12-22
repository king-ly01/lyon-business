package tools

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestPathCandidates(t *testing.T) {
	isolateToolDirs(t)
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	attached := filepath.Join(base, "attached")
	put := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(ws, "docs", "readme.txt"), "readme\n")
	put(filepath.Join(attached, "real", "secret.txt"), "TOPSECRET\n")
	if err := os.Symlink("real", filepath.Join(attached, "shortcut")); err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(attached)
	if err != nil {
		t.Fatal(err)
	}
	env := &Env{Workspace: ws, ExtraDirs: []ExtraDir{{Alias: "docs", Path: attached, Identity: info}}}
	if f, err := env.openRead("@docs/shortcut/secret.txt"); err != nil {
		t.Fatalf("read through a symlink inside the attached directory: %v", err)
	} else {
		f.Close()
	}
	check := func(env *Env, tool, target string, want ...string) {
		t.Helper()
		if got := env.PathCandidates(tool, target); !slices.Equal(got, want) {
			t.Fatalf("%s %q: got %q, want %q", tool, target, got, want)
		}
	}

	// An attached directory is reached through its alias by the read tools only, and
	// both the lexical and the symlink-resolved spelling are listed. The name is
	// cleaned as the tool would clean it, also when the tool then refuses it.
	check(env, "read_file", "@docs/real/secret.txt", filepath.Join(attached, "real", "secret.txt"))
	check(env, "view_image", "@docs/shortcut/secret.txt", filepath.Join(attached, "shortcut", "secret.txt"), filepath.Join(attached, "real", "secret.txt"))
	check(env, "list_dir", "@docs/real/secret.txt", filepath.Join(ws, "@docs", "real", "secret.txt"))
	check(env, "read_file", "@unknown/real/secret.txt", filepath.Join(ws, "@unknown", "real", "secret.txt"))
	check(env, "read_file", "@docs/../secret.txt", filepath.Join(base, "secret.txt"))
	check(env, "list_dir", "@docs/../secret.txt", filepath.Join(ws, "secret.txt"))

	// Workspace targets are listed as written, as the tools clean them, and with the
	// home directory and the workspace spellings of "~/...".
	check(env, "grep_search", "", ws)
	check(env, "read_file", "./sub/../docs", filepath.Join(ws, "docs"))
	check(env, "read_file", "~/notes.txt", filepath.Join(home, "notes.txt"), filepath.Join(ws, "~", "notes.txt"))
	check(env, "write_file", filepath.Join(ws, "docs", "new.txt"), filepath.Join(ws, "docs", "new.txt"))
	check(env, "edit_file", filepath.Join(attached, "real", "secret.txt"), filepath.Join(attached, "real", "secret.txt"))

	// A workspace reached through a symlink yields both roots, also for a missing file.
	link := filepath.Join(base, "ws-link")
	if err := os.Symlink(ws, link); err != nil {
		t.Fatal(err)
	}
	linked := &Env{Workspace: link}
	check(linked, "read_file", "docs/readme.txt", filepath.Join(link, "docs", "readme.txt"), filepath.Join(ws, "docs", "readme.txt"))
	check(linked, "edit_file", "docs/missing.txt", filepath.Join(link, "docs", "missing.txt"), filepath.Join(ws, "docs", "missing.txt"))
}
