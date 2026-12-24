package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"

	"github.com/king-ly01/lyon-business/internal/osport"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/king-ly01/lyon-business/internal/agents"
	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/hooks"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/mcp"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/plugins"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/skills"
	"github.com/king-ly01/lyon-business/internal/tools"
	"github.com/king-ly01/lyon-business/internal/ui"
	"github.com/king-ly01/lyon-business/internal/workflow"
)

func (a *app) selectAction(title string, items []ui.SelectItem) (int, error) {
	if !a.term.TTY() || len(items) == 0 {
		return -1, nil
	}
	index, _, cancel, err := a.term.SelectOne(title, items, false)
	if cancel || err != nil {
		return -1, err
	}
	return index, nil
}

func (a *app) confirmAction(label string) (bool, error) {
	index, err := a.selectAction(label, []ui.SelectItem{{Label: "Done"}, {Label: label}})
	return index == 1, err
}

func (a *app) untrustedProjectExtensions() (hasHooks, hasMCP bool) {
	if a == nil || a.workspace == "" {
		return false, false
	}
	if a.perms != nil && a.perms.IsTrusted() {
		return false, false
	}
	return hooks.HasProjectFile(a.workspace), config.HasProjectMCPConfig(a.workspace)
}

func (a *app) untrustedProjectNotice() string {
	hasHooks, hasMCP := a.untrustedProjectExtensions()
	if !hasHooks && !hasMCP {
		return ""
	}
	kind := "project MCP servers"
	switch {
	case hasHooks && hasMCP:
		kind = "project hooks and MCP servers"
	case hasHooks:
		kind = "project hooks"
	}
	return fmt.Sprintf("untrusted workspace disabled %s in %s (run /trust to enable)", kind, a.workspace)
}

func (a *app) promptTrustForProjectExtensions(kind string) (bool, error) {
	if a == nil || a.perms == nil {
		return false, nil
	}
	if a.perms.IsTrusted() {
		return true, nil
	}
	if notice := a.untrustedProjectNotice(); notice != "" {
		fmt.Fprintln(a.stdout, "Notice: "+notice)
	}
	if a.term == nil || !a.term.TTY() {
		return false, nil
	}
	ok, err := a.confirmAction("Trust workspace and enable " + kind)
	if err != nil || !ok {
		return false, err
	}
	if err := a.perms.TrustCurrent(); err != nil {
		return false, err
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "trust_allowed", a.workspace))
	return true, nil
}

func (a *app) reloadLocal() error {
	loaded, serr := skills.Discover(a.workspace)
	a.skills, a.engine.Skills = loaded, loaded
	defs, aerr := agents.Discover(a.workspace)
	a.agents, a.engine.Agents = defs, defs
	if a.activeAgent != "" {
		if def, ok := agents.Find(defs, a.activeAgent); ok {
			a.engine.SystemOverride = def.SystemPrompt
		}
	}
	trusted := a.perms != nil && a.perms.IsTrusted()
	herr := a.hooks.ReloadWithTrust(a.workspace, trusted)
	if herr != nil && a.hooks.Workspace() != a.workspace {
		a.hooks, _ = hooks.LoadGlobal(a.workspace)
		if a.hooks == nil {
			a.hooks = &hooks.Manager{}
			a.hooks.SetWorkspace(a.workspace)
		}
		if a.perms != nil {
			a.hooks.SetTrustCheck(a.perms.IsTrusted)
		}
		a.engine.HooksManager = a.hooks
	}
	if !trusted && errors.Is(herr, hooks.ErrUntrustedProjectHook) {
		herr = nil
	}
	return errors.Join(serr, aerr, herr)
}

type canonicalMCPServer struct {
	Name      string   `json:"name"`
	Command   string   `json:"command,omitempty"`
	Args      []string `json:"args,omitempty"`
	Env       []string `json:"env,omitempty"`
	URL       string   `json:"url,omitempty"`
	BearerEnv string   `json:"bearer_env,omitempty"`
	Headers   []string `json:"headers,omitempty"`
	Disabled  bool     `json:"disabled,omitempty"`
}

