package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

// factsHistory is prunableHistory with the facts a fallback has to carry in
// front of its three bulky read_file bodies (tool call ids a, b, d): a written
// file, a spilled output, a failed shell whose error code follows "exit code 7"
// and, through e.Todos, a pending task. The bulky bodies sit at indexes 5, 8
// and 11, all before the recent split at index 12.
func factsHistory(bodyChars int) []model.Message {
	body := "HEAD<" + strings.Repeat("x", bodyChars-10) + ">TAIL"
	call := func(id, name, args string) model.Message {
		return model.Message{Role: "assistant", ToolCalls: []model.ToolCall{makeToolCall(id, name, args)}}
	}
	result := func(id, name, content string) model.Message {
		return model.Message{Role: "tool", ToolCallID: id, Name: name, Content: content}
	}
	return []model.Message{
		{Role: "user", Content: "prepare ledger"},
		{Role: "assistant", ToolCalls: []model.ToolCall{
			makeToolCall("w", "write_file", `{"path":"ledger.py"}`),
			makeToolCall("l", "read_file", `{"path":"build.log"}`),
			makeToolCall("c", "shell", `{"command":"check"}`),
			makeToolCall("a", "read_file", `{"path":"notes.txt"}`),
		}},
		result("w", "write_file", "ok"),
		result("l", "read_file", `{"spilled":true,"output_id":"out-1","total_lines":250,"anchor_lines":[50]}`),
		{Role: "tool", ToolCallID: "c", Name: "shell", ToolFailed: true, Content: "exit code 7\nERROR_R43_LEDGER"},
		result("a", "read_file", body),
		{Role: "user", Content: "continue"},
		call("b", "read_file", `{"path":"notes.txt"}`),
		result("b", "read_file", body),
		{Role: "user", Content: "and now"},
		call("d", "read_file", `{"path":"notes.txt"}`),
		result("d", "read_file", body),
		{Role: "assistant", Content: "done reading"},
		{Role: "user", Content: "thanks"},
		{Role: "assistant", Content: "welcome"},
		{Role: "user", Content: "final question"},
	}
}

type factWant struct{ label, want string }

var prunedFactWants = []factWant{
	{"open_tasks", "task-1 (pending): Verify R43 ledger"},
	{"modified_files", "ledger.py"},
	{"last_error", "shell: ERROR_R43_LEDGER"},
	{"spilled_outputs", "out-1 total_lines=250 anchor_lines=[50]"},
}

// factSectionText returns the text under [label] in content, up to the next
// section, so a hit cannot come from another part of the message.
func factSectionText(content, label string) string {
	_, rest, found := strings.Cut(content, "["+label+"]\n")
	if !found {
		return ""
	}
	section, _, _ := strings.Cut(rest, "\n[")
	return section
}

// checkFactSections fails when a wanted fact is missing from its own section
// or when the sections are stacked more than once.
func checkFactSections(t *testing.T, content string, wants []factWant) {
	t.Helper()
	for _, w := range wants {
		if section := factSectionText(content, w.label); !strings.Contains(section, w.want) {
			t.Errorf("[%s] missing %q in section %q of:\n%s", w.label, w.want, section, content)
		}
	}
	for _, label := range []string{"open_tasks", "modified_files", "last_error", "spilled_outputs"} {
		if n := strings.Count(content, "["+label+"]"); n != 1 {
			t.Errorf("[%s] appears %d times, want exactly one:\n%s", label, n, content)
		}
	}
}

// prunedFactsEngine stores factsHistory under a summarizer that always fails,
// with a pending task in the todo store.
func prunedFactsEngine(t *testing.T, chars int) (*Engine, *fakeServer, []model.Message, *store.Store, string) {
	t.Helper()
	orig := factsHistory(5000)
	st, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatalf("store.OpenDir: %v", err)
	}
	meta, err := st.Create(t.TempDir(), "mock-model", "prune-facts")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	rev, err := st.ReplaceMessages(meta.ID, orig, meta.Revision)
	if err != nil {
		t.Fatalf("ReplaceMessages: %v", err)
	}
	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		http.Error(w, "upstream failure", http.StatusInternalServerError)
	})
	e := &Engine{
		Client:           fs.client(),
		Model:            "mock-model",
		Store:            st,
		SessionID:        meta.ID,
		StoreRevision:    rev,
		Messages:         cloneMessages(orig),
		AutoCompactChars: chars,
		Todos:            tools.NewTodoStore(),
	}
	if _, err := e.Todos.Replace([]tools.TodoItem{{Content: "Verify R43 ledger"}}); err != nil {
		t.Fatalf("Todos.Replace: %v", err)
	}
	return e, fs, orig, st, meta.ID
}

