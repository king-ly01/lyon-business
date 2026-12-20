package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/king-ly01/lyonex/internal/agent"
	"github.com/king-ly01/lyonex/internal/config"
	"github.com/king-ly01/lyonex/internal/hooks"
	"github.com/king-ly01/lyonex/internal/i18n"
	"github.com/king-ly01/lyonex/internal/model"
	"github.com/king-ly01/lyonex/internal/permissions"
	"github.com/king-ly01/lyonex/internal/sandbox"
	"github.com/king-ly01/lyonex/internal/sharing"
	"github.com/king-ly01/lyonex/internal/store"
	"github.com/king-ly01/lyonex/internal/tools"
	"github.com/king-ly01/lyonex/internal/ui"
)

func (a *app) slashCommands() []ui.SlashCommand {
	return []ui.SlashCommand{
		{Name: "/help", Aliases: []string{"/?"}, Description: i18n.T(a.lang, "cmd_help")},
		{Name: "/exit", Aliases: []string{"/quit", "/q"}, Description: i18n.T(a.lang, "cmd_exit")},
		{Name: "/clear", Description: i18n.T(a.lang, "cmd_clear")},
		{Name: "/connect", Description: i18n.T(a.lang, "cmd_connect")},
		{Name: "/list", Description: i18n.T(a.lang, "cmd_sessions"), TakesArg: true},
		{Name: "/new", Description: i18n.T(a.lang, "cmd_new")},
		{Name: "/models", Aliases: []string{"/model"}, Description: i18n.T(a.lang, "cmd_models"), TakesArg: true},
		{Name: "/effort", Description: i18n.T(a.lang, "cmd_effort"), TakesArg: true},
		{Name: "/thinking", Aliases: []string{"/think"}, Description: i18n.T(a.lang, "cmd_thinking"), TakesArg: true},
		{Name: "/permissions", Aliases: []string{"/perm"}, Description: i18n.T(a.lang, "cmd_permissions"), TakesArg: true},
		{Name: "/trust", Description: i18n.T(a.lang, "cmd_trust"), TakesArg: true},
		{Name: "/language", Aliases: []string{"/lang"}, Description: i18n.T(a.lang, "cmd_language"), TakesArg: true},
		{Name: "/mode", Description: i18n.T(a.lang, "cmd_mode"), TakesArg: true},
		{Name: "/sessions", Description: i18n.T(a.lang, "cmd_sessions"), TakesArg: true},
		{Name: "/resume", Description: i18n.T(a.lang, "cmd_resume"), TakesArg: true},
		{Name: "/theme", Description: "edge | sigil", TakesArg: true},
		{Name: "/density", Description: "rich | compact | plain", TakesArg: true},
		{Name: "/compact", Description: i18n.T(a.lang, "cmd_compact")},
		{Name: "/diff", Description: i18n.T(a.lang, "cmd_diff")},
		{Name: "/cd", Description: i18n.T(a.lang, "cmd_cd"), TakesArg: true},
		{Name: "/tasks", Description: i18n.T(a.lang, "cmd_tasks"), TakesArg: true},
		{Name: "/skills", Description: i18n.T(a.lang, "skills_title")},
		{Name: "/hooks", Description: i18n.T(a.lang, "cmd_hooks"), TakesArg: true},
		{Name: "/agents", Description: i18n.T(a.lang, "cmd_agents"), TakesArg: true},
		{Name: "/mcps", Aliases: []string{"/mcp"}, Description: i18n.T(a.lang, "cmd_mcps"), TakesArg: true},
		{Name: "/swarm", Description: i18n.T(a.lang, "cmd_swarm"), TakesArg: true},
		{Name: "/plugins", Description: i18n.T(a.lang, "cmd_plugins"), TakesArg: true},
		{Name: "/workflow", Description: "Run or resume persistent DAG workflows (list | run <json> | resume <id>)", TakesArg: true},
		{Name: "/memory", Description: i18n.T(a.lang, "cmd_memory"), TakesArg: true},
		{Name: "/remember", Description: i18n.T(a.lang, "cmd_remember"), TakesArg: true},
		{Name: "/forget", Description: i18n.T(a.lang, "cmd_forget"), TakesArg: true},
		{Name: "/undo", Description: i18n.T(a.lang, "cmd_undo")},
		{Name: "/redo", Description: i18n.T(a.lang, "cmd_redo")},
		{Name: "/fork", Description: i18n.T(a.lang, "cmd_fork"), TakesArg: true},
		{Name: "/pin", Description: i18n.T(a.lang, "cmd_pin"), TakesArg: true},
		{Name: "/unpin", Description: i18n.T(a.lang, "cmd_unpin"), TakesArg: true},
		{Name: "/export", Description: i18n.T(a.lang, "cmd_export"), TakesArg: true},
		{Name: "/worktrees", Description: i18n.T(a.lang, "cmd_worktrees"), TakesArg: true},
		{Name: "/update", Description: i18n.T(a.lang, "cmd_update"), TakesArg: true},
		{Name: "/btw", Description: i18n.T(a.lang, "cmd_btw"), TakesArg: true},
		{Name: "/rename", Description: i18n.T(a.lang, "cmd_rename"), TakesArg: true},
		{Name: "/handoff", Description: i18n.T(a.lang, "cmd_handoff"), TakesArg: true},
		{Name: "/timeline", Description: i18n.T(a.lang, "cmd_timeline")},
		{Name: "/context", Description: i18n.T(a.lang, "cmd_context")},
		{Name: "/usage", Description: i18n.T(a.lang, "cmd_usage")},
		{Name: "/add-dir", Description: i18n.T(a.lang, "cmd_add_dir"), TakesArg: true},
		{Name: "/boost", Description: i18n.T(a.lang, "cmd_boost"), TakesArg: true},
		{Name: "/review", Description: i18n.T(a.lang, "cmd_review"), TakesArg: true},
		{Name: "/sandbox", Description: "Sandbox mode and active backend"},
		{Name: "/status", Description: i18n.T(a.lang, "cmd_status")},
	}
}

func normalizeCommandName(token string) string {
	cmd := strings.ToLower(strings.TrimSpace(token))
	switch cmd {
	case "/worktree":
		return "/worktrees"
	case "/mcp":
		return "/mcps"
	case "/?":
		return "/help"
	case "/list":
		return "/sessions"
	case "/model":
		return "/models"
	case "/think":
		return "/thinking"
	case "/perm":
		return "/permissions"
	case "/lang":
		return "/language"
	case "/quit", "/q":
		return "/exit"
	case "/add_dir":
		return "/add-dir"
	case "/btw", "/rename", "/handoff", "/timeline", "/context", "/usage", "/add-dir", "/boost", "/review":
		return cmd
	default:
		return cmd
	}
}