func canonicalMCPServers(cfg map[string]config.MCPServerConfig) []canonicalMCPServer {
	names := make([]string, 0, len(cfg))
	for name := range cfg {
		names = append(names, name)
	}
	slices.Sort(names)

	entries := make([]canonicalMCPServer, 0, len(names))
	for _, name := range names {
		srv := cfg[name]
		envPairs := make([]string, 0, len(srv.Env))
		for k, v := range srv.Env {
			envPairs = append(envPairs, k+"="+v)
		}
		slices.Sort(envPairs)
		headerPairs := make([]string, 0, len(srv.Headers))
		for k, v := range srv.Headers {
			headerPairs = append(headerPairs, k+":"+v)
		}
		slices.Sort(headerPairs)
		entries = append(entries, canonicalMCPServer{
			Name:      name,
			Command:   srv.Command,
			Args:      srv.Args,
			Env:       envPairs,
			URL:       srv.URL,
			BearerEnv: srv.BearerEnv,
			Headers:   headerPairs,
			Disabled:  srv.Disabled,
		})
	}
	return entries
}

func mcpConfigFingerprint(globalCfg, projectCfg map[string]config.MCPServerConfig, trusted bool) string {
	payload := struct {
		Trusted bool                 `json:"trusted"`
		Global  []canonicalMCPServer `json:"global,omitempty"`
		Project []canonicalMCPServer `json:"project,omitempty"`
	}{
		Trusted: trusted,
		Global:  canonicalMCPServers(globalCfg),
		Project: canonicalMCPServers(projectCfg),
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (a *app) syncMCP(force bool) error {
	trusted := a.perms != nil && a.perms.IsTrusted()
	globalCfg, gerr := config.LoadGlobalMCPConfigs()
	for _, pf := range plugins.InstalledMCPFiles(plugins.PluginsRoot()) {
		if raw, err := os.ReadFile(pf); err == nil {
			var doc struct {
				MCPServers map[string]config.MCPServerConfig `json:"mcpServers"`
				Servers    map[string]config.MCPServerConfig `json:"servers"`
			}
			if json.Unmarshal(raw, &doc) == nil {
				if globalCfg == nil {
					globalCfg = map[string]config.MCPServerConfig{}
				}
				for name, srv := range doc.MCPServers {
					if _, exists := globalCfg[name]; !exists {
						globalCfg[name] = srv
					}
				}
				for name, srv := range doc.Servers {
					if _, exists := globalCfg[name]; !exists {
						globalCfg[name] = srv
					}
				}
			}
		}
	}
	var projectCfg map[string]config.MCPServerConfig
	var perr error
	if trusted {
		projectCfg, perr = config.LoadProjectMCPConfigs(a.workspace)
	} else if config.HasProjectMCPConfig(a.workspace) {
		if parsed, err := config.LoadProjectMCPConfigs(a.workspace); err == nil {
			projectCfg = parsed
		}
	}
	err := errors.Join(gerr, perr)
	fp := ""
	if err == nil {
		fp = mcpConfigFingerprint(globalCfg, projectCfg, trusted)
		if !force && a.mcpLoaded && a.mcp != nil && fp == a.mcpFingerprint {
			return nil
		}
	}
	if err != nil {
		err = fmt.Errorf("load MCP config: %w", err)
	}
	if closeErr := a.mcp.Close(); closeErr != nil {
		fmt.Fprintf(a.stderr, "warning: close MCP: %v\n", closeErr)
	}
	var mgr *mcp.Manager
	var errs []error
	if osport.Getenv("LAZY_MCP") == "1" {
		mgr, errs = mcp.NewLazyManager(globalCfg, projectCfg, trusted)
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		mgr, errs = mcp.StartAllWithTrust(ctx, globalCfg, projectCfg, trusted)
	}
	for _, startErr := range errs {
		if !trusted && errors.Is(startErr, mcp.ErrUntrustedProjectMCP) {
			continue
		}
		err = errors.Join(err, fmt.Errorf("MCP server: %w", startErr))
	}
	a.mcp = mgr
	if fp != "" {
		a.mcpFingerprint = fp
		a.mcpLoaded = true
	} else {
		a.mcpFingerprint = ""
		a.mcpLoaded = false
	}
	if a.registry != nil {
		_ = a.registry.Close()
	}
	a.registry = tools.NewDefaultRegistry()
	mgr.RegisterLazyLoader(a.registry)
	a.engine.Registry = a.registry
	a.engine.LazyToolResolver = func(ctx context.Context, name string) (tools.Tool, bool) {
		return a.mcp.EnsureServerForTool(ctx, name, a.registry)
	}
	return err
}

func (a *app) reloadMCP() error {
	return a.syncMCP(true)
}

func (a *app) cmdHooks(arg string) error {
	if !strings.EqualFold(strings.TrimSpace(arg), "reload") {
		all := a.hooks.AllRules()
		show := func(event string, rules []hooks.LoadedRule) {
			fmt.Fprintf(a.stdout, "%s (%d)\n", event, len(rules))
			for _, r := range rules {
				fmt.Fprintf(a.stdout, "  [%s] matcher=%q command=%q timeout_ms=%d disabled=%t\n", r.Scope, r.Matcher, r.Command, r.TimeoutMS, r.Disabled)
			}
		}
		show(hooks.EventPreApproval, all[hooks.EventPreApproval])
		show(hooks.EventToolError, all[hooks.EventToolError])
		show(hooks.EventPreTool, all[hooks.EventPreTool])
		show(hooks.EventPostTool, all[hooks.EventPostTool])
		for _, ev := range []string{hooks.EventSessionStart, hooks.EventUserPromptSubmit, hooks.EventPreCompact, hooks.EventStop} {
			if len(all[ev]) > 0 {
				show(ev, all[ev])
			}
		}
		if notice := a.untrustedProjectNotice(); notice != "" {
			fmt.Fprintln(a.stdout, "Notice: "+notice)
		}
		if ok, err := a.confirmAction("Reload hooks"); !ok {
			return err
		}
	}
	trusted := a.perms != nil && a.perms.IsTrusted()
	if hooks.HasProjectFile(a.workspace) && !trusted {
		var err error
		trusted, err = a.promptTrustForProjectExtensions("project hooks")
		if err != nil {
			return err
		}
		if trusted {
			_ = a.syncMCP(true)
		}
	}
	if err := a.hooks.ReloadWithTrust(a.workspace, trusted); err != nil {
		if trusted || !errors.Is(err, hooks.ErrUntrustedProjectHook) {
			return err
		}
	}
	fmt.Fprintln(a.stdout, "Hooks reloaded")
	return nil
}

func (a *app) activateAgent(def agents.AgentDef) {
	a.activeAgent = def.Name
	if a.engine != nil {
		a.engine.SystemOverride = def.SystemPrompt
		if effort := strings.TrimSpace(def.Effort); effort != "" {
			if !a.hasPreAgentEffort {
				a.preAgentEffort = a.engine.CurrentReasoningEffort()
				a.hasPreAgentEffort = true
			}
			a.engine.SetReasoningEffort(effort)
		} else if a.hasPreAgentEffort {
			a.engine.SetReasoningEffort(a.preAgentEffort)
			a.preAgentEffort = ""
			a.hasPreAgentEffort = false
		}
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "agent_switched", def.Name))
}

func (a *app) resetActiveAgent() {
	a.activeAgent = ""
	if a.engine != nil {
		a.engine.SystemOverride = ""
		if a.hasPreAgentEffort {
			a.engine.SetReasoningEffort(a.preAgentEffort)
			a.preAgentEffort = ""
			a.hasPreAgentEffort = false
		}
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "agent_reset"))
}

