package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/ui"
)

func (a *app) bannerTools() string {
	if a.perms == nil {
		return ""
	}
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

var sensitiveActivity = regexp.MustCompile(`(?i)authorization|bearer\s|password|passwd|token[\s:="']|secret|api[-_ ]?key|key=|cookie|private key|sk-[a-z0-9_-]{12,}|ghp_|github_pat_|akia|eyjhb|xoxb-|credential|--key\s|密钥|密码`)

func activityText(text string) string {
	text = dockText(text)
	if sensitiveActivity.MatchString(text) {
		return "[redacted]"
	}
	return text
}

func (a *app) toolDisplay(text string) string {
	return a.toolDisplayOf(a.engine, text)
}

// toolDisplayOf is toolDisplay for a turn running on eng, which may have been
// parked behind a session that replaced it; the key redacted is the one that
// turn actually uses.
func (a *app) toolDisplayOf(eng *agent.Engine, text string) string {
	if eng != nil {
		if c := eng.CurrentClient(); c != nil && c.APIKey != "" && strings.Contains(text, c.APIKey) {
			return "[redacted]"
		}
	}
	if sensitiveActivity.MatchString(text) {
		return "[redacted]"
	}
	return text
}

func (a *app) approvalPreview(args json.RawMessage) string {
	if a.toolDisplay(string(args)) == "[redacted]" {
		return "[redacted]"
	}
	return a.toolDisplay(argumentPreview(args))
}

func (a *app) toolDisplayError(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(a.toolDisplay(err.Error()))
}

func (o cliOptions) displayMode(p *permissions.Manager) string {
	mode := p.EffectiveMode()
	if p.AcceptsEdits() && mode == permissions.ModeAuto {
		return "accept-edits"
	}
	return string(mode)
}

func formatTokensShort(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000.0)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000.0)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func ctxGauge(contextTokens, contextWindow int) string {
	if contextTokens <= 0 || contextWindow <= 0 {
		return ""
	}
	pct := min(100, contextTokens*100/contextWindow)
	filled := min(8, (pct*8+50)/100)
	bar := strings.Repeat("█", filled) + strings.Repeat("░", 8-filled)
	return fmt.Sprintf("ctx %s %d%% (%s/%s)", bar, pct, formatTokensShort(contextTokens), formatTokensShort(contextWindow))
}

func (a *app) dockStatus() (string, string) {
	modelName := dockText(a.engine.CurrentModel())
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
	left := fmt.Sprintf("%s · %s · %s · %s", modelName, mode, effort, path)
	if gauge := ctxGauge(a.engine.LastPromptTokens(), model.ModelContextWindow(a.engine.CurrentModel())); gauge != "" {
		left += "  │  " + gauge
	}
	return left + fmt.Sprintf("  │  sandbox: %s", sb), ready
}
