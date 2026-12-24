package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"

	"github.com/king-ly01/lyon-business/internal/osport"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/hooks"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/sharing"
	"github.com/king-ly01/lyon-business/internal/skills"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
	"github.com/king-ly01/lyon-business/internal/ui"
)

type argumentMode uint8

const (
	noArg argumentMode = iota
	optionalArg
	requiredArg
)

type action func(*app, string) error

func simple(run func(*app)) action {
	return func(a *app, _ string) error {
		run(a)
		return nil
	}
}

func option(run func(*app, string)) action {
	return func(a *app, arg string) error {
		run(a, arg)
		return nil
	}
}

type commandSpec struct {
	name        string
	args        argumentMode
	description string
	aliases     []string
	run         action // nil for commands with custom control flow
}

var commands []commandSpec
var commandActions = make(map[string]action)

// Compatibility spellings not advertised as completion aliases.
var commandAliases = map[string]string{"/worktree": "/worktrees", "/list": "/sessions", "/add_dir": "/add-dir"}

func init() {
	commands = []commandSpec{
		{"/help", noArg, "cmd_help", []string{"/?"}, simple((*app).cmdHelp)},
		{"/exit", noArg, "cmd_exit", []string{"/quit", "/q"}, nil},
		{"/clear", noArg, "cmd_clear", nil, simple((*app).cmdClear)},
		{"/connect", noArg, "cmd_connect", nil, simple((*app).cmdConnect)},
		{"/list", optionalArg, "cmd_sessions", nil, nil},
		{"/new", noArg, "cmd_new", nil, simple((*app).cmdNew)},
		{"/models", optionalArg, "cmd_models", []string{"/model"}, option((*app).cmdModels)},
		{"/effort", optionalArg, "cmd_effort", nil, option((*app).cmdEffort)},
		{"/thinking", optionalArg, "cmd_thinking", []string{"/think"}, option((*app).cmdThinking)},
		{"/verbose", noArg, "cmd_verbose", nil, nil},
		{"/permissions", optionalArg, "cmd_permissions", []string{"/perm"}, nil},
		{"/trust", optionalArg, "cmd_trust", nil, option((*app).cmdTrust)},
		{"/language", optionalArg, "cmd_language", []string{"/lang"}, option((*app).cmdLanguage)},
		{"/mode", optionalArg, "cmd_mode", nil, option((*app).cmdMode)},
		{"/sessions", optionalArg, "cmd_sessions", nil, nil},
		{"/resume", optionalArg, "cmd_resume", nil, option((*app).cmdResume)},
		{"/theme", optionalArg, "edge | sigil", nil, nil},
		{"/copy", optionalArg, "cmd_copy [last|code|thinking|all]", nil, nil},
		{"/copy-mode", optionalArg, "cmd_copy_mode [on|off|status]", nil, nil},
		{"/density", optionalArg, "rich | compact | plain", nil, nil},
		{"/compact", noArg, "cmd_compact", nil, nil},
		{"/diff", noArg, "cmd_diff", nil, simple((*app).cmdDiff)},
		{"/cd", optionalArg, "cmd_cd", nil, option((*app).cmdCD)},
		{"/tasks", optionalArg, "cmd_tasks", nil, option((*app).cmdTasks)},
		{"/skills", optionalArg, "skills_title", nil, option((*app).cmdSkills)},
		{"/voice", optionalArg, "实时流式多国语言语音（Alt+V）：/voice [live|model|lang|speak|reflex|subtitles|daemon|音频路径]", nil, option((*app).cmdVoice)},
		{"/desktop", optionalArg, "Lyonfall 原生桌面反射与屏幕感知：/desktop [windows|observe|reflex <指令>|note <内容>]", nil, option((*app).cmdDesktop)},
		{"/hooks", optionalArg, "cmd_hooks", nil, (*app).cmdHooks},
		{"/agents", optionalArg, "cmd_agents", nil, (*app).cmdAgents},
		{"/mcps", optionalArg, "cmd_mcps", []string{"/mcp"}, (*app).cmdMCPs},
		{"/swarm", optionalArg, "cmd_swarm", nil, (*app).cmdSwarm},
		{"/plugins", optionalArg, "cmd_plugins", nil, (*app).cmdPlugins},
		{"/workflow", optionalArg, "Run or resume persistent DAG workflows (list | run <json> | resume <id>)", nil, (*app).cmdWorkflow},
		{"/memory", optionalArg, "cmd_memory", nil, nil},
		{"/remember", requiredArg, "cmd_remember", nil, nil},
		{"/forget", requiredArg, "cmd_forget", nil, nil},
		{"/undo", noArg, "cmd_undo", nil, nil},
		{"/redo", noArg, "cmd_redo", nil, nil},
		{"/fork", optionalArg, "cmd_fork", nil, (*app).cmdFork},
		{"/pin", requiredArg, "cmd_pin", nil, nil},
		{"/unpin", requiredArg, "cmd_unpin", nil, nil},
		{"/export", optionalArg, "cmd_export", nil, (*app).cmdExport},
		{"/worktrees", optionalArg, "cmd_worktrees", nil, (*app).cmdWorktrees},
		{"/update", optionalArg, "cmd_update", nil, (*app).cmdUpdate},
		{"/btw", requiredArg, "cmd_btw", nil, (*app).cmdBTW},
		{"/rename", requiredArg, "cmd_rename", nil, (*app).cmdRename},
		{"/handoff", optionalArg, "cmd_handoff", nil, (*app).cmdHandoff},
		{"/timeline", noArg, "cmd_timeline", nil, nil},
		{"/context", noArg, "cmd_context", nil, nil},
		{"/usage", noArg, "cmd_usage", nil, nil},
		{"/add-dir", optionalArg, "cmd_add_dir", nil, (*app).cmdAddDir},
		{"/boost", optionalArg, "cmd_boost", nil, (*app).cmdBoost},
		{"/review", optionalArg, "cmd_review", nil, (*app).cmdReview},
		{"/sandbox", optionalArg, "Sandbox status or trial <command> in a disposable Windows copy", nil, nil},
		{"/doctor", noArg, "Check workspace, sandbox, permissions, audit storage, model config and desktop environment", nil, nil},
		{"/status", noArg, "cmd_status", nil, simple((*app).cmdStatus)},
	}
	for _, cmd := range commands {
		commandActions[cmd.name] = cmd.run
		for _, alias := range cmd.aliases {
			commandAliases[alias] = cmd.name
		}
	}
}

func (a *app) slashCommands() []ui.SlashCommand {
	out := make([]ui.SlashCommand, 0, len(commands))
	for _, cmd := range commands {
		desc := cmd.description
		if strings.HasPrefix(desc, "cmd_") || desc == "skills_title" {
			key, _, _ := strings.Cut(desc, " ")
			desc = i18n.T(a.lang, key) + desc[len(key):]
		}
		out = append(out, ui.SlashCommand{
			Name: cmd.name, Aliases: slices.Clone(cmd.aliases),
			Description: desc, TakesArg: cmd.args != noArg, RequiresArg: cmd.args == requiredArg,
		})
	}
	return append(out, ui.SlashCommand{Name: "/permissions mode autosafe", Aliases: []string{"autosafe"}, Description: i18n.T(a.lang, "cmd_autosafe")})
}