func (a *app) cmdAgents(arg string) error {
	if strings.IndexFunc(arg, unicode.IsControl) >= 0 {
		return errors.New("control characters are not allowed in agent settings")
	}
	trimmed := strings.TrimSpace(arg)
	if trimmed == "" {
		a.printSchedule()
	}
	if trimmed != "" {
		switch strings.ToLower(trimmed) {
		case "off", "reset", "none":
			a.resetActiveAgent()
			return nil
		}
		def, ok := agents.Find(a.agents, trimmed)
		if !ok {
			args := strings.Fields(trimmed)
			// Model IDs can contain repeated spaces. Preserve the remainder verbatim.
			start := 0
			if args[0] == "schedule" || args[0] == "scheduler" || args[0] == "settings" {
				start = 1
			}
			if len(args) > start+2 && args[start] == "model" {
				id := trimmed
				for _, word := range args[:start+2] {
					id = strings.TrimSpace(strings.TrimPrefix(id, word))
				}
				args = append(args[:start+2], id)
			}
			switch strings.ToLower(args[0]) {
			case "scheduler", "schedule", "settings":
				return a.cmdSchedule(args[1:])
			case "auto", "eco", "balanced", "performance", "turbo", "manual", "batch", "tasks", "requests", "tokens", "model", "status":
				return a.cmdSchedule(args)
			}
			names := make([]string, 0, len(a.agents))
			for _, ag := range a.agents {
				names = append(names, ag.Name)
			}
			slices.Sort(names)
			if len(names) == 0 {
				return fmt.Errorf("agent %q not found (no custom agents loaded)", trimmed)
			}
			return fmt.Errorf("agent %q not found (available: %s)", trimmed, strings.Join(names, ", "))
		}
		a.activateAgent(def)
		return nil
	}

	fmt.Fprintf(a.stdout, "Custom Agents (%d)\n", len(a.agents))
	if a.activeAgent != "" {
		fmt.Fprintf(a.stdout, "  Active: %s (use /agents off to reset)\n", a.activeAgent)
	}
	if len(a.agents) == 0 {
		fmt.Fprintln(a.stdout, "  No custom agents loaded (checked .lyon-business/agents, .lyon/agents, and global agents).")
		return a.scheduleMenu()
	}
	var items []ui.SelectItem
	for _, def := range a.agents {
		isActive := strings.EqualFold(def.Name, a.activeAgent)
		prefix := "  "
		desc := def.Description
		if isActive {
			prefix = "* "
			if desc != "" {
				desc = "[active] " + desc
			} else {
				desc = "[active]"
			}
		}
		line := fmt.Sprintf("%s%s [%s] mode=%s model=%s tools=%s", prefix, def.Name, def.Scope, def.Mode, def.Model, strings.Join(def.Tools, ", "))
		if strings.TrimSpace(def.Effort) != "" {
			line += " effort=" + def.Effort
		}
		fmt.Fprintf(a.stdout, "%s\n    %s (%s)\n", line, desc, def.Path)
		items = append(items, ui.SelectItem{Label: def.Name, Description: desc, Value: def.Name, Selected: isActive})
	}
	fmt.Fprintln(a.stdout, "  Sources: .lyon-business/agents, .lyon/agents, global agents")
	if a.term == nil || !a.term.TTY() {
		return nil
	}
	if a.activeAgent != "" {
		items = append(items, ui.SelectItem{Label: "Reset to default main agent (/agents off)", Value: "__reset__"})
	}
	items = append(items, ui.SelectItem{Label: "Scheduler / 调度设置", Value: "__scheduler__"}, ui.SelectItem{Label: "Done", Value: "__done__"})
	idx, item, action, canceled, err := a.term.SelectOneWithAction("Custom Agents (Enter: activate & view, v: view prompt only)", items, false, 'v')
	if err != nil || canceled || item.Value == "__done__" {
		return err
	}
	if item.Value == "__reset__" {
		a.resetActiveAgent()
		return nil
	}
	if item.Value == "__scheduler__" {
		return a.scheduleMenu()
	}
	if idx >= 0 && idx < len(a.agents) {
		def := a.agents[idx]
		if action != 'v' {
			a.activateAgent(def)
		}
		if strings.TrimSpace(def.SystemPrompt) != "" {
			fmt.Fprintln(a.stdout, def.SystemPrompt)
		}
	}
	return nil
}

