package sandbox

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// snapshotWriteTree creates the directories in dirs and the files in files (slash
// separated paths) under root.
func snapshotWriteTree(t *testing.T, root string, files map[string]string, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// snapshotReadTree lists a tree as slash separated relative paths: every file with
// its content, every directory with "", every link as "<link>".
func snapshotReadTree(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		switch {
		case d.Type()&os.ModeSymlink != 0:
			tree[name] = "<link>"
		case d.IsDir():
			tree[name+"/"] = ""
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			tree[name] = string(data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func snapshotAssertTree(t *testing.T, got, want map[string]string) {
	t.Helper()
	for name, content := range want {
		if actual, ok := got[name]; !ok || actual != content {
			t.Errorf("copy has %q = %q, want %q", name, actual, content)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("copy has unexpected %q = %q", name, got[name])
		}
	}
}

// snapshotAssertRefused checks that the copy failed and that the error wraps
// sentinel and names at least one of rels.
func snapshotAssertRefused(t *testing.T, err error, sentinel error, rels ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("copySnapshot error = nil, want one wrapping %v", sentinel)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("copySnapshot error = %v, want one wrapping %v", err, sentinel)
	}
	named := false
	for _, rel := range rels {
		if strings.Contains(err.Error(), rel) {
			named = true
		}
	}
	if len(rels) != 0 && !named {
		t.Fatalf("copySnapshot error %v does not name any of %v", err, rels)
	}
}

// snapshotAssertNoLeak checks that nothing in the copy carries secret content.
func snapshotAssertNoLeak(t *testing.T, dst, secret string) {
	t.Helper()
	for name, content := range snapshotReadTree(t, dst) {
		if strings.Contains(content, secret) {
			t.Fatalf("copy %s carries content from outside the workspace", name)
		}
	}
}

func TestSnapshotExcluded(t *testing.T) {
	excluded := []string{
		".git", ".GIT", ".lyon-business", ".LYONEX", ".lyon-business-tmp", ".lyon", ".LYON.", ".codex", ".config", ".kube",
		".env", ".ENV", ".env.local", ".env.production", ".envrc",
		".ssh", ".aws", ".azure", ".docker", ".gnupg", ".netrc", "_netrc", ".npmrc", ".pypirc",
		".htpasswd", ".pgpass", ".git-credentials", "credentials", "credentials.json", "auth.json",
		"service-account.json", "application_default_credentials.json",
		"id_rsa", "id_ed25519_sk", "ID_ECDSA",
		"server.pem", "server.KEY", "cert.p12", "cert.pfx", "keystore.jks", "vault.kdbx", "session.ppk",
	}
	for _, name := range excluded {
		if !snapshotExcluded(name) {
			t.Errorf("snapshotExcluded(%q) = false, want true", name)
		}
	}
	kept := []string{
		"main.go", "environment.md", "id_rsa.pub", "id_ed25519.pub", "id_utils.go", "keys.md",
		"server.crt", "server.csr", "credentials.go", "auth.go", "env", "docker", "git",
		"monkey.txt", "keyboard.json", "docker-compose.yml", "workflows",
	}
	for _, name := range kept {
		if snapshotExcluded(name) {
			t.Errorf("snapshotExcluded(%q) = true, want false", name)
		}
	}
}

func TestCopySnapshotCopiesWorkspace(t *testing.T) {
	ws := t.TempDir()
	snapshotWriteTree(t, ws, map[string]string{
		"main.go":              "package main\n",
		"run.sh":               "#!/bin/sh\necho ok\n",
		"docs/guide.md":        "# guide\n",
		"src/a/b/c.txt":        "deep\n",
		".git/config":          "[core]\n",
		".lyon-business/state": "{}\n",
		".env":                 "TOKEN=x\n",
		"deploy.pem":           "PRIVATE\n",
	}, "empty")
	if err := os.Chmod(filepath.Join(ws, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(ws, "docs"), 0o750); err != nil {
		t.Fatal(err)
	}
	before := snapshotReadTree(t, ws)

	dst := t.TempDir()
	if err := copySnapshot(t.Context(), ws, dst, defaultSnapshotLimits()); err != nil {
		t.Fatalf("copySnapshot error = %v", err)
	}

	snapshotAssertTree(t, snapshotReadTree(t, dst), map[string]string{
		"main.go": "package main\n",
		"run.sh":  "#!/bin/sh\necho ok\n",
		"docs/":   "", "docs/guide.md": "# guide\n",
		"src/": "", "src/a/": "", "src/a/b/": "", "src/a/b/c.txt": "deep\n",
		"empty/": "",
	})
	wantModes := map[string]os.FileMode{"run.sh": 0o755, "main.go": 0o644, "docs": 0o750, "empty": 0o755}
	if runtime.GOOS == "windows" {
		wantModes = map[string]os.FileMode{"run.sh": 0o666, "main.go": 0o666, "docs": 0o777, "empty": 0o777}
	}
	for name, want := range wantModes {
		info, err := os.Stat(filepath.Join(dst, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("copy %s mode = %o, want %o", name, got, want)
		}
	}
	if after := snapshotReadTree(t, ws); !reflect.DeepEqual(before, after) {
		t.Fatalf("workspace changed:\nbefore %v\nafter  %v", before, after)
	}
}

// TestCopySnapshotRefusesLinks covers links to a file or directory outside the
// workspace, a link inside it and a dangling link: none of them is copied, and the
// error names the link.
func TestCopySnapshotRefusesLinks(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	snapshotWriteTree(t, outside, map[string]string{"secret.txt": "outside-secret", "dir/other.txt": "outside-secret"})
	cases := []struct {
		name   string
		target string
		dir    bool
	}{
		{"file link outside", secret, false},
		{"directory link outside", outside, true},
		{"file link inside", "main.go", false},
		{"dangling link", "missing.txt", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			snapshotWriteTree(t, ws, map[string]string{"main.go": "package main\n"})
			if err := os.Symlink(tc.target, filepath.Join(ws, "link")); err != nil {
				if runtime.GOOS == "windows" {
					t.Skipf("symlinks need a privilege this host lacks: %v", err)
				}
				t.Fatal(err)
			}
			dst := t.TempDir()
			err := copySnapshot(t.Context(), ws, dst, defaultSnapshotLimits())
			snapshotAssertRefused(t, err, errSnapshotLink, "link")
			snapshotAssertNoLeak(t, dst, "outside-secret")
		})
	}
}

// TestCopySnapshotRefusesHardLinks covers a hard link to a file outside the workspace,
// which is the case the check exists for, and one inside it, which is indistinguishable
// and refused the same way: whichever of the two names is met first is refused.
func TestCopySnapshotRefusesHardLinks(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	snapshotWriteTree(t, outside, map[string]string{"secret.txt": "outside-secret"})
	cases := []struct {
		name   string
		inside bool
		rels   []string
	}{{"outside", false, []string{"hard.txt"}}, {"inside", true, []string{"hard.txt", "main.go"}}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			snapshotWriteTree(t, ws, map[string]string{"main.go": "package main\n"})
			target := secret
			if tc.inside {
				target = filepath.Join(ws, "main.go")
			}
			if err := os.Link(target, filepath.Join(ws, "hard.txt")); err != nil {
				t.Skipf("hard links unsupported here: %v", err)
			}
			dst := t.TempDir()
			err := copySnapshot(t.Context(), ws, dst, defaultSnapshotLimits())
			snapshotAssertRefused(t, err, errSnapshotHardlink, tc.rels...)
			snapshotAssertNoLeak(t, dst, "outside-secret")
		})
	}
}

// TestCopySnapshotRefusesOverlappingDestination covers a destination inside the
// workspace, the workspace inside the destination, the same directory and a destination
// reached through a link: each would make the copy read or write the workspace.
func TestCopySnapshotRefusesOverlappingDestination(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	snapshotWriteTree(t, ws, map[string]string{"main.go": "package main\n"})
	inside := filepath.Join(ws, "snapshot")
	if err := os.Mkdir(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	destinations := map[string]string{"inside workspace": inside, "around workspace": base, "the workspace": ws}
	linked := filepath.Join(base, "linked")
	if err := os.Symlink(base, linked); err == nil {
		destinations["through a link"] = linked
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	}
	for name, dst := range destinations {
		t.Run(name, func(t *testing.T) {
			err := copySnapshot(t.Context(), ws, dst, defaultSnapshotLimits())
			snapshotAssertRefused(t, err, errSnapshotOverlap)
		})
	}
	if tree := snapshotReadTree(t, ws); len(tree) != 2 {
		t.Fatalf("workspace has %v, want main.go and the empty snapshot directory", tree)
	}
}

func TestCopySnapshotRefusesNonEmptyDestination(t *testing.T) {
	ws := t.TempDir()
	snapshotWriteTree(t, ws, map[string]string{"main.go": "package main\n"})
	dst := t.TempDir()
	snapshotWriteTree(t, dst, map[string]string{"stale.txt": "keep\n"})
	err := copySnapshot(t.Context(), ws, dst, defaultSnapshotLimits())
	snapshotAssertRefused(t, err, errSnapshotNotEmpty, dst)
	snapshotAssertTree(t, snapshotReadTree(t, dst), map[string]string{"stale.txt": "keep\n"})
}

// TestCopySnapshotLimits lowers each limit in turn and checks that the copy stops
// with an error naming the entry that crossed it and that only the entries before it
// were copied. Directory order decides which entry crosses a limit, so where several
// could, any of them is accepted and the count is checked instead.
func TestCopySnapshotLimits(t *testing.T) {
	cases := []struct {
		name   string
		limits snapshotLimits
		files  map[string]string
		refuse []string
		copied int
	}{
		{"file count", snapshotLimits{entries: 2}, map[string]string{"a.txt": "1", "b.txt": "2", "c.txt": "3"}, []string{"a.txt", "b.txt", "c.txt"}, 2},
		{"directories count too", snapshotLimits{entries: 1}, map[string]string{"a/x.txt": "1"}, []string{filepath.Join("a", "x.txt")}, 0},
		{"bytes in one file", snapshotLimits{bytes: 10}, map[string]string{"big.txt": "12345678901"}, []string{"big.txt"}, 0},
		{"bytes across files", snapshotLimits{bytes: 10}, map[string]string{"a.txt": "123456", "b.txt": "123456"}, []string{"a.txt", "b.txt"}, 1},
		{"depth", snapshotLimits{depth: 1}, map[string]string{filepath.Join("a", "b.txt"): "1"}, []string{filepath.Join("a", "b.txt")}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			snapshotWriteTree(t, ws, tc.files)
			dst := t.TempDir()
			err := copySnapshot(t.Context(), ws, dst, tc.limits)
			snapshotAssertRefused(t, err, errSnapshotLimit, tc.refuse...)
			copied := 0
			for _, content := range snapshotReadTree(t, dst) {
				if content != "" {
					copied++
				}
			}
			if copied != tc.copied {
				t.Fatalf("copy holds %d files, want %d: %v", copied, tc.copied, snapshotReadTree(t, dst))
			}
		})
	}

	t.Run("unset limits take the defaults", func(t *testing.T) {
		ws := t.TempDir()
		snapshotWriteTree(t, ws, map[string]string{"a/b/c.txt": "1"})
		dst := t.TempDir()
		if err := copySnapshot(t.Context(), ws, dst, snapshotLimits{entries: 10}); err != nil {
			t.Fatalf("copySnapshotWithLimits error = %v, want nil", err)
		}
		snapshotAssertTree(t, snapshotReadTree(t, dst), map[string]string{"a/b/c.txt": "1", "a/": "", "a/b/": ""})
	})
}

// TestCopySnapshotNeverWritesToWorkspace makes the workspace read-only to the user
// before copying it: the copy must still succeed and leave the tree as it was.
func TestCopySnapshotNeverWritesToWorkspace(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Log("running as root: the permission bits do not restrict this test")
	}
	ws := t.TempDir()
	snapshotWriteTree(t, ws, map[string]string{"main.go": "package main\n", "src/a/b.txt": "deep\n"})
	if runtime.GOOS != "windows" {
		err := filepath.WalkDir(ws, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return os.Chmod(path, 0o500)
			}
			return os.Chmod(path, 0o400)
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = filepath.WalkDir(ws, func(path string, d fs.DirEntry, err error) error {
				if d != nil && d.IsDir() {
					return os.Chmod(path, 0o700)
				}
				return nil
			})
		})
	}
	before := snapshotReadTree(t, ws)

	dst := t.TempDir()
	if err := copySnapshot(t.Context(), ws, dst, defaultSnapshotLimits()); err != nil {
		t.Fatalf("copySnapshot error = %v", err)
	}
	snapshotAssertTree(t, snapshotReadTree(t, dst), map[string]string{
		"main.go": "package main\n", "src/a/b.txt": "deep\n", "src/": "", "src/a/": "",
	})
	if after := snapshotReadTree(t, ws); !reflect.DeepEqual(before, after) {
		t.Fatalf("workspace changed:\nbefore %v\nafter  %v", before, after)
	}
}

func TestCopySnapshotMissingWorkspace(t *testing.T) {
	dst := t.TempDir()
	err := copySnapshot(t.Context(), filepath.Join(t.TempDir(), "missing"), dst, defaultSnapshotLimits())
	if err == nil {
		t.Fatal("copySnapshot of a missing workspace error = nil")
	}
	for _, sentinel := range []error{errSnapshotLink, errSnapshotHardlink, errSnapshotSpecial, errSnapshotLimit, errSnapshotOverlap, errSnapshotNotEmpty} {
		if errors.Is(err, sentinel) {
			t.Fatalf("copySnapshot of a missing workspace error = %v, which wraps %v", err, sentinel)
		}
	}
	if tree := snapshotReadTree(t, dst); len(tree) != 0 {
		t.Fatalf("destination has %v, want nothing", tree)
	}
}
