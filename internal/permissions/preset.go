package permissions

import (
	"errors"

	"github.com/king-ly01/lyon-business/internal/sandbox"
)

type Preset string

const (
	PresetPlan       Preset = "plan"
	PresetReadOnly   Preset = "read-only"
	PresetAutoSafe   Preset = "autosafe"
	PresetAuto       Preset = "auto"
	PresetFullAccess Preset = "full-access"
	PresetReset      Preset = "reset"
)

func (m *Manager) Preset() Preset {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.preset
}

// The overlay never becomes part of a saved policy or another session.
func (m *Manager) SetPreset(p Preset, confirmed bool) error {
	switch p {
	case PresetPlan, PresetReadOnly, PresetAuto, PresetAutoSafe:
	case PresetFullAccess:
		if !confirmed {
			return errors.New("full-access requires local confirmation")
		}
	case PresetReset:
		p = ""
	default:
		return errors.New("unknown permission mode")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.preset = p
	return nil
}

func (m *Manager) presetSandboxLocked() sandbox.Mode {
	if m.preset == PresetReadOnly || m.effectiveModeRLocked() == ModePlan {
		return sandbox.ModeReadOnly
	}
	mode := sandbox.ModeOff
	if m.preset == PresetAuto || m.preset == PresetAutoSafe {
		mode = sandbox.ModeWorkspaceWrite
	}
	for _, layer := range []PolicyFile{m.global, m.project, m.cli, m.session} {
		if s := normalizedSandboxOrEmpty(layer.Sandbox); s != "" {
			mode = sandbox.Stricter(mode, s)
		}
	}
	return mode
}

func (m *Manager) presetRuleLocked(cap Capability, rule Decision) Decision {
	for _, layer := range []PolicyFile{m.global, m.project, m.cli, m.session} {
		if layer.Rules[cap] == Deny {
			return Deny
		}
	}
	if m.preset == PresetReadOnly && (cap == CapWrite || cap == CapShell) {
		return Deny
	}
	if rule != Ask || m.effectiveModeRLocked() == ModePlan || m.presetSandboxLocked() == sandbox.ModeReadOnly {
		return rule
	}
	if m.preset == PresetFullAccess || (m.preset == PresetAuto || m.preset == PresetAutoSafe) && (cap == CapRead || cap == CapWrite || cap == CapShell) {
		return Allow
	}
	return rule
}
