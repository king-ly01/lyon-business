package cli

import (
	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/ui"
)

type taskRow struct {
	ID       string `json:"id"`
	Text     string `json:"text"`
	Status   string `json:"status"`
	Priority string `json:"priority"`
}

func (a *app) taskProgress() ([]taskRow, int, string) {
	return a.taskProgressOf(a.engine)
}

// taskProgressOf is taskProgress for a turn running on eng, which may have
// been parked behind a session that replaced it.
func (a *app) taskProgressOf(eng *agent.Engine) ([]taskRow, int, string) {
	if eng == nil || eng.Todos == nil {
		return nil, 0, ""
	}
	items := eng.Todos.List()
	rows := make([]taskRow, 0, len(items))
	done := 0
	var active, pending string
	for _, t := range items {
		text := a.toolDisplayOf(eng, t.Content)
		rows = append(rows, taskRow{t.ID, text, t.Status, t.Priority})
		switch t.Status {
		case "completed":
			done++
		case "in_progress":
			if active == "" {
				active = text
			}
		case "pending":
			if pending == "" {
				pending = text
			}
		}
	}
	if active == "" {
		active = pending
	}
	return rows, done, ui.TaskProgress(done, len(items), active)
}