func normalizeCommandName(token string) string {
	cmd := strings.ToLower(strings.TrimSpace(token))
	if canonical, ok := commandAliases[cmd]; ok {
		return canonical
	}
	return cmd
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
	case "/verbose":
		verbose := !a.verboseTools.Load()
		a.verboseTools.Store(verbose)
		if verbose {
			a.printMessage("tools_expanded")
		} else {
			a.printMessage("tools_collapsed")
		}
	case "/permissions":
		if arg == "" {
			a.cmdPermissions()
		} else if fields[1] == "mode" {
			a.cmdPermissionMode(fields[2:])
		} else if fields[1] == "trial" {
			err = a.sandboxTrial(strings.TrimSpace(strings.TrimPrefix(arg, "trial")))
		} else if fields[1] == "check" {
			remaining := strings.TrimSpace(strings.TrimPrefix(arg, "check"))
			tool, command, _ := strings.Cut(remaining, " ")
			if (tool != "shell" && tool != "background_run") || strings.TrimSpace(command) == "" {
				fmt.Fprintln(a.stdout, "Usage: /permissions check shell|background_run <command>")
				break
			}
			d, mandatory, checkErr := a.perms.EvaluateCommand(tool, command)
			if checkErr != nil {
				err = checkErr
				break
			}
			fmt.Fprintf(a.stdout, "%s: decision=%s mandatory=%t sandbox=%s %s (not executed)\n", tool, d, mandatory, a.perms.EffectiveSandbox(), shellNetworkStatus())
		} else {
			a.cmdGlobalApproval(arg)
		}
	case "/sessions":
		if arg != "" {
			a.cmdResume(arg)
		} else {
			a.cmdSessions()
		}
	case "/copy", "/copy-mode":
		a.cmdCopy(cmd, arg)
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
	case "/memory", "/remember", "/forget":
		err = a.cmdMemory(cmd, arg)
	case "/undo", "/redo":
		err = a.cmdHistory(cmd == "/redo")
	case "/pin", "/unpin":
		err = a.cmdPin(arg, cmd == "/unpin")
	case "/sandbox":
		if arg == "" {
			fmt.Fprintln(a.stdout, "Sandbox:", a.sandboxStatus())
		} else if command, ok := strings.CutPrefix(arg, "trial "); ok {
			err = a.sandboxTrial(strings.TrimSpace(command))
		} else {
			err = errors.New("usage: /sandbox [trial <command>]")
		}
	case "/timeline":
		err = a.cmdTimeline()
	case "/context":
		err = a.cmdContext()
	case "/usage":
		err = a.cmdUsage()
	case "/doctor":
		err = a.cmdDoctor()
	case "/exit":
		a.printMessage("goodbye")
		return true
	default:
		if run := commandActions[cmd]; run != nil {
			err = run(a, arg)
			break
		}
		if skillName, ok := strings.CutPrefix(cmd, "/"); ok && skillName != "" {
			for _, sk := range skills.Catalog(a.workspace) {
				if strings.EqualFold(sk.Name, skillName) {
					if strings.TrimSpace(arg) == "" && a.term != nil && a.term.TTY() {
						a.nextDraft = "/" + sk.Name + " "
						return false
					}
					body, fmtErr := sk.Format()
					if fmtErr != nil {
						err = fmtErr
						break
					}
					userTask := strings.TrimSpace(arg)
					if userTask == "" {
						userTask = "请按技能要求执行当前任务。"
					}
					prompt := fmt.Sprintf("[Skill: %s]\n%s\n\n---\nUser request:\n%s", sk.Name, body, userTask)
					a.runAgentTurn(prompt)
					return false
				}
			}
		}
		ui.PrintError(a.stdout, "Unknown command: "+fields[0]+". Use /help for available commands.")
	}
	if err != nil {
		fmt.Fprintf(ui.ErrorWriter(a.stdout), "%s: %v\n", cmd, err)
	}
	return false
}

func (a *app) printMessage(key string, args ...any) {
	fmt.Fprintln(a.stdout, i18n.T(a.lang, key, args...))
}

func (a *app) cmdHelp() {
	a.printMessage("help_title")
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
		mode = a.opts.displayMode(a.perms)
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
	return model.ParseFlexibleEffort(raw)
}

func effortDisplay(raw string) string {
	norm, ok := normalizeEffort(raw)
	if !ok || norm == "" {
		return "none"
	}
	return norm
}

func (a *app) currentEffortSpec() model.EffortSpec {
	curModel := ""
	if a.engine != nil {
		curModel = a.effectiveModel()
	}
	if curModel == "" {
		curModel = a.profile.Model
	}
	proto := effectiveAPI(a.profile, curModel)
	return model.DetectEffortSpec(proto, curModel, a.profile.BaseURL)
}

func effortDescription(lang string, spec model.EffortSpec, level string) string {
	zh := strings.HasPrefix(strings.ToLower(lang), "zh")
	if spec.Mode == model.EffortBinary {
		if level == "none" {
			if zh {
				return "关闭深度思考（最快）"
			}
			return "disable thinking (fastest)"
		}
		if zh {
			return "开启深度思考"
		}
		return "enable thinking"
	}
	switch level {
	case "none":
		if zh {
			return "关闭深度思考 / 模型默认（最快）"
		}
		return "use model default (fastest)"
	case "minimal":
		if zh {
			return "极低思考强度（最低延迟，极少推理 Token）"
		}
		return "minimal reasoning (lowest latency)"
	case "low":
		if zh {
			return "低强度思考（轻量推理，省 Token）"
		}
		return "light reasoning"
	case "medium":
		if zh {
			return "中等强度思考（平衡速度与质量）"
		}
		return "balanced reasoning"
	case "high":
		if zh {
			return "高强度思考（复杂编程与排查推荐）"
		}
		return "deep reasoning (recommended)"
	case "xhigh":
		if zh {
			return "超高强度思考（深度架构与复杂难题）"
		}
		return "extra-high reasoning (hardest tasks)"
	case "max":
		if zh {
			return "最大思考预算（深度推理上限）"
		}
		return "maximum thinking budget"
	default:
		return ""
	}
}

func (a *app) promptEffortIfSupported() {
	if !a.term.TTY() || a.signals.isTerminated() {
		return
	}
	if !a.currentEffortSpec().IsConfigurable() {
		return
	}
	a.cmdEffort("")
}

func (a *app) pickItem(title string, items []ui.SelectItem, filter bool) (ui.SelectItem, bool) {
	_, item, canceled, err := a.term.SelectOne(title, items, filter)
	if err != nil {
		ui.PrintError(a.stdout, err.Error())
	}
	return item, !canceled && err == nil
}

func (a *app) cmdEffort(arg string) {
	spec := a.currentEffortSpec()
	var raw string
	if a.engine != nil {
		raw = a.engine.CurrentReasoningEffort()
	}
	if !spec.IsConfigurable() {
		if spec.Mode == model.EffortFixedOn {
			fmt.Fprintln(a.stdout, "当前模型固定开启深度思考，不支持档位调节。")
		} else {
			fmt.Fprintln(a.stdout, "当前模型不支持思考强度调节。")
		}
		return
	}
	current := spec.Clamp(effortDisplay(raw))
	if arg = strings.TrimSpace(arg); arg != "" {
		if norm, ok := spec.ParseInput(arg); ok {
			a.applyEffort(norm)
		} else {
			fmt.Fprintf(a.stdout, "Usage: /effort [%s] (current: %s)\n", spec.AllowedLabels(), spec.DisplayLabel(current))
		}
		return
	}
	items := make([]ui.SelectItem, 0, len(spec.Levels))
	for _, lv := range spec.Levels {
		items = append(items, ui.SelectItem{
			Label:       spec.DisplayLabel(lv),
			Description: effortDescription(a.lang, spec, lv),
			Value:       lv,
			Selected:    current == lv,
		})
	}
	item, picked := a.pickItem(i18n.T(a.lang, "effort_title"), items, false)
	if !picked {
		return
	}
	a.applyEffort(item.Value)
}

func (a *app) applyEffort(effort string) {
	spec := a.currentEffortSpec()
	norm, ok := normalizeEffort(effort)
	if !ok {
		return
	}
	if spec.IsConfigurable() && spec.Source != "fallback" {
		norm = spec.Clamp(norm)
	}
	if a.isAttachedClient() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := a.shareClient.SetEffort(ctx, norm)
		cancel()
		if err != nil {
			fmt.Fprintf(ui.ErrorWriter(a.stdout), "Failed to update host effort: %v\n", err)
			return
		}
	}
	if a.engine != nil {
		a.engine.SetReasoningEffort(norm)
	}
	curModel := ""
	if a.engine != nil {
		curModel = a.effectiveModel()
	}
	if curModel == "" {
		curModel = a.profile.Model
	}
	if a.profile.Name != "" {
		a.profile.Effort = norm
		if curModel != "" {
			if a.profile.ModelEfforts == nil {
				a.profile.ModelEfforts = map[string]string{}
			}
			a.profile.ModelEfforts[curModel] = norm
		}
		_ = config.SaveModelEffort(a.profile.Name, curModel, norm)
	}
	a.printMessage("effort_switched", spec.DisplayLabel(norm))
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
		a.printMessage("thinking_switched_on")
	} else {
		a.printMessage("thinking_switched_off")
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
	item, picked := a.pickItem("Language", items, true)
	if !picked {
		return
	}
	a.setLanguage(item.Value)
}

