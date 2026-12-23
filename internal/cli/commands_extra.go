package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/agents"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/skills"
	"github.com/king-ly01/lyon-business/internal/ui"
)

func (a *app) currentSessionMessages() []model.Message {
	if a == nil || a.engine == nil {
		return nil
	}
	if a.isAttachedClient() && a.store != nil && strings.TrimSpace(a.engine.SessionID) != "" {
		if loaded, err := a.store.LoadMessages(a.engine.SessionID); err == nil && len(loaded) > 0 {
			return loaded
		}
	}
	return a.engine.Messages
}

func (a *app) effectiveModelName() string {
	if a != nil && a.engine != nil {
		if m := strings.TrimSpace(a.engine.CurrentModel()); m != "" {
			return m
		}
	}
	if a != nil {
		return strings.TrimSpace(a.profile.Model)
	}
	return ""
}

func (a *app) stdoutPrinter() *liveStreamPrinter {
	term := a.term
	if term == nil || !term.TTY() {
		term = ui.NewTerminal(nil, a.stdout, ^uintptr(0), ^uintptr(0))
	}
	return newLiveStreamPrinter(term, a.lang, a.showThinkingEnabled)
}

func (a *app) cmdBTW(arg string) error {
	if a.engine == nil || a.engine.CurrentClient() == nil {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "no_model_hint"))
		return nil
	}
	question := strings.TrimSpace(arg)
	if question == "" {
		if a.term == nil || !a.term.TTY() {
			return errors.New("usage: /btw <question>")
		}
		val, canceled, err := a.term.ReadLine("Side question: ", "", false)
		if err != nil || canceled {
			return err
		}
		question = strings.TrimSpace(val)
		if question == "" {
			return nil
		}
	}

	sys := "You are Lyon Business. Answer this independent side question concisely and directly. Do not claim to run tools or modify session files."
	if hint := i18n.SystemPromptHint(a.lang); hint != "" {
		sys += "\n" + hint
	}
	req := model.ChatRequest{
		Model:           a.effectiveModelName(),
		ReasoningEffort: a.engine.CurrentReasoningEffort(),
		Messages: []model.Message{
			{Role: "system", Content: sys},
			{Role: "user", Content: question},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	a.signals.setCancel(cancel)
	defer func() {
		a.signals.clearCancel()
		cancel()
	}()

	sp := a.stdoutPrinter()
	defer func() { sp.sp.Finish(0) }()
	var (
		thinkingStarted bool
		thinkingDone    bool
		thinkingChars   int
		thinkingStart   time.Time
		anyText         bool
		endsWithNL      bool
	)
	finishThinking := func() {
		if !thinkingStarted || thinkingDone {
			return
		}
		thinkingDone = true
		sp.OnThinkingDone(thinkingChars, time.Since(thinkingStart))
	}

	resp, err := a.engine.CurrentClient().StreamChat(ctx, req, func(ev model.StreamEvent) {
		switch ev.Type {
		case model.StreamThinking:
			if ev.Delta == "" {
				return
			}
			if !thinkingStarted {
				thinkingStarted = true
				thinkingStart = time.Now()
			}
			thinkingChars += utf8.RuneCountInString(ev.Delta)
			sp.OnThinkingDelta(ev.Delta)
		case model.StreamText:
			finishThinking()
			if ev.Delta != "" {
				sp.OnTextDelta(ev.Delta)
				anyText = true
				endsWithNL = strings.HasSuffix(ev.Delta, "\n")
			}
		case model.StreamUsage:
			if ev.Usage != nil {
				sp.OnUsage(*ev.Usage)
				if ev.Usage.PromptTokens > 0 || ev.Usage.CompletionTokens > 0 || ev.Usage.TotalTokens > 0 {
					endsWithNL = true
				}
			}
		}
	})
	finishThinking()
	if err != nil {
		if ctx.Err() == context.Canceled || errors.Is(err, context.Canceled) {
			fmt.Fprintln(a.stdout, i18n.T(a.lang, "cancelled"))
			return nil
		}
		var quotaErr *model.QuotaError
		if errors.As(err, &quotaErr) {
			fmt.Fprintln(a.stdout, quotaErr.Error())
			return nil
		}
		return err
	}
	if !anyText && resp != nil && strings.TrimSpace(resp.Content) != "" {
		sp.OnTextDelta(resp.Content)
		anyText = true
		endsWithNL = strings.HasSuffix(resp.Content, "\n")
	}
	if anyText && !endsWithNL {
		sp.OnTextDelta("\n")
	}
	return nil
}

func (a *app) cmdRename(arg string) error {
	if a.isAttachedClient() || (a.engine != nil && a.engine.ReadOnlyHistory) {
		return fmt.Errorf("cannot rename: %w", agent.ErrReadOnlySession)
	}
	if a.store == nil || a.engine == nil || strings.TrimSpace(a.engine.SessionID) == "" {
		return errors.New("no active session to rename")
	}
	title := strings.TrimSpace(arg)
	if title == "" {
		if a.term == nil || !a.term.TTY() {
			return errors.New("usage: /rename <title>")
		}
		val, canceled, err := a.term.ReadLine("Session title: ", "", false)
		if err != nil || canceled {
			return err
		}
		title = strings.TrimSpace(val)
		if title == "" {
			return nil
		}
	}
	if err := a.store.UpdateTitle(a.engine.SessionID, title); err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "rename_saved", title))
	return nil
}

