package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

// A turn that stopped between appending an assistant message and persisting
// its results leaves calls nothing later answers. The next turn pairs them
// where they were issued, in memory and in the store, before the request.
func TestRunTurnPairsOrphanedMidHistoryCallsBeforeRequest(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	s, err := store.OpenDir(ws)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := s.Create(ws, "test", "orphan")
	if err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	reg.Register(echoTool{})
	fs := newFakeServer(t, respondChat("done", "", nil, model.Usage{}), respondChat("again", "", nil, model.Usage{}))
	history := []model.Message{
		{Role: "user", Content: "one"},
		{Role: "assistant", ToolCalls: []model.ToolCall{makeToolCall("kept", "echo", `{}`), makeToolCall("lost", "echo", `{}`)}},
		{Role: "tool", ToolCallID: "kept", Name: "echo", Content: "kept"},
		{Role: "user", Content: "two"},
		{Role: "assistant", Content: "sure"},
	}
	for _, m := range history {
		if err := s.AppendMessage(meta.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	// A reopened session carries its history and revision into the engine.
	loaded, rev, err := s.LoadMessagesWithRevision(meta.ID)
	if err != nil || len(loaded) != len(history) {
		t.Fatalf("LoadMessagesWithRevision: %d messages, %v", len(loaded), err)
	}
	e := &Engine{Client: fs.client(), Model: meta.Model, Registry: reg, Workspace: ws, Store: s, SessionID: meta.ID, Messages: loaded, StoreRevision: rev}

	res, err := e.RunTurn(t.Context(), "three", Hooks{})
	if err != nil || res == nil || res.Response != "done" {
		t.Fatalf("RunTurn: res=%+v err=%v", res, err)
	}

	var req struct {
		Messages []model.Message `json:"messages"`
	}
	if err := json.Unmarshal(fs.requestBody(0), &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	roles := make([]string, len(req.Messages))
	for i, m := range req.Messages {
		roles[i] = m.Role[0:1] + ":" + m.ToolCallID
	}
	// The placeholder follows the result block of its own assistant message,
	// ahead of the later user turn; the new prompt comes last.
	want := []string{"s:", "u:", "a:", "t:kept", "t:lost", "u:", "a:", "u:"}
	if strings.Join(roles, " ") != strings.Join(want, " ") {
		t.Fatalf("request roles = %v, want %v", roles, want)
	}
	if lost := req.Messages[4]; !strings.Contains(lost.Content, "interrupted before completion") {
		t.Errorf("placeholder = %+v", lost)
	}

	persisted, err := s.LoadMessages(meta.ID)
	if err != nil || len(persisted) != 8 {
		t.Fatalf("persisted = %+v, %v", persisted, err)
	}
	if p := persisted[3]; p.Role != "tool" || p.ToolCallID != "lost" || p.Name != "echo" || !p.ToolFailed {
		t.Errorf("placeholder not persisted in place: %+v", persisted)
	}
	if persisted[4].Role != "user" || persisted[4].Content != "two" || persisted[5].Role != "assistant" || persisted[5].Content != "sure" || persisted[7].Role != "assistant" || persisted[7].Content != "done" {
		t.Errorf("later turn changed: %+v", persisted[4:])
	}
	// A second turn finds nothing left to pair.
	if _, err := e.RunTurn(t.Context(), "four", Hooks{}); err != nil {
		t.Fatal(err)
	}
	after, err := s.LoadMessages(meta.ID)
	if err != nil || len(after) != 10 {
		t.Fatalf("second turn changed history again: %d messages, %v", len(after), err)
	}
}

func TestWithOrphanToolResults(t *testing.T) {
	placeholder := model.Message{Role: "tool", ToolCallID: "x", Name: "sh", Content: orphanedToolResult, ToolFailed: true}
	for _, tc := range []struct {
		name string
		in   []model.Message
		want []model.Message
	}{
		{
			name: "paired history is untouched",
			in: []model.Message{
				{Role: "user", Content: "q"},
				{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "a"}, {ID: "b"}}},
				{Role: "tool", ToolCallID: "a"}, {Role: "tool", ToolCallID: "b"},
			},
		},
		{
			name: "a blank call ID is not paired",
			in: []model.Message{
				{Role: "assistant", ToolCalls: []model.ToolCall{{ID: " "}}},
			},
		},
		{
			name: "a result elsewhere in the history does not answer a different call",
			in: []model.Message{
				{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "x", Function: model.FunctionCall{Name: "sh"}}}},
				{Role: "tool", ToolCallID: "other"},
				{Role: "user", Content: "next"},
				{Role: "assistant", Content: "done"},
			},
			want: []model.Message{
				{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "x", Function: model.FunctionCall{Name: "sh"}}}},
				{Role: "tool", ToolCallID: "other"},
				placeholder,
				{Role: "user", Content: "next"},
				{Role: "assistant", Content: "done"},
			},
		},
		{
			name: "two orphans are inserted at their own places",
			in: []model.Message{
				{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "x", Function: model.FunctionCall{Name: "sh"}}}},
				{Role: "user", Content: "next"},
				{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "y", Function: model.FunctionCall{Name: "sh"}}}},
			},
			want: []model.Message{
				{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "x", Function: model.FunctionCall{Name: "sh"}}}},
				placeholder,
				{Role: "user", Content: "next"},
				{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "y", Function: model.FunctionCall{Name: "sh"}}}},
				{Role: "tool", ToolCallID: "y", Name: "sh", Content: orphanedToolResult, ToolFailed: true},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := withOrphanToolResults(tc.in)
			if tc.want == nil {
				tc.want = tc.in
			}
			if len(got) != len(tc.want) || changed != (len(got) != len(tc.in)) {
				t.Fatalf("got %d messages (changed=%v), want %d", len(got), changed, len(tc.want))
			}
			for i := range got {
				if got[i].Role != tc.want[i].Role || got[i].ToolCallID != tc.want[i].ToolCallID || got[i].Content != tc.want[i].Content || got[i].Name != tc.want[i].Name || got[i].ToolFailed != tc.want[i].ToolFailed {
					t.Errorf("message %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}