func (a *app) setLanguage(code string) {
	code = i18n.NormalizeLang(code)
	// The confirmation speaks the language the user was reading, not the one just
	// chosen: the rest of the interface follows on the next start, so a notice in
	// the new language could be unreadable here.
	prevLang := a.lang
	a.lang = code
	a.engine.Lang = code
	if c := a.engine.CurrentClient(); c != nil {
		c.Lang = code
	}
	if err := config.SaveLanguage(code); err != nil {
		fmt.Fprintf(a.stderr, "warning: save language: %v\n", err)
	}
	lookup := i18n.Lookup(code)
	fmt.Fprintln(a.stdout, i18n.T(prevLang, "lang_switched", code, lookup.NativeName))
}

func (a *app) cmdMode(arg string) {
	if strings.TrimSpace(arg) != "" {
		mode := permissions.Mode(strings.ToLower(strings.TrimSpace(arg)))
		if mode != permissions.ModeAuto && mode != permissions.ModePlan && mode != permissions.ModeAcceptEdits {
			ui.PrintError(a.stdout, "Unknown mode: "+arg+" (use auto, plan or accept-edits)")
			return
		}
		a.setMode(mode)
		return
	}
	current := permissions.Mode(a.opts.displayMode(a.perms))
	items := []ui.SelectItem{
		{Label: string(permissions.ModeAuto), Description: i18n.T(a.lang, "mode_auto_desc"), Value: string(permissions.ModeAuto), Selected: current == permissions.ModeAuto},
		{Label: string(permissions.ModePlan), Description: i18n.T(a.lang, "mode_plan_desc"), Value: string(permissions.ModePlan), Selected: current == permissions.ModePlan},
		{Label: "accept-edits", Description: "write: ask → allow", Value: "accept-edits", Selected: current == permissions.ModeAcceptEdits},
	}
	item, picked := a.pickItem(i18n.T(a.lang, "mode_title"), items, false)
	if !picked {
		return
	}
	a.setMode(permissions.Mode(item.Value))
}

func (a *app) setMode(mode permissions.Mode) {
	a.perms.SetSessionMode(mode)
	a.printMessage("mode_switched", a.opts.displayMode(a.perms))
}

func (a *app) globalApprovalState() string {
	if a.perms.GlobalAutoApprove() {
		return "ON"
	}
	return "OFF"
}

func (a *app) globalApprovalLabel() string {
	return i18n.T(a.lang, "perm_auto", strings.ToLower(a.globalApprovalState()))
}

func (a *app) chooseGlobalApproval() {
	current := a.globalApprovalState()
	items := []ui.SelectItem{
		{Label: "OFF", Value: "OFF", Selected: current == "OFF", Description: i18n.T(a.lang, "perm_auto_off")},
		{Label: "ON", Value: "ON", Selected: current == "ON", Description: i18n.T(a.lang, "perm_auto_on")},
	}
	_, item, canceled, err := a.term.SelectOne(i18n.T(a.lang, "perm_auto", current), items, false)
	if err != nil {
		ui.PrintError(a.stdout, err.Error())
	} else if !canceled && item.Value != current {
		a.setGlobalApproval(item.Value == "ON")
	}
}

func (a *app) cmdGlobalApproval(arg string) {
	switch action := strings.Join(strings.Fields(strings.ToLower(arg)), " "); action {
	case "once", "once cancel":
		if a.term == nil || !a.term.TTY() || a.engine == nil || a.engine.ReadOnlyHistory || a.engine.DelegateDepth != 0 || a.shareClient != nil {
			fmt.Fprintln(a.stdout, "Requires the interactive host terminal.")
			return
		}
		if action == "once cancel" {
			a.perms.TakeCallPrompt()
			a.printMessage("cancel_next_shell")
			return
		}
		a.perms.PromptNextCall()
		a.printMessage("prompt_next_shell")
	case "global on", "global off":
		a.setGlobalApproval(action == "global on")
	case "global status":
		fmt.Fprintln(a.stdout, a.globalApprovalLabel())
	default:
		fmt.Fprintln(a.stdout, "Usage: /permissions global on|off|status | /permissions once [cancel]")
	}
}

func (a *app) setGlobalApproval(enabled bool) {
	if err := a.perms.SetGlobalAutoApprove(enabled); err != nil {
		ui.PrintError(a.stdout, err.Error())
		return
	}
	fmt.Fprintln(a.stdout, a.globalApprovalLabel())
}

const permissionModeHint = "/permissions mode [plan|read-only|auto|autosafe|full-access|reset]"

func (a *app) cmdPermissionMode(args []string) {
	if len(args) > 1 {
		fmt.Fprintln(a.stdout, permissionModeHint)
		return
	}
	if len(args) == 1 {
		p := permissions.Preset(args[0])
		confirmed := false
		if p == permissions.PresetFullAccess {
			if a.term == nil || !a.term.FullScreen() || a.engine == nil || a.engine.ReadOnlyHistory || a.engine.DelegateDepth != 0 || a.shareClient != nil {
				fmt.Fprintln(a.stdout, "full-access requires the interactive host terminal.")
				return
			}
			fmt.Fprintln(a.stdout, "Session full-access may disable the sandbox and allow all tools.")
			answer, canceled, err := a.term.ReadLine("Type confirm: ", "", false)
			confirmed = err == nil && !canceled && answer == "confirm"
		}
		if err := a.perms.SetPreset(p, confirmed); err != nil {
			fmt.Fprintln(a.stdout, err, permissionModeHint)
			return
		}
	}
	p := a.perms.Preset()
	if p == "" {
		p = "default"
	}
	fmt.Fprintf(a.stdout, "Session preset=%s mode=%s sandbox=%s %s\n", p, a.opts.displayMode(a.perms), a.perms.EffectiveSandbox(), shellNetworkStatus())
	summary := a.perms.EffectiveSummary()
	for _, cap := range permissions.AllCapabilities {
		fmt.Fprintf(a.stdout, "%s=%s ", cap, summary[cap])
	}
	fmt.Fprintln(a.stdout, "\n"+permissionModeHint)
}

func (a *app) cmdPermissions() {
	displayed := a.globalApprovalState()
	scopeItems := []ui.SelectItem{
		{Label: "Project", Value: string(permissions.ScopeProject), Selected: true},
		{Label: "Global", Value: string(permissions.ScopeGlobal)},
		{Label: "Session", Value: string(permissions.ScopeSession), Description: permissionModeHint},
		{Label: i18n.T(a.lang, "perm_auto", strings.ToLower(displayed)), Description: i18n.T(a.lang, "perm_auto_desc"), Value: "auto-approve"},
	}
	scopeItem, picked := a.pickItem(i18n.T(a.lang, "perm_scope_title"), scopeItems, false)
	if !picked {
		return
	}
	if scopeItem.Value == "auto-approve" {
		a.setGlobalApproval(displayed == "OFF")
		return
	}
	scope := permissions.Scope(scopeItem.Value)

	capItems := []ui.SelectItem{{
		Label: i18n.T(a.lang, "perm_auto_first", a.globalApprovalState()), Value: "auto-approve",
		Description: i18n.T(a.lang, "perm_auto_choose"),
	}}
	for i, cap := range permissions.AllCapabilities {
		capItems = append(capItems, ui.SelectItem{
			Selected:    i == 0,
			Label:       string(cap),
			Description: string(a.perms.RuleBeforeAutoApprove(cap)),
			Value:       string(cap),
		})
	}
	capItems = append(capItems, ui.SelectItem{Label: "sandbox", Value: "sandbox", Description: string(a.perms.ConfiguredSandbox())})
	capItem, picked := a.pickItem(i18n.T(a.lang, "perm_cap_title", string(scope)), capItems, false)
	if !picked {
		return
	}
	if capItem.Value == "auto-approve" {
		a.chooseGlobalApproval()
		return
	}
	if capItem.Value == "sandbox" {
		var items []ui.SelectItem
		for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeReadOnly, sandbox.ModeOff} {
			items = append(items, ui.SelectItem{Label: string(mode), Value: string(mode), Selected: mode == a.perms.ConfiguredSandbox()})
		}
		item, ok := a.pickItem("Sandbox", items, false)
		if !ok {
			return
		}
		if err := a.perms.SetSandbox(scope, sandbox.Mode(item.Value)); err != nil {
			ui.PrintError(a.stdout, err.Error())
			return
		}
		a.permissionSaved(scope, "sandbox", item.Value)
		return
	}
	cap := permissions.Capability(capItem.Value)

	currentDecision := a.perms.RuleBeforeAutoApprove(cap)
	decisionItems := []ui.SelectItem{
		{Label: i18n.T(a.lang, "perm_allow"), Value: string(permissions.Allow), Selected: currentDecision == permissions.Allow},
		{Label: i18n.T(a.lang, "perm_ask"), Value: string(permissions.Ask), Selected: currentDecision == permissions.Ask},
		{Label: i18n.T(a.lang, "perm_deny"), Value: string(permissions.Deny), Selected: currentDecision == permissions.Deny},
	}
	decisionItem, picked := a.pickItem(i18n.T(a.lang, "perm_decision_title", string(cap), string(scope)), decisionItems, false)
	if !picked {
		return
	}
	decision := permissions.Decision(decisionItem.Value)
	if err := a.perms.SetRule(scope, cap, decision); err != nil {
		fmt.Fprintf(ui.ErrorWriter(a.stdout), "Failed to save permission: %v\n", err)
		return
	}
	a.permissionSaved(scope, string(cap), string(decision))
	if effective, _ := a.perms.Evaluate(cap); effective != decision {
		fmt.Fprintf(a.stdout, "Effective: %s = %s\n", cap, effective)
	}
}

