package cli

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/king-ly01/lyonex/internal/i18n"
	"github.com/king-ly01/lyonex/internal/permissions"
	"github.com/king-ly01/lyonex/internal/sandbox"
	"github.com/king-ly01/lyonex/internal/ui"
)

func (a *app) bannerTools() string {
	summary := a.perms.EffectiveSummary()
	tools := make([]string, 0, len(permissions.AllCapabilities))
	for _, cap := range permissions.AllCapabilities {
		if summary[cap] != permissions.Deny {
			tools = append(tools, string(cap))
		}
	}
	return strings.Join(tools, "/")
}

func dockText(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, ui.StripANSI(s)))
}

func (o cliOptions) displayMode(p *permissions.Manager) string {
	mode := p.EffectiveMode()
	if o.AcceptEdits && mode == permissions.ModeAuto && p.EffectiveSummary()[permissions.CapWrite] == permissions.Allow {
		return "accept-edits"
	}
	return string(mode)
}

func (a *app) dockStatus() (string, string) {
	model := dockText(a.engine.CurrentModel())
	mode := dockText(a.opts.displayMode(a.perms))
	effort := dockText(a.engine.CurrentReasoningEffort())
	if effort == "" {
		effort = "none"
	}
	path := dockText(ui.ShortPath(a.workspace))
	policy := a.perms.EffectiveSandbox()
	sb := "off"
	if policy != sandbox.ModeOff {
		backend := sandbox.ActiveBackend()
		sb = fmt.Sprintf("%s (%s)", backend, dockText(string(policy)))
		if backend == "landlock" {
			if abi, err := sandbox.DetectABI(); err == nil {
				sb += fmt.Sprintf(", ABI %d", abi)
			}
		}
	}
	ready := "ready"
	if strings.HasPrefix(i18n.NormalizeLang(a.lang), "zh") {
		ready = "就绪"
	}
	return fmt.Sprintf("%s · %s · %s · %s  │  sandbox: %s", model, mode, effort, path, sb), ready
}