func (a *app) cmdMCPs(arg string) error {
	if strings.EqualFold(strings.TrimSpace(arg), "doctor") {
		a.mcpDoctor()
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(arg), "reload") {
		statuses := a.mcp.ServerStatuses()
		fmt.Fprintf(a.stdout, "MCP servers (%d)\n", len(statuses))
		var items []ui.SelectItem
		for _, s := range statuses {
			line := fmt.Sprintf("  %s: connected=%t disabled=%t tools=%d", s.Name, s.Connected, s.Disabled, s.ToolCount)
			if s.Transport != "" {
				line += " transport=" + s.Transport
			}
			if redacted := redactURL(s.URL); redacted != "" {
				line += " url=" + redacted
			}
			fmt.Fprintf(a.stdout, "%s error=%q\n", line, s.Error)
			items = append(items, ui.SelectItem{Label: s.Name})
		}
		items = append(items, ui.SelectItem{Label: "Reload MCP servers"})
		if notice := a.untrustedProjectNotice(); notice != "" {
			fmt.Fprintln(a.stdout, "Notice: "+notice)
		}
		i, err := a.selectAction("MCP servers", items)
		if i < 0 {
			return err
		}
		if i < len(statuses) {
			shown := false
			for _, info := range a.mcp.ServerTools(statuses[i].Name) {
				fmt.Fprintf(a.stdout, "  %s: %s\n", mcp.SanitizedToolName(statuses[i].Name, info.Name), info.Description)
				shown = true
			}
			if !shown {
				server := regexp.MustCompile(`[^a-zA-Z0-9_-]`).ReplaceAllString(statuses[i].Name, "_")
				for _, name := range a.registry.Names() {
					if strings.HasPrefix(name, "mcp__"+server+"__") {
						if tool, ok := a.registry.Get(name); ok && tool != nil {
							fmt.Fprintf(a.stdout, "  %s: %s\n", name, tool.Description())
						}
					}
				}
			}
			return nil
		}
	} else if notice := a.untrustedProjectNotice(); notice != "" && !config.HasProjectMCPConfig(a.workspace) {
		fmt.Fprintln(a.stdout, "Notice: "+notice)
	}
	if config.HasProjectMCPConfig(a.workspace) && a.perms != nil && !a.perms.IsTrusted() {
		trusted, err := a.promptTrustForProjectExtensions("project MCP servers")
		if err != nil {
			return err
		}
		if trusted {
			_ = a.hooks.ReloadWithTrust(a.workspace, true)
		}
	}
	if err := a.reloadMCP(); err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, "MCP servers reloaded")
	return nil
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	u.User = nil
	return u.String()
}