func (a *app) permissionSaved(scope permissions.Scope, key, value string) {
	a.printMessage("perm_saved", string(scope), key, value)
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
		a.printMessage("trust_status_trusted", a.workspace)
	} else {
		a.printMessage("trust_status_untrusted", a.workspace)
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
		ui.PrintError(a.stdout, err.Error())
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
		ui.PrintError(a.stdout, strings.TrimSpace(err.Error()))
		return
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, key, a.workspace))
	a.syncWorkspaceTrust(allow)
}

func (a *app) readField(label, initial string, secret bool) (string, bool) {
	value, canceled, err := a.term.ReadLine(label+": ", initial, secret)
	if err != nil {
		ui.PrintError(a.stdout, err.Error())
	}
	return value, !canceled && err == nil
}

func (a *app) cmdConnect() {
	presets := config.BuiltinProviders()
	providerItems := make([]ui.SelectItem, 0, len(presets))
	for _, p := range presets {
		shown := p.DefaultURL
		if shown == "" {
			if p.RegionRequired {
				shown = model.BedrockRuntimeRoot("<region>")
			} else {
				shown = "https://<resource>.openai.azure.com/openai"
			}
		}
		providerItems = append(providerItems, ui.SelectItem{
			Label:       p.DisplayName,
			Description: p.ID + " · " + shown,
			Value:       p.ID,
			Selected:    strings.EqualFold(p.ID, a.profile.Provider),
		})
	}
	providerItem, picked := a.pickItem(i18n.T(a.lang, "connect_title"), providerItems, true)
	if !picked {
		return
	}
	preset := presets[0]
	for _, p := range presets {
		if p.ID == providerItem.Value {
			preset = p
			break
		}
	}

	name, ok := a.readField(i18n.T(a.lang, "connect_profile_name"), preset.ID, false)
	if !ok {
		return
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = preset.ID
	}
	sameProvider := strings.EqualFold(a.profile.Provider, preset.ID)

	// A regional preset takes the region first: the runtime root follows
	// it, so the base URL prompt offers the derived endpoint and the saved
	// profile keeps the region it was built from. No region, no profile.
	region := ""
	if preset.RegionRequired {
		defaultRegion := config.AmbientRegion()
		if sameProvider && strings.TrimSpace(a.profile.Region) != "" {
			defaultRegion = a.profile.Region
		}
		region, ok = a.readField(i18n.T(a.lang, "connect_region"), defaultRegion, false)
		if !ok {
			return
		}
		region = strings.ToLower(strings.TrimSpace(region))
		if region == "" {
			fmt.Fprintln(a.stderr, config.ErrRegionRequired)
			return
		}
		if err := (model.Options{AWSRegion: region}).Validate(); err != nil {
			ui.PrintError(a.stderr, err.Error())
			return
		}
	}

	defaultBaseURL := preset.DefaultURL
	if preset.RegionRequired {
		defaultBaseURL = model.BedrockRuntimeRoot(region)
	} else if sameProvider && strings.TrimSpace(a.profile.BaseURL) != "" {
		defaultBaseURL = a.profile.BaseURL
	}
	baseURL, ok := a.readField(i18n.T(a.lang, "connect_base_url"), defaultBaseURL, false)
	if !ok {
		return
	}
	baseURL = model.NormalizeBaseURL(baseURL)
	if baseURL == "" {
		baseURL = model.NormalizeBaseURL(defaultBaseURL)
	}
	if baseURL == "" {
		fmt.Fprintln(a.stderr, config.ErrResourceURLRequired)
		return
	}
	// A preset ID alone never authorizes replacing a saved profile: the
	// name is kept only for a saved entry on the same endpoint, so the
	// legacy Ollama /v1 profile survives connecting the native protocol.
	if name == preset.ID {
		if saved, ok := a.findProfile(name); ok && config.CanonicalModelEndpoint(saved.BaseURL) != config.CanonicalModelEndpoint(baseURL) {
			name = freshProfileName(name, func(n string) bool { _, taken := a.findProfile(n); return taken })
		}
	}

	defaultAPI := "auto"
	if preset.DefaultAPI != "chat" {
		defaultAPI = preset.DefaultAPI
	}
	if sameProvider && !a.profile.AutoAPI && a.profile.API != "" {
		defaultAPI = a.profile.API
	}
	apiType, ok := a.readField(i18n.T(a.lang, "connect_api_type"), defaultAPI, false)
	if !ok {
		return
	}
	apiType = strings.ToLower(strings.TrimSpace(apiType))
	if apiType == "" {
		apiType = defaultAPI
	}
	if !model.ValidSelector(apiType) {
		fmt.Fprintln(a.stderr, model.ErrUnknownAPI)
		return
	}
	api, err := model.ResolveAPI(apiType, baseURL, "")
	if err != nil {
		ui.PrintError(a.stderr, err.Error())
		return
	}
	if err := model.CheckEndpoint(api, baseURL); err != nil {
		ui.PrintError(a.stderr, err.Error())
		return
	}

	defaultModel := preset.DefaultModel
	if sameProvider && strings.TrimSpace(a.profile.Model) != "" {
		defaultModel = a.profile.Model
	}
	modelName, ok := a.readField(i18n.T(a.lang, "connect_model"), defaultModel, false)
	if !ok {
		return
	}
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		modelName = defaultModel
	}
	if modelName == "" && (preset.ModelRequired || api.Native()) {
		fmt.Fprintln(a.stderr, config.ErrModelRequired)
		return
	}

	// Bedrock's key is its optional API key: a blank answer signs with the
	// AWS pair from the environment, so the prompt names no secret to paste.
	keyPrompt := i18n.T(a.lang, "connect_api_key")
	if preset.RegionRequired {
		keyPrompt = i18n.T(a.lang, "connect_aws_env")
	}
	apiKey, ok := a.readField(keyPrompt, "", true)
	if !ok {
		return
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey != "" {
		if err := config.SaveAPIKey(name, apiKey); err != nil {
			fmt.Fprintf(a.stderr, "warning: save API key: %v\n", err)
			return
		}
	}

	if apiType == "auto" {
		apiType = ""
	}
	p := config.Profile{
		Name:     name,
		Provider: preset.ID,
		BaseURL:  baseURL,
		Model:    modelName,
		API:      apiType,
	}
	// The region is saved only where the wire reads it; a picker choice
	// the user then switched to another protocol keeps a clean profile.
	if api == model.APIBedrock {
		p.Region = region
	}
	resolvedKey := apiKey
	if resolvedKey == "" {
		// The preset's environment binding is adopted only at its own
		// origin, or for Azure on a validated Azure host; the Gemini
		// preset accepts either of its two variable names.
		if env := presetKeyEnv(preset, baseURL); env != "" {
			p.APIKeyEnv = env
			if os.Getenv(env) == "" && preset.AltKeyEnv != "" && os.Getenv(preset.AltKeyEnv) != "" {
				p.APIKeyEnv = preset.AltKeyEnv
			}
		}
		if saved, err := config.LoadProfiles(); err == nil {
			for _, prev := range saved.Profiles {
				if prev.Name == name && config.SameOrigin(prev.BaseURL, baseURL) {
					p.APIKeyEnv = prev.APIKeyEnv
					break
				}
			}
		}
		var ok bool
		resolvedKey, ok = p.ModelCredential()
		if !ok || (resolvedKey == "" && !preset.KeyOptional) {
			ui.PrintError(a.stderr, errModelCredential.Error())
			return
		}
	}
	if err := config.UpdateProfiles(func(pf *config.ProfilesFile) error {
		pf.UpsertProfile(p)
		return nil
	}); err != nil {
		fmt.Fprintf(a.stderr, "warning: save profiles: %v\n", err)
		return
	}

	// The saved selection goes through the same resolver as startup, with
	// the --api flag over it, and the transient flags tune the client only.
	resolved, err := config.ResolveProfileFrom(p, "", "", a.opts.API)
	if err != nil {
		ui.PrintError(a.stderr, err.Error())
		return
	}
	client, err := a.mainClient(resolved, resolvedKey)
	if err != nil {
		ui.PrintError(a.stderr, err.Error())
		return
	}
	a.profile = resolved
	a.client = client
	a.engine.SetClient(a.client)
	a.engine.SetModel(resolved.Model)
	a.printMessage("connect_saved", p.Name, p.BaseURL, p.Model)
	a.promptEffortIfSupported()
}