func TestAutoCompactPruneKeepsFallbackFacts(t *testing.T) {
	isolateAgentTest(t)

	t.Run("pruning that fits carries the facts", func(t *testing.T) {
		const chars = 6500
		e, fs, orig, st, id := prunedFactsEngine(t, chars)
		e.maybeAutoCompact(context.Background())

		if fs.callCount() != 1 {
			t.Fatalf("summarizer calls = %d, want 1", fs.callCount())
		}
		if len(e.Messages) != len(orig)+1 || e.Messages[0].Role != "system" {
			t.Fatalf("expected one facts summary in front of the %d pruned messages:\n%+v", len(orig), e.Messages)
		}
		summary := e.Messages[0]
		checkFactSections(t, summary.Content, prunedFactWants)
		want := &model.CompactFacts{
			Tasks:     []tools.TodoItem{{ID: "task-1", Content: "Verify R43 ledger", Status: "pending", Priority: "medium"}},
			Files:     []string{"ledger.py"},
			LastError: "shell: ERROR_R43_LEDGER",
			Spills:    []string{"out-1 total_lines=250 anchor_lines=[50]"},
		}
		if !reflect.DeepEqual(summary.CompactFacts, want) {
			t.Errorf("CompactFacts = %+v, want %+v", summary.CompactFacts, want)
		}

		// Bodies a and b are pruned oldest first, d stays intact, and every
		// other message, the facts-bearing ones included, is verbatim one
		// index later.
		for i := range orig {
			got := e.Messages[i+1]
			if orig[i].ToolCallID == "a" || orig[i].ToolCallID == "b" {
				if want := fmt.Sprintf("[pruned earlier tool output (5000 chars) after summarizer failure]\n%s", TrimHeadTail(orig[i].Content, 200)); got.Content != want {
					t.Errorf("tool %s content = %q, want %q", orig[i].ToolCallID, got.Content, want)
				}
				continue
			}
			if !reflect.DeepEqual(got, orig[i]) {
				t.Errorf("message %d changed:\ngot  %+v\nwant %+v", i, got, orig[i])
			}
		}
		if estimateMessageChars(e.Messages) > chars {
			t.Errorf("chars = %d, still above the %d budget", estimateMessageChars(e.Messages), chars)
		}
		// One pruned body would not have been enough.
		if one := estimateMessageChars(orig) - messageChars(orig[5]) + messageChars(e.Messages[6]); one <= chars {
			t.Fatalf("one pruned body would already fit (%d <= %d)", one, chars)
		}

		if todos := tools.RestoreTodos(e.Messages).List(); len(todos) != 1 || todos[0].Content != "Verify R43 ledger" || todos[0].Status != "pending" {
			t.Errorf("tasks restored from the summary = %+v", todos)
		}
		loaded, err := st.LoadMessages(id)
		if err != nil {
			t.Fatalf("LoadMessages: %v", err)
		}
		if !reflect.DeepEqual(loaded, e.Messages) {
			t.Errorf("stored history differs from memory:\nstored=%+v\nmemory=%+v", loaded, e.Messages)
		}
	})

	t.Run("the summary counts toward the budget", func(t *testing.T) {
		// Without the summary two pruned bodies would leave room to spare;
		// with it they do not, so d has to be pruned as well.
		const chars = 6000
		e, _, orig, _, _ := prunedFactsEngine(t, chars)
		e.maybeAutoCompact(context.Background())

		if len(e.Messages) != len(orig)+1 || !strings.HasPrefix(e.Messages[12].Content, "[pruned earlier tool output") {
			t.Fatalf("tool d should be pruned to make room for the summary:\n%+v", e.Messages)
		}
		if estimateMessageChars(e.Messages) > chars {
			t.Errorf("chars = %d, still above the %d budget", estimateMessageChars(e.Messages), chars)
		}
		withoutSummary := estimateMessageChars(orig) - messageChars(orig[5]) - messageChars(orig[8]) + messageChars(e.Messages[6]) + messageChars(e.Messages[9])
		if withoutSummary > chars {
			t.Fatalf("two pruned bodies without the summary would not fit either (%d > %d); fixture proves nothing", withoutSummary, chars)
		}
		checkFactSections(t, e.Messages[0].Content, prunedFactWants)
	})

	t.Run("a repeat refreshes the one summary instead of stacking a stale copy", func(t *testing.T) {
		const chars = 6500
		e, fs, _, _, _ := prunedFactsEngine(t, chars)
		e.maybeAutoCompact(context.Background())
		if len(e.Messages) != 17 || e.Messages[0].Role != "system" {
			t.Fatalf("first compaction = %+v", e.Messages)
		}

		body := "HEAD<" + strings.Repeat("y", 4990) + ">TAIL"
		e.Messages = append(e.Messages,
			model.Message{Role: "user", Content: "more"},
			model.Message{Role: "assistant", ToolCalls: []model.ToolCall{makeToolCall("e", "read_file", `{"path":"notes.txt"}`)}},
			model.Message{Role: "tool", ToolCallID: "e", Name: "read_file", Content: body},
			model.Message{Role: "user", Content: "again"},
		)
		if _, err := e.Todos.Replace([]tools.TodoItem{{Content: "Verify R43 ledger", Status: "in_progress"}}); err != nil {
			t.Fatal(err)
		}
		e.maybeAutoCompact(context.Background())

		if fs.callCount() != 2 {
			t.Fatalf("summarizer calls = %d, want 2", fs.callCount())
		}
		if len(e.Messages) != 21 {
			t.Fatalf("message count = %d, want 21 (the summary is replaced, not added):\n%+v", len(e.Messages), e.Messages)
		}
		summaries := 0
		for i, m := range e.Messages {
			if m.CompactFacts == nil {
				continue
			}
			summaries++
			if i != 0 || m.Role != "system" {
				t.Errorf("facts summary at index %d (%s), want the leading system message", i, m.Role)
			}
		}
		if summaries != 1 {
			t.Fatalf("%d messages carry facts, want exactly one", summaries)
		}
		summary := e.Messages[0]
		checkFactSections(t, summary.Content, []factWant{
			{"open_tasks", "task-1 (in_progress): Verify R43 ledger"},
			{"modified_files", "ledger.py"},
			{"last_error", "shell: ERROR_R43_LEDGER"},
			{"spilled_outputs", "out-1 total_lines=250 anchor_lines=[50]"},
		})
		if !reflect.DeepEqual(summary.CompactFacts.Files, []string{"ledger.py"}) || summary.CompactFacts.LastError != "shell: ERROR_R43_LEDGER" || len(summary.CompactFacts.Spills) != 1 {
			t.Errorf("facts were duplicated or lost on repeat: %+v", summary.CompactFacts)
		}
		// Body d is pruned now; e is recent and stays intact.
		if !strings.HasPrefix(e.Messages[12].Content, "[pruned earlier tool output") || e.Messages[19].Content != body {
			t.Errorf("unexpected pruning on repeat:\n%q\n%q", e.Messages[12].Content, e.Messages[19].Content)
		}
		if estimateMessageChars(e.Messages) > chars {
			t.Errorf("chars = %d, still above the %d budget", estimateMessageChars(e.Messages), chars)
		}
	})
}

