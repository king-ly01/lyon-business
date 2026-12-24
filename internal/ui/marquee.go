package ui

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

const activityDoneLinger = 1200 * time.Millisecond

var activitySpinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧"}

// ActivityKind categorizes live bottom-dock marquee items.
type ActivityKind int

const (
	ActivitySubagent ActivityKind = iota
	ActivityBackground
	ActivityTool
)

// ActivityItem represents a live running (or briefly-lingering completed) tool,
// background job, or parallel subagent rendered in the bottom DECSTBM dock.
type ActivityItem struct {
	Key             string
	Kind            ActivityKind
	StartedClock    string // HH:MM:SS
	Started         time.Time
	Finished        time.Time // zero while running
	Label           string
	Detail          string
	ToolsDone       int
	Status          string // "running" | "done" | "partial" | "failed"
	ElapsedOverride float64
}

// StripShellBoilerplate removes leading shell boilerplate (`set -euo pipefail;`,
// `cd ... &&`, `export ...;`) so Bash(...) surfaces the actual command being run.
func StripShellBoilerplate(raw string) string {
	s := strings.Join(strings.Fields(strings.NewReplacer("\r", " ", "\n", "; ").Replace(cleanText(raw))), " ")
	for range 6 {
		trimmed := strings.TrimSpace(strings.TrimLeft(s, ";& "))
		lower := strings.ToLower(trimmed)
		var rest string
		switch {
		case strings.HasPrefix(lower, "set "):
			if idx := strings.Index(trimmed, ";"); idx >= 0 {
				rest = trimmed[idx+1:]
			} else if idx := strings.Index(trimmed, "&&"); idx >= 0 {
				rest = trimmed[idx+2:]
			}
		case strings.HasPrefix(lower, "cd "):
			if idx := strings.Index(trimmed, "&&"); idx >= 0 {
				rest = trimmed[idx+2:]
			} else if idx := strings.Index(trimmed, ";"); idx >= 0 {
				rest = trimmed[idx+1:]
			}
		case strings.HasPrefix(lower, "export "):
			if idx := strings.Index(trimmed, ";"); idx >= 0 {
				rest = trimmed[idx+1:]
			} else if idx := strings.Index(trimmed, "&&"); idx >= 0 {
				rest = trimmed[idx+2:]
			}
		}
		rest = strings.TrimSpace(rest)
		if rest == "" {
			break
		}
		s = rest
	}
	return s
}

func extractToolArgSummary(name, rawArgs string) string {
	rawArgs = strings.TrimSpace(rawArgs)
	if rawArgs == "" {
		return ""
	}
	if strings.HasPrefix(rawArgs, "{") {
		var m map[string]any
		if json.Unmarshal([]byte(rawArgs), &m) == nil {
			for _, k := range []string{"command", "cmd", "path", "file_path", "pattern", "query", "url", "title", "role"} {
				if v, ok := m[k]; ok {
					if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
						return s
					}
				}
			}
			if todos, ok := m["todos"].([]any); ok {
				return fmt.Sprintf("%d tasks", len(todos))
			}
		}
	}
	return rawArgs
}

// FormatToolMarquee maps a tool name + JSON/raw argument summary into an AGY-style
// semantic call like `Bash(cargo test)`, `Read(src/voice.rs)`, `Edit(dock.go)`.
func FormatToolMarquee(name, rawArgs string, maxArgCells int) string {
	if maxArgCells < 12 {
		maxArgCells = 12
	}
	lower := strings.ToLower(strings.TrimSpace(name))
	verb := ""
	switch lower {
	case "shell", "bash", "run_command", "exec":
		verb = "Bash"
	case "read_file", "read", "view_file":
		verb = "Read"
	case "edit_file", "apply_patch", "patch":
		verb = "Edit"
	case "write_file", "create_file":
		verb = "Create"
	case "grep", "glob", "search", "symbol_search", "list_dir", "find":
		verb = "Search"
	case "web_fetch", "web_search":
		verb = "Web"
	case "update_tasks", "tasks":
		verb = "Tasks"
	case "ask_question":
		verb = "Ask"
	case "delegate", "agent", "spawn_agent":
		verb = "Agent"
	default:
		if strings.HasPrefix(lower, "mcp__") || strings.Contains(lower, "mcp") {
			verb = "MCP"
		} else {
			verb = strings.TrimSpace(name)
		}
	}
	arg := extractToolArgSummary(name, rawArgs)
	if verb == "Bash" {
		arg = StripShellBoilerplate(arg)
	} else {
		arg = collapseWhitespace(cleanText(arg))
	}
	if DisplayWidth(arg) > maxArgCells {
		arg = truncateWidth(arg, maxArgCells-1) + "…"
	}
	if arg == "" {
		return verb
	}
	return fmt.Sprintf("%s(%s)", verb, arg)
}