func latestGoalFromMessages(msgs []model.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		if text := messageText(msgs[i]); text != "" {
			return collapsePreview(text)
		}
	}
	return ""
}

func gitSummarySnippet(workspace string) (status, stat string) {
	if _, err := runGit(workspace, "rev-parse", "--is-inside-work-tree"); err != nil {
		return "", ""
	}
	s, _ := runGit(workspace, "status", "-s")
	st, stErr := runGit(workspace, "diff", "HEAD", "--stat")
	if stErr != nil {
		st, _ = runGit(workspace, "diff", "--stat")
	}
	return strings.TrimSpace(s), strings.TrimSpace(st)
}

func deterministicHandoffBody(workspace, goal, status, stat string, msgs []model.Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "  Workspace: %s\n", workspace)
	if goal != "" {
		fmt.Fprintf(&b, "  Goal:      %s\n", goal)
	}
	var recent []string
	for _, m := range msgs {
		if m.Role == "system" {
			continue
		}
		switch m.Role {
		case "user":
			if t := summarizeReplayUser(m); strings.TrimSpace(t) != "" {
				recent = append(recent, "user: "+collapsePreview(t))
			}
		case "assistant":
			if len(m.ToolCalls) > 0 {
				var names []string
				for _, tc := range m.ToolCalls {
					names = append(names, tc.Function.Name)
				}
				recent = append(recent, "assistant tools: "+strings.Join(names, ", "))
			}
			if strings.TrimSpace(m.Content) != "" {
				recent = append(recent, "assistant: "+collapsePreview(m.Content))
			}
		}
	}
	const maxRecent = 8
	if len(recent) > maxRecent {
		recent = recent[len(recent)-maxRecent:]
	}
	b.WriteString("  Recent context:\n")
	if len(recent) == 0 {
		b.WriteString("    (no conversation turns yet)\n")
	} else {
		for _, line := range recent {
			fmt.Fprintf(&b, "    - %s\n", line)
		}
	}
	if status != "" || stat != "" {
		b.WriteString("  Git status:\n")
		if status != "" {
			for _, line := range strings.Split(status, "\n") {
				fmt.Fprintf(&b, "    %s\n", line)
			}
		}
		if stat != "" {
			for _, line := range strings.Split(stat, "\n") {
				fmt.Fprintf(&b, "    %s\n", line)
			}
		}
	} else {
		b.WriteString("  Git status: clean or not a git repository\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func (a *app) cmdHandoff(arg string) error {
	goal := strings.TrimSpace(arg)
	msgs := a.currentSessionMessages()
	if goal == "" {
		goal = latestGoalFromMessages(msgs)
	}
	if goal == "" {
		goal = "(continue current session)"
	}
	status, stat := gitSummarySnippet(a.workspace)
	fallback := deterministicHandoffBody(a.workspace, goal, status, stat, msgs)

	var modelSummary string
	if a.engine != nil && a.engine.CurrentClient() != nil && a.effectiveModelName() != "" {
		ctx, cancel := context.WithCancel(context.Background())
		a.signals.setCancel(cancel)
		sys := "Summarize the current session concisely as an actionable handoff note covering completed work, key files/decisions, git state, and next steps."
		if hint := i18n.SystemPromptHint(a.lang); hint != "" {
			sys += "\n" + hint
		}
		req := model.ChatRequest{
			Model:           a.effectiveModelName(),
			ReasoningEffort: agent.CompactionReasoningEffort(a.effectiveModelName()),
			Messages: []model.Message{
				{Role: "system", Content: sys},
				{Role: "user", Content: "Create a concise session handoff note from this state:\n\n" + fallback},
			},
		}
		resp, err := a.engine.CurrentClient().StreamChat(ctx, req, nil)
		cancelled := ctx.Err() == context.Canceled || errors.Is(err, context.Canceled)
		a.signals.clearCancel()
		cancel()
		if cancelled {
			fmt.Fprintln(a.stdout, i18n.T(a.lang, "cancelled"))
			return nil
		}
		if err == nil && resp != nil {
			modelSummary = strings.TrimSpace(resp.Content)
		}
	}

	fmt.Fprintln(a.stdout, i18n.T(a.lang, "handoff_title"))
	if modelSummary != "" {
		fmt.Fprintf(a.stdout, "  Workspace: %s\n", a.workspace)
		fmt.Fprintf(a.stdout, "  Goal:      %s\n\n%s\n", goal, modelSummary)
		return nil
	}
	fmt.Fprintln(a.stdout, fallback)
	return nil
}

func formatElapsedMS(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
}

func (a *app) cmdTimeline() error {
	msgs := a.currentSessionMessages()
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "timeline_title"))
	if len(msgs) == 0 {
		fmt.Fprintln(a.stdout, "  (no turns recorded)")
		return nil
	}
	turn := 0
	step := 0
	for _, m := range msgs {
		switch m.Role {
		case "system":
			fmt.Fprintf(a.stdout, "  [system] %s\n", collapsePreview(m.Content))
		case "user":
			turn++
			step = 0
			fmt.Fprintf(a.stdout, "  Turn %d · user: %s\n", turn, collapsePreview(summarizeReplayUser(m)))
		case "assistant":
			if turn == 0 {
				turn = 1
			}
			step++
			meta := ""
			if m.LyonElapsedMS > 0 {
				meta = fmt.Sprintf(" (thought %s)", formatElapsedMS(m.LyonElapsedMS))
			}
			if len(m.ToolCalls) > 0 {
				fmt.Fprintf(a.stdout, "    Step %d · assistant%s -> %d tool call(s)\n", step, meta, len(m.ToolCalls))
				for _, tc := range m.ToolCalls {
					args := formatReplayArgs(tc.Function.Arguments)
					fmt.Fprintf(a.stdout, "      - %s(%s)\n", tc.Function.Name, args)
				}
			}
			if strings.TrimSpace(m.Content) != "" {
				fmt.Fprintf(a.stdout, "    Step %d · assistant%s: %s\n", step, meta, collapsePreview(m.Content))
			} else if len(m.ToolCalls) == 0 && meta != "" {
				fmt.Fprintf(a.stdout, "    Step %d · assistant%s\n", step, meta)
			}
		case "tool":
			name := strings.TrimSpace(m.Name)
			if name == "" {
				name = strings.TrimSpace(m.ToolCallID)
			}
			if name == "" {
				name = "tool"
			}
			fmt.Fprintf(a.stdout, "      <- %s: %s\n", name, previewToolOutput(m.Content))
		default:
			if strings.TrimSpace(m.Content) != "" {
				fmt.Fprintf(a.stdout, "  %s: %s\n", m.Role, collapsePreview(m.Content))
			}
		}
	}
	return nil
}