func TestRunTurnSendsFallbackFactsAfterPruning(t *testing.T) {
	isolateAgentTest(t)

	orig := factsHistory(5000)
	fs := newFakeServer(t,
		func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			http.Error(w, "summarizer 500", http.StatusInternalServerError)
		},
		respondChat("done", "", nil, model.Usage{}),
		// The pending task makes the turn guard ask once for update_tasks.
		respondChat("blocked on the ledger", "", nil, model.Usage{}),
	)
	e := &Engine{Client: fs.client(), Model: "mock-model", Messages: cloneMessages(orig), AutoCompactChars: 6500, Todos: tools.NewTodoStore()}
	if _, err := e.Todos.Replace([]tools.TodoItem{{Content: "Verify R43 ledger"}}); err != nil {
		t.Fatal(err)
	}

	res, err := e.RunTurn(context.Background(), "keep going", Hooks{})
	if err != nil || res.Response != "blocked on the ledger" {
		t.Fatalf("RunTurn = %+v, %v", res, err)
	}
	if fs.callCount() != 3 {
		t.Fatalf("model calls = %d, want 3 (failed summary + two turn steps)", fs.callCount())
	}
	// Summary, the sixteen original messages (a and b pruned, d intact), the
	// new question, the reply, the guard's follow-up and the final reply.
	if len(e.Messages) != 21 || e.Messages[0].Role != "system" ||
		!strings.HasPrefix(e.Messages[6].Content, "[pruned earlier tool output") ||
		!strings.HasPrefix(e.Messages[9].Content, "[pruned earlier tool output") ||
		e.Messages[12].Content != orig[11].Content ||
		e.Messages[17].Content != "keep going" || e.Messages[18].Content != "done" {
		t.Fatalf("unexpected history after the turn:\n%+v", e.Messages)
	}

	// Every turn request after the pruning carries the facts.
	for _, call := range []int{1, 2} {
		var req struct{ Messages []model.Message }
		if err := json.Unmarshal(fs.requestBody(call), &req); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, m := range req.Messages {
			if m.Role == "system" {
				found = true
				checkFactSections(t, m.Content, prunedFactWants)
			}
		}
		if !found {
			t.Errorf("request %d carries no fallback facts:\n%s", call, fs.requestBody(call))
		}
	}
}

