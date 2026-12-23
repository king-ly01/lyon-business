package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
)

func TestStreamTasksUpdated(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	calls := []model.ToolCall{
		toolCall("a", "update_tasks", `{"todos":[{"content":"inspect","status":"completed"},{"content":"verify","status":"in_progress","priority":"high"}]}`),
		toolCall("b", "read_tasks", `{}`),
		toolCall("c", "update_tasks", `{"todos":[{"content":"bad","status":"oops"}]}`),
		toolCall("d", "update_tasks", `{"todos":[]}`),
	}
	srv := newCLIChatServer(t, sseHandler("", "", calls), sseHandler("finished", "", nil))
	configureProfile(t, srv.URL(), "mock-model")
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "--plan", "-p", "inspect", "--output-format", "stream-json"})
	if code != 0 {
		t.Fatalf("%d %s %s", code, out, stderr)
	}
	var count int
	for line := range strings.Lines(out) {
		var ev struct {
			Type        string
			Tasks       []taskRow
			Done, Total int
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type != "tasks_updated" {
			continue
		}
		count++
		if count == 1 && (ev.Done != 1 || ev.Total != 2 || len(ev.Tasks) != 2 || ev.Tasks[0].ID == "" || ev.Tasks[0].Priority != "medium" || ev.Tasks[1].Text != "verify" || ev.Tasks[1].Status != "in_progress") {
			t.Fatal(line)
		}
		if count == 2 && (ev.Tasks == nil || ev.Total != 0 || ev.Done != 0) {
			t.Fatal(line)
		}
	}
	if count != 2 {
		t.Fatal(out)
	}
}
