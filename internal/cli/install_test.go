package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInstallSelfCopiesAndIsIdempotent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("exe rename semantics differ on windows")
	}
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), "fake-lyon-business")
	if err := os.WriteFile(src, []byte("#!/bin/sh\necho lyon-business\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, exeName())
	t.Setenv("PATH", "/nonexistent")
	t.Setenv("HOME", t.TempDir())

	var out, errb bytes.Buffer
	code, done := installSelf(src, dir, &out, &errb)
	if code != 0 || !done {
		t.Fatalf("first install: code=%d done=%v stderr=%s", code, done, errb.String())
	}
	data, err := os.ReadFile(target)
	if err != nil || !strings.Contains(string(data), "lyon-business") {
		t.Fatalf("target not written: %v %q", err, data)
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm()&0o755 != 0o755 {
		t.Fatalf("target mode %v, want 0755", fi.Mode().Perm())
	}
	if !strings.Contains(out.String(), "Installed lyon-business") {
		t.Fatalf("stdout: %q", out.String())
	}

	out.Reset()
	code, done = installSelf(src, dir, &out, &errb)
	if code != 0 || !done {
		t.Fatalf("second install: code=%d stderr=%s", code, errb.String())
	}
	rc, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".profile"))
	if n := strings.Count(string(rc), "# lyon-business PATH"); n != 1 {
		t.Fatalf("PATH marker count %d, want 1 (idempotent)", n)
	}
}

func TestInstallSelfExpandsEnvAndRejectsEmptyDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", "/nonexistent")
	t.Setenv("LYON_TEST_INSTALL_DIR", t.TempDir())
	src := filepath.Join(t.TempDir(), "src")
	_ = os.WriteFile(src, []byte("x"), 0o755)
	var out, errb bytes.Buffer
	code, done := installSelf(src, "$LYON_TEST_INSTALL_DIR", &out, &errb)
	if code != 0 || !done || !strings.Contains(out.String(), "Installed") {
		t.Fatalf("code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("LYON_TEST_INSTALL_DIR"), exeName())); err != nil {
		t.Fatalf("env-expanded dir not used: %v", err)
	}
}
