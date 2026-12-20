//go:build windows

package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWindowsRefusesRestrictedShellBeforeSpawn proves the refusal is the real
// Windows path, not an injected probe: no command is built, no token is requested
// and nothing runs for any non-off mode, while off still runs the plain shell.
func TestWindowsRefusesRestrictedShellBeforeSpawn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	marker := filepath.Join(ws, "marker.txt")
	const command = "echo ran > marker.txt"

	for _, mode := range []Mode{ModeWorkspaceWrite, ModeReadOnly, Mode(" Read-Only "), ""} {
		cmd, err := BuildShellCommand(mode, ws, command)
		assertUnavailable(t, "BuildShellCommand("+string(mode)+")", err, errNoDirectoryIsolation)
		if cmd != nil {
			t.Fatalf("BuildShellCommand(%q) returned a command: %v", mode, cmd)
		}
		assertNoFile(t, marker)
	}
	if _, err := DetectABI(); !errors.Is(err, errNoDirectoryIsolation) {
		t.Fatalf("DetectABI() error = %v, want the directory-isolation cause", err)
	}
	if Supported() {
		t.Fatal("Supported() = true, want false")
	}
	if backend := ActiveBackend(); backend != "unavailable" {
		t.Fatalf("ActiveBackend() = %q, want unavailable", backend)
	}

	cmd, err := BuildShellCommand(ModeOff, ws, command)
	if err != nil {
		t.Fatalf("BuildShellCommand(off) error = %v", err)
	}
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Token != 0 {
		t.Fatal("ModeOff must not attach a token")
	}
	for _, entry := range cmd.Env {
		if strings.HasPrefix(entry, "LYONEX_SANDBOX_") {
			t.Fatalf("ModeOff carries sandbox metadata %q", entry)
		}
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("off command failed: %v (output %q)", err, out)
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read marker error = %v", err)
	}
	if strings.TrimSpace(string(data)) != "ran" {
		t.Fatalf("marker = %q, want %q", data, "ran")
	}
}
