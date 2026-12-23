package agent

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestMidTurnCompactBytesHTTP500(t *testing.T) {
	pressure := makeToolCall("pressure", "big_output", `{}`)
	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{pressure}, model.Usage{}),
		func(w http.ResponseWriter, _ *http.Request, body []byte) {
			if !strings.Contains(string(body), "Summarize this conversation history") {
				t.Error("expected a summarization request after the large tool result")
			}
			http.Error(w, "unavailable", http.StatusInternalServerError)
		},
		respondChat("done", "", nil, model.Usage{}),
	)
	e, _ := newBudgetEngine(t, 10, fs, &oversizedOutputTool{output: strings.Repeat("x", 2049)})
	e.CompactBytesOverride = 2048
	e.MaxStepOverride = 2
	e.Todos = tools.NewTodoStore()
	if _, err := e.Todos.Replace([]tools.TodoItem{{Content: "Verify R43 ledger"}}); err != nil {
		t.Fatal(err)
	}
	e.Messages = []model.Message{
		{Role: "user", Content: "prepare ledger"},
		{Role: "assistant", ToolCalls: []model.ToolCall{
			makeToolCall("write", "write_file", `{"path":"ledger.py"}`),
			makeToolCall("log", "read_file", `{"path":"build.log"}`),
			makeToolCall("check", "shell", `{"command":"check"}`),
		}},
		{Role: "tool", ToolCallID: "write", Content: "ok"},
		{Role: "tool", ToolCallID: "log", Content: `{"spilled":true,"output_id":"out-1"}`},
		{Role: "tool", ToolCallID: "check", ToolFailed: true, Content: "exit code 7\nERROR_R43_LEDGER"},
	}
	result, err := e.RunTurn(t.Context(), "continue", Hooks{})
	if err != nil || result.Response != "done" {
		t.Fatalf("turn result=%v err=%v", result, err)
	}
	var req struct{ Messages []model.Message }
	if err := json.Unmarshal(fs.requestBody(2), &req); err != nil {
		t.Fatal(err)
	}
	for _, m := range req.Messages {
		if (m.Role != "system" && m.Role != "user") || !strings.Contains(m.Content, "[open_tasks]") {
			continue
		}
		for label, want := range map[string]string{
			"open_tasks": "Verify R43 ledger", "modified_files": "ledger.py",
			"last_error": "ERROR_R43_LEDGER", "spilled_outputs": "out-1",
		} {
			_, rest, found := strings.Cut(m.Content, "["+label+"]\n")
			section, _, _ := strings.Cut(rest, "\n[")
			if !found || !strings.Contains(section, want) {
				t.Errorf("[%s] missing %q in %q", label, want, section)
			}
		}
		return
	}
	t.Fatal("no fallback in the next model request")
}