// presetKeyEnv is the environment binding a preset offers for a base URL:
// nothing for a keyless or key-optional provider, its own variable at its
// own origin, and for a preset without an origin only on a host the
// protocol itself recognizes.
func presetKeyEnv(preset config.ProviderPreset, baseURL string) string {
	if preset.DefaultKeyEnv == "" {
		return ""
	}
	if preset.URLRequired {
		if api, err := model.ResolveAPI("auto", baseURL, ""); err == nil && (api == model.APIAzure || api == model.APIAzureResponses) {
			return preset.DefaultKeyEnv
		}
		return ""
	}
	if config.SameOrigin(baseURL, preset.DefaultURL) {
		return preset.DefaultKeyEnv
	}
	return ""
}

// freshProfileName is the first free name built from base: base itself,
// then base-2, base-3 and so on.
func freshProfileName(base string, taken func(string) bool) string {
	for n := 2; ; n++ {
		name := fmt.Sprintf("%s-%d", base, n)
		if !taken(name) {
			return name
		}
	}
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
		endpoint := p.ModelScope()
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

var errModelCredential = errors.New("API key unavailable for this profile and endpoint")

// profileSelector is the API selector a profile hands to its client: blank
// for an automatic selection, so every model change reads the endpoint
// again; otherwise the pinned label, or the ambient LYON_BUSINESS_API for a
// profile read straight from profiles.json that saves none.
func profileSelector(p config.Profile) string {
	if p.AutoAPI {
		return ""
	}
	if sel := strings.ToLower(strings.TrimSpace(p.API)); sel != "" {
		return sel
	}
	return strings.ToLower(strings.TrimSpace(osport.Getenv("API")))
}

// effectiveAPI is the protocol one request would use right now: the pinned
// label, or auto read against the endpoint and the live model.
func effectiveAPI(p config.Profile, modelID string) string {
	sel := profileSelector(p)
	api, err := model.ResolveAPI(sel, p.BaseURL, modelID)
	if err != nil {
		return sel
	}
	return string(api)
}

// tuning merges the transient --api-version and --aws-region flags over the
// saved tuning of the main selection. An explicit version on a non-Azure
// protocol, or a region outside Bedrock, is refused rather than silently
// dropped; the model package judges the rest when the client is configured.
func (o cliOptions) tuning(p config.Profile) (model.Options, error) {
	opts := p.Options()
	if v := strings.ToLower(strings.TrimSpace(o.AWSRegion)); v != "" {
		if api := effectiveAPI(p, p.Model); api != string(model.APIBedrock) {
			return opts, fmt.Errorf("%w: --aws-region requires bedrock, not %s", model.ErrInvalidOptions, api)
		}
		opts.AWSRegion = v
	}
	if v := strings.TrimSpace(o.APIVersion); v != "" {
		switch api := effectiveAPI(p, p.Model); api {
		case string(model.APIAzure), string(model.APIAzureResponses):
		default:
			return opts, fmt.Errorf("%w: --api-version requires azure or azure-responses, not %s", model.ErrInvalidOptions, api)
		}
		opts.APIVersion = v
	}
	if err := opts.Validate(); err != nil {
		return opts, err
	}
	return opts, nil
}

// buildModelClient builds a client on the profile's endpoint with the given
// tuning installed. A saved tuning the pinned protocol cannot honor is an
// error here, before any request is made.
func buildModelClient(p config.Profile, key, lang string, tuning model.Options) (*model.Client, error) {
	if strings.TrimSpace(p.BaseURL) != "" {
		// The endpoint is judged under the rules of the wire it will carry
		// before any request: a native credential never leaves over plain
		// http to a remote host.
		api, err := model.ResolveAPI(profileSelector(p), p.BaseURL, p.Model)
		if err != nil {
			return nil, err
		}
		if api.Native() {
			if err := model.CheckEndpoint(api, p.BaseURL); err != nil {
				return nil, err
			}
		}
	}
	c := newModelClient(p.BaseURL, key, profileSelector(p), lang)
	if c == nil {
		return nil, nil
	}
	if err := c.Configure(tuning); err != nil {
		return nil, err
	}
	if cache, err := config.LoadModelCache(); err == nil {
		c.AdoptV1(cache.Endpoints[config.ModelScope(p.BaseURL, key)].V1)
	}
	return c, nil
}

// modelClient builds a client on the profile's saved tuning alone: what
// refresh, probes and other profiles use, never the transient flags.
func modelClient(p config.Profile, key, lang string) *model.Client {
	c, err := buildModelClient(p, key, lang, p.Options())
	if err != nil {
		return nil
	}
	return c
}

// mainClient builds the client for the active selection, so the transient
// flags apply to it, to later switches and to the same-profile fallback.
func (a *app) mainClient(p config.Profile, key string) (*model.Client, error) {
	tuning, err := a.opts.tuning(p)
	if err != nil {
		return nil, err
	}
	return buildModelClient(p, key, a.lang, tuning)
}

func (a *app) clientFor(p config.Profile) *model.Client {
	key, ok := p.ModelCredential()
	if !ok {
		return nil
	}
	return modelClient(p, key, a.lang)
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
	maxRetries = min(maxRetries, 1)
	listing := client.CloneWithMaxRetries(maxRetries)
	items, err := listing.ListModels(ctx)
	if err == nil && len(items) > 0 {
		client.AdoptV1(listing.ModelBase() != model.NormalizeBaseURL(client.BaseURL))
	}
	return items, err
}

// A failed or empty listing leaves the last complete snapshot intact.
func (a *app) refreshEndpointModels(ctx context.Context, prof config.Profile, client *model.Client) ([]config.CachedModelInfo, error) {
	key, ok := prof.ModelCredential()
	if !ok {
		return nil, errModelCredential
	}
	if client == nil || client.APIKey != key || client.BaseURL != model.NormalizeBaseURL(prof.BaseURL) {
		client = modelClient(prof, key, a.lang)
	}
	if client == nil || strings.TrimSpace(client.BaseURL) == "" {
		return nil, errors.New("empty model endpoint")
	}
	discovered, err := listModels(ctx, client)
	if err != nil {
		return nil, err
	}
	items := cachedModels(discovered)
	items = slices.DeleteFunc(items, func(m config.CachedModelInfo) bool {
		return strings.ContainsAny(m.ID+m.OwnedBy, "\x00\r\n\t") || (client.APIKey != "" && (strings.Contains(m.ID, client.APIKey) || strings.Contains(m.OwnedBy, client.APIKey)))
	})
	if len(items) == 0 {
		return nil, nil
	}
	v1 := client.ModelBase() != model.NormalizeBaseURL(client.BaseURL)
	entry, err := config.ReplaceModels(prof.ModelScopeForKey(key), prof.Provider, prof.Name, items, v1)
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
	if bgCtx == nil || osport.Getenv("NO_BG_REFRESH") == "1" {
		return
	}
	var pending []modelRefresh
	var claimed []string
	a.bgMu.Lock()
	if a.bgInFlight == nil {
		a.bgInFlight = make(map[string]struct{})
	}
	for _, p := range targets {
		ep := p.ModelScope()
		if ep == "" || !cache.IsStale(ep, modelCacheTTL) {
			continue
		}
		if _, busy := a.bgInFlight[ep]; busy {
			continue
		}
		a.bgInFlight[ep] = struct{}{}
		claimed = append(claimed, ep)
		client := a.clientFor(p)
		if p.Name == a.profile.Name && a.client != nil {
			client = a.client
		}
		pending = append(pending, modelRefresh{profile: p, client: client})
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
	if osport.Getenv("NO_BG_REFRESH") == "1" {
		return
	}
	cache := a.loadModelCache()
	if len(cache.Endpoints) == 0 {
		return
	}
	targets := a.refreshTargets()
	endpoints := make([]string, 0, len(targets))
	for _, p := range targets {
		endpoints = append(endpoints, p.ModelScope())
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
		a.printMessage("no_model_hint")
		return false
	}
	activeClient := a.engine.CurrentClient()
	activeEndpoint := a.profile.ModelScope()
	pending := make([]modelRefresh, 0, len(targets))
	for _, p := range targets {
		var c *model.Client
		if activeClient != nil && p.Name == a.profile.Name && p.ModelScope() == activeEndpoint {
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
		a.printMessage("cancelled")
		return false
	}
	total := 0
	cache := a.loadModelCache()
	for _, p := range targets {
		total += len(cache.ModelsForEndpoint(p.ModelScope()))
	}
	a.printMessage("models_cache_refreshed", refreshed, total)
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
					a.printMessage("no_model_hint")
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
		a.printMessage("no_model_hint")
		return false
	}

	current := a.engine.CurrentModel()
	if current == "" {
		current = a.profile.Model
	}
	active := cache.ModelsForEndpoint(a.profile.ModelScope())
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
		a.printMessage("models_fallback", reason)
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
		if a.term.TTY() && !a.signals.isTerminated() {
			a.cmdEffort("")
		}
		return false
	}
	if len(active) == 0 && client != nil {
		reason := "no models returned"
		if discoveryErr != nil {
			reason = discoveryErr.Error()
		}
		a.printMessage("models_fallback", reason)
	}
	sortCachedModels(active)

	multiProvider := len(others) > 0
	currentBadge := "[current]"
	if a.lang == "zh-CN" {
		currentBadge = "[当前]"
	} else if a.lang == "zh-TW" {
		currentBadge = "[目前]"
	}
	activeHost := endpointHostLabel(a.profile.BaseURL)
	items := make([]ui.SelectItem, 0, len(active)+len(others)+3)
	listed := make(map[string]bool)
	for _, m := range active {
		m.ID = strings.TrimSpace(m.ID)
		if m.ID == "" || listed[m.ID] {
			continue
		}
		listed[m.ID] = true
		isCurrent := m.ID == current
		rawDesc := modelDescription(a.profile.Provider, m.OwnedBy)
		desc := ""
		if multiProvider {
			desc = rawDesc
		}
		if isCurrent {
			if desc != "" {
				desc = currentBadge + " · " + desc
			} else {
				desc = currentBadge
			}
		}
		items = append(items, ui.SelectItem{
			Label:       m.ID,
			Description: desc,
			Search:      strings.TrimSpace(rawDesc + " " + activeHost + " " + a.profile.Name),
			Value:       modelPickerValue(a.profile.Name, m.ID),
			Selected:    isCurrent,
		})
	}
	// Mark the manual ID independently of the initial cursor position.
	if current != "" && !listed[current] {
		desc := currentBadge
		if multiProvider && a.profile.Provider != "" {
			desc = currentBadge + " · " + a.profile.Provider
		}
		items = append(items, ui.SelectItem{
			Label:       current,
			Description: desc,
			Search:      strings.TrimSpace(a.profile.Provider + " " + activeHost + " " + a.profile.Name),
			Value:       modelPickerValue(a.profile.Name, current),
			Selected:    len(listed) == 0,
		})
	}
	items = append(items, others...)
	items = append(items,
		ui.SelectItem{Label: i18n.T(a.lang, "models_cache_refresh_label"), Value: modelPickerRefresh},
		ui.SelectItem{Label: i18n.T(a.lang, "question_custom"), Value: modelPickerCustom})
	title := i18n.T(a.lang, "models_title")
	if !multiProvider && activeHost != "" {
		title += " · " + activeHost
	}
	_, item, action, canceled, selErr := a.term.SelectOneWithAction(title, items, true, 'd')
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
		a.promptEffortIfSupported()
	default:
		a.applyModelWithPersistence(item.Value, persistDefault)
		a.promptEffortIfSupported()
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
	a.printMessage("models_fetching")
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
		a.printMessage("cancelled")
		return nil, nil, true
	}
	return models, err, false
}