func (a *app) cmdPlugins(arg string) error {
	trimmed := strings.TrimSpace(arg)
	fields := strings.Fields(trimmed)
	if len(fields) > 0 {
		sub := strings.ToLower(fields[0])
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0]))
		root := plugins.PluginsRoot()
		switch sub {
		case "install":
			if rest == "" {
				return errors.New("usage: /plugins install <dir|git-url>")
			}
			e, err := plugins.InstallFromSource(root, rest)
			if err != nil {
				return err
			}
			short := e.SHA256
			if len(short) > 12 {
				short = short[:12]
			}
			fmt.Fprintf(a.stdout, "Installed plugin %s v%s [sha256:%s] (skills:%d mcp:%v hooks:%v agents:%d)\n",
				e.Name, e.Version, short, e.Skills, e.MCP, e.Hooks, e.Agents)
			return nil
		case "update":
			if rest == "" {
				return errors.New("usage: /plugins update <name>")
			}
			e, err := plugins.UpdatePlugin(root, rest)
			if err != nil {
				return err
			}
			short := e.SHA256
			if len(short) > 12 {
				short = short[:12]
			}
			fmt.Fprintf(a.stdout, "Updated plugin %s v%s [sha256:%s]\n", e.Name, e.Version, short)
			return nil
		case "remove", "uninstall":
			if rest == "" {
				return errors.New("usage: /plugins remove <name>")
			}
			ok, err := plugins.RemovePlugin(root, rest)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("plugin not installed: %s", rest)
			}
			fmt.Fprintf(a.stdout, "Removed plugin %s and updated plugins.lock.json\n", rest)
			return nil
		case "verify":
			checks, err := plugins.VerifyLockfile(root)
			if err != nil {
				return err
			}
			if len(checks) == 0 {
				fmt.Fprintln(a.stdout, "No locked plugins in plugins.lock.json.")
				return nil
			}
			fmt.Fprintln(a.stdout, "Plugin integrity check (SHA-256):")
			for _, c := range checks {
				mark := "✓"
				if !c.OK {
					mark = "✗"
				}
				fmt.Fprintf(a.stdout, "  %s %s: %s\n", mark, c.Name, c.Message)
			}
			return nil
		}
	}
	if !strings.EqualFold(trimmed, "reload") {
		pre, post := a.hooks.Rules()
		fmt.Fprintf(a.stdout, "Lyon Business native extensions\n  MCP servers: %d (/mcps)\n  Hooks: %d pre_tool, %d post_tool (/hooks)\n  Custom Agents: %d (/agents)\n  Skills: %d (/skills)\n", len(a.mcp.ServerStatuses()), len(pre), len(post), len(a.agents), len(a.skills))
		if locked := plugins.FormatList(plugins.PluginsRoot()); locked != "" {
			fmt.Fprintln(a.stdout, locked)
		}
		if notice := a.untrustedProjectNotice(); notice != "" {
			fmt.Fprintln(a.stdout, "Notice: "+notice)
		}
		if ok, err := a.confirmAction("Reload all extensions"); !ok {
			return err
		}
	}
	if hasHooks, hasMCP := a.untrustedProjectExtensions(); hasHooks || hasMCP {
		if _, err := a.promptTrustForProjectExtensions("project extensions"); err != nil {
			return err
		}
	}
	err := errors.Join(a.reloadLocal(), a.reloadMCP())
	if err == nil {
		fmt.Fprintln(a.stdout, "Lyon Business extensions reloaded")
	}
	return err
}

