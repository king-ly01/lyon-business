package permissions

import (
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"testing"
)

func TestDelegateCeiling(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	p, err := NewManager(ws, CLIOverrides{AllowShell: true, AllowWeb: true, AllowMCP: true, AllowWrite: true})
	if err != nil {
		t.Fatal(err)
	}
	cap := DelegateCap{Read: Ask, Write: Deny, Shell: Ask, Sandbox: sandbox.ModeReadOnly}
	child := p.RestrictForDelegate(t.TempDir(), cap).RestrictForDelegate(t.TempDir(), DelegateCap{Read: Allow, Write: Allow, Shell: Allow, Sandbox: sandbox.ModeOff})
	if !child.ForbidsEscalation() || child.EffectiveSandbox() != sandbox.ModeReadOnly {
		t.Fatal("weakened sandbox")
	}
	for k, want := range map[Capability]Decision{CapRead: Ask, CapWrite: Deny, CapShell: Ask, CapWeb: Deny, CapMCP: Deny} {
		child.GrantSession(k, "test")
		if d, _ := child.EvaluateTool(k, "test"); d != want {
			t.Fatalf("%s %s", k, d)
		}
	}
	p.SetSessionMode(ModePlan)
	if d, plan := p.RestrictForDelegate(ws, DelegateCap{Mode: ModeAuto}).Evaluate(CapShell); !plan || d != Deny {
		t.Fatal("escaped plan")
	}
}