func (a *app) handleSlashCommand(line string) bool {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return false
	}
	cmd := normalizeCommandName(fields[0])
	arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), fields[0]))

	var err error
	switch cmd {
	case "/help":
		a.cmdHelp()
	case "/connect":
		a.cmdConnect()
	case "/models":
		a.cmdModels(arg)
	case "/effort":
		a.cmdEffort(arg)
	case "/thinking":
		a.cmdThinking(arg)
	case "/permissions":
		a.cmdPermissions()
	case "/trust":
		a.cmdTrust(arg)
	case "/language":
		a.cmdLanguage(arg)
	case "/mode":
		a.cmdMode(arg)
	case "/new":
		a.cmdNew()
	case "/sessions":
		if arg != "" {
			a.cmdResume(arg)
		} else {
			a.cmdSessions()
		}
	case "/resume":
		a.cmdResume(arg)
	case "/theme", "/density":
		d, theme := a.term.Display()
		choices := []string{"edge", "sigil"}
		current := theme
		if cmd == "/density" {
			choices = []string{"rich", "compact", "plain"}
			current = d
		}
		if arg == "" && a.term.TTY() {
			var items []ui.SelectItem
			previews := map[string]string{"rich": "◆  Title   ╭─ code ─╮", "compact": "Read  ✓  31ms", "plain": "Text", "edge": "╱╱ LYON", "sigil": "◥ ◤  L Y O N"}
			for _, v := range choices {
				items = append(items, ui.SelectItem{Label: v, Value: v, Description: previews[v], Selected: v == current})
			}
			_, item, canceled, e := a.term.SelectOne(cmd, items, false)
			if canceled || e != nil {
				return false
			}
			arg = item.Value
		}
		if !slices.Contains(choices, arg) {
			fmt.Fprintln(a.stdout, cmd, strings.Join(choices, " | "))
			return false
		}
		a.term.SetDisplay(cmd, arg)
		fmt.Fprintln(a.stdout, cmd, arg)
		fmt.Fprint(a.stdout, ui.RenderBanner(a.bannerInfo(), a.term.Color()))
	case "/compact":
		return a.cmdCompact()
	case "/diff":
		a.cmdDiff()
	case "/cd":
		a.cmdCD(arg)
	case "/tasks":
		a.cmdTasks(arg)
	case "/skills":
		a.cmdSkills()
	case "/hooks":
		err = a.cmdHooks(arg)
	case "/agents":
		err = a.cmdAgents(arg)
	case "/mcps":
		err = a.cmdMCPs(arg)
	case "/swarm":
		err = a.cmdSwarm(arg)
	case "/plugins":
		err = a.cmdPlugins(arg)
	case "/workflow":
		err = a.cmdWorkflow(arg)
	case "/memory", "/remember", "/forget":
		err = a.cmdMemory(cmd, arg)
	case "/undo":
		err = a.cmdHistory(false)
	case "/redo":
		err = a.cmdHistory(true)
	case "/fork":
		err = a.cmdFork(arg)
	case "/pin":
		err = a.cmdPin(arg, false)
	case "/unpin":
		err = a.cmdPin(arg, true)
	case "/export":
		err = a.cmdExport(arg)
	case "/worktrees":
		err = a.cmdWorktrees(arg)
	case "/update":
		err = a.cmdUpdate(arg)
	case "/btw":
		err = a.cmdBTW(arg)
	case "/rename":
		err = a.cmdRename(arg)
	case "/handoff":
		err = a.cmdHandoff(arg)
	case "/timeline":
		err = a.cmdTimeline()
	case "/context":
		err = a.cmdContext()
	case "/usage":
		err = a.cmdUsage()
	case "/add-dir":
		err = a.cmdAddDir(arg)
	case "/boost":
		err = a.cmdBoost(arg)
	case "/review":
		err = a.cmdReview(arg)
	case "/clear":
		a.cmdClear()
	case "/sandbox":
		fmt.Fprintln(a.stdout, "Sandbox:", a.sandboxStatus())
	case "/status":
		a.cmdStatus()
	case "/exit":
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "goodbye"))
		return true
	default:
		fmt.Fprintf(a.stdout, "Unknown command: %s. Use /help for available commands.\n", fields[0])
	}
	if err != nil {
		fmt.Fprintf(a.stdout, "%s: %v\n", cmd, err)
	}
	return false
}

func (a *app) cmdHelp() {
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "help_title"))
	modelName := ""
	effortRaw := ""
	if a.engine != nil {
		modelName = strings.TrimSpace(a.engine.CurrentModel())
		effortRaw = a.engine.CurrentReasoningEffort()
	}
	if modelName == "" {
		modelName = "(none)"
	}
	effort := effortDisplay(effortRaw)
	thinking := "off"
	if a.showThinkingEnabled() {
		thinking = "on"
	}
	mode := "ask"
	if a.perms != nil && a.perms.EffectiveMode() != "" {
		mode = string(a.perms.EffectiveMode())
	}
	fmt.Fprintf(a.stdout, "  %-10s %-24s  %-10s %s\n", "Model:", modelName, "Effort:", effort)
	fmt.Fprintf(a.stdout, "  %-10s %-24s  %-10s %s\n", "Thinking:", thinking, "Mode:", mode)
	for _, cmd := range a.slashCommands() {
		names := cmd.Name
		if len(cmd.Aliases) > 0 {
			names += " (" + strings.Join(cmd.Aliases, ", ") + ")"
		}
		fmt.Fprintf(a.stdout, "  %-30s %s\n", names, cmd.Description)
	}
}

func normalizeEffort(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none", "off", "default":
		return "none", true
	case "low":
		return "low", true
	case "medium", "med":
		return "medium", true
	case "high":
		return "high", true
	default:
		return "", false
	}
}

func effortDisplay(raw string) string {
	norm, ok := normalizeEffort(raw)
	if !ok || norm == "" {
		return "none"
	}
	return norm
}

func (a *app) cmdEffort(arg string) {
	arg = strings.TrimSpace(arg)
	if arg != "" {
		norm, ok := normalizeEffort(arg)
		if !ok {
			current := ""
			if a.engine != nil {
				current = a.engine.CurrentReasoningEffort()
			}
			fmt.Fprintf(a.stdout, "Usage: /effort [none|low|medium|high] (current: %s)\n", effortDisplay(current))
			return
		}
		a.applyEffort(norm)
		return
	}
	currentRaw := ""
	if a.engine != nil {
		currentRaw = a.engine.CurrentReasoningEffort()
	}
	current := effortDisplay(currentRaw)
	items := []ui.SelectItem{
		{Label: "none", Description: "use model default", Value: "none", Selected: current == "none"},
		{Label: "low", Description: "light reasoning", Value: "low", Selected: current == "low"},
		{Label: "medium", Description: "balanced reasoning", Value: "medium", Selected: current == "medium"},
		{Label: "high", Description: "deep reasoning", Value: "high", Selected: current == "high"},
	}
	_, item, canceled, err := a.term.SelectOne(i18n.T(a.lang, "effort_title"), items, false)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if canceled {
		return
	}
	a.applyEffort(item.Value)
}

func (a *app) applyEffort(effort string) {
	norm, ok := normalizeEffort(effort)
	if !ok {
		return
	}
	if a.isAttachedClient() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := a.shareClient.SetEffort(ctx, norm)
		cancel()
		if err != nil {
			fmt.Fprintf(a.stdout, "Failed to update host effort: %v\n", err)
			return
		}
	}
	if a.engine != nil {
		a.engine.SetReasoningEffort(norm)
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "effort_switched", norm))
}

func (a *app) cmdThinking(arg string) {
	var target bool
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "", "toggle":
		target = !a.showThinkingEnabled()
	case "on", "true", "yes", "enable", "show", "1":
		target = true
	case "off", "false", "no", "disable", "hide", "0":
		target = false
	default:
		cur := "off"
		if a.showThinkingEnabled() {
			cur = "on"
		}
		fmt.Fprintf(a.stdout, "Usage: /thinking [on|off|toggle] (current: %s)\n", cur)
		return
	}
	a.setShowThinking(target)
	if target {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "thinking_switched_on"))
	} else {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "thinking_switched_off"))
	}
}

func (a *app) cmdLanguage(arg string) {
	if strings.TrimSpace(arg) != "" {
		a.setLanguage(i18n.NormalizeLang(arg))
		return
	}
	langs := i18n.AllLanguages()
	items := make([]ui.SelectItem, 0, len(langs))
	for _, l := range langs {
		items = append(items, ui.SelectItem{
			Label:       fmt.Sprintf("%s (%s)", l.NativeName, l.Code),
			Description: l.Name,
			Value:       l.Code,
			Selected:    l.Code == a.lang,
		})
	}
	_, item, canceled, err := a.term.SelectOne("Language", items, true)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if canceled {
		return
	}
	a.setLanguage(item.Value)
}

func (a *app) setLanguage(code string) {
	code = i18n.NormalizeLang(code)
	a.lang = code
	a.engine.Lang = code
	if c := a.engine.CurrentClient(); c != nil {
		c.Lang = code
	}
	if err := config.SaveLanguage(code); err != nil {
		fmt.Fprintf(a.stderr, "warning: save language: %v\n", err)
	}
	lookup := i18n.Lookup(code)
	fmt.Fprintln(a.stdout, i18n.T(code, "lang_switched", code, lookup.NativeName))
}

func (a *app) cmdMode(arg string) {
	if strings.TrimSpace(arg) != "" {
		mode := permissions.Mode(strings.ToLower(strings.TrimSpace(arg)))
		if mode != permissions.ModeAuto && mode != permissions.ModePlan {
			fmt.Fprintf(a.stdout, "Unknown mode: %s (use auto or plan)\n", arg)
			return
		}
		a.setMode(mode)
		return
	}
	current := a.perms.EffectiveMode()
	items := []ui.SelectItem{
		{Label: string(permissions.ModeAuto), Description: i18n.T(a.lang, "mode_auto_desc"), Value: string(permissions.ModeAuto), Selected: current == permissions.ModeAuto},
		{Label: string(permissions.ModePlan), Description: i18n.T(a.lang, "mode_plan_desc"), Value: string(permissions.ModePlan), Selected: current == permissions.ModePlan},
	}
	_, item, canceled, err := a.term.SelectOne(i18n.T(a.lang, "mode_title"), items, false)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if canceled {
		return
	}
	a.setMode(permissions.Mode(item.Value))
}

func (a *app) setMode(mode permissions.Mode) {
	a.perms.SetSessionMode(mode)
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "mode_switched", string(mode)))
}

