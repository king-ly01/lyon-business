package cli

import (
	"strings"
	"testing"
)

func TestPermissionModeCLI(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	t.Setenv("LYON_SHELL_NETWORK", "deny")
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/permissions\r\x03/permissions mode plan\r/permissions mode auto\r/permissions mode full-access confirm\r/permissions mode reset\r/exit\r")
	for _, want := range []string{"/permissions mode [plan", "preset=plan mode=plan sandbox=read-only", "preset=auto mode=auto sandbox=workspace-write", "LYON_SHELL_NETWORK=deny", "write=allow shell=allow web=ask mcp=ask", "preset=default", "write=ask shell=ask"} {
		if code != 0 || !strings.Contains(out, want) || strings.Contains(out, "preset=full-access") {
			t.Fatalf("missing %q: %s %s", want, stderr, out)
		}
	}
}

func TestPermissionModeScriptCannotConfirm(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	t.Setenv("LYON_SHELL_NETWORK", "")
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/permissions mode full-access\r/permissions mode\r/exit\r")
	if code != 0 || !strings.Contains(out, "requires the interactive host terminal") || !strings.Contains(out, "preset=default mode=auto sandbox=workspace-write LYON_SHELL_NETWORK=default") {
		t.Fatalf("script changed permissions: %s %s", stderr, out)
	}
}
