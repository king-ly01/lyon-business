package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestOrchestration(t *testing.T) {
	for _, mode := range []string{"pipeline", "parallel"} {
		t.Run(mode, func(t *testing.T) {
			fs := newFakeServer(t, respondChat("first finding", "", nil, model.Usage{}), respondChat("next finding", "", nil, model.Usage{}))
			tool := new(tools.OrchestrateTool)
			e, _ := newBudgetEngine(t, 20, fs, tool, new(tools.DelegateTool), new(tools.ReadFileTool))
			var mu sync.Mutex
			final := map[uint64]AgentState{}
			ctx := context.WithValue(context.Background(), agentStateKey{}, func(s AgentState) { mu.Lock(); final[s.ID] = s; mu.Unlock() })
			out, err := tool.Execute(ctx, []byte(`{"mode":"`+mode+`","tasks":[{"role":"explore","prompt":"inspect","model":"fast"},{"role":"audit","prompt":"review"}]}`), &tools.Env{Delegate: e.delegate})
			if err != nil || !json.Valid([]byte(out)) || len(final) != 2 || !strings.Contains(out, "next finding") {
				t.Fatalf("%v %s %+v", err, out, final)
			}
			for _, s := range final {
				if s.Status != "done" || s.Tail == "" || s.Cancel != nil || s.Role == "explore" && s.Model != "fast" {
					t.Fatalf("%+v", s)
				}
			}
			for i := range 2 {
				body := string(fs.requestBody(i))
				if strings.Contains(body, `"name":"orchestrate"`) || strings.Contains(body, `"name":"delegate"`) {
					t.Fatal("recursive tool")
				}
				if i == 1 && strings.Contains(body, "first finding") != (mode == "pipeline") {
					t.Fatalf("bad handoff: %s", body)
				}
			}
		})
	}
}
func TestChildCancel(t *testing.T) {
	var last AgentState
	ctx, h, done := observeChild(context.Background(), Hooks{}, "core", "fast", func(s AgentState) { last = s })
	h.OnToolCall(ToolCallEvent{CallID: "id", Name: "read_file"})
	if last.CurrentTool != "read_file" {
		t.Fatal(last)
	}
	h.OnToolResult(ToolOutcome{CallID: "id"})
	last.Cancel()
	done(false)
	if ctx.Err() == nil || last.Status != "cancelled" || last.ToolsDone != 1 {
		t.Fatal(last)
	}
}
