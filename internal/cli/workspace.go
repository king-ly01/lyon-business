package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/tools"
	"github.com/king-ly01/lyon-business/internal/ui"
)

func (a *app) cmdMemory(cmd, arg string) error {
	var tool tools.Tool = &tools.RememberTool{}
	args := map[string]any{}
	switch cmd {
	case "/memory":
		tool = &tools.RecallMemoryTool{}
		args["query"] = arg
	case "/remember":
		trimmed := strings.TrimSpace(arg)
		fields := strings.Fields(trimmed)
		if len(fields) >= 2 {
			args["key"] = fields[0]
			args["content"] = strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0]))
		} else {
			if !a.term.TTY() {
				return errors.New("usage: /remember <key> <content>")
			}
			key, cancel, err := a.term.ReadLine("Key: ", trimmed, false)
			if err != nil || cancel {
				return err
			}
			content, cancel, err := a.term.ReadLine("Content: ", "", false)
			if err != nil || cancel {
				return err
			}
			tags, cancel, err := a.term.ReadLine("Tags (comma-separated): ", "", false)
			if err != nil || cancel {
				return err
			}
			args["key"], args["content"], args["tags"] = key, content, strings.Split(tags, ",")
		}
	case "/forget":
		arg = strings.TrimSpace(arg)
		if arg == "" {
			if !a.term.TTY() {
				return errors.New("usage: /forget <key>")
			}
			path, err := tools.ResolveSafePath(a.workspace, memoryPath)
			if err != nil {
				return err
			}
			file, err := snapshot(path)
			if err != nil {
				return err
			}
			var entries []tools.MemoryEntry
			if len(file.data) > 0 {
				if err := json.Unmarshal(file.data, &entries); err != nil {
					return err
				}
			}
			if len(entries) == 0 {
				return errors.New("no memories")
			}
			var items []ui.SelectItem
			for _, e := range entries {
				items = append(items, ui.SelectItem{Label: e.Key, Description: e.Content})
			}
			i, err := a.selectAction("Forget memory", items)
			if i < 0 {
				return err
			}
			arg = entries[i].Key
		}
		args["key"], args["delete"] = arg, true
	}
	raw, err := marshalCompactJSON(args)
	if err != nil {
		return err
	}
	result, err := tool.Execute(context.Background(), raw, &tools.Env{Workspace: a.workspace})
	if err == nil {
		fmt.Fprintln(a.stdout, result)
	}
	return err
}

func (a *app) cmdFork(title string) error {
	// A running turn keeps appending to the engine, so a busy fork copies the
	// saved history instead of racing it; the fork is created and filled
	// before the turn is parked, so a failure leaves the session as it was.
	busy := a.isTurnActive()
	detached := busy || a.isAttachedClient() || (a.engine != nil && a.engine.ReadOnlyHistory)
	var msgs []model.Message
	if detached {
		// The live turn owns engine.Messages here, so it is never read; the
		// store is the only source, and without one there is nothing to copy.
		if a.store == nil || strings.TrimSpace(a.engine.SessionID) == "" {
			return errors.New("fork: session history is unavailable while the current turn is running")
		}
		loaded, err := a.store.LoadMessages(a.engine.SessionID)
		if err != nil {
			return err
		}
		msgs = loaded
	} else {
		msgs = a.engine.Messages
	}
	meta, err := a.store.Create(a.workspace, a.effectiveModel(), title)
	if err != nil {
		return err
	}
	rev, err := a.store.ReplaceMessages(meta.ID, persistableMessages(msgs), meta.Revision)
	if err != nil {
		return err
	}
	if busy {
		a.parkActiveTurnForSwitch()
	}
	a.leaveSessionSharing()
	a.engine.SessionID = meta.ID
	a.engine.Messages = cloneMessages(msgs)
	a.engine.Todos = tools.RestoreTodos(msgs)
	a.engine.StoreRevision = rev
	a.engine.ReadOnlyHistory = false
	if detached {
		// Undo and redo refer to the source session's turns and usage.
		a.undoStack, a.redoStack = nil, nil
		a.engine.TotalUsage = model.Usage{}
	}
	if a.perms != nil {
		a.perms.SetSessionID(meta.ID)
	}
	if a.tasks != nil {
		a.tasks.SetSession(meta.ID)
	}
	// The fork is another session: its history replaces the page and the replay
	// shows what it holds, whether the source turn was parked or sat idle.
	a.clearScreen()
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "session_forked", meta.ID))
	color := a.term != nil && a.term.Color()
	renderSessionReplay(a.stdout, a.lang, msgs, color, a)
	a.joinSessionSharing()
	return nil
}