func (a *app) cmdPermissions() {
	scopes := []struct {
		label string
		scope permissions.Scope
	}{
		{label: "Project", scope: permissions.ScopeProject},
		{label: "Global", scope: permissions.ScopeGlobal},
		{label: "Session", scope: permissions.ScopeSession},
	}
	scopeItems := make([]ui.SelectItem, 0, len(scopes))
	for i, s := range scopes {
		scopeItems = append(scopeItems, ui.SelectItem{
			Label:    s.label,
			Value:    string(s.scope),
			Selected: i == 0,
		})
	}
	_, scopeItem, canceled, err := a.term.SelectOne(i18n.T(a.lang, "perm_scope_title"), scopeItems, false)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if canceled {
		return
	}
	scope := permissions.Scope(scopeItem.Value)

	capItems := make([]ui.SelectItem, 0, len(permissions.AllCapabilities))
	for _, cap := range permissions.AllCapabilities {
		capItems = append(capItems, ui.SelectItem{
			Label:       string(cap),
			Description: string(a.perms.EffectiveRule(cap)),
			Value:       string(cap),
		})
	}
	capItems = append(capItems, ui.SelectItem{Label: "sandbox", Value: "sandbox", Description: string(a.perms.EffectiveSandbox())})
	_, capItem, canceled, err := a.term.SelectOne(i18n.T(a.lang, "perm_cap_title", string(scope)), capItems, false)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if canceled {
		return
	}
	if capItem.Value == "sandbox" {
		var items []ui.SelectItem
		for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeReadOnly, sandbox.ModeOff} {
			items = append(items, ui.SelectItem{Label: string(mode), Value: string(mode), Selected: mode == a.perms.EffectiveSandbox()})
		}
		_, item, canceled, err := a.term.SelectOne("Sandbox", items, false)
		if err == nil && !canceled {
			err = a.perms.SetSandbox(scope, sandbox.Mode(item.Value))
		}
		if err != nil {
			fmt.Fprintln(a.stdout, err)
		} else if !canceled {
			fmt.Fprintln(a.stdout, i18n.T(a.lang, "perm_saved", string(scope), "sandbox", item.Value))
			if scope == permissions.ScopeProject {
				a.syncWorkspaceTrust(true)
			}
		}
		return
	}
	cap := permissions.Capability(capItem.Value)

	currentDecision := a.perms.EffectiveRule(cap)
	decisionItems := []ui.SelectItem{
		{Label: i18n.T(a.lang, "perm_allow"), Value: string(permissions.Allow), Selected: currentDecision == permissions.Allow},
		{Label: i18n.T(a.lang, "perm_ask"), Value: string(permissions.Ask), Selected: currentDecision == permissions.Ask},
		{Label: i18n.T(a.lang, "perm_deny"), Value: string(permissions.Deny), Selected: currentDecision == permissions.Deny},
	}
	_, decisionItem, canceled, err := a.term.SelectOne(i18n.T(a.lang, "perm_decision_title", string(cap), string(scope)), decisionItems, false)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if canceled {
		return
	}
	decision := permissions.Decision(decisionItem.Value)
	if err := a.perms.SetRule(scope, cap, decision); err != nil {
		fmt.Fprintf(a.stdout, "Failed to save permission: %v\n", err)
		return
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "perm_saved", string(scope), string(cap), string(decision)))
	if scope == permissions.ScopeProject {
		a.syncWorkspaceTrust(true)
	}
}

func (a *app) cmdTrust(arg string) {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "allow", "yes", "trust", "on":
		a.applyTrust(true)
		return
	case "revoke", "deny", "untrust", "off", "remove":
		a.applyTrust(false)
		return
	case "":
	default:
		fmt.Fprint(a.stdout, "Usage: /trust [allow|revoke]\n")
		return
	}
	trusted := a.perms.IsTrusted()
	if trusted {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "trust_status_trusted", a.workspace))
	} else {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "trust_status_untrusted", a.workspace))
	}
	if a.term == nil || !a.term.TTY() {
		return
	}
	_, item, canceled, err := a.term.SelectOne(i18n.T(a.lang, "cmd_trust"), []ui.SelectItem{
		{Label: i18n.T(a.lang, "trust_action_allow"), Value: "allow", Selected: trusted},
		{Label: i18n.T(a.lang, "trust_action_revoke"), Value: "revoke", Selected: !trusted},
		{Label: "Done", Value: "__done__"},
	}, false)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if canceled || item.Value == "__done__" {
		return
	}
	a.applyTrust(item.Value == "allow")
}

func (a *app) syncWorkspaceTrust(trusted bool) {
	if a.hooks != nil {
		if err := a.hooks.ReloadWithTrust(a.workspace, trusted); err != nil {
			if trusted || !errors.Is(err, hooks.ErrUntrustedProjectHook) {
				fmt.Fprintf(a.stderr, "warning: reload hooks: %v\n", err)
			}
		}
	}
	if err := a.syncMCP(true); err != nil {
		fmt.Fprintf(a.stderr, "warning: reload MCP: %v\n", err)
	}
}

func (a *app) applyTrust(allow bool) {
	apply, key := a.perms.RevokeCurrent, "trust_revoked"
	if allow {
		apply, key = a.perms.TrustCurrent, "trust_allowed"
	}
	if err := apply(); err != nil {
		fmt.Fprintln(a.stdout, strings.TrimSpace(err.Error()))
		return
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, key, a.workspace))
	a.syncWorkspaceTrust(allow)
}

func (a *app) cmdConnect() {
	presets := config.BuiltinProviders()
	providerItems := make([]ui.SelectItem, 0, len(presets))
	for _, p := range presets {
		providerItems = append(providerItems, ui.SelectItem{
			Label:       p.DisplayName,
			Description: p.ID + " · " + p.DefaultURL,
			Value:       p.ID,
			Selected:    strings.EqualFold(p.ID, a.profile.Provider),
		})
	}
	_, providerItem, canceled, err := a.term.SelectOne(i18n.T(a.lang, "connect_title"), providerItems, true)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if canceled {
		return
	}
	preset := presets[0]
	for _, p := range presets {
		if p.ID == providerItem.Value {
			preset = p
			break
		}
	}

	name, canceled, err := a.term.ReadLine(i18n.T(a.lang, "connect_profile_name")+": ", preset.ID, false)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if canceled {
		return
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = preset.ID
	}

	sameProvider := strings.EqualFold(a.profile.Provider, preset.ID)
	defaultBaseURL := preset.DefaultURL
	if sameProvider && strings.TrimSpace(a.profile.BaseURL) != "" {
		defaultBaseURL = a.profile.BaseURL
	}
	baseURL, canceled, err := a.term.ReadLine(i18n.T(a.lang, "connect_base_url")+": ", defaultBaseURL, false)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if canceled {
		return
	}
	baseURL = model.NormalizeBaseURL(baseURL)
	if baseURL == "" {
		baseURL = model.NormalizeBaseURL(defaultBaseURL)
	}

	defaultAPI := preset.DefaultAPI
	if defaultAPI == "" {
		defaultAPI = "chat"
	}
	if sameProvider && strings.TrimSpace(a.profile.API) != "" {
		defaultAPI = a.profile.API
	}
	apiType, canceled, err := a.term.ReadLine(i18n.T(a.lang, "connect_api_type")+": ", defaultAPI, false)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if canceled {
		return
	}
	apiType = strings.ToLower(strings.TrimSpace(apiType))
	if apiType != "chat" && apiType != "responses" {
		apiType = defaultAPI
	}

	defaultModel := preset.DefaultModel
	if sameProvider && strings.TrimSpace(a.profile.Model) != "" {
		defaultModel = a.profile.Model
	}
	modelName, canceled, err := a.term.ReadLine(i18n.T(a.lang, "connect_model")+": ", defaultModel, false)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if canceled {
		return
	}
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		modelName = defaultModel
	}

	apiKey, canceled, err := a.term.ReadLine(i18n.T(a.lang, "connect_api_key")+": ", "", true)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if canceled {
		return
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey != "" {
		if err := config.SaveAPIKey(name, apiKey); err != nil {
			fmt.Fprintf(a.stderr, "warning: save API key: %v\n", err)
		}
	}

	p := config.Profile{
		Name:      name,
		Provider:  preset.ID,
		BaseURL:   baseURL,
		Model:     modelName,
		API:       apiType,
		APIKeyEnv: preset.DefaultKeyEnv,
	}
	if err := config.UpdateProfiles(func(pf *config.ProfilesFile) error {
		pf.UpsertProfile(p)
		return nil
	}); err != nil {
		fmt.Fprintf(a.stderr, "warning: save profiles: %v\n", err)
	}

	resolvedKey := apiKey
	if resolvedKey == "" {
		resolvedKey = config.ResolveAPIKey(p)
	}
	if resolvedKey == "" {
		resolvedKey = strings.TrimSpace(os.Getenv("LYONEX_API_KEY"))
	}
	a.profile = p
	a.client = newModelClient(p.BaseURL, resolvedKey, p.API, a.lang)
	a.engine.SetClient(a.client)
	a.engine.SetModel(p.Model)
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "connect_saved", p.Name, p.BaseURL, p.Model))
}

