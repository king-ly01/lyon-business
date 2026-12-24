package agent

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
)

type activity struct {
	read, write, check, cleanup bool
	exec, acceptance            bool
	paths                       []string
	readFiles                   []string // separate inputs for mixed shell commands
	reverse, forward            [32]byte
}

var (
	patchPaths = regexp.MustCompile(`(?m)^\*\*\* (?:Add File|Update File|Delete File|Move to): (.+)$`)
)

// Registered extensions may have names unknown to the built-in classifier.
// Don't invoke the lazy resolver just to preflight a model's proposed batch.
func (e *Engine) classifyCall(tc model.ToolCall) activity {
	a := classify(tc)
	if e.Registry == nil {
		return a
	}
	if t, ok := e.Registry.Get(tc.Function.Name); ok {
		switch e.effectiveCapability(t, normalizeToolArgs(tc.Function.Arguments)) {
		case permissions.CapRead, permissions.CapWeb:
			switch tc.Function.Name {
			case "ask_question", "update_tasks", "task":
			default:
				a.read = true
			}
		case permissions.CapWrite, permissions.CapShell:
			a.exec = true
		}
	}
	return a
}

func classify(tc model.ToolCall) activity {
	var in struct{ Path, Command, Patch, Target, Replacement, Action string }
	_ = json.Unmarshal(normalizeToolArgs(tc.Function.Arguments), &in)
	var a activity
	switch tc.Function.Name {
	case "browser", "view_image":
		a.read, a.acceptance = true, true
		a.exec = tc.Function.Name == "browser" && strings.EqualFold(strings.TrimSpace(in.Action), "screenshot")
	case "read_file":
		a.read = true
		a.acceptance = imagePath.MatchString(in.Path)
	case "list_dir", "find_files", "grep_search", "web_fetch", "web_search", "load_skill", "recall_memory", "read_tasks":
		a.read = true
	case "delegate", "task":
		a.read, a.exec = true, true
	case "remember":
		a.exec = true
	case "write_file", "office_create", "edit_file":
		a.write = true
		if in.Target != "" && in.Target != in.Replacement {
			a.forward = sha256.Sum256([]byte(in.Target + "\x00" + in.Replacement))
			a.reverse = sha256.Sum256([]byte(in.Replacement + "\x00" + in.Target))
		}
	case "apply_patch":
		a.write = true
		for _, m := range patchPaths.FindAllStringSubmatch(in.Patch, -1) {
			a.paths = append(a.paths, filepath.Clean(strings.TrimSpace(m[1])))
		}
	case "manage_task":
		a.cleanup = in.Action == "kill"
		a.read = in.Action == "subagents"
		a.exec = !a.read
	case "shell", "background_run":
		a = classifyShell(in.Command, 0)
		a.acceptance = tc.Function.Name == "shell" && runtimeRunner.MatchString(strings.TrimSpace(in.Command))
		return a
	}
	if in.Path != "" {
		a.paths = append(a.paths, filepath.Clean(in.Path))
	}
	return a
}

type readStamp struct {
	digest [32]byte
	count  int
	paths  []string
}
type turnLedger struct {
	guarded                                     int
	budgetBlocked, writeBlocked                 bool
	canVerify                                   bool
	acceptance                                  *acceptance
	limit, reads, writes                        int
	readLimit                                   *int
	planOnly                                    bool
	enforce, verified, halfWarned, verifyWarned bool
	seen                                        map[string]readStamp
	edits                                       map[string][32]byte
	readPaths, changed                          []string
	hints                                       []string
}

func (e *Engine) newLedger(limit int) *turnLedger {
	writable := !e.PlanOnly && e.Registry != nil
	canVerify := false
	if writable {
		_, canVerify = e.Registry.Get("shell")
		writable = false
		for _, name := range []string{"edit_file", "write_file", "apply_patch"} {
			if _, ok := e.Registry.Get(name); ok {
				writable = true
				break
			}
		}
	}
	if e.Perms != nil {
		d, _ := e.Perms.EvaluateTool(permissions.CapWrite, "write_file")
		writable = writable && d != permissions.Deny
		d, _ = e.Perms.Evaluate(permissions.CapShell)
		canVerify = canVerify && d != permissions.Deny
	}
	return &turnLedger{limit: limit, readLimit: e.MaxReadCalls, planOnly: e.PlanOnly, canVerify: canVerify, enforce: limit >= 4 && writable, seen: make(map[string]readStamp), edits: make(map[string][32]byte)}
}