func estimateStringTokens(s string) int {
	if s == "" {
		return 0
	}
	t := agent.EstimateTokens([]model.Message{{Content: s}})
	if t > 4 {
		return t - 4
	}
	return t
}

func formatExtraDirsSection(dirs []agent.ExtraDir) string {
	if len(dirs) == 0 {
		return ""
	}
	var eb strings.Builder
	eb.WriteString("\n## Extra Directories\n\n")
	wrote := false
	for _, dir := range dirs {
		p := strings.TrimSpace(dir.Path)
		if p == "" {
			continue
		}
		alias := strings.TrimPrefix(strings.TrimSpace(dir.Alias), "@")
		if alias == "" {
			fmt.Fprintf(&eb, "- %s\n", p)
		} else {
			fmt.Fprintf(&eb, "- @%s: %s\n", alias, p)
		}
		wrote = true
	}
	if !wrote {
		return ""
	}
	return eb.String()
}

func formatAgentsSection(defs []agents.AgentDef) string {
	if len(defs) == 0 {
		return ""
	}
	var ab strings.Builder
	ab.WriteString("\n## Custom Agents\n\nUse `delegate` with `agent` set to one of:\n")
	for _, ag := range defs {
		meta := strings.TrimSpace(ag.Mode)
		if effort := strings.TrimSpace(ag.Effort); effort != "" {
			if meta != "" {
				meta += ", "
			}
			meta += "effort=" + effort
		}
		if meta != "" {
			fmt.Fprintf(&ab, "- %s (%s)", ag.Name, meta)
		} else {
			fmt.Fprintf(&ab, "- %s", ag.Name)
		}
		if strings.TrimSpace(ag.Description) != "" {
			fmt.Fprintf(&ab, ": %s", ag.Description)
		}
		ab.WriteString("\n")
	}
	return ab.String()
}