func messageText(m model.Message) string {
	if text := strings.TrimSpace(m.Content); text != "" {
		return text
	}
	var parts []string
	for _, p := range m.ContentParts {
		if t := strings.TrimSpace(p.Text); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.TrimSpace(strings.Join(parts, " "))
}

func defaultSwarmGoal(msgs []model.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		text := messageText(msgs[i])
		if text == "" {
			continue
		}
		const maxRunes = 240
		if runes := []rune(text); len(runes) > maxRunes {
			text = string(runes[:maxRunes]) + "..."
		}
		return "Continue and complete the active session task with parallel worker coordination based on the conversation so far. Latest user request: " + text
	}
	return "Continue and complete the active session task with parallel worker coordination based on the current conversation context."
}

func (a *app) cmdSwarm(goal string) error {
	if a.engine.CurrentClient() == nil {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "no_model_hint"))
		return nil
	}
	goal = strings.TrimSpace(goal)
	if goal == "" {
		if len(a.engine.Messages) > 0 {
			goal = defaultSwarmGoal(a.engine.Messages)
		} else {
			if !a.term.TTY() {
				return errors.New("usage: /swarm <goal>")
			}
			value, cancel, err := a.term.ReadLine("Swarm goal: ", "", false)
			if err != nil || cancel || strings.TrimSpace(value) == "" {
				return err
			}
			goal = strings.TrimSpace(value)
		}
	}
	var agentHint string
	if len(a.agents) > 0 {
		names := make([]string, 0, len(a.agents))
		for _, ag := range a.agents {
			names = append(names, ag.Name)
		}
		slices.Sort(names)
		agentHint = "\nAvailable custom agents for delegate: " + strings.Join(names, ", ") + "."
	}
	a.runAgentTurn(`Act as the swarm coordinator.
1. Break the goal into sub-tasks and track them with update_tasks.
2. Call orchestrate with role-prompt tasks: parallel for independent analyses, pipeline for dependent stages. Use delegate with worktree isolation for edits.
3. Review and integrate worker findings, verify the result, and update task status.
4. Report consolidated results and any unresolved issues.` + agentHint + `

Goal: ` + goal)
	return nil
}