// anyConfiguredModel reports whether any configured endpoint has cached or
// configured models to choose from.
func anyConfiguredModel(cache *config.ModelCache, targets []config.Profile) bool {
	for _, p := range targets {
		if len(cache.ModelsForEndpoint(p.ModelScope())) > 0 || strings.TrimSpace(p.Model) != "" {
			return true
		}
	}
	return false
}

// otherProfileModelItems lists the cached models of every other configured
// profile as "<profile>/<model>", one profile per distinct endpoint, plus
// each profile's configured model.
func (a *app) otherProfileModelItems(cache *config.ModelCache) []ui.SelectItem {
	activeEndpoint := a.profile.ModelScope()
	endpoints := map[string]struct{}{activeEndpoint: {}}
	var items []ui.SelectItem
	for _, p := range a.allProfiles() {
		endpoint := p.ModelScope()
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
		cached := cache.ModelsForEndpoint(p.ModelScope())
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

// endpointHostLabel extracts a clean host[:port] from a profile base URL.
func endpointHostLabel(raw string) string {
	canon := config.CanonicalModelEndpoint(raw)
	if canon == "" {
		return ""
	}
	u, err := url.Parse(canon)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host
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
	for _, part := range []string{p.Provider, config.CanonicalModelEndpoint(p.BaseURL), owner} {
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
	a.applyModelWithPersistence(modelPickerValue(a.profile.Name, value), persistDefault)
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
		items = append(items, ui.SelectItem{Label: id, Description: desc, Value: modelPickerValue(a.profile.Name, id), Selected: selected})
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

// applyModelWithPersistence switches to the model raw resolves to, saving
// the selection when persistProfile is set, and reports the switch once for
// every path: typed, default and picker. A foreground turn keeps its model
// for the rest of the turn, so the engine change waits until that turn ends
// while the profile, the session record and the notice reflect the choice now.
func (a *app) applyModelWithPersistence(raw string, persistProfile bool) {
	target, newModel := a.resolveModelTarget(raw)
	if newModel == "" {
		return
	}
	// The profile the switch lands on goes through the same resolver as
	// startup: the --api flag over the saved api over LYON_BUSINESS_API, then auto
	// against the endpoint and the model being switched to.
	profile, err := config.ResolveProfileFrom(target, "", newModel, a.opts.API)
	if err != nil {
		ui.PrintError(a.stderr, err.Error())
		return
	}
	key, ok := profile.ModelCredential()
	if !ok {
		ui.PrintError(a.stderr, errModelCredential.Error())
		return
	}
	profileSwitched := profile.Name != a.profile.Name ||
		(a.client != nil && a.client.APIKey != key) ||
		profile.ModelScope() != a.profile.ModelScope() ||
		profile.AutoAPI != a.profile.AutoAPI || profile.API != a.profile.API ||
		profile.APIKeyEnv != a.profile.APIKeyEnv
	var client *model.Client
	if profileSwitched || (a.client == nil && strings.TrimSpace(profile.BaseURL) != "") {
		client, err = a.mainClient(profile, key)
		if err != nil {
			ui.PrintError(a.stderr, err.Error())
			return
		}
		a.profile = profile
		a.client = client
	}
	a.profile.Model = newModel
	if persistProfile {
		a.persistActiveModel(a.profile, newModel)
	} else if err := config.RememberModel(a.profile); err != nil {
		fmt.Fprintf(a.stderr, "warning: save last selection: %v\n", err)
	}
	deferred := a.switchEngineModel(client, newModel)
	if deferred {
		a.printMessage("models_switch_pending")
	} else {
		a.printMessage("models_switched", newModel)
	}
	baseDisplay := config.CanonicalModelEndpoint(profile.BaseURL)
	if persistProfile {
		if profileSwitched {
			a.printMessage("connect_saved", a.profile.Name, baseDisplay, newModel)
		}
		a.printMessage("models_saved_default", newModel)
	} else if profileSwitched {
		fmt.Fprintf(a.stdout, "Active profile: %q (%s)\n", profile.Name, baseDisplay)
	}
}

// switchEngineModel hands a model choice to the engine. While a foreground
// turn runs, the engine keeps the model that turn started with and the choice
// is applied when the turn ends or the session is switched; the engines of
// turns parked in the background are never touched. It reports whether the
// change was deferred.
func (a *app) switchEngineModel(client *model.Client, name string) bool {
	a.activeTurnMu.Lock()
	if a.activeTurnDone != nil {
		// A selection within the profile a still-pending selection switched
		// to carries no client of its own: keep that profile's client, or the
		// second choice would send the new profile's model to the old one.
		if client == nil && a.pendingModel != nil {
			client = a.pendingModel.client
		}
		a.pendingModel = &pendingModel{client: client, model: name}
		a.activeTurnMu.Unlock()
		return true
	}
	a.activeTurnMu.Unlock()
	if client != nil {
		a.engine.SetClient(client)
	}
	a.engine.SetModel(name)
	a.recordSessionModel(name)
	return false
}

// recordSessionModel notes on the active session the model its next message
// uses, which is the model the engine holds when a selection reaches it.
func (a *app) recordSessionModel(name string) {
	if a.store == nil || a.engine == nil || strings.TrimSpace(a.engine.SessionID) == "" || a.isAttachedClient() || a.engine.ReadOnlyHistory {
		return
	}
	if err := a.store.UpdateModel(a.engine.SessionID, name); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(a.stderr, "warning: update session model: %v\n", err)
	}
}

// effectiveModel is the model the next message uses: a selection still waiting
// for the running turn counts, as it reaches the engine before that message.
func (a *app) effectiveModel() string {
	a.activeTurnMu.Lock()
	pending := a.pendingModel
	a.activeTurnMu.Unlock()
	if pending != nil {
		return pending.model
	}
	return a.engine.CurrentModel()
}

func selectModel(opts *cliOptions) error {
	pf, err := config.LoadProfiles()
	if err != nil {
		return err
	}
	if opts.Profile != "" {
		for _, p := range pf.Profiles {
			if p.Name == opts.Profile {
				return nil
			}
		}
		return errors.New("profile not found")
	}
	active, ok := pf.ActiveProfile()
	if !ok {
		return nil
	}
	profiles := []config.Profile{*active}
	for _, p := range pf.Profiles {
		if p.Name != active.Name || p.Model != active.Model {
			profiles = append(profiles, p)
		}
	}
	var cache *config.ModelCache
	if !opts.RuntimeInfo && !opts.Doctor {
		cache, _ = config.LoadModelCache()
	}
	p, id, err := routeModel(*active, profiles, cache, strings.TrimSpace(opts.Model))
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New("model ID is required")
	}
	opts.Profile, opts.Model = p.Name, id
	return nil
}

// Picker values bind a profile explicitly. Typed IDs match in full before
// parsing profile/model, including when a vendor is also a profile name.
func (a *app) resolveModelTarget(raw string) (config.Profile, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return config.Profile{}, ""
	}
	if name, id, ok := strings.Cut(raw, "\x00"); ok {
		if name == "" {
			return a.profile, strings.TrimSpace(id)
		}
		p, _ := a.findProfile(name)
		if p.Name == "" {
			return p, ""
		}
		return p, strings.TrimSpace(id)
	}
	profiles := a.allProfiles()
	// The live model may differ from the account's configured model.
	if pf, err := config.LoadProfiles(); err == nil {
		for _, saved := range pf.Profiles {
			if saved.Name == a.profile.Name && saved.Model == raw && saved.ModelScope() == a.profile.ModelScope() {
				profiles = append(profiles, saved)
			}
		}
	}
	p, id, err := routeModel(a.profile, profiles, a.loadModelCache(), raw)
	if err != nil {
		ui.PrintError(a.stdout, err.Error())
		return config.Profile{}, ""
	}
	return p, id
}

func routeModel(active config.Profile, profiles []config.Profile, cache *config.ModelCache, raw string) (config.Profile, string, error) {
	var target config.Profile
	var scope string
	ambiguous := false
	prefix, suffix, split := strings.Cut(raw, "/")
	var qualified *config.Profile
	if split && strings.HasPrefix(prefix, "@") {
		for _, p := range profiles {
			if p.Name != "" && "@"+p.Name == prefix {
				return p, strings.TrimSpace(suffix), nil
			}
		}
	}
	for _, p := range profiles {
		if split && p.Name != "" && p.Name == prefix {
			q := p
			qualified = &q
		}
		key := config.CanonicalModelEndpoint(p.BaseURL)
		if cache != nil {
			key = p.ModelScope()
			// Keep configured IDs routable to their owner even when its key is missing.
			if key == "" && p.Model == raw && p.BaseURL != "" {
				key = "\x00unavailable:" + p.Name
			}
		} else if key != "" {
			key += "\x00" + p.Name
		}
		if key == "" || (p.Model != raw && !slices.ContainsFunc(cache.ModelsForEndpoint(key), func(m config.CachedModelInfo) bool { return m.ID == raw })) {
			continue
		}
		if p.Name == active.Name {
			return active, raw, nil
		}
		if scope != "" && scope != key {
			ambiguous = true
		}
		if scope == "" {
			target, scope = p, key
		}
	}
	if ambiguous {
		return config.Profile{}, "", errors.New("ambiguous model ID; specify profile/model")
	}
	if scope != "" {
		return target, raw, nil
	}
	if qualified != nil {
		return *qualified, strings.TrimSpace(suffix), nil
	}
	return active, raw, nil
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
	meta, err := a.store.Create(a.workspace, a.effectiveModel(), "")
	if err != nil {
		fmt.Fprintf(ui.ErrorWriter(a.stdout), "Failed to create session: %v\n", err)
		return
	}
	parked := a.parkActiveTurnForSwitch()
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
	// The new session starts on a clean page; the notices follow the banner.
	a.clearScreen()
	if parked {
		fmt.Fprintln(a.stdout, "Previous task moved to background.")
	}
	a.printMessage("session_created", meta.ID)
	a.joinSessionSharing()
}

func (a *app) cmdSessions() {
	list, err := a.store.List()
	if err != nil {
		fmt.Fprintf(ui.ErrorWriter(a.stdout), "Failed to list sessions: %v\n", err)
		return
	}
	if len(list) == 0 {
		a.printMessage("no_sessions")
		return
	}
	a.printMessage("sessions_title")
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
			fmt.Fprintf(ui.ErrorWriter(a.stdout), "Failed to resume session %q: %v\n", arg, err)
			return
		}
		meta = m
	} else {
		list, err := a.store.List()
		if err != nil {
			fmt.Fprintf(ui.ErrorWriter(a.stdout), "Failed to list sessions: %v\n", err)
			return
		}
		if len(list) == 0 {
			a.printMessage("no_sessions")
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
			ui.PrintError(a.stdout, err.Error())
			return
		}
		if canceled {
			return
		}
		m, err := a.store.Get(item.Value)
		if err != nil {
			fmt.Fprintf(ui.ErrorWriter(a.stdout), "Failed to resume session %q: %v\n", item.Value, err)
			return
		}
		meta = m
	}

	if meta.ID == a.engine.SessionID && a.isTurnActive() {
		fmt.Fprintf(a.stdout, "Already in active session: %s\n", meta.ID)
		return
	}
	oldID := a.engine.SessionID
	parked := a.parkActiveTurnForSwitch()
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
		if parked {
			fmt.Fprintln(a.stdout, "Previous task moved to background.")
		}
		fmt.Fprintf(ui.ErrorWriter(a.stdout), "Failed to load session %q: %v\n", meta.ID, err)
		return
	}
	// Another session's history replaces the page; resuming the one already
	// shown keeps its scrollback.
	if meta.ID != oldID {
		a.clearScreen()
	}
	if parked {
		fmt.Fprintln(a.stdout, "Previous task moved to background.")
	}
	if len(recovered) > 0 {
		fmt.Fprintf(a.stdout, "Recovered %d interrupted tool WAL record(s) for session %s.\n", len(recovered), meta.ID)
	}
	a.engine.SessionID = meta.ID
	a.engine.Messages = msgs
	a.engine.StoreRevision = rev
	a.engine.ReadOnlyHistory = link != nil && link.Mode == sharing.ModeClient
	a.undoStack, a.redoStack = nil, nil
	a.engine.Todos = tools.RestoreTodos(msgs)
	if a.perms != nil {
		a.perms.SetSessionID(meta.ID)
	}
	if a.tasks != nil {
		a.tasks.SetSession(meta.ID)
	}
	if strings.TrimSpace(a.engine.CurrentModel()) == "" && strings.TrimSpace(meta.Model) != "" {
		a.engine.SetModel(meta.Model)
	}
	a.printMessage("session_resumed", meta.ID, len(msgs))
	color := a.term != nil && a.term.Color()
	renderSessionReplay(a.stdout, a.lang, msgs, color, a)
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
			case a.currentShareHost() != nil:
				before, after, err = a.executeCompact(turnCtx, "host")
			}
		}
		if err == nil && a.store != nil && a.engine != nil && strings.TrimSpace(a.engine.SessionID) != "" {
			if msgs, rev, loadErr := a.store.LoadMessagesWithRevision(a.engine.SessionID); loadErr == nil && rev > a.engine.StoreRevision {
				a.engine.Messages = msgs
				a.engine.Todos = tools.RestoreTodos(msgs)
				a.engine.StoreRevision = rev
			}
		}
	} else if a.engine != nil && a.engine.ReadOnlyHistory {
		err = agent.ErrReadOnlySession
	} else {
		eng := a.engine
		eng.LockOps()
		before, after, err = eng.Compact(turnCtx)
		eng.UnlockOps()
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
		a.printMessage("cancelled")
		return false
	}
	if err != nil {
		fmt.Fprintf(ui.ErrorWriter(a.stdout), "Failed to compact session: %v\n", err)
		return false
	}
	if before == after {
		a.printMessage("compact_nothing")
		return false
	}
	a.printMessage("session_compacted", before, after)
	return false
}