func messagesByteSize(msgs []model.Message) int {
	total := 0
	for _, m := range msgs {
		total += len(m.Content) + len(m.ReasoningContent)
		for _, tc := range m.ToolCalls {
			total += len(tc.Function.Name) + len(tc.Function.Arguments)
		}
		for _, cp := range m.ContentParts {
			total += len(cp.Text)
		}
	}
	return total
}

func (a *app) cmdContext() error {
	baseSys := agent.BuildSystemPrompt(a.workspace, a.lang, nil)
	skillsCat := skills.FormatPromptCatalog(a.skills)
	var extraDirs []agent.ExtraDir
	var sysOverride string
	var budgetTokens int
	if a.engine != nil {
		extraDirs = a.engine.ExtraDirsSnapshot()
		sysOverride = strings.TrimSpace(a.engine.SystemOverride)
		budgetTokens = a.engine.AutoCompactTokens
	}
	if budgetTokens <= 0 {
		budgetTokens = agent.DefaultAutoCompactTokens
	}
	extraSection := formatExtraDirsSection(extraDirs)
	agentsSection := formatAgentsSection(a.agents)
	overrideSection := ""
	if sysOverride != "" {
		overrideSection = "\n## Custom Agent Instructions\n\n" + sysOverride + "\n"
	}

	fullSysBytes := len(baseSys) + len(skillsCat) + len(extraSection) + len(agentsSection) + len(overrideSection)
	baseTokens := estimateStringTokens(baseSys)
	skillsTokens := estimateStringTokens(skillsCat)
	extraTokens := estimateStringTokens(extraSection)
	agentsTokens := estimateStringTokens(agentsSection)
	overrideTokens := estimateStringTokens(overrideSection)
	sysTokens := estimateStringTokens(baseSys + skillsCat + extraSection + agentsSection + overrideSection)

	var builtinCount, mcpCount int
	var builtinBytes, mcpBytes int
	var builtinTokens, mcpTokens int
	if a.registry != nil {
		for _, td := range a.registry.ToolDefs() {
			raw, _ := marshalCompactJSON(td)
			tok := estimateStringTokens(string(raw))
			if strings.HasPrefix(td.Function.Name, "mcp__") {
				mcpCount++
				mcpBytes += len(raw)
				mcpTokens += tok
			} else {
				builtinCount++
				builtinBytes += len(raw)
				builtinTokens += tok
			}
		}
	}
	toolBytes := builtinBytes + mcpBytes
	toolTokens := builtinTokens + mcpTokens

	msgs := a.currentSessionMessages()
	msgBytes := messagesByteSize(msgs)
	msgTokens := agent.EstimateTokens(msgs)

	totalTokens := sysTokens + toolTokens + msgTokens
	pct := float64(totalTokens) * 100.0 / float64(budgetTokens)

	fmt.Fprintln(a.stdout, i18n.T(a.lang, "context_title"))
	if modelName := a.effectiveModelName(); modelName != "" {
		fmt.Fprintf(a.stdout, "  Model:         %s\n", modelName)
	}
	fmt.Fprintf(a.stdout, "  System prompt: %d bytes (~%d tokens)\n", fullSysBytes, sysTokens)
	fmt.Fprintf(a.stdout, "    Base:          %d bytes (~%d tokens)\n", len(baseSys), baseTokens)
	fmt.Fprintf(a.stdout, "    Skills (%d):   %d bytes (~%d tokens)\n", len(a.skills), len(skillsCat), skillsTokens)
	fmt.Fprintf(a.stdout, "    Agents (%d):   %d bytes (~%d tokens)\n", len(a.agents), len(agentsSection), agentsTokens)
	fmt.Fprintf(a.stdout, "    Extra dirs (%d): %d bytes (~%d tokens)\n", len(extraDirs), len(extraSection), extraTokens)
	if len(overrideSection) > 0 {
		fmt.Fprintf(a.stdout, "    Active agent:  %d bytes (~%d tokens)\n", len(overrideSection), overrideTokens)
	}
	fmt.Fprintf(a.stdout, "  Tools (%d total: %d built-in, %d MCP): %d bytes (~%d tokens)\n",
		builtinCount+mcpCount, builtinCount, mcpCount, toolBytes, toolTokens)
	if mcpCount > 0 {
		fmt.Fprintf(a.stdout, "    MCP tools (%d): %d bytes (~%d tokens)\n", mcpCount, mcpBytes, mcpTokens)
	}
	fmt.Fprintf(a.stdout, "  Conversation (%d msgs): %d bytes (~%d tokens)\n", len(msgs), msgBytes, msgTokens)
	fmt.Fprintf(a.stdout, "  Total estimate: ~%d / %d tokens (%.1f%%)\n", totalTokens, budgetTokens, pct)
	return nil
}