const (
	// modelsFetchTimeout bounds one foreground or background model listing.
	modelsFetchTimeout = 15 * time.Second
	// modelCacheTTL is how long a cached endpoint counts as current.
	modelCacheTTL = 15 * time.Minute
)

// /models menu entries that are not models.
const (
	modelPickerRefresh = "__refresh__"
	modelPickerCustom  = "__custom__"
)

// modelPickerValue addresses a model under the profile that serves it.
func modelPickerValue(profileName, modelID string) string {
	return profileName + "\x00" + modelID
}

// allProfiles returns the active profile followed by every profile stored in
// profiles.json, one entry per name, for explicit <profile>/<model> lookups.
func (a *app) allProfiles() []config.Profile {
	profiles := []config.Profile{a.profile}
	seen := map[string]struct{}{}
	if a.profile.Name != "" {
		seen[a.profile.Name] = struct{}{}
	}
	if pf, err := config.LoadProfiles(); err == nil {
		for _, p := range pf.Profiles {
			if p.Name == "" {
				continue
			}
			if _, dup := seen[p.Name]; dup {
				continue
			}
			seen[p.Name] = struct{}{}
			profiles = append(profiles, p)
		}
	}
	return profiles
}

// refreshTargets returns the configured profiles deduplicated by canonical
// model endpoint, active profile first, so each endpoint is listed once.
func (a *app) refreshTargets() []config.Profile {
	seen := make(map[string]struct{})
	var targets []config.Profile
	for _, p := range a.allProfiles() {
		endpoint := config.CanonicalModelEndpoint(p.BaseURL)
		if endpoint == "" {
			continue
		}
		if _, dup := seen[endpoint]; dup {
			continue
		}
		seen[endpoint] = struct{}{}
		targets = append(targets, p)
	}
	return targets
}

// findProfile looks a configured profile up by name.
func (a *app) findProfile(name string) (config.Profile, bool) {
	if name != "" {
		for _, p := range a.allProfiles() {
			if p.Name == name {
				return p, true
			}
		}
	}
	return config.Profile{}, false
}

// clientFor builds a client for a configured profile with the key resolution
// ResolveActiveConnection applies: profile env or key file, then LYONEX_API_KEY.
func (a *app) clientFor(p config.Profile) *model.Client {
	key := config.ResolveAPIKey(p)
	if key == "" {
		key = strings.TrimSpace(os.Getenv("LYONEX_API_KEY"))
	}
	return newModelClient(p.BaseURL, key, p.API, a.lang)
}

// loadModelCache reads model-cache.json. An unreadable cache counts as empty
// and is reported on stderr once per session, because MergeEndpointModels
// refuses to overwrite it. Only the foreground goroutine calls it.
func (a *app) loadModelCache() *config.ModelCache {
	cache, err := config.LoadModelCache()
	if err != nil {
		if !a.cacheWarned {
			a.cacheWarned = true
			fmt.Fprintf(a.stderr, "warning: load model cache: %v\n", err)
		}
		return &config.ModelCache{}
	}
	return cache
}

// modelRefresh is one endpoint to list: its profile and the client to use,
// or a nil client to build one from the profile.
type modelRefresh struct {
	profile config.Profile
	client  *model.Client
}

// listModels fetches a model listing with at most one retry: the cache keeps
// what it had, so the chat backoff schedule would only stall the picker.
func listModels(ctx context.Context, client *model.Client) ([]model.ModelInfo, error) {
	maxRetries := client.MaxRetries
	if maxRetries > 1 {
		maxRetries = 1
	}
	listing := client.CloneWithMaxRetries(maxRetries)
	return listing.ListModels(ctx)
}

// refreshEndpointModels fetches the model list of one profile and merges it
// into model-cache.json, returning what the upstream listed. The merge is
// append-only, so an upstream error or an empty list never drops previously
// cached models.
func (a *app) refreshEndpointModels(ctx context.Context, prof config.Profile, client *model.Client) ([]config.CachedModelInfo, error) {
	if client == nil {
		client = a.clientFor(prof)
	}
	if client == nil || strings.TrimSpace(client.BaseURL) == "" {
		return nil, errors.New("empty model endpoint")
	}
	discovered, err := listModels(ctx, client)
	if err != nil {
		return nil, err
	}
	items := cachedModels(discovered)
	if len(items) == 0 {
		return nil, nil
	}
	entry, err := config.MergeEndpointModels(prof.BaseURL, prof.Provider, prof.Name, items)
	if err != nil {
		return items, err
	}
	return entry.Models, nil
}

// cachedModels converts a discovered list to cache entries, dropping blank IDs.
func cachedModels(discovered []model.ModelInfo) []config.CachedModelInfo {
	items := make([]config.CachedModelInfo, 0, len(discovered))
	for _, m := range discovered {
		if strings.TrimSpace(m.ID) == "" {
			continue
		}
		items = append(items, config.CachedModelInfo{ID: m.ID, OwnedBy: m.OwnedBy})
	}
	return items
}

// refreshEndpoints lists every endpoint in turn under ctx, which carries the
// overall budget, and returns how many listed models. Each endpoint gets an
// even slice of the budget so a failing or hanging one cannot starve the rest.
func (a *app) refreshEndpoints(ctx context.Context, pending []modelRefresh) int {
	slice := max(modelsFetchTimeout/time.Duration(len(pending)), time.Second)
	refreshed := 0
	for _, r := range pending {
		if ctx.Err() != nil || a.signals.isTerminated() {
			break
		}
		deadline := time.Now().Add(slice)
		if overall, ok := ctx.Deadline(); ok && overall.Before(deadline) {
			deadline = overall
		}
		endpointCtx, cancel := context.WithDeadline(ctx, deadline)
		if models, err := a.refreshEndpointModels(endpointCtx, r.profile, r.client); err == nil && len(models) > 0 {
			refreshed++
		}
		cancel()
	}
	return refreshed
}

// startBackgroundRefresh refreshes the stale endpoints among targets without
// touching the screen or the live session. Profiles and clients are
// snapshotted on the caller's goroutine; the worker only reads the snapshot.
func (a *app) startBackgroundRefresh(cache *config.ModelCache, targets []config.Profile) {
	bgCtx := a.bgCtx
	if bgCtx == nil || os.Getenv("LYONEX_NO_BG_REFRESH") == "1" {
		return
	}
	var pending []modelRefresh
	var claimed []string
	a.bgMu.Lock()
	if a.bgInFlight == nil {
		a.bgInFlight = make(map[string]struct{})
	}
	for _, p := range targets {
		ep := config.CanonicalModelEndpoint(p.BaseURL)
		if ep == "" || !cache.IsStale(p.BaseURL, modelCacheTTL) {
			continue
		}
		if _, busy := a.bgInFlight[ep]; busy {
			continue
		}
		a.bgInFlight[ep] = struct{}{}
		claimed = append(claimed, ep)
		pending = append(pending, modelRefresh{profile: p, client: a.clientFor(p)})
	}
	a.bgMu.Unlock()
	if len(pending) == 0 {
		return
	}
	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		defer func() {
			a.bgMu.Lock()
			for _, ep := range claimed {
				delete(a.bgInFlight, ep)
			}
			a.bgMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(bgCtx, modelsFetchTimeout)
		defer cancel()
		_ = a.refreshEndpoints(ctx, pending)
	}()
}

// refreshStaleModelsAtStartup refreshes stale cached endpoints in the
// background once a cache exists, so /models opens on a current list.
func (a *app) refreshStaleModelsAtStartup() {
	if os.Getenv("LYONEX_NO_BG_REFRESH") == "1" {
		return
	}
	cache := a.loadModelCache()
	if len(cache.Endpoints) == 0 {
		return
	}
	targets := a.refreshTargets()
	endpoints := make([]string, 0, len(targets))
	for _, p := range targets {
		endpoints = append(endpoints, p.BaseURL)
	}
	if !cache.HasAnyStale(endpoints, modelCacheTTL) {
		return
	}
	a.startBackgroundRefresh(cache, targets)
}

// cmdModelsRefresh fetches every configured endpoint in the foreground. It
// returns false when Ctrl+C or termination stopped it, so nothing reopens.
func (a *app) cmdModelsRefresh() bool {
	targets := a.refreshTargets()
	if len(targets) == 0 {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "no_model_hint"))
		return false
	}
	activeClient := a.engine.CurrentClient()
	activeEndpoint := config.CanonicalModelEndpoint(a.profile.BaseURL)
	pending := make([]modelRefresh, 0, len(targets))
	for _, p := range targets {
		var c *model.Client
		if activeClient != nil && p.Name == a.profile.Name && config.CanonicalModelEndpoint(p.BaseURL) == activeEndpoint {
			c = activeClient
		}
		pending = append(pending, modelRefresh{profile: p, client: c})
	}
	ctx, cancel := context.WithTimeout(context.Background(), modelsFetchTimeout)
	a.signals.setCancel(cancel)
	stopWatch := a.term.WatchCancelKey(ctx, cancel)
	refreshed := a.refreshEndpoints(ctx, pending)
	stopWatch()
	cancelled := ctx.Err() == context.Canceled
	a.signals.clearCancel()
	cancel()
	switch {
	case a.signals.isTerminated():
		return false
	case cancelled:
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "cancelled"))
		return false
	}
	total := 0
	for _, entry := range a.loadModelCache().Endpoints {
		total += len(entry.Models)
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "models_cache_refreshed", refreshed, total))
	return true
}