func (a *app) cmdDiff() {
	if _, err := runGit(a.workspace, "rev-parse", "--is-inside-work-tree"); err != nil {
		a.printMessage("diff_no_git")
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
		a.printMessage("diff_title")
		a.printMessage("diff_empty")
		return
	}
	a.printMessage("diff_title")
	if status != "" {
		fmt.Fprintln(a.stdout, status)
	}
	if stat != "" {
		fmt.Fprintln(a.stdout, stat)
	}
	if diffOut != "" {
		fmt.Fprintln(a.stdout, limitDiff(diffOut, 8192))
	}
}

func limitDiff(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "\n...[diff truncated]"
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
			ui.PrintError(a.stdout, err.Error())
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
		ui.PrintError(a.stdout, err.Error())
		return
	}
	if err := a.perms.ReloadWorkspace(newWS); err != nil {
		fmt.Fprintf(ui.ErrorWriter(a.stdout), "Failed to reload project permissions: %v\n", err)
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
	a.printMessage("cd_switched", newWS)
}

func shellNetworkStatus() string {
	return "LYON_SHELL_NETWORK=" + shellNetworkPolicy(os.Getenv("LYON_SHELL_NETWORK"))
}

func (a *app) sandboxStatus() string {
	mode := a.perms.EffectiveSandbox()
	if mode == sandbox.ModeOff {
		return string(mode) + "\n  " + shellNetworkStatus()
	}
	return fmt.Sprintf("%s\n  Backend: %s\n  %s", mode, sandbox.ActiveBackend(), shellNetworkStatus())
}