// used and reads include the accepted prefix of the current parallel wave.
func (l *turnLedger) block(a activity, used, reads int) string {
	if l.planOnly && (a.write || a.exec) {
		return "Plan only: execution denied."
	}
	if a.read && l.readLimit != nil && *l.readLimit >= 0 && reads >= *l.readLimit {
		return "Read budget exhausted. Use existing context; do not bypass via shell or delegation."
	}
	if l.acceptance != nil {
		if a.acceptance || a.check && !a.read || a.cleanup && !a.read {
			return ""
		}
		if l.acceptance.mode == "code" && l.limit >= 4 && used == l.limit-1 && l.writes > 0 && l.canVerify && !l.verified {
			return "Last call reserved for a foreground test or build."
		}
		if l.acceptance.mode != "code" && l.limit >= 6 && used >= l.limit-l.acceptance.reserve(l.limit) && (!a.write || l.writes > 0 && len(l.acceptance.failures) == 0) {
			return "Remaining calls reserved for acceptance checks, screenshots and cleanup."
		}
	}
	if l.enforce {
		if used >= l.limit-2 && (a.read || !(a.write || a.check || a.cleanup)) {
			return "Last two calls reserved for writes, verification or cleanup."
		}
		if a.read && l.writes == 0 && used*4 >= 3*l.limit {
			return "75% of tool budget used without a write. Stop reading; implement now if requested, or report the blocker."
		}
	}
	return ""
}

func addPaths(paths []string, more []string) []string {
	for _, p := range more {
		if len(paths) >= 24 {
			break
		}
		found := false
		for _, old := range paths {
			if p == old {
				found = true
				break
			}
		}
		if !found {
			paths = append(paths, p)
		}
	}
	return paths
}

func (l *turnLedger) observe(a activity, out toolCallOutcome, text string) {
	if a.read {
		l.reads++
	}
	if a.check && out.name == "shell" {
		l.verified = !out.failed
	}
	if out.failed {
		return
	}
	if a.write {
		l.writeBlocked = false
	}
	l.budgetBlocked = l.writeBlocked
	if a.read {
		paths := a.paths
		if a.write {
			paths = a.readFiles
		}
		l.readPaths = addPaths(l.readPaths, paths)
		digest := sha256.Sum256([]byte(text))
		s := l.seen[out.sig]
		if s.digest != digest {
			s = readStamp{digest: digest, paths: paths}
		}
		s.count++
		l.seen[out.sig] = s
		if s.count == 3 {
			l.hints = append(l.hints, "Same read returned unchanged content 3 times. Use existing context instead of rereading.")
		}
	}
	if a.write {
		l.writes++
		l.verified = false
		l.changed = addPaths(l.changed, a.paths)
		for _, p := range a.paths {
			for k, stamp := range l.seen {
				if slices.Contains(stamp.paths, p) {
					delete(l.seen, k)
				}
			}
			if prev, ok := l.edits[p]; ok && prev == a.reverse && a.reverse != ([32]byte{}) {
				l.hints = append(l.hints, "Edit reversed the previous change. Stop undo/redo loops; settle intent and verify.")
			}
			l.edits[p] = a.forward
		}
		l.hints = append(l.hints, "Edit succeeded. Run affected tests and check callers before finishing.")
	}
}

func (l *turnLedger) report(base string) string {
	if len(l.readPaths) == 0 && l.writes == 0 {
		return base
	}
	return fmt.Sprintf("%s\nReads: %d %q; changes: %d %q; verified: %t. Unfinished: final completion not confirmed. Resume from these results, check remaining tasks and verify changes.", base, l.reads, truncateUTF8Bytes(strings.Join(l.readPaths, ", "), 512), l.writes, truncateUTF8Bytes(strings.Join(l.changed, ", "), 512), l.verified)
}

func (l *turnLedger) guidance(used int) string {
	var b strings.Builder
	if l.readLimit != nil && *l.readLimit >= 0 {
		fmt.Fprintf(&b, "\nRead calls: %d/%d (including shell reads).", l.reads, *l.readLimit)
	}
	if used > 0 && l.reads+l.writes > 0 {
		fmt.Fprintf(&b, "\nTurn ledger: %d/%d tools; reads %d %q; writes %d %q; verified %t.", used, l.limit, l.reads, truncateUTF8Bytes(strings.Join(l.readPaths, ", "), 512), l.writes, truncateUTF8Bytes(strings.Join(l.changed, ", "), 512), l.verified)
	}
	if l.acceptance != nil && used > 0 {
		fmt.Fprintf(&b, "\nAcceptance reserve: %d calls. Remaining evidence: %s.", l.acceptance.reserve(l.limit), strings.Join(l.acceptance.gaps(), ", "))
	}
	if l.enforce {
		if !l.halfWarned && used*2 >= l.limit && l.writes == 0 {
			l.halfWarned = true
			l.hints = append(l.hints, "Half the tool budget used with zero writes. Implement requested edits now; reads stop at 75% without a write.")
		}
		if !l.verifyWarned && used*5 >= 4*l.limit && !l.verified {
			l.verifyWarned = true
			l.hints = append(l.hints, "20% or less remains without verification. Run affected tests and acceptance checks now.")
		}
	}
	if used >= l.limit-2 && l.enforce {
		b.WriteString("\nWrap up: report reads, changes, verification, unfinished work and how to resume.")
	}
	for _, h := range l.hints {
		if !strings.Contains(b.String(), h) {
			b.WriteString("\n" + h)
		}
	}
	l.hints = nil
	return b.String()
}