func (a *app) currentModelSpec() string {
	modelID := ""
	if a.engine != nil {
		modelID = strings.TrimSpace(a.engine.CurrentModel())
	}
	if modelID == "" {
		modelID = strings.TrimSpace(a.profile.Model)
	}
	if modelID == "" {
		return ""
	}
	if name := strings.TrimSpace(a.profile.Name); name != "" {
		return modelPickerValue(name, modelID)
	}
	return modelID
}

func (a *app) cmdModels(arg string) {
	arg = strings.TrimSpace(arg)
	if arg != "" {
		fields := strings.Fields(arg)
		if len(fields) == 1 && strings.EqualFold(fields[0], "refresh") {
			a.cmdModelsRefresh()
			return
		}
		if len(fields) > 0 && strings.EqualFold(fields[0], "default") {
			target := strings.TrimSpace(strings.TrimPrefix(arg, fields[0]))
			if target == "" {
				target = a.currentModelSpec()
				if target == "" {
					fmt.Fprintln(a.stdout, i18n.T(a.lang, "no_model_hint"))
					return
				}
			}
			a.applyModelWithPersistence(target, true)
			return
		}
		a.applyModelWithPersistence(arg, false)
		return
	}
	for a.modelPicker() {
	}
}

// modelPicker shows the /models menu and reports whether to reopen it after a
// refresh. The active endpoint's cached models come first, then the cached
// models of every other configured profile, then refresh and custom entries.
// An endpoint without a cache is listed synchronously before the menu opens.
func (a *app) modelPicker() bool {
	cache := a.loadModelCache()
	client := a.engine.CurrentClient()
	targets := a.refreshTargets()
	if client == nil && !anyConfiguredModel(cache, targets) {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "no_model_hint"))
		return false
	}

	current := a.engine.CurrentModel()
	if current == "" {
		current = a.profile.Model
	}
	active := cache.ModelsForEndpoint(a.profile.BaseURL)
	var discoveryErr error
	switch {
	case len(active) > 0:
		a.startBackgroundRefresh(cache, targets)
	case client != nil:
		discovered, err, aborted := a.discoverModels(client)
		if aborted {
			return false
		}
		active, discoveryErr = discovered, err
	}
	others := a.otherProfileModelItems(cache)

	if len(active) == 0 && len(others) == 0 {
		reason := "no models returned"
		if discoveryErr != nil {
			reason = discoveryErr.Error()
		}
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "models_fallback", reason))
		items := append(a.fallbackModelItems(), ui.SelectItem{Label: i18n.T(a.lang, "question_custom"), Value: modelPickerCustom})
		_, item, action, canceled, selErr := a.term.SelectOneWithAction(i18n.T(a.lang, "models_title"), items, true, 'd')
		if selErr != nil {
			fmt.Fprintln(a.stdout, selErr.Error())
			return false
		}
		if canceled {
			return false
		}
		persistDefault := action == 'd'
		if item.Value == modelPickerCustom {
			a.promptCustomModel(persistDefault)
		} else {
			a.applyModelWithPersistence(item.Value, persistDefault)
		}
		return false
	}
	if len(active) == 0 && client != nil {
		reason := "no models returned"
		if discoveryErr != nil {
			reason = discoveryErr.Error()
		}
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "models_fallback", reason))
	}
	sortCachedModels(active)

	items := make([]ui.SelectItem, 0, len(active)+len(others)+3)
	listed := false
	for _, m := range active {
		listed = listed || m.ID == current
		items = append(items, ui.SelectItem{
			Label:       m.ID,
			Description: modelDescription(a.profile.Provider, m.OwnedBy),
			Value:       modelPickerValue(a.profile.Name, m.ID),
			Selected:    m.ID == current,
		})
	}
	// Keep the current model reachable without moving the cursor off the first
	// listed model when it is not part of the active endpoint's list.
	if current != "" && !listed {
		items = append(items, ui.SelectItem{
			Label:       current,
			Description: a.profile.Provider,
			Value:       modelPickerValue(a.profile.Name, current),
			Selected:    len(active) == 0,
		})
	}
	items = append(items, others...)
	items = append(items,
		ui.SelectItem{Label: i18n.T(a.lang, "models_cache_refresh_label"), Value: modelPickerRefresh},
		ui.SelectItem{Label: i18n.T(a.lang, "question_custom"), Value: modelPickerCustom})
	_, item, action, canceled, selErr := a.term.SelectOneWithAction(i18n.T(a.lang, "models_title"), items, true, 'd')
	if selErr != nil {
		fmt.Fprintln(a.stdout, selErr.Error())
		return false
	}
	if canceled {
		return false
	}
	persistDefault := action == 'd'
	switch item.Value {
	case modelPickerRefresh:
		return a.cmdModelsRefresh() && a.term.TTY() && !a.signals.isTerminated()
	case modelPickerCustom:
		a.promptCustomModel(persistDefault)
	default:
		a.applyModelWithPersistence(item.Value, persistDefault)
	}
	return false
}

// discoverModels lists the active endpoint on the foreground goroutine and
// caches the result. aborted is true when Ctrl+C or termination ended it.
func (a *app) discoverModels(client *model.Client) (models []config.CachedModelInfo, err error, aborted bool) {
	ctx, cancel := context.WithTimeout(context.Background(), modelsFetchTimeout)
	a.signals.setCancel(cancel)
	if a.signals.isTerminated() {
		a.signals.clearCancel()
		cancel()
		return nil, nil, true
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "models_fetching"))
	stopWatch := a.term.WatchCancelKey(ctx, cancel)
	models, err = a.refreshEndpointModels(ctx, a.profile, client)
	stopWatch()
	cancelled := ctx.Err() == context.Canceled || errors.Is(err, context.Canceled)
	a.signals.clearCancel()
	cancel()
	if a.signals.isTerminated() {
		return nil, nil, true
	}
	if cancelled {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "cancelled"))
		return nil, nil, true
	}
	return models, err, false
}

// anyConfiguredModel reports whether any configured endpoint has cached or
// configured models to choose from.
func anyConfiguredModel(cache *config.ModelCache, targets []config.Profile) bool {
	for _, p := range targets {
		if len(cache.ModelsForEndpoint(p.BaseURL)) > 0 || strings.TrimSpace(p.Model) != "" {
			return true
		}
	}
	return false
}

// otherProfileModelItems lists the cached models of every other configured
// profile as "<profile>/<model>", one profile per distinct endpoint, plus
// each profile's configured model.
func (a *app) otherProfileModelItems(cache *config.ModelCache) []ui.SelectItem {
	activeEndpoint := config.CanonicalModelEndpoint(a.profile.BaseURL)
	endpoints := map[string]struct{}{activeEndpoint: {}}
	var items []ui.SelectItem
	for _, p := range a.allProfiles() {
		endpoint := config.CanonicalModelEndpoint(p.BaseURL)
		if p.Name == "" || endpoint == "" {
			continue
		}
		if _, dup := endpoints[endpoint]; dup {
			continue
		}
		endpoints[endpoint] = struct{}{}
		listed := map[string]struct{}{}
		add := func(id, owner string) {
			id = strings.TrimSpace(id)
			if id == "" {
				return
			}
			if _, dup := listed[id]; dup {
				return
			}
			listed[id] = struct{}{}
			items = append(items, ui.SelectItem{
				Label:       p.Name + "/" + id,
				Description: profileDescription(p, owner),
				Value:       modelPickerValue(p.Name, id),
			})
		}
		cached := cache.ModelsForEndpoint(p.BaseURL)
		sortCachedModels(cached)
		for _, m := range cached {
			add(m.ID, m.OwnedBy)
		}
		add(p.Model, "")
	}
	return items
}

func sortCachedModels(models []config.CachedModelInfo) {
	slices.SortFunc(models, func(a, b config.CachedModelInfo) int {
		return strings.Compare(a.ID, b.ID)
	})
}

// modelDescription names who serves a model on the active endpoint.
func modelDescription(provider, owner string) string {
	if owner != "" {
		return owner
	}
	return provider
}

// profileDescription renders the non-empty parts among provider, base URL
// without embedded credentials, and owner.
func profileDescription(p config.Profile, owner string) string {
	var parts []string
	for _, part := range []string{p.Provider, redactURL(p.BaseURL), owner} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, " · ")
}