func (a *app) cmdUsage() error {
	u := a.effectiveUsage()
	total := u.TotalTokens
	if total == 0 && (u.PromptTokens > 0 || u.CompletionTokens > 0) {
		total = u.PromptTokens + u.CompletionTokens
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "usage_title"))
	if a.engine != nil && strings.TrimSpace(a.engine.SessionID) != "" {
		fmt.Fprintf(a.stdout, "  Session:           %s\n", a.engine.SessionID)
	}
	if modelName := a.effectiveModelName(); modelName != "" {
		fmt.Fprintf(a.stdout, "  Model:             %s\n", modelName)
	}
	fmt.Fprintf(a.stdout, "  Prompt tokens:     %d\n", u.PromptTokens)
	fmt.Fprintf(a.stdout, "  Completion tokens: %d\n", u.CompletionTokens)
	fmt.Fprintf(a.stdout, "  Total tokens:      %d\n", total)
	return nil
}

func expandDirPath(workspace, raw string) (string, error) {
	target := strings.TrimSpace(raw)
	if target == "" {
		return "", errors.New("directory path cannot be empty")
	}
	if target == "~" || strings.HasPrefix(target, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			if target == "~" {
				target = home
			} else {
				target = filepath.Join(home, target[2:])
			}
		}
	} else if !filepath.IsAbs(target) && strings.TrimSpace(workspace) != "" {
		target = filepath.Join(workspace, target)
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("resolve directory %q: %w", raw, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("directory %q: %w", raw, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", abs)
	}
	return abs, nil
}

func parseAddDirArgs(arg string) (rawPath, rawAlias string) {
	trimmed := strings.TrimSpace(arg)
	if trimmed == "" {
		return "", ""
	}
	if trimmed[0] == '"' || trimmed[0] == '\'' {
		quote := trimmed[0]
		if end := strings.IndexByte(trimmed[1:], quote); end >= 0 {
			rawPath = trimmed[1 : 1+end]
			rest := strings.TrimSpace(trimmed[1+end+1:])
			if fields := strings.Fields(rest); len(fields) > 0 {
				rawAlias = fields[0]
			}
			return rawPath, rawAlias
		}
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 1 {
		return fields[0], ""
	}
	last := fields[len(fields)-1]
	if strings.HasPrefix(last, "@") {
		return strings.Join(fields[:len(fields)-1], " "), last
	}
	if len(fields) == 2 {
		return fields[0], fields[1]
	}
	return trimmed, ""
}

func (a *app) cmdAddDir(arg string) error {
	if a.engine == nil {
		return errors.New("engine unavailable")
	}
	trimmed := strings.TrimSpace(arg)
	if trimmed == "" {
		dirs := a.engine.ExtraDirsSnapshot()
		if len(dirs) > 0 {
			fmt.Fprintf(a.stdout, "Extra Directories (%d)\n", len(dirs))
			for _, d := range dirs {
				alias := strings.TrimPrefix(strings.TrimSpace(d.Alias), "@")
				if alias == "" {
					fmt.Fprintf(a.stdout, "  - %s\n", d.Path)
				} else {
					fmt.Fprintf(a.stdout, "  - @%s: %s\n", alias, d.Path)
				}
			}
			return nil
		}
		fmt.Fprintln(a.stdout, "No extra directories configured.")
		if a.term == nil || !a.term.TTY() {
			return nil
		}
		val, canceled, err := a.term.ReadLine("Directory path [@alias]: ", "", false)
		if err != nil || canceled {
			return err
		}
		trimmed = strings.TrimSpace(val)
		if trimmed == "" {
			return nil
		}
	}

	fields := strings.Fields(trimmed)
	switch strings.ToLower(fields[0]) {
	case "clear":
		a.engine.SetExtraDirs(nil)
		fmt.Fprintln(a.stdout, "Cleared all extra directories.")
		return nil
	case "remove", "rm":
		if len(fields) < 2 {
			return errors.New("usage: /add-dir remove <alias|path>")
		}
		target := strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0]))
		cleanAlias := strings.TrimPrefix(target, "@")
		dirs := a.engine.ExtraDirsSnapshot()
		remaining := make([]agent.ExtraDir, 0, len(dirs))
		var removed *agent.ExtraDir
		for _, d := range dirs {
			if removed == nil && (strings.EqualFold(strings.TrimPrefix(d.Alias, "@"), cleanAlias) || d.Path == target) {
				cp := d
				removed = &cp
				continue
			}
			remaining = append(remaining, d)
		}
		if removed == nil {
			return fmt.Errorf("extra directory %q not found", target)
		}
		a.engine.SetExtraDirs(remaining)
		fmt.Fprintf(a.stdout, "Removed extra directory: @%s (%s)\n", strings.TrimPrefix(removed.Alias, "@"), removed.Path)
		return nil
	}

	rawPath, rawAlias := parseAddDirArgs(trimmed)
	absPath, err := expandDirPath(a.workspace, rawPath)
	if err != nil {
		return err
	}
	explicitAlias := strings.TrimSpace(rawAlias) != ""
	alias := strings.TrimPrefix(strings.TrimSpace(rawAlias), "@")
	if alias == "" {
		base := filepath.Base(absPath)
		if base == "" || base == "." || base == string(filepath.Separator) {
			base = "dir"
		}
		alias = base
	}
	if strings.HasPrefix(alias, "@") || strings.ContainsAny(alias, "/\\\r\n") || alias == "." || alias == ".." {
		return errors.New("invalid directory alias")
	}
	identity, err := os.Lstat(absPath)
	if err != nil || !identity.IsDir() {
		return errors.New("expected a directory, not a symlink")
	}

	dirs := a.engine.ExtraDirsSnapshot()
	updated := false
	for i := range dirs {
		if dirs[i].Path == absPath {
			for j, other := range dirs {
				if i != j && strings.EqualFold(other.Alias, alias) {
					return errors.New("directory alias already in use")
				}
			}
			dirs[i].Identity = identity
			dirs[i].Alias = alias
			updated = true
			break
		}
	}
	if !updated {
		if explicitAlias {
			for i := range dirs {
				if strings.EqualFold(strings.TrimPrefix(dirs[i].Alias, "@"), alias) {
					dirs[i].Path = absPath
					dirs[i].Identity = identity
					dirs[i].Alias = alias
					updated = true
					break
				}
			}
		} else {
			baseAlias := alias
			for n := 2; ; n++ {
				conflict := false
				for _, d := range dirs {
					if strings.EqualFold(strings.TrimPrefix(d.Alias, "@"), alias) {
						conflict = true
						break
					}
				}
				if !conflict {
					break
				}
				alias = fmt.Sprintf("%s-%d", baseAlias, n)
			}
		}
	}
	if !updated {
		dirs = append(dirs, agent.ExtraDir{Alias: alias, Path: absPath, Identity: identity})
	}
	a.engine.SetExtraDirs(dirs)
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "add_dir_added", fmt.Sprintf("@%s (%s)", alias, absPath)))
	return nil
}

