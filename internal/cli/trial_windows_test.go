package cli

import (
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sharing"
	"github.com/king-ly01/lyon-business/internal/ui"
)

func TestTrialOnlyLocalHostCanReview(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("LYON_SHELL_NETWORK", "deny")
	ws := t.TempDir()
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"host", "attached", "history", "delegate", "pipe"} {
		t.Run(role, func(t *testing.T) {
			var screen strings.Builder
			a := &app{workspace: ws, perms: perms, engine: &agent.Engine{}, term: ui.NewTestTerminal(strings.NewReader("3"), &screen, 160, 40, false)}
			switch role {
			case "host":
				a.shareHost = &sharing.Host{}
			case "attached":
				a.shareClient = &sharing.AttachClient{}
			case "history":
				a.engine.ReadOnlyHistory = true
			case "delegate":
				a.engine.DelegateDepth = 1
			case "pipe":
				a.term.SetTTY(false)
			}
			perms.PromptNextCall()
			err := a.sandboxTrial("echo trial")
			if err == nil || !perms.TakeCallPrompt() {
				t.Fatalf("unexpected launch or consumed once: %v", err)
			}
			if role == "host" {
				if !strings.Contains(err.Error(), "cancelled") || !strings.Contains(screen.String(), "AppContainer") {
					t.Fatalf("missing local review: %v %q", err, screen.String())
				}
			} else if screen.Len() != 0 || !strings.Contains(err.Error(), "local interactive host") {
				t.Fatalf("unexpected review: %v %q", err, screen.String())
			}
		})
	}
}