func (a *app) promptCustomModel(persistDefault bool) {
	value, lineCanceled, lineErr := a.term.ReadLine(i18n.T(a.lang, "models_manual_prompt")+": ", a.engine.CurrentModel(), false)
	if lineErr != nil {
		fmt.Fprintln(a.stdout, lineErr.Error())
		return
	}
	if lineCanceled {
		return
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	a.applyModelWithPersistence(value, persistDefault)
}

func (a *app) fallbackModelItems() []ui.SelectItem {
	seen := make(map[string]struct{})
	var items []ui.SelectItem
	add := func(id, desc string, selected bool) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		items = append(items, ui.SelectItem{Label: id, Description: desc, Value: id, Selected: selected})
	}
	current := a.engine.CurrentModel()
	if current == "" {
		current = a.profile.Model
	}
	add(current, a.profile.Provider, true)
	for _, p := range config.BuiltinProviders() {
		if strings.EqualFold(p.ID, a.profile.Provider) {
			add(p.DefaultModel, p.DisplayName, len(items) == 0)
			break
		}
	}
	if len(items) == 0 {
		for _, p := range config.BuiltinProviders() {
			add(p.DefaultModel, p.DisplayName, len(items) == 0)
		}
	}
	return items
}

// applyModel switches the session to a model. raw is a picker value
// ("<profile>\x00<model>") or a typed "<model>" or "<profile>/<model>". A model
// that another configured profile serves takes the session with it: the
// active profile and its client switch together, so the very next request
// goes to the endpoint that owns the model. Messages, tasks and the session
// id stay as they are.
func (a *app) applyModel(raw string) {
	a.applyModelWithPersistence(raw, false)
}

func (a *app) applyModelWithPersistence(raw string, persistProfile bool) {
	profile, newModel := a.resolveModelTarget(raw)
	if newModel == "" {
		return
	}
	profileSwitched := profile.Name != a.profile.Name ||
		config.CanonicalModelEndpoint(profile.BaseURL) != config.CanonicalModelEndpoint(a.profile.BaseURL) ||
		profile.API != a.profile.API ||
		profile.APIKeyEnv != a.profile.APIKeyEnv
	if profileSwitched || (a.client == nil && strings.TrimSpace(profile.BaseURL) != "") {
		a.profile = profile
		a.client = a.clientFor(profile)
		a.engine.SetClient(a.client)
	}
	a.profile.Model = newModel
	if persistProfile {
		a.persistActiveModel(a.profile, newModel)
	}
	// Live switch: the engine picks the new model up before its next request.
	a.engine.SetModel(newModel)
	if a.store != nil && strings.TrimSpace(a.engine.SessionID) != "" && !a.isAttachedClient() && !a.engine.ReadOnlyHistory {
		if err := a.store.UpdateModel(a.engine.SessionID, newModel); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(a.stderr, "warning: update session model: %v\n", err)
		}
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "models_switched", newModel))
	baseDisplay := redactURL(profile.BaseURL)
	if baseDisplay == "" {
		baseDisplay = strings.TrimSpace(profile.BaseURL)
	}
	if persistProfile {
		if profileSwitched {
			fmt.Fprintln(a.stdout, i18n.T(a.lang, "connect_saved", a.profile.Name, baseDisplay, newModel))
		}
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "models_saved_default", newModel))
	} else if profileSwitched {
		fmt.Fprintf(a.stdout, "Active profile for this window: %q (%s)\n", profile.Name, baseDisplay)
	}
}

// resolveModelTarget maps a /models argument to the profile that serves the
// model and the model ID. A picker value names its profile. A typed argument
// keeps the active profile when that endpoint serves the model, and otherwise
// moves to the first other configured profile that lists it.
func (a *app) resolveModelTarget(raw string) (config.Profile, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return config.Profile{}, ""
	}
	cache := a.loadModelCache()
	serves := func(p config.Profile, id string) bool {
		if id == "" {
			return false
		}
		if strings.TrimSpace(p.Model) == id {
			return true
		}
		for _, m := range cache.ModelsForEndpoint(p.BaseURL) {
			if m.ID == id {
				return true
			}
		}
		return false
	}

	if profileName, modelID, ok := strings.Cut(raw, "\x00"); ok {
		if p, found := a.findProfile(profileName); found {
			if strings.TrimSpace(modelID) == "" {
				return config.Profile{}, ""
			}
			return p, strings.TrimSpace(modelID)
		}
		raw = strings.TrimSpace(modelID)
	}
	if profileName, modelID, ok := strings.Cut(raw, "/"); ok {
		if p, found := a.findProfile(profileName); found {
			modelID = strings.TrimSpace(modelID)
			// A model ID that itself contains a slash (vendor/model) stays on
			// the active endpoint when that endpoint lists it and the
			// same-named profile does not serve the suffix.
			if modelID == "" || (serves(a.profile, raw) && !serves(p, modelID)) {
				return a.profile, raw
			}
			return p, modelID
		}
	}
	if serves(a.profile, raw) {
		return a.profile, raw
	}
	activeEndpoint := config.CanonicalModelEndpoint(a.profile.BaseURL)
	for _, p := range a.allProfiles() {
		if config.CanonicalModelEndpoint(p.BaseURL) == activeEndpoint {
			continue
		}
		if serves(p, raw) {
			return p, raw
		}
	}
	return a.profile, raw
}

// persistActiveModel stores the model on the active profile in profiles.json
// and marks the profile active. A session started from environment variables
// without a stored profile gets one, named as /connect would name it.
func (a *app) persistActiveModel(p config.Profile, newModel string) {
	if strings.TrimSpace(p.BaseURL) == "" {
		return
	}
	if strings.TrimSpace(p.Name) == "" {
		if strings.TrimSpace(p.Provider) != "" {
			p.Name = p.Provider
		} else {
			p.Name = "default"
		}
	}
	if strings.TrimSpace(p.Provider) == "" {
		p.Provider = "custom"
	}
	if err := config.UpdateProfiles(func(pf *config.ProfilesFile) error {
		upsert := true
		for i := range pf.Profiles {
			if pf.Profiles[i].Name == p.Name {
				pf.RecordLastSelection(p.Name, newModel)
				upsert = false
				break
			}
		}
		if upsert {
			p.Model = newModel
			pf.UpsertProfile(p)
		}
		return nil
	}); err != nil {
		fmt.Fprintf(a.stderr, "warning: save profiles: %v\n", err)
	}
	a.profile.Name = p.Name
	if strings.TrimSpace(a.profile.Provider) == "" {
		a.profile.Provider = p.Provider
	}
}

func (a *app) cmdNew() {
	meta, err := a.store.Create(a.workspace, a.engine.CurrentModel(), "")
	if err != nil {
		fmt.Fprintf(a.stdout, "Failed to create session: %v\n", err)
		return
	}
	if a.parkActiveTurnForSwitch() {
		fmt.Fprintln(a.stdout, "Previous task moved to background.")
	}
	a.leaveSessionSharing()
	a.engine.SessionID = meta.ID
	a.engine.StoreRevision = meta.Revision
	a.engine.ReadOnlyHistory = false
	a.engine.Messages = nil
	a.engine.TotalUsage = model.Usage{}
	a.undoStack, a.redoStack = nil, nil
	a.engine.Todos = tools.NewTodoStore()
	if a.perms != nil {
		a.perms.SetSessionID(meta.ID)
	}
	if a.tasks != nil {
		a.tasks.SetSession(meta.ID)
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "session_created", meta.ID))
	a.joinSessionSharing()
}

func (a *app) cmdSessions() {
	list, err := a.store.List()
	if err != nil {
		fmt.Fprintf(a.stdout, "Failed to list sessions: %v\n", err)
		return
	}
	if len(list) == 0 {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "no_sessions"))
		return
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "sessions_title"))
	for _, m := range list {
		title := strings.TrimSpace(m.Title)
		if title == "" {
			title = "(untitled)"
		}
		marker := " "
		if m.ID == a.engine.SessionID {
			marker = "*"
		}
		fmt.Fprintf(a.stdout, "  %s %s — %s  [%s]  %d msgs\n", marker, m.ID, title, m.Model, m.MessageCount)
	}
}

