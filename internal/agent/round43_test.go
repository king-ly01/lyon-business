package agent

import (
	"net/http"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestPostReadHandoffAndRepeatedFailure(t *testing.T) {
	first := makeToolCall("first", "read_file", `{"path":"absent"}`)
	second := makeToolCall("second", "read_file", `{"path": "absent"}`)
	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{first, second}, model.Usage{}),
		respondChat("Run: go test ./...", "", nil, model.Usage{}),
		respondChat("done", "", nil, model.Usage{}))
	e, _ := newBudgetEngine(t, 10, fs, &tools.ReadFileTool{}, &tools.ShellTool{})
	e.Perms.GrantSession(permissions.CapShell, "shell")
	var outputs []string
	result, err := e.RunTurn(t.Context(), "inspect", Hooks{OnToolResult: func(out ToolOutcome) { outputs = append(outputs, out.Output) }})
	if err != nil || result.Response != "done" || fs.callCount() != 3 {
		t.Fatalf("result=%+v err=%v messages=%+v", result, err, e.Messages)
	}
	if len(outputs) != 2 || strings.Contains(outputs[0], "[self-heal hint]") || !strings.Contains(outputs[1], "[self-heal hint]") {
		t.Fatalf("outputs %q", outputs)
	}
	if !strings.Contains(e.Messages[len(e.Messages)-2].Content, "verify real artifacts") {
		t.Fatal(e.Messages)
	}
}

func TestHandoffConditions(t *testing.T) {
	e, _ := newBudgetEngine(t, 10, newFakeServer(t), &tools.ShellTool{})
	e.Perms.GrantSession(permissions.CapShell, "shell")
	verify := makeToolCall("a", "shell", `{"command":"go test ./..."}`)
	write := makeToolCall("b", "edit_file", `{"path":"a"}`)
	for _, text := range []string{"请运行 `make`", "```powershell\ngo test\n```", "```zsh\nls\n```"} {
		var g turnGuard
		g.observeInRequestOrder(verify, &ToolOutcome{Name: "shell", Status: ToolSucceeded})
		if g.handoff(e, text) {
			t.Fatal("already verified")
		}
		g.observeInRequestOrder(write, &ToolOutcome{Name: "edit_file", Status: ToolSucceeded})
		if !g.handoff(e, text) || g.handoff(e, text) {
			t.Fatal("expected exactly one correction after edit")
		}
	}
	var blocked turnGuard
	blocked.observeInRequestOrder(verify, &ToolOutcome{Name: "shell", Status: ToolBlocked})
	if blocked.handoff(e, "Run: make") {
		t.Fatal("retried denied command")
	}
	e.PlanOnly = true
	if (&turnGuard{}).handoff(e, "Run: make") {
		t.Fatal("plan handoff")
	}
}

func TestFallbackFactsSurviveCompaction(t *testing.T) {
	fail := func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		http.Error(w, "unavailable", http.StatusInternalServerError)
	}
	server := newFakeServer(t, fail, fail)
	e := &Engine{Todos: tools.NewTodoStore(), Client: server.client(), Model: "mock-model"}
	_, err := e.Todos.Replace([]tools.TodoItem{{Content: "verify build"}, {Content: "done task", Status: "completed"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []model.ToolCall{makeToolCall("1", "write_file", `{"path":"app.go"}`), makeToolCall("2", "edit_file", `{"path":"app.go"}`), makeToolCall("3", "apply_patch", `{"patch":"*** Begin Patch\n*** Add File: next.go\n+ok\n*** End Patch"}`)} {
		e.Messages = append(e.Messages, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{tc}}, model.Message{Role: "tool", ToolCallID: tc.ID, Name: tc.Function.Name, Content: "ok"})
	}
	e.Messages = append(e.Messages, model.Message{Role: "tool", Name: "shell", ToolFailed: true, Content: "log\nL50: fatal token=private-value-123456789\n" + `{"spilled":true,"output_id":"out-1","total_lines":250,"anchor_lines":[50]}`})
	for range 2 {
		for range 5 {
			e.Messages = append(e.Messages, model.Message{Role: "user", Content: "continue"})
		}
		if _, _, err := e.Compact(t.Context()); err != nil {
			t.Fatal(err)
		}
		s := e.Messages[0].Content
		for _, want := range []string{"[open_tasks]", "verify build", "[modified_files]\napp.go\nnext.go\n[last_error]\nshell: L50: fatal", "[spilled_outputs]\nout-1 total_lines=250 anchor_lines=[50]"} {
			if !strings.Contains(s, want) {
				t.Errorf("lost %q in %s", want, s)
			}
		}
		if strings.Contains(s, "private-value") || strings.Contains(s, "done task") {
			t.Fatalf("unexpected summary %s", s)
		}
		e.Todos = tools.RestoreTodos(e.Messages)
		if got := e.Todos.List(); len(got) != 2 || got[0].Content != "verify build" {
			t.Fatalf("restored tasks: %+v", got)
		}
	}
	if server.callCount() != 2 {
		t.Fatalf("summarizer calls: %d", server.callCount())
	}
}

func TestResumeTasksIgnoresFailedReplacement(t *testing.T) {
	var history []model.Message
	for i, args := range []string{`{"todos":[{"content":"remaining"}]}`, `{"todos":[]}`} {
		call := makeToolCall("id", "update_tasks", args)
		history = append(history, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{call}}, model.Message{Role: "tool", ToolCallID: call.ID, Name: "update_tasks", ToolFailed: i == 1})
	}
	got := tools.RestoreTodos(history).List()
	if len(got) != 1 || got[0].Content != "remaining" || got[0].Priority != "medium" {
		t.Fatalf("restored: %+v", got)
	}
}
