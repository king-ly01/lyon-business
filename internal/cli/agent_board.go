package cli

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/ui"
)

type boardRow struct {
	agent.AgentState
	updated time.Time
}
type agentBoard struct {
	mu                      sync.Mutex
	rows                    []boardRow
	selected                int
	inspect, detail, closed bool
}

func (a *app) currentBoard() *agentBoard {
	a.activeTurnMu.Lock()
	defer a.activeTurnMu.Unlock()
	return a.board
}
func (b *agentBoard) update(s agent.AgentState) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	r := boardRow{s, time.Now()}
	for i := range b.rows {
		if b.rows[i].ID == s.ID {
			b.rows[i] = r
			return
		}
	}
	b.rows = append(b.rows, r)
}
func (b *agentBoard) key(k ui.KeyEvent) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || len(b.rows) == 0 || k.Kind == ui.KeyCtrlC {
		return false
	}
	if k.Kind == ui.KeyCtrlA {
		b.inspect = !b.inspect
		b.detail = false
		return true
	}
	if !b.inspect {
		return false
	}
	switch k.Kind {
	case ui.KeyUp:
		b.selected = max(0, b.selected-1)
	case ui.KeyDown:
		b.selected = min(len(b.rows)-1, b.selected+1)
	case ui.KeyEnter:
		b.detail = !b.detail
	case ui.KeyEsc:
		if b.detail {
			b.detail = false
		} else {
			b.inspect = false
		}
	case ui.KeyRune:
		if cancel := b.rows[b.selected].Cancel; k.Rune == 'x' && cancel != nil {
			cancel()
		}
	}
	return true
}
func (b *agentBoard) draw(t *ui.Terminal, closing bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if closing {
		b.closed = true
		t.ShowAgentBoard(nil)
		return
	}
	if len(b.rows) == 0 {
		return
	}
	running, done := 0, 0
	for _, r := range b.rows {
		switch r.Status {
		case "running":
			running++
		case "done":
			done++
		}
	}
	if running == 0 && !b.inspect {
		t.ShowAgentBoard(nil)
		return
	}
	_, height := t.Size()
	limit := min(6, max(1, height-6))
	if b.detail {
		limit = max(1, limit-2)
	}
	hint := "Ctrl+A 看板"
	if b.inspect {
		hint = "↑↓ Enter  x:取消  Esc"
	}
	lines := []string{fmt.Sprintf("Agents · %d running · %d done  [%s]", running, done, hint)}
	start := max(0, len(b.rows)-limit)
	if b.inspect {
		start = max(0, b.selected-limit+1)
	}
	for i := start; i < min(len(b.rows), start+limit); i++ {
		r := b.rows[i]
		branch := "├─"
		if i == len(b.rows)-1 {
			branch = "└─"
		}
		if b.inspect && i == b.selected {
			branch = "▶ "
		}
		icon := "✓"
		elapsed := r.Elapsed
		if r.Status == "running" {
			elapsed += time.Since(r.updated)
			icon = string([]rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")[int(elapsed/(125*time.Millisecond))%10])
		} else if r.Status != "done" {
			icon = "×"
		}
		phase := r.CurrentTool
		if phase == "" {
			phase = r.Phase
		}
		lines = append(lines, fmt.Sprintf("%s %s %s   %.28s   %s   %d tools · %.1fs", branch, icon, r.Role, activityText(r.Model), activityText(phase), r.ToolsDone, elapsed.Seconds()))
		actStatus := r.Status
		if actStatus != "running" && actStatus != "done" {
			actStatus = "failed"
		}
		tailSnip := ""
		if tailFields := strings.Fields(r.Tail); len(tailFields) > 0 {
			tailSnip = activityText(strings.Join(tailFields, " "))
		}
		detail := ui.FormatToolMarquee(phase, "", 32)
		if tailSnip != "" {
			detail = detail + " · " + tailSnip
		}
		item := ui.ActivityItem{
			Key:             fmt.Sprintf("agent:%d", r.ID),
			Kind:            ui.ActivitySubagent,
			Label:           fmt.Sprintf("Agent:%s (%s)", r.Role, activityText(r.Model)),
			Detail:          detail,
			ToolsDone:       r.ToolsDone,
			Status:          actStatus,
			ElapsedOverride: elapsed.Seconds(),
		}
		if actStatus != "running" {
			item.Finished = time.Now()
		}
		t.UpsertActivity(item)
	}
	if b.detail {
		r := b.rows[b.selected]
		lines = append(lines, fmt.Sprintf("#%d · %s · %s", r.ID, r.Status, r.Phase), activityText(strings.Join(strings.Fields(r.Tail), " ")))
	}
	t.ShowAgentBoard(lines)
}
