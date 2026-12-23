package permissions

import (
	"testing"

	"github.com/king-ly01/lyon-business/internal/sandbox"
)

func TestPermissionPreset(t *testing.T) {
	isolateConfig(t)
	m, err := NewManager(t.TempDir(), CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	check := func(p Preset, sb sandbox.Mode, shell, web Decision) {
		t.Helper()
		if err := m.SetPreset(p, true); err != nil {
			t.Fatal(err)
		}
		s := m.EffectiveSummary()
		if m.EffectiveSandbox() != sb || s[CapShell] != shell || s[CapWrite] != shell || s[CapWeb] != web || s[CapMCP] != web {
			t.Fatal(p, s, m.EffectiveSandbox())
		}
	}
	check(PresetPlan, sandbox.ModeReadOnly, Deny, Deny)
	check(PresetReadOnly, sandbox.ModeReadOnly, Deny, Ask)
	check(PresetAuto, sandbox.ModeWorkspaceWrite, Allow, Ask)
	if m.SetPreset(PresetFullAccess, false) == nil || m.Preset() != PresetAuto {
		t.Fatal("unconfirmed full-access")
	}
	check(PresetFullAccess, sandbox.ModeOff, Allow, Allow)
	check(PresetReset, sandbox.ModeWorkspaceWrite, Ask, Ask)
	check(PresetAuto, sandbox.ModeWorkspaceWrite, Allow, Ask)
	m.SetSessionID("next")
	if m.EffectiveRule(CapShell) != Ask {
		t.Fatal("preset leaked")
	}
}

func TestPermissionPresetFloor(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()
	writeGlobalPolicy(t, `{"sandbox":"workspace-write","rules":{"shell":"deny"}}`)
	writeProjectPolicy(t, ws, `{"rules":{"web":"deny"}}`)
	for _, cli := range []CLIOverrides{{Sandbox: sandbox.ModeOff, AllowShell: true}, {Plan: true}, {Sandbox: sandbox.ModeReadOnly}} {
		m, err := NewManager(ws, cli)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []Preset{PresetAuto, PresetFullAccess} {
			if err := m.SetPreset(p, true); err != nil {
				t.Fatal(err)
			}
			s := m.EffectiveSummary()
			if s[CapShell] != Deny || s[CapWeb] != Deny || m.EffectiveSandbox() == sandbox.ModeOff || (cli.Plan || cli.Sandbox == sandbox.ModeReadOnly) && s[CapWrite] != Deny {
				t.Fatal(p, s, m.EffectiveSandbox())
			}
		}
	}
}