func (a *app) printBackgroundTurns() {
	a.bgTurnsMu.Lock()
	ids := make([]string, 0, len(a.bgTurns))
	for _, turn := range a.bgTurns {
		ids = append(ids, turn.sid)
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
				ui.PrintError(a.stdout, err.Error())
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
				ui.PrintError(a.stdout, err.Error())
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
		a.printMessage("no_tasks")
		return
	}
	a.printMessage("tasks_title")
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
		ui.PrintError(a.stdout, err.Error())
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
				ui.PrintError(a.stdout, kerr.Error())
			} else {
				fmt.Fprintf(a.stdout, "killed %s\n", snap.ID)
			}
		}
	}
}

func (a *app) cmdSkills(arg string) {
	trimmed := strings.TrimSpace(arg)
	if strings.HasPrefix(strings.ToLower(trimmed), "external") {
		sub := strings.ToLower(strings.TrimSpace(trimmed[len("external"):]))
		switch sub {
		case "", "status":
			status := "已关闭（仅显示 Lyon 自有技能）"
			if skills.ExternalSkillsEnabled() {
				status = "已开启"
			}
			fmt.Fprintf(a.stdout, "外部第三方工具技能（.codex/.claude/.cursor/.gemini）：%s（用法：/skills external on|off）\n", status)
		case "on", "1", "true":
			if err := skills.SetExternalSkills(true); err != nil {
				ui.PrintError(a.stderr, err.Error())
				return
			}
			fmt.Fprintln(a.stdout, "已开启外部第三方工具技能发现。")
		case "off", "0", "false":
			if err := skills.SetExternalSkills(false); err != nil {
				ui.PrintError(a.stderr, err.Error())
				return
			}
			fmt.Fprintln(a.stdout, "已关闭外部第三方工具技能发现（仅显示 Lyon 自有与内置技能）。")
		default:
			fmt.Fprintln(a.stdout, "用法：/skills external [on|off|status]")
		}
		if a.workspace != "" {
			if found, err := skills.Discover(a.workspace); err == nil {
				a.skills = found
				if a.engine != nil {
					a.engine.Skills = found
				}
			}
		}
		return
	}
	if a.workspace != "" {
		if found, err := skills.Discover(a.workspace); err == nil {
			a.skills = found
			if a.engine != nil {
				a.engine.Skills = found
			}
		} else {
			fmt.Fprintln(a.stdout, err)
		}
	}
	catalog := skills.Catalog(a.workspace)
	if (strings.EqualFold(trimmed, "pick") || strings.EqualFold(trimmed, "select")) && a.term != nil && a.term.TTY() && len(catalog) > 0 {
		items := make([]ui.SelectItem, 0, len(catalog))
		for _, sk := range catalog {
			desc := "[" + sk.SourceBadge() + "]"
			if sk.Description != "" {
				desc += " " + sk.Description
			}
			items = append(items, ui.SelectItem{
				Label:       "/" + sk.Name,
				Value:       sk.Name,
				Description: desc,
			})
		}
		_, item, canceled, err := a.term.SelectOne("/skills", items, false)
		if !canceled && err == nil && item.Value != "" {
			a.nextDraft = "/" + item.Value + " "
		}
		return
	}
	a.printMessage("skills_title")
	if len(catalog) == 0 {
		a.printMessage("no_skills")
		return
	}
	for _, skill := range catalog {
		line := "  /" + skill.Name + " [" + skill.SourceBadge() + "]"
		if skill.Description != "" {
			line += " — " + skill.Description
		}
		fmt.Fprintln(a.stdout, line)
	}
}

func (a *app) cmdClear() {
	if a.term == nil || !a.term.TTY() {
		return
	}
	a.clearScreen()
}

// clearScreen wipes the visible screen and prints the banner again, the way a
// fresh start looks, for a session switch that succeeded. A piped output
// stream has no screen to clear and keeps its transcript.
func (a *app) clearScreen() {
	if a.term == nil || !a.term.TTY() {
		return
	}
	if a.term.InAltScreen() {
		// Clear the alternate screen and its scrollback together.
		a.term.Repaint(nil)
	}
	fmt.Fprint(a.stdout, "\x1b[3J\x1b[2J\x1b[H")
	fmt.Fprint(a.stdout, ui.RenderBanner(a.bannerInfo(), a.term.Color()))
	if a.docked && a.opts.Inline {
		fmt.Fprintln(a.stdout)
	}
}

func (a *app) cmdStatus() {
	a.printBackgroundTurns()
	a.printMessage("status_title")
	fmt.Fprintf(a.stdout, "  Version: %s\n", Version)
	provider := strings.TrimSpace(a.profile.Provider)
	if provider == "" {
		provider = "(none)"
	}
	fmt.Fprintf(a.stdout, "  Provider: %s\n", provider)
	fmt.Fprintf(a.stdout, "  Model: %s\n", a.engine.CurrentModel())
	fmt.Fprintln(a.stdout, "  "+capabilityLine(profileCapabilities(a.profile, a.engine.CurrentModel())))
	fmt.Fprintf(a.stdout, "  API: %s\n", effectiveAPI(a.profile, a.engine.CurrentModel()))
	if strings.TrimSpace(a.profile.BaseURL) != "" {
		fmt.Fprintf(a.stdout, "  Base URL: %s\n", a.profile.BaseURL)
	}
	fmt.Fprintf(a.stdout, "  Workspace: %s\n", a.workspace)
	if a.perms.IsTrusted() {
		fmt.Fprintln(a.stdout, "  Trust: trusted")
	} else {
		fmt.Fprintln(a.stdout, "  Trust: untrusted")
	}
	fmt.Fprintf(a.stdout, "  Mode: %s\n", a.opts.displayMode(a.perms))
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
	fmt.Fprintln(a.stdout, " ", a.globalApprovalLabel())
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
