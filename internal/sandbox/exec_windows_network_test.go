//go:build windows

package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsRefusesNetworkPolicyBeforeSpawn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	marker := filepath.Join(ws, "marker.txt")
	const command = "echo ran > marker.txt"

	for _, raw := range []string{"deny", " DENY ", "bogus", "deny all", "off"} {
		t.Setenv("LYON_SHELL_NETWORK", raw)
		cmd, err := BuildShellCommand(ModeOff, ws, command)
		if cmd != nil || err == nil {
			t.Fatalf("LYON_SHELL_NETWORK=%q: BuildShellCommand(off) = %v, %v; want a refusal before spawn", raw, cmd, err)
		}
		refusal := err.Error()
		for _, want := range []string{"LYON_SHELL_NETWORK", "unset it", "LYON_SHELL_NETWORK=allow"} {
			if !strings.Contains(refusal, want) {
				t.Fatalf("LYON_SHELL_NETWORK=%q: refusal %q does not mention %q", raw, refusal, want)
			}
		}
		if _, parseErr := ParseNetwork(raw); parseErr != nil && strings.Contains(refusal, strings.TrimSpace(raw)) {
			t.Fatalf("LYON_SHELL_NETWORK=%q: refusal %q echoes the raw value", raw, refusal)
		}
		for _, mode := range []Mode{ModeWorkspaceWrite, ModeReadOnly, ""} {
			_, err := BuildShellCommand(mode, ws, command)
			assertUnavailable(t, "BuildShellCommand("+string(mode)+")", err, errNoDirectoryIsolation)
			if strings.Contains(err.Error(), "LYON_SHELL_NETWORK") {
				t.Fatalf("LYON_SHELL_NETWORK=%q: restricted mode %q reports the network refusal %q instead of its own cause", raw, mode, err)
			}
		}
		assertNoFile(t, marker)
	}

	for _, raw := range []string{"", "allow", " Allow "} {
		t.Setenv("LYON_SHELL_NETWORK", raw)
		cmd, err := BuildShellCommand(ModeOff, ws, command)
		if err != nil {
			t.Fatalf("LYON_SHELL_NETWORK=%q: BuildShellCommand(off) error = %v", raw, err)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("LYON_SHELL_NETWORK=%q: off command failed: %v (output %q)", raw, err, out)
		}
		data, err := os.ReadFile(marker)
		if err != nil || strings.TrimSpace(string(data)) != "ran" {
			t.Fatalf("LYON_SHELL_NETWORK=%q: marker = %q, %v; want %q", raw, data, err, "ran")
		}
	}
}
