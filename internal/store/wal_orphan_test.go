package store

import (
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
)

// A turn that stopped between appending an assistant message and its first
// result leaves tool calls the next turns never answer. Recovery pairs them
// where they were issued, so the transcript stays wire-valid without a WAL.
func TestRecoverWALPairsMidHistoryOrphansInPlace(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	mustAppend(t, st, id, model.Message{Role: "system", Content: "earlier summary"})
	mustAppend(t, st, id, model.Message{Role: "user", Content: "first"})
	// "kept" was answered; "lost" never was.
	mustAppend(t, st, id, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{toolCall("kept", "read_file", `{"path":"a"}`), toolCall("lost", "write_file", `{"path":"b"}`)}})
	mustAppend(t, st, id, model.Message{Role: "tool", ToolCallID: "kept", Name: "read_file", Content: "kept result"})
	mustAppend(t, st, id, model.Message{Role: "user", Content: "second"})
	// A whole batch abandoned before any result ran, followed by a later turn.
	mustAppend(t, st, id, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{toolCall("x1", "shell", `{"command":"ls"}`), toolCall("x2", "shell", `{"command":"pwd"}`), toolCall("x1", "shell", `{"command":"ls"}`)}})
	mustAppend(t, st, id, model.Message{Role: "user", Content: "third"})
	mustAppend(t, st, id, model.Message{Role: "assistant", Content: "done"})

	msgs, entries, err := st.RecoverWAL(id)
	if err != nil {
		t.Fatalf("RecoverWAL: %v", err)
	}
	if len(entries) != 3 || entries[0].ToolCallID != "lost" || entries[1].ToolCallID != "x1" || entries[2].ToolCallID != "x2" {
		t.Fatalf("entries = %+v, want lost, x1, x2 once each in order", entries)
	}
	for _, e := range entries {
		if e.Status != WALStatusInterrupted {
			t.Errorf("entry %s status = %q, want %q", e.ToolCallID, e.Status, WALStatusInterrupted)
		}
	}
	wantRoles := []string{"system", "user", "assistant", "tool", "tool", "user", "assistant", "tool", "tool", "user", "assistant", "system"}
	if len(msgs) != len(wantRoles) {
		t.Fatalf("got %d messages, want %d: %+v", len(msgs), len(wantRoles), msgs)
	}
	for i, role := range wantRoles {
		if msgs[i].Role != role {
			t.Fatalf("message %d is %q, want %q: %+v", i, msgs[i].Role, role, msgs)
		}
	}
	// "lost" lands right after "kept", its own assistant message's result block.
	if msgs[3].ToolCallID != "kept" || msgs[3].Content != "kept result" {
		t.Errorf("kept result moved: %+v", msgs[3])
	}
	if msgs[4].ToolCallID != "lost" || msgs[4].Name != "write_file" || !msgs[4].ToolFailed || !strings.Contains(msgs[4].Content, "tool write_file did not complete before session ended.") {
		t.Errorf("lost placeholder = %+v", msgs[4])
	}
	if msgs[7].ToolCallID != "x1" || msgs[8].ToolCallID != "x2" || msgs[5].Content != "second" || msgs[6].Role != "assistant" {
		t.Errorf("abandoned batch repaired out of place: %+v", msgs[5:9])
	}
	summary := msgs[len(msgs)-1]
	if !strings.Contains(summary.Content, "3 unpaired tool call(s)") || !strings.Contains(summary.Content, "write_file (lost) interrupted") || !strings.Contains(summary.Content, "shell (x1) interrupted") {
		t.Errorf("summary = %q", summary.Content)
	}
	persisted, err := st.LoadMessages(id)
	if err != nil || !sameMessages(persisted, msgs) {
		t.Fatalf("repaired transcript not persisted: %+v, %v", persisted, err)
	}
	assertWALRemoved(t, st, id)
	if again, _, err := st.RecoverWAL(id); err != nil || !sameMessages(again, msgs) {
		t.Fatalf("second recovery changed the session: %+v, %v", again, err)
	}
}

// With a WAL present, the entries it holds describe the trailing calls while a
// mid-history call without a record still gets its placeholder in place.
func TestRecoverWALMidHistoryOrphanBesideWALEntries(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	mustAppend(t, st, id, model.Message{Role: "user", Content: "one"})
	mustAppend(t, st, id, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{toolCall("old", "shell", `{}`)}})
	mustAppend(t, st, id, model.Message{Role: "user", Content: "two"})
	mustAppend(t, st, id, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{toolCall("new", "shell", `{}`)}})
	mustRecord(t, st, id, WALEntry{ToolCallID: "new", ToolName: "shell", Status: WALStatusOK, Output: "fine"})

	msgs, entries, err := st.RecoverWAL(id)
	if err != nil || len(entries) != 1 {
		t.Fatalf("RecoverWAL: %+v, %v", entries, err)
	}
	if len(msgs) != 7 || msgs[2].ToolCallID != "old" || msgs[2].Content != "Recovered from interrupted session: tool shell did not complete before session ended." || !msgs[2].ToolFailed {
		t.Fatalf("mid-history orphan = %+v", msgs)
	}
	if msgs[5].ToolCallID != "new" || msgs[5].Content != "Recovered from interrupted session: tool shell completed before session ended.\n\nfine" || msgs[5].ToolFailed {
		t.Fatalf("WAL-recorded call = %+v", msgs)
	}
	if msgs[3].Role != "user" || msgs[6].Role != "system" || !strings.Contains(msgs[6].Content, "1 tool call(s) were recorded") {
		t.Fatalf("later turn or summary = %+v", msgs)
	}
}