func (a *app) cmdPin(item string, remove bool) error {
	pins, err := config.LoadPinned()
	if err != nil {
		return err
	}
	action := "Pinned"
	if remove {
		action = "Unpinned"
		if item == "" {
			if len(pins) == 0 {
				return errors.New("no pinned items")
			}
			if !a.term.TTY() {
				return errors.New("usage: /unpin <item>")
			}
			var items []ui.SelectItem
			for _, p := range pins {
				items = append(items, ui.SelectItem{Label: p})
			}
			i, err := a.selectAction("Unpin item", items)
			if i < 0 {
				return err
			}
			item = pins[i]
		}
		index := slices.Index(pins, item)
		if index < 0 {
			return fmt.Errorf("not pinned: %s", item)
		}
		pins = slices.Delete(pins, index, index+1)
	} else {
		modelName := strings.TrimSpace(a.engine.CurrentModel())
		if modelName == "" {
			modelName = strings.TrimSpace(a.profile.Model)
		}
		if item == "" && modelName != "" {
			item = "model:" + modelName
		}
		if item == "" {
			if !a.term.TTY() {
				return errors.New("usage: /pin <item>")
			}
			value, cancel, err := a.term.ReadLine("Item to pin: ", "", false)
			if err != nil || cancel || strings.TrimSpace(value) == "" {
				return err
			}
			item = strings.TrimSpace(value)
		}
		pins = append(pins, item)
	}
	if err := config.SavePinned(pins); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s: %s\n", action, item)
	return nil
}

func (a *app) cmdExport(target string) error {
	if target == "" {
		target = "lyon-business-session-" + a.engine.SessionID + ".md"
	}
	if filepath.IsAbs(target) {
		return errors.New("use a workspace-relative path")
	}
	path, err := tools.ResolveSafePath(a.workspace, target)
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Lyon Business session %s\n\nModel: %s\n", a.engine.SessionID, a.engine.CurrentModel())
	for _, m := range a.engine.Messages {
		fmt.Fprintf(&b, "\n## %s", m.Role)
		if m.Name != "" {
			fmt.Fprintf(&b, " (%s)", m.Name)
		}
		thinking := m.LyonThinking
		if strings.TrimSpace(thinking) == "" {
			thinking = m.ReasoningContent
		}
		if strings.TrimSpace(thinking) != "" {
			fmt.Fprintf(&b, "\n### Reasoning\n\n%s\n", thinking)
		}
		fmt.Fprintf(&b, "\n\n%s\n", m.Content)
		for _, part := range m.ContentParts {
			if part.Type == "text" {
				fmt.Fprintln(&b, part.Text)
			}
		}
		for _, call := range m.ToolCalls {
			fmt.Fprintf(&b, "\n### %s\n\n```json\n%s\n```\n", call.Function.Name, call.Function.Arguments)
		}
	}
	if err := tools.AtomicWriteFile(path, []byte(b.String()), 0600); err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, "Exported session to", path)
	return nil
}

func (a *app) cmdWorktrees(arg string) error {
	if !strings.EqualFold(strings.TrimSpace(arg), "prune") {
		out, err := runGit(a.workspace, "worktree", "list")
		if err != nil {
			return err
		}
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		fmt.Fprint(a.stdout, out)
		if ok, err := a.confirmAction("Prune stale worktrees"); !ok {
			return err
		}
	}
	if _, err := runGit(a.workspace, "worktree", "prune"); err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, "Pruned stale worktrees")
	return nil
}