func parseBoostArgs(arg string) (action string, explicitEffort string, err error) {
	fields := strings.Fields(strings.TrimSpace(arg))
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		lower := strings.ToLower(f)
		switch {
		case lower == "--effort":
			if i+1 >= len(fields) {
				return "", "", errors.New("missing value for --effort")
			}
			i++
			explicitEffort = strings.ToLower(strings.TrimSpace(fields[i]))
		case strings.HasPrefix(lower, "--effort="):
			explicitEffort = strings.ToLower(strings.TrimSpace(f[len("--effort="):]))
		case action == "":
			action = lower
		default:
			return "", "", fmt.Errorf("unexpected argument: %s", f)
		}
	}
	if explicitEffort != "" {
		switch explicitEffort {
		case "none", "off", "low", "medium", "high", "xhigh", "max":
		default:
			return "", "", fmt.Errorf("invalid effort: %s", explicitEffort)
		}
	}
	return action, explicitEffort, nil
}

func (a *app) cmdBoost(arg string) error {
	if a.engine == nil {
		return errors.New("engine unavailable")
	}
	action, explicitEffort, parseErr := parseBoostArgs(arg)
	if parseErr != nil {
		cur := "off"
		if a.boostActive {
			cur = "on"
		}
		fmt.Fprintf(a.stdout, "Usage: /boost [on|off] [--effort none|low|medium|high|max] (current: %s)\n", cur)
		return nil
	}
	var target bool
	switch action {
	case "", "toggle":
		if explicitEffort != "" {
			target = true
		} else {
			target = !a.boostActive
		}
	case "on", "true", "yes", "enable", "1":
		target = true
	case "off", "false", "no", "disable", "0":
		target = false
	default:
		cur := "off"
		if a.boostActive {
			cur = "on"
		}
		fmt.Fprintf(a.stdout, "Usage: /boost [on|off] [--effort none|low|medium|high|max] (current: %s)\n", cur)
		return nil
	}

	if target {
		if !a.boostActive {
			a.preBoostEffort = a.engine.CurrentReasoningEffort()
			a.preBoostMaxSteps = a.engine.MaxStepOverride
			a.boostActive = true
		}
		cur := strings.ToLower(strings.TrimSpace(a.engine.CurrentReasoningEffort()))
		cacheSafe := false
		if client := a.engine.CurrentClient(); client != nil {
			cacheSafe = client.SupportsCacheSafeEffort(a.engine.CurrentModel())
		}
		targetEffort := a.engine.CurrentReasoningEffort()
		effortChanged := false
		if explicitEffort != "" {
			targetEffort = explicitEffort
			effortChanged = strings.ToLower(strings.TrimSpace(targetEffort)) != cur
		} else if cacheSafe {
			if cur != "high" && cur != "xhigh" && cur != "max" {
				targetEffort = "high"
				effortChanged = true
			}
		}
		if effortChanged {
			if a.isAttachedClient() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				err := a.shareClient.SetEffort(ctx, targetEffort)
				cancel()
				if err != nil {
					return err
				}
			}
			a.engine.SetReasoningEffort(targetEffort)
		}
		if a.engine.MaxStepOverride < agent.MaxSteps {
			a.engine.MaxStepOverride = agent.MaxSteps
		}
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "boost_enabled"))
		if explicitEffort != "" && effortChanged && !cacheSafe {
			fmt.Fprintf(a.stdout, "⚠ 当前模型切换推理强度可能破坏 Prompt Cache 并增加计费，已按显式参数使用 --effort %s。\n", targetEffort)
		} else if explicitEffort == "" && !cacheSafe {
			effLabel := cur
			if effLabel == "" {
				effLabel = "none"
			}
			fmt.Fprintf(a.stdout, "· 为保护 Prompt Cache，本次 /boost 保留当前推理强度（%s）；如需强制提升请用 /boost on --effort high。\n", effLabel)
		}
		return nil
	}

	if a.boostActive {
		restoreEffort := a.preBoostEffort
		if restoreEffort != a.engine.CurrentReasoningEffort() {
			if a.isAttachedClient() {
				eff := restoreEffort
				if strings.TrimSpace(eff) == "" {
					eff = "none"
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				err := a.shareClient.SetEffort(ctx, eff)
				cancel()
				if err != nil {
					return err
				}
			}
			a.engine.SetReasoningEffort(restoreEffort)
		}
		a.engine.MaxStepOverride = a.preBoostMaxSteps
		a.boostActive = false
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "boost_disabled"))
	return nil
}