func (a *app) cmdWorkflow(arg string) error {
	dir := workflow.WorkflowsRoot()
	trimmed := strings.TrimSpace(arg)
	fields := strings.Fields(trimmed)
	sub := ""
	rest := ""
	if len(fields) > 0 {
		sub = strings.ToLower(fields[0])
		rest = strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0]))
	}
	switch sub {
	case "", "list":
		runs := workflow.ListRuns(dir)
		if len(runs) == 0 {
			fmt.Fprintln(a.stdout, "No persisted workflows yet. Usage: /workflow run <spec.json> | resume <run_id>")
			return nil
		}
		fmt.Fprintf(a.stdout, "Persisted workflows (%d):\n", len(runs))
		for i, r := range runs {
			if i >= 15 {
				break
			}
			done := 0
			for _, n := range r.Nodes {
				if n.Status == workflow.StatusCompleted {
					done++
				}
			}
			fmt.Fprintf(a.stdout, "  - %s (%s) · %d/%d completed\n", r.RunID, r.Name, done, len(r.Nodes))
		}
		return nil
	case "run":
		if rest == "" {
			return errors.New("usage: /workflow run <spec.json>")
		}
		// A spec is data, not a trusted path: it may only be read from the workspace.
		full, err := tools.ResolveSafePath(a.workspace, rest)
		if err != nil {
			return fmt.Errorf("workflow spec: %w", err)
		}
		if a.perms == nil {
			return errors.New("workflow policy unavailable")
		}
		read, _ := a.perms.Evaluate(permissions.CapRead)
		restriction, mandatory, err := a.perms.EvaluateFile("read_file", []string{full})
		if err != nil {
			return err
		}
		read = permissions.StricterDecision(read, restriction)
		if read == permissions.Deny {
			return errors.New("workflow spec read denied")
		}
		if read == permissions.Ask {
			if !a.localWorkflowTerminal() {
				return errors.New("workflow spec requires local read approval")
			}
			mode := ui.StandardApproval
			if mandatory {
				mode = ui.OnceOnly
			}
			choice, err := a.term.SelectLocalApproval(context.Background(), "read_file", permissions.CapRead, fmt.Sprintf("%q", full), a.lang, mode)
			if err != nil || (choice != 0 && (mandatory || choice != 1)) {
				return errors.New("workflow spec read declined")
			}
			current, required, err := a.perms.EvaluateFile("read_file", []string{full})
			if err != nil || current == permissions.Deny || (required && choice != 0) {
				return errors.New("workflow spec read authorization changed")
			}
			if choice == 1 {
				a.perms.GrantSession(permissions.CapRead, "read_file")
			}
		}
		file, err := tools.OpenReadNoFollow(full)
		if err != nil {
			return err
		}
		defer file.Close()
		raw, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
		if err != nil || len(raw) > 1<<20 {
			return errors.New("workflow spec unreadable or larger than 1 MiB")
		}
		var spec workflow.Spec
		if err := json.Unmarshal(raw, &spec); err != nil {
			return err
		}
		runID := fmt.Sprintf("wf-%d", time.Now().UnixMilli())
		return a.executeWorkflow(dir, runID, workflow.RunState{Spec: spec}, "")
	case "resume":
		if rest == "" {
			return errors.New("usage: /workflow resume <run_id>")
		}
		existing, err := workflow.LoadRun(dir, rest)
		if err != nil {
			return err
		}
		return a.executeWorkflow(dir, rest, existing, "")
	case "approve":
		ap := strings.Fields(rest)
		if len(ap) < 2 {
			return errors.New("usage: /workflow approve <run_id> <node_id>")
		}
		existing, err := workflow.LoadRun(dir, ap[0])
		if err != nil {
			return err
		}
		if err := workflow.CheckApprove(existing, ap[1], a.workspace); err != nil {
			return err
		}
		return a.executeWorkflow(dir, ap[0], existing, ap[1])
	default:
		return errors.New("usage: /workflow [list | run <spec.json> | resume <run_id> | approve <run_id> <node_id>]")
	}
}