func (a *app) cmdResume(arg string) {
	var meta *store.SessionMeta
	trimmed := strings.TrimSpace(arg)
	if trimmed != "" {
		m, err := a.store.Get(trimmed)
		if err != nil {
			// Allow unique short-prefix matching (e.g. first 8 chars of session ID).
			if list, lerr := a.store.List(); lerr == nil {
				var matches []string
				for _, s := range list {
					if strings.HasPrefix(s.ID, trimmed) {
						matches = append(matches, s.ID)
					}
				}
				if len(matches) == 1 {
					m, err = a.store.Get(matches[0])
				}
			}
		}
		if err != nil {
			fmt.Fprintf(a.stdout, "Failed to resume session %q: %v\n", arg, err)
			return
		}
		meta = m
	} else {
		list, err := a.store.List()
		if err != nil {
			fmt.Fprintf(a.stdout, "Failed to list sessions: %v\n", err)
			return
		}
		if len(list) == 0 {
			fmt.Fprintln(a.stdout, i18n.T(a.lang, "no_sessions"))
			return
		}
		items := make([]ui.SelectItem, 0, len(list))
		for _, m := range list {
			desc := fmt.Sprintf("%s · %s · %d msgs", m.Title, m.Model, m.MessageCount)
			if m.ID == a.engine.SessionID && a.isTurnActive() {
				desc = "● 运行中 · " + desc
			}
			items = append(items, ui.SelectItem{
				Label:       m.ID,
				Description: desc,
				Value:       m.ID,
				Selected:    m.ID == a.engine.SessionID,
			})
		}
		_, item, canceled, err := a.term.SelectOne(i18n.T(a.lang, "resume_title"), items, true)
		if err != nil {
			fmt.Fprintln(a.stdout, err.Error())
			return
		}
		if canceled {
			return
		}
		m, err := a.store.Get(item.Value)
		if err != nil {
			fmt.Fprintf(a.stdout, "Failed to resume session %q: %v\n", item.Value, err)
			return
		}
		meta = m
	}

	if meta.ID == a.engine.SessionID && a.isTurnActive() {
		fmt.Fprintf(a.stdout, "Already in active session: %s\n", meta.ID)
		return
	}
	if a.parkActiveTurnForSwitch() {
		fmt.Fprintln(a.stdout, "Previous task moved to background.")
	}
	a.leaveSessionSharing()
	a.activeAgent = ""
	a.preAgentEffort = ""
	a.hasPreAgentEffort = false
	a.boostActive = false
	a.preBoostEffort = ""
	a.preBoostMaxSteps = 0
	if a.engine != nil {
		a.engine.SystemOverride = ""
		if meta.TotalUsage != nil {
			a.engine.TotalUsage = *meta.TotalUsage
		} else {
			a.engine.TotalUsage = model.Usage{}
		}
	}
	var (
		link      *sharing.Link
		msgs      []model.Message
		recovered []store.WALEntry
		rev       int64
		err       error
	)
	if a.bgCtx != nil {
		link, msgs, recovered, rev, err = a.electSessionHost(meta.ID)
	} else {
		msgs, recovered, rev, err = a.store.RecoverWALWithRevision(meta.ID)
	}
	if err != nil {
		fmt.Fprintf(a.stdout, "Failed to load session %q: %v\n", meta.ID, err)
		return
	}
	if len(recovered) > 0 {
		fmt.Fprintf(a.stdout, "Recovered %d interrupted tool WAL record(s) for session %s.\n", len(recovered), meta.ID)
	}
	a.engine.SessionID = meta.ID
	a.engine.Messages = msgs
	a.engine.StoreRevision = rev
	a.engine.ReadOnlyHistory = link != nil && link.Mode == sharing.ModeClient
	a.undoStack, a.redoStack = nil, nil
	a.engine.Todos = tools.NewTodoStore()
	if a.perms != nil {
		a.perms.SetSessionID(meta.ID)
	}
	if a.tasks != nil {
		a.tasks.SetSession(meta.ID)
	}
	if strings.TrimSpace(a.engine.CurrentModel()) == "" && strings.TrimSpace(meta.Model) != "" {
		a.engine.SetModel(meta.Model)
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "session_resumed", meta.ID, len(msgs)))
	color := a.term != nil && a.term.Color()
	renderSessionReplay(a.stdout, a.lang, msgs, color)
	if link != nil {
		a.applyShareLink(link, false)
	}
}

func (a *app) cmdCompact() bool {
	turnCtx, cancel := context.WithCancel(context.Background())
	turnSeq, turnDone := a.beginActiveTurn(cancel)
	defer a.endActiveTurn(turnSeq, turnDone)
	a.signals.setCancel(cancel)
	var before, after int
	var err error
	if a.isAttachedClient() {
		before, after, err = a.shareClient.Compact(turnCtx)
		if errors.Is(err, sharing.ErrHostClosed) {
			a.handleClientHostLost()
			switch {
			case a.shareClient != nil:
				before, after, err = a.shareClient.Compact(turnCtx)
			case a.shareHost != nil:
				before, after, err = a.executeCompact(turnCtx, "host")
			}
		}
		if err == nil && a.store != nil && a.engine != nil && strings.TrimSpace(a.engine.SessionID) != "" {
			if msgs, rev, loadErr := a.store.LoadMessagesWithRevision(a.engine.SessionID); loadErr == nil && rev > a.engine.StoreRevision {
				a.engine.Messages = msgs
				a.engine.StoreRevision = rev
			}
		}
	} else if a.engine != nil && a.engine.ReadOnlyHistory {
		err = agent.ErrReadOnlySession
	} else {
		a.engineOpMu.Lock()
		before, after, err = a.engine.Compact(turnCtx)
		a.engineOpMu.Unlock()
		if err == nil {
			a.persistSessionUsage()
		}
	}
	cancelled := turnCtx.Err() != nil || errors.Is(err, context.Canceled)
	a.signals.clearCancel()
	cancel()

	if a.signals.isTerminated() {
		return true
	}
	if a.isTurnSuppressed(turnSeq) {
		return false
	}
	if cancelled {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "cancelled"))
		return false
	}
	if err != nil {
		fmt.Fprintf(a.stdout, "Failed to compact session: %v\n", err)
		return false
	}
	if before == after {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "compact_nothing"))
		return false
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "session_compacted", before, after))
	return false
}

func (a *app) cmdDiff() {
	if _, err := runGit(a.workspace, "rev-parse", "--is-inside-work-tree"); err != nil {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "diff_no_git"))
		return
	}
	status, _ := runGit(a.workspace, "status", "-s")
	stat, statErr := runGit(a.workspace, "diff", "HEAD", "--stat")
	if statErr != nil {
		stat, _ = runGit(a.workspace, "diff", "--stat")
	}
	diffOut, diffErr := runGit(a.workspace, "diff", "HEAD")
	if diffErr != nil {
		diffOut, _ = runGit(a.workspace, "diff")
	}
	status = strings.TrimRight(status, "\n")
	stat = strings.TrimRight(stat, "\n")
	diffOut = strings.TrimRight(diffOut, "\n")
	if strings.TrimSpace(status) == "" && strings.TrimSpace(stat) == "" && strings.TrimSpace(diffOut) == "" {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "diff_title"))
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "diff_empty"))
		return
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "diff_title"))
	if status != "" {
		fmt.Fprintln(a.stdout, status)
	}
	if stat != "" {
		fmt.Fprintln(a.stdout, stat)
	}
	if diffOut != "" {
		const maxDiffBytes = 8192
		if len(diffOut) > maxDiffBytes {
			cut := maxDiffBytes
			for cut > 0 && !utf8.RuneStart(diffOut[cut]) {
				cut--
			}
			diffOut = diffOut[:cut] + "\n...[diff truncated]"
		}
		fmt.Fprintln(a.stdout, diffOut)
	}
}

func runGit(workspace string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fullArgs := append([]string{"-C", workspace}, args...)
	out, err := exec.CommandContext(ctx, "git", fullArgs...).Output()
	return string(out), err
}

func (a *app) cmdCD(arg string) {
	target := strings.TrimSpace(arg)
	if target == "" {
		val, canceled, err := a.term.ReadLine("Directory: ", a.workspace, false)
		if err != nil {
			fmt.Fprintln(a.stdout, err.Error())
			return
		}
		if canceled {
			return
		}
		target = strings.TrimSpace(val)
	}
	if target == "" {
		return
	}
	if target == "~" || strings.HasPrefix(target, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			if target == "~" {
				target = home
			} else {
				target = filepath.Join(home, target[2:])
			}
		}
	} else if !filepath.IsAbs(target) {
		target = filepath.Join(a.workspace, target)
	}
	newWS, err := resolveWorkspace(target)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	if err := a.perms.ReloadWorkspace(newWS); err != nil {
		fmt.Fprintf(a.stdout, "Failed to reload project permissions: %v\n", err)
		return
	}
	if a.workspace != newWS {
		a.undoStack, a.redoStack = nil, nil
	}
	a.workspace = newWS
	a.engine.Workspace = newWS
	if err := a.reloadLocal(); err != nil {
		fmt.Fprintf(a.stderr, "warning: %v\n", err)
	}
	if err := a.syncMCP(false); err != nil {
		fmt.Fprintf(a.stderr, "warning: %v\n", err)
	}
	if notice := a.untrustedProjectNotice(); notice != "" {
		fmt.Fprintln(a.stdout, "Notice: "+notice)
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "cd_switched", newWS))
}