func gatherReviewContext(workspace, target string) string {
	var b strings.Builder
	if target != "" {
		fmt.Fprintf(&b, "Review target: %s\n", target)
	}
	if _, err := runGit(workspace, "rev-parse", "--is-inside-work-tree"); err != nil {
		b.WriteString("Git status: not a git repository\n")
		return b.String()
	}

	status, _ := runGit(workspace, "status", "-s")
	status = strings.TrimRight(status, "\n")

	var stat, diffOut string
	if target != "" {
		isRange := strings.Contains(target, "..")
		_, isRefErr := runGit(workspace, "rev-parse", "--verify", "--quiet", target)
		if isRange || isRefErr == nil {
			stat, _ = runGit(workspace, "diff", "--stat", target)
			diffOut, _ = runGit(workspace, "diff", target)
		} else {
			var statErr, diffErr error
			stat, statErr = runGit(workspace, "diff", "HEAD", "--stat", "--", target)
			if statErr != nil {
				stat, _ = runGit(workspace, "diff", "--stat", "--", target)
			}
			diffOut, diffErr = runGit(workspace, "diff", "HEAD", "--", target)
			if diffErr != nil {
				diffOut, _ = runGit(workspace, "diff", "--", target)
			}
		}
	} else {
		var statErr, diffErr error
		stat, statErr = runGit(workspace, "diff", "HEAD", "--stat")
		if statErr != nil {
			stat, _ = runGit(workspace, "diff", "--stat")
		}
		diffOut, diffErr = runGit(workspace, "diff", "HEAD")
		if diffErr != nil {
			diffOut, _ = runGit(workspace, "diff")
		}
	}

	stat = strings.TrimRight(stat, "\n")
	diffOut = strings.TrimRight(diffOut, "\n")

	if status != "" {
		fmt.Fprintf(&b, "Git status:\n%s\n\n", status)
	} else {
		b.WriteString("Git status: clean\n\n")
	}
	if stat != "" {
		fmt.Fprintf(&b, "Diff stat:\n%s\n\n", stat)
	}
	if diffOut != "" {
		const maxReviewDiffBytes = 16 * 1024
		if len(diffOut) > maxReviewDiffBytes {
			cut := maxReviewDiffBytes
			for cut > 0 && !utf8.RuneStart(diffOut[cut]) {
				cut--
			}
			diffOut = diffOut[:cut] + "\n...[diff truncated]"
		}
		fmt.Fprintf(&b, "Diff:\n```diff\n%s\n```\n", diffOut)
	} else {
		b.WriteString("Diff: (no uncommitted diff captured; inspect relevant files or commits with tools as needed)\n")
	}
	return b.String()
}

func (a *app) cmdReview(arg string) error {
	if !a.isAttachedClient() {
		if a.engine != nil && a.engine.ReadOnlyHistory {
			return agent.ErrReadOnlySession
		}
		if a.engine == nil || a.engine.CurrentClient() == nil {
			fmt.Fprintln(a.stdout, i18n.T(a.lang, "no_model_hint"))
			return nil
		}
	}

	target := strings.TrimSpace(arg)
	ctxBlock := gatherReviewContext(a.workspace, target)
	var b strings.Builder
	b.WriteString("Perform a thorough code review of the workspace changes")
	if target != "" {
		fmt.Fprintf(&b, " focusing on %q", target)
	}
	b.WriteString(".\nCheck carefully for:\n")
	b.WriteString("1. Correctness bugs, edge cases, and behavioral regressions\n")
	b.WriteString("2. Security, path validation, permissions, and error-handling gaps\n")
	b.WriteString("3. Concurrency/resource leaks and missing test coverage\n")
	b.WriteString("Report actionable findings prioritized by severity with exact file paths and line references. Inspect files directly if any diff is truncated.\n\n")
	b.WriteString(ctxBlock)

	a.runAgentTurn(b.String())
	return nil
}