func TestWithPrunedFactsRefreshesEarlierSummary(t *testing.T) {
	old := &model.CompactFacts{Tasks: []tools.TodoItem{{ID: "task-1", Content: "old task"}}, Files: []string{"old.go"}}
	fresh := &model.CompactFacts{
		Tasks:     []tools.TodoItem{{ID: "task-1", Content: "Verify R43 ledger", Status: "pending"}},
		Files:     []string{"ledger.py"},
		LastError: "shell: ERROR_R43_LEDGER",
	}
	conversation := "[Conversation summary: 3 earlier messages compacted]\n- user: start"
	recent := []model.Message{{Role: "user", Content: "final question"}, {Role: "assistant", Content: "welcome"}}

	cases := []struct {
		name    string
		summary *model.Message
		lead    string
		added   int
	}{
		{"no earlier summary", nil, fallbackFactsHeader, 1},
		{"deterministic summary keeps its text", &model.Message{Role: "system", Content: conversation + factSections(old), CompactFacts: old}, conversation, 0},
		{"model summary keeps its text", &model.Message{Role: "system", Content: "The user asked for a ledger.", CompactFacts: old}, "The user asked for a ledger.", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msgs := cloneMessages(recent)
			if tc.summary != nil {
				msgs = append([]model.Message{*tc.summary}, msgs...)
			}
			split := len(msgs) - len(recent)
			out, outSplit := withPrunedFacts(msgs, split, fresh)

			if len(out) != len(msgs)+tc.added || outSplit != split+tc.added {
				t.Fatalf("len/split = %d/%d, want %d/%d", len(out), outSplit, len(msgs)+tc.added, split+tc.added)
			}
			if out[0].Role != "system" || out[0].Content != tc.lead+factSections(fresh) || !reflect.DeepEqual(out[0].CompactFacts, fresh) {
				t.Errorf("unexpected summary: %+v", out[0])
			}
			if !reflect.DeepEqual(out[outSplit:], recent) {
				t.Errorf("recent part = %+v, want %+v", out[outSplit:], recent)
			}
			for i, m := range out[1:] {
				if m.CompactFacts != nil {
					t.Errorf("stale facts left behind at index %d", i+1)
				}
			}
			if strings.Contains(out[0].Content, "old task") || strings.Contains(out[0].Content, "old.go") {
				t.Errorf("stale facts survived the refresh:\n%s", out[0].Content)
			}
		})
	}

	if hasCompactFacts(nil) || hasCompactFacts(&model.CompactFacts{}) {
		t.Error("empty facts count as facts")
	}
	for _, f := range []*model.CompactFacts{{Files: []string{"a"}}, {Spills: []string{"b"}}, {LastError: "x"}, {Tasks: []tools.TodoItem{{Content: "t"}}}} {
		if !hasCompactFacts(f) {
			t.Errorf("hasCompactFacts(%+v) = false, want true", f)
		}
	}
}

func TestErrorAnchorMatchesUnderscoreCodes(t *testing.T) {
	for _, line := range []string{"ERROR_R43_LEDGER", "Error: missing", "make: *** [Makefile:10: build] Error 1", "FAIL_FAST", "panic: boom", "error_code=5"} {
		if !errorAnchor.MatchString(line) {
			t.Errorf("errorAnchor does not match %q", line)
		}
	}
	for _, line := range []string{"exit code 7", "errors: 3", "all good"} {
		if errorAnchor.MatchString(line) {
			t.Errorf("errorAnchor matches %q", line)
		}
	}

	// The exit line names no error; the code line after it does.
	e := &Engine{}
	facts := e.compactFacts([]model.Message{
		{Role: "assistant", ToolCalls: []model.ToolCall{makeToolCall("c", "shell", `{"command":"check"}`)}},
		{Role: "tool", ToolCallID: "c", ToolFailed: true, Content: "exit code 7\nERROR_R43_LEDGER\nmake: *** [Makefile:10: build] Error 1"},
	})
	if facts.LastError != "shell: ERROR_R43_LEDGER" {
		t.Errorf("LastError = %q, want the first error line", facts.LastError)
	}
}