func (a *app) sandboxStatus() string {
	mode := a.perms.EffectiveSandbox()
	if mode == sandbox.ModeOff {
		return string(mode)
	}
	return fmt.Sprintf("%s\n  Backend: %s", mode, sandbox.ActiveBackend())
}

func (a *app) printBackgroundTurns() {
	a.bgTurnsMu.Lock()
	ids := make([]string, 0, len(a.bgTurns))
	for id := range a.bgTurns {
		ids = append(ids, id)
	}
	a.bgTurnsMu.Unlock()
	slices.Sort(ids)
	fmt.Fprintf(a.stdout, "  Background sessions: %d", len(ids))
	for _, id := range ids {
		fmt.Fprintf(a.stdout, "  %q", id)
	}
	fmt.Fprintln(a.stdout)
}

func (a *app) cmdTasks(arg string) {
	if strings.TrimSpace(arg) == "" {
		a.printBackgroundTurns()
	}
	fields := strings.Fields(arg)
	if len(fields) >= 1 {
		switch fields[0] {
		case "kill":
			if len(fields) < 2 {
				fmt.Fprintln(a.stdout, "Usage: /tasks kill <task_id>")
				return
			}
			if err := a.tasks.Kill(fields[1]); err != nil {
				fmt.Fprintln(a.stdout, err.Error())
				return
			}
			fmt.Fprintf(a.stdout, "killed %s\n", fields[1])
			return
		case "status":
			if len(fields) < 2 {
				fmt.Fprintln(a.stdout, "Usage: /tasks status <task_id>")
				return
			}
			snap, err := a.tasks.Status(fields[1])
			if err != nil {
				fmt.Fprintln(a.stdout, err.Error())
				return
			}
			fmt.Fprintf(a.stdout, "%s [%s] exit=%d pid=%d cmd=%q\n", snap.ID, snap.Status, snap.ExitCode, snap.PID, snap.Command)
			if out := strings.TrimSpace(snap.Output); out != "" {
				fmt.Fprintln(a.stdout, out)
			}
			return
		}
	}
	list := a.tasks.List()
	if len(list) == 0 {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "no_tasks"))
		return
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "tasks_title"))
	for _, snap := range list {
		fmt.Fprintf(a.stdout, "  %s [%s] pid=%d exit=%d cmd=%q\n", snap.ID, snap.Status, snap.PID, snap.ExitCode, snap.Command)
	}
	if a.term == nil || !a.term.TTY() {
		return
	}
	items := make([]ui.SelectItem, 0, len(list)+1)
	for _, snap := range list {
		items = append(items, ui.SelectItem{
			Label:       fmt.Sprintf("%s [%s]", snap.ID, snap.Status),
			Description: fmt.Sprintf("pid=%d %s", snap.PID, snap.Command),
			Value:       snap.ID,
		})
	}
	items = append(items, ui.SelectItem{Label: "Done", Value: "__done__"})
	_, sel, canceled, err := a.term.SelectOne(i18n.T(a.lang, "tasks_title"), items, false)
	if err != nil || canceled || sel.Value == "__done__" {
		return
	}
	snap, err := a.tasks.Status(sel.Value)
	if err != nil {
		fmt.Fprintln(a.stdout, err.Error())
		return
	}
	fmt.Fprintf(a.stdout, "%s [%s] exit=%d pid=%d cmd=%q\n", snap.ID, snap.Status, snap.ExitCode, snap.PID, snap.Command)
	if out := strings.TrimSpace(snap.Output); out != "" {
		fmt.Fprintln(a.stdout, out)
	}
	if snap.Status == tools.TaskRunning {
		actions := []ui.SelectItem{
			{Label: "Kill task", Value: "kill"},
			{Label: "Back", Value: "back"},
		}
		_, act, actCanceled, actErr := a.term.SelectOne(snap.ID, actions, false)
		if actErr == nil && !actCanceled && act.Value == "kill" {
			if kerr := a.tasks.Kill(snap.ID); kerr != nil {
				fmt.Fprintln(a.stdout, kerr.Error())
			} else {
				fmt.Fprintf(a.stdout, "killed %s\n", snap.ID)
			}
		}
	}
}

func (a *app) cmdSkills() {
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "skills_title"))
	if len(a.skills) == 0 {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "no_skills"))
		return
	}
	for _, skill := range a.skills {
		line := "  " + skill.Name
		if skill.Scope != "" {
			line += " [" + skill.Scope + "]"
		}
		if skill.Description != "" {
			line += " — " + skill.Description
		}
		if skill.Path != "" {
			line += " (" + skill.Path + ")"
		}
		fmt.Fprintln(a.stdout, line)
	}
}

func (a *app) cmdClear() {
	fmt.Fprint(a.stdout, "\x1b[H\x1b[2J")
	fmt.Fprint(a.stdout, ui.RenderBanner(a.bannerInfo(), a.term.Color()))
}

func (a *app) cmdStatus() {
	a.printBackgroundTurns()
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "status_title"))
	fmt.Fprintf(a.stdout, "  Version: %s\n", Version)
	provider := strings.TrimSpace(a.profile.Provider)
	if provider == "" {
		provider = "(none)"
	}
	fmt.Fprintf(a.stdout, "  Provider: %s\n", provider)
	fmt.Fprintf(a.stdout, "  Model: %s\n", a.engine.CurrentModel())
	apiMode := strings.TrimSpace(a.profile.API)
	if apiMode == "" {
		apiMode = "chat"
	}
	fmt.Fprintf(a.stdout, "  API: %s\n", apiMode)
	if strings.TrimSpace(a.profile.BaseURL) != "" {
		fmt.Fprintf(a.stdout, "  Base URL: %s\n", a.profile.BaseURL)
	}
	fmt.Fprintf(a.stdout, "  Workspace: %s\n", a.workspace)
	if a.perms.IsTrusted() {
		fmt.Fprintln(a.stdout, "  Trust: trusted")
	} else {
		fmt.Fprintln(a.stdout, "  Trust: untrusted")
	}
	fmt.Fprintf(a.stdout, "  Mode: %s\n", a.perms.EffectiveMode())
	thinking := "off"
	if a.showThinkingEnabled() {
		thinking = "on"
	}
	fmt.Fprintf(a.stdout, "  Effort: %s\n  Thinking: %s\n", effortDisplay(a.engine.CurrentReasoningEffort()), thinking)
	pre, post := a.hooks.Rules()
	agentLine := fmt.Sprintf("  Agents: %d", len(a.agents))
	if a.activeAgent != "" {
		agentLine += fmt.Sprintf(" (active: %s)", a.activeAgent)
	}
	fmt.Fprintf(a.stdout, "  Sandbox: %s\n  Hooks: %d pre_tool, %d post_tool\n%s\n", a.sandboxStatus(), len(pre), len(post), agentLine)
	if extraDirs := a.engine.ExtraDirsSnapshot(); len(extraDirs) > 0 {
		fmt.Fprintf(a.stdout, "  Extra Dirs: %d\n", len(extraDirs))
	}
	summary := a.perms.EffectiveSummary()
	permParts := make([]string, 0, len(permissions.AllCapabilities))
	for _, cap := range permissions.AllCapabilities {
		permParts = append(permParts, fmt.Sprintf("%s=%s", cap, summary[cap]))
	}
	fmt.Fprintf(a.stdout, "  Permissions: %s\n", strings.Join(permParts, " "))
	fmt.Fprintf(a.stdout, "  Language: %s\n", a.lang)
	fmt.Fprintf(a.stdout, "  Session: %s (%d messages)\n", a.engine.SessionID, len(a.engine.Messages))
	fmt.Fprintf(a.stdout, "  Sharing: %s\n", a.sharingStatusLine())
	usage := a.effectiveUsage()
	totalTokens := usage.TotalTokens
	if totalTokens == 0 && (usage.PromptTokens > 0 || usage.CompletionTokens > 0) {
		totalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	fmt.Fprintf(a.stdout, "  Tokens: %d prompt, %d completion, %d total\n",
		usage.PromptTokens, usage.CompletionTokens, totalTokens)
	fmt.Fprintf(a.stdout, "  Skills: %d\n", len(a.skills))
	if a.mcp == nil || len(a.mcp.ServerStatuses()) == 0 {
		fmt.Fprintf(a.stdout, "  MCP: %s\n", i18n.T(a.lang, "no_mcp"))
	} else {
		fmt.Fprintln(a.stdout, "  "+i18n.T(a.lang, "mcp_title")+":")
		for _, status := range a.mcp.ServerStatuses() {
			state := "disconnected"
			if status.Disabled {
				state = "disabled"
			} else if status.Connected {
				state = fmt.Sprintf("connected (%d tools)", status.ToolCount)
				if status.Transport != "" {
					state += " [" + status.Transport + "]"
				}
			} else if status.Error != "" {
				state = "error: " + status.Error
			}
			fmt.Fprintf(a.stdout, "    %s: %s\n", status.Name, state)
		}
	}
}