func activityMarqueeLines(items []ActivityItem, width, maxRows, tick int, color bool) []string {
	if len(items) == 0 || width < 18 || maxRows <= 0 {
		return nil
	}
	now := time.Now()
	visible := make([]ActivityItem, 0, len(items))
	for _, it := range items {
		if it.Status == "running" || (!it.Finished.IsZero() && now.Sub(it.Finished) < activityDoneLinger) {
			visible = append(visible, it)
		}
	}
	if len(visible) == 0 {
		return nil
	}
	sort.SliceStable(visible, func(i, j int) bool {
		ri := visible[i].Status == "running"
		rj := visible[j].Status == "running"
		if ri != rj {
			return ri
		}
		return visible[i].Kind < visible[j].Kind
	})

	total := len(visible)
	showMore := total > maxRows
	slots := min(total, maxRows)
	if showMore && maxRows >= 2 {
		slots = maxRows - 1
	}
	spin := activitySpinner[tick%len(activitySpinner)]
	out := make([]string, 0, slots+1)

	for _, it := range visible[:slots] {
		elapsed := it.ElapsedOverride
		if elapsed <= 0 && !it.Started.IsZero() {
			elapsed = now.Sub(it.Started).Seconds()
		}
		timeStr := fmt.Sprintf("%dms", int(elapsed*1000))
		if elapsed >= 1.0 {
			timeStr = fmt.Sprintf("%.1fs", elapsed)
		}
		glyph, tone, word := spin, 4, "running"
		switch it.Status {
		case "done":
			glyph, tone, word = "✓", 3, "done"
		case "partial":
			glyph, tone, word = "!", 8, "partial"
		case "failed":
			glyph, tone, word = "✗", 5, "failed"
		}
		rightPlain := fmt.Sprintf("%s · %s", timeStr, word)
		if it.Kind == ActivitySubagent && it.ToolsDone > 0 {
			rightPlain = fmt.Sprintf("%d tools · %s", it.ToolsDone, rightPlain)
		}
		clk := it.StartedClock
		if clk == "" && !it.Started.IsZero() {
			clk = it.Started.Format("15:04:05")
		}
		showClock := true
		prefixPlain := fmt.Sprintf("  %s [%s] ", glyph, clk)
		if DisplayWidth(prefixPlain)+DisplayWidth(rightPlain)+10 > width {
			rightPlain = fmt.Sprintf("%s · %s", timeStr, word)
		}
		if DisplayWidth(prefixPlain)+DisplayWidth(rightPlain)+10 > width {
			rightPlain = timeStr
		}
		if DisplayWidth(prefixPlain)+DisplayWidth(rightPlain)+8 > width {
			showClock = false
			prefixPlain = fmt.Sprintf("  %s ", glyph)
		}
		reserved := DisplayWidth(prefixPlain) + DisplayWidth(rightPlain) + 1
		bodyBudget := max(4, width-reserved)
		bodyFull := it.Label
		if it.Detail != "" {
			bodyFull = bodyFull + " · " + it.Detail
		}
		bodyClipped := fit(dockText(bodyFull), bodyBudget)
		gap := max(1, width-DisplayWidth(prefixPlain)-DisplayWidth(bodyClipped)-DisplayWidth(rightPlain))
		if color {
			var row string
			if showClock {
				row = "  " + paint(glyph, tone, true) + " " + paint("["+clk+"]", 1, true) + " "
			} else {
				row = "  " + paint(glyph, tone, true) + " "
			}
			if it.Status == "running" {
				row += bodyClipped
			} else {
				row += paint(bodyClipped, 1, true)
			}
			row += strings.Repeat(" ", gap) + paint(rightPlain, tone, true)
			out = append(out, row)
		} else {
			out = append(out, fit(prefixPlain+bodyClipped+strings.Repeat(" ", gap)+rightPlain, width))
		}
	}
	if showMore && len(out) < maxRows {
		more := fit(fmt.Sprintf("  … +%d active", total-slots), width)
		out = append(out, paint(more, 1, color))
	}
	return out
}

func (t *Terminal) UpsertActivity(item ActivityItem) {
	t.stateMu.Lock()
	if item.Started.IsZero() {
		item.Started = time.Now()
	}
	if item.StartedClock == "" {
		item.StartedClock = item.Started.Format("15:04:05")
	}
	if item.Status == "" {
		item.Status = "running"
	}
	for i := range t.activities {
		if t.activities[i].Key == item.Key {
			item.Started = t.activities[i].Started
			item.StartedClock = t.activities[i].StartedClock
			t.activities[i] = item
			t.stateMu.Unlock()
			return
		}
	}
	t.activities = append(t.activities, item)
	t.stateMu.Unlock()
}

func (t *Terminal) CompleteActivity(key, status string, elapsed time.Duration) {
	t.stateMu.Lock()
	now := time.Now()
	for i := range t.activities {
		if t.activities[i].Key == key && t.activities[i].Status == "running" {
			t.activities[i].Status = status
			t.activities[i].Finished = now
			t.activities[i].ElapsedOverride = elapsed.Seconds()
			break
		}
	}
	t.stateMu.Unlock()
}

func (t *Terminal) ClearActivities() {
	t.stateMu.Lock()
	t.activities = nil
	t.stateMu.Unlock()
}
