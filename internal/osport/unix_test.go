//go:build !windows

package osport

import (
	"os"
	"path/filepath"
	"testing"
)

func TestShellDefaults(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("EXAMPLE_API_KEY", "dummy")
	cmd := Shell(`: > ordinary; false | true`)
	cmd.Dir = dir
	env := ShellEnvironment()
	cmd.Env = EnvList(env)
	if env["EXAMPLE_API_KEY"] != "" || env["HOME"] != dir || env["USER"] == "" || env["LANG"] == "" {
		t.Fatal("incorrect environment")
	}
	if err := cmd.Run(); err == nil && filepath.Base(cmd.Path) == "bash" {
		t.Fatal("pipefail disabled")
	}
	if info, err := os.Stat(filepath.Join(dir, "ordinary")); err != nil || info.Mode().Perm() != 0644 {
		t.Fatal(info, err)
	}
}
