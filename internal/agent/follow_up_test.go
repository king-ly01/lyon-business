package agent

import (
	"context"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/tools"
	"strings"
	"testing"
)

func TestFollowUpChecklistReminder(t *testing.T) {
	for _, status := range []string{"completed", "cancelled", "pending", "in_progress"} {
		got := followUpReminder([]tools.TodoItem{{Status: status}})
		active := status == "pending" || status == "in_progress"
		if strings.Contains(got, "Call update_tasks first") != active {
			t.Fatalf("%s: %q", status, got)
		}
	}
	if followUpReminder(nil) != "" {
		t.Fatal("empty checklist reminder")
	}
}
func TestPowerShellScriptEncodingPrompt(t *testing.T) {
	s := BuildSystemPrompt(t.TempDir(), "en", nil)
	for _, v := range []string{"PowerShell 5.1", ".ps1", "EF BB BF", "ASCII-only"} {
		if !strings.Contains(s, v) {
			t.Fatal(v)
		}
	}
}

func TestFollowUpReminderSentOnlyWithOpenWork(t *testing.T) {
	reply := respondChat("answer", "", nil, model.Usage{})
	srv := newFakeServer(t, reply, reply, reply)
	eng, _ := newBudgetEngine(t, 0, srv)
	eng.MaxStepOverride = 1
	eng.Todos = tools.NewTodoStore()
	for i, status := range []string{"", "in_progress", "completed"} {
		if status != "" {
			if _, err := eng.Todos.Replace([]tools.TodoItem{{Content: "original task", Status: status}}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := eng.RunTurn(context.Background(), "latest request", Hooks{}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(srv.requestBody(i)), checklistFollowUp); got != (i == 1) {
			t.Fatalf("request %d reminder=%v", i, got)
		}
	}
}