func (a *app) executeWorkflow(dir, runID string, st workflow.RunState, approveNode string) error {
	if a.perms == nil {
		return errors.New("workflow policy unavailable")
	}
	decision, plan := a.perms.Evaluate(permissions.CapShell)
	mode := a.perms.EffectiveSandbox()
	if plan || decision == permissions.Deny || mode == sandbox.ModeReadOnly || st.SandboxMode == sandbox.ModeReadOnly {
		return errors.New("workflow execution denied by policy")
	}
	if err := st.CheckWorkspace(a.workspace); err != nil {
		return err
	}
	pending, err := workflow.RunnableShellNodes(st, approveNode)
	if err != nil {
		return err
	}
	for _, node := range pending {
		if d, _, err := a.perms.EvaluateCommand("shell", node.Command); err != nil || d == permissions.Deny {
			return fmt.Errorf("workflow node %q denied by command policy", node.ID)
		}
	}
	force := len(pending) > 0 && a.localWorkflowTerminal() && a.perms.TakeCallPrompt()
	approved := make(map[string]bool)
	for i, node := range pending {
		d, required, err := a.perms.EvaluateCommand("shell", node.Command)
		if err != nil || d == permissions.Deny {
			return errors.New("workflow command policy changed")
		}
		required = required || (force && i == 0)
		if d == permissions.Allow && !required {
			continue
		}
		if !a.localWorkflowTerminal() {
			return errors.New("workflow needs local approval")
		}
		choice, err := a.confirmWorkflowShell(node, required)
		if err != nil {
			return err
		}
		if choice == 1 && !required {
			if now, ask, err := a.perms.EvaluateCommand("shell", node.Command); err != nil || now == permissions.Deny || ask {
				return errors.New("workflow command policy changed")
			}
			a.perms.GrantSession(permissions.CapShell, "shell")
			continue
		}
		if choice != 0 {
			return fmt.Errorf("workflow node %q was not approved; nothing ran", node.ID)
		}
		approved[node.ID] = true
	}
	check := func(node workflow.Node) error {
		d, _, err := a.perms.EvaluateCommand("shell", node.Command)
		if err != nil || d == permissions.Deny || (d == permissions.Ask && !approved[node.ID]) || a.perms.EffectiveSandbox() != mode {
			return errors.New("workflow policy changed; node blocked")
		}
		return nil
	}
	for _, node := range pending {
		if err := check(node); err != nil {
			return err
		}
	}
	st, err = workflow.ExecuteReviewed(dir, runID, st, a.workspace, mode, approveNode, check)
	if err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, workflow.FormatRun(st))
	return nil
}

func (a *app) localWorkflowTerminal() bool {
	return a.term != nil && a.term.TTY() && a.engine != nil && !a.engine.ReadOnlyHistory && a.engine.DelegateDepth == 0 && a.shareClient == nil
}

// confirmWorkflowShell shows the node's complete command and asks for it the way
// the shell tool is asked for: 0 allow once, 1 allow for this session, 2 deny.
func (a *app) confirmWorkflowShell(node workflow.Node, required bool) (int, error) {
	if a.toolDisplay(node.Command) == "[redacted]" {
		return 2, errors.New("cannot approve a redacted workflow command; use an environment variable for secrets")
	}
	command := fmt.Sprintf("%q", node.Command)
	fmt.Fprintf(a.stdout, "Workflow node %q requests shell:\n  %s\n", node.ID, command)
	mode := ui.StandardApproval
	if required {
		mode = ui.OnceOnly
	}
	return a.term.SelectLocalApproval(context.Background(), "shell", permissions.CapShell, command, a.lang, mode)
}

func (a *app) mcpDoctor() {
	statuses := a.mcp.ServerStatuses()
	fmt.Fprintf(a.stdout, "MCP doctor (%d)\n", len(statuses))
	for _, s := range statuses {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		result := a.mcp.Diagnose(ctx, s.Name)
		cancel()
		fmt.Fprintf(a.stdout, "  %s: transport=%s connected=%t disabled=%t tools=%d", s.Name, result.Transport, result.Connected, result.Disabled, result.ToolCount)
		switch {
		case result.Disabled:
			fmt.Fprint(a.stdout, " — check disabled setting and project trust")
		case !result.Connected && result.Transport == "stdio":
			fmt.Fprint(a.stdout, " — check command, PATH, args, environment and stderr")
		case !result.Connected:
			fmt.Fprint(a.stdout, " — check endpoint, TLS, authorization and HTTP/SSE response")
		case result.ToolCount == 0:
			fmt.Fprint(a.stdout, " — check tools/list and access permissions")
		}
		fmt.Fprintln(a.stdout)
	}
}
