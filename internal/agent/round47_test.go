package agent

import (
	"strings"
	"testing"

	"github.com/king-ly01/lyonex/internal/model"
	"github.com/king-ly01/lyonex/internal/store"
	"github.com/king-ly01/lyonex/internal/tools"
)

// prefixPastTool returns the index just past the n-th tool message: everything
// before it is the pruned prefix.
func prefixPastTool(msgs []model.Message, n int) int {
	seen := 0
	for i, m := range msgs {
		if m.Role != "tool" {
			continue
		}
		seen++
		if seen == n {
			return i + 1
		}
	}
	return -1
}

func contents(msgs []model.Message) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Content
	}
	return out
}

// verbatim reports whether every tool message still carries the full output.
func verbatim(msgs []model.Message, full string) bool {
	for _, m := range msgs {
		if m.Role == "tool" && m.Content != full {
			return false
		}
	}
	return true
}

// A slide-by-one cutoff rewrote the pruned prefix on every tool step, which
// expired the upstream prompt cache each time (observed: 84% -> 7.5% hits).
func TestPruneStaleToolOutputsIfLargeHoldsPrefixForEightToolSteps(t *testing.T) {
	big := strings.Repeat("x", 7000)
	msgs := []model.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "go"}}
	toolStep := func(n int) {
		call := model.ToolCall{ID: "c", Type: "function", Function: model.FunctionCall{Name: "shell", Arguments: "{}"}}
		msgs = append(msgs, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{call}})
		msgs = append(msgs, model.Message{Role: "tool", ToolCallID: "c", Content: big})
	}
	for n := 0; n < 15; n++ {
		toolStep(n)
	}
	// 15 results are past the size gate, but the 7 beyond the 8 kept ones are
	// not a full group yet: nothing is touched.
	pruneStaleToolOutputsIfLarge(msgs, 96*1024)
	for i, m := range msgs {
		if m.Role == "tool" && m.Content != big {
			t.Fatalf("tool message %d pruned before a full group of 8", i)
		}
	}
	toolStep(15)
	pruneStaleToolOutputsIfLarge(msgs, 96*1024)
	end := prefixPastTool(msgs, 8)
	if end < 0 || msgs[end-1].Content == big {
		t.Fatalf("the first 8 tool results were not compacted (end=%d)", end)
	}
	first := contents(msgs[:end])
	if !verbatim(msgs[end:], big) {
		t.Fatal("the newest 8 tool results must stay verbatim")
	}
	// Seven more tool steps: the pruned prefix is byte-identical, so the cached
	// prefix survives; only the untouched tail grows.
	for n := 16; n < 23; n++ {
		toolStep(n)
		before := contents(msgs[end:])
		pruneStaleToolOutputsIfLarge(msgs, 96*1024)
		if got := contents(msgs[:end]); strings.Join(got, "\x00") != strings.Join(first, "\x00") {
			t.Fatalf("pruned prefix moved at tool step %d", n)
		}
		if got := contents(msgs[end:]); strings.Join(got, "\x00") != strings.Join(before, "\x00") {
			t.Fatalf("tail changed at tool step %d", n)
		}
	}
	// The 8th step advances the prefix by exactly one group of 8.
	toolStep(23)
	pruneStaleToolOutputsIfLarge(msgs, 96*1024)
	next := prefixPastTool(msgs, 16)
	if got := contents(msgs[:end]); strings.Join(got, "\x00") != strings.Join(first, "\x00") {
		t.Fatal("the old prefix changed when the group advanced")
	}
	for _, m := range msgs[end:next] {
		if m.Role == "tool" && m.Content == big {
			t.Fatal("tool results 9..=16 were not compacted once the group advanced")
		}
	}
	if !verbatim(msgs[next:], big) {
		t.Fatal("the newest 8 tool results must stay verbatim after the group advanced")
	}
}

// The Go engine keeps tool pictures in its in-memory history. They carry the
// file name, only the newest four keep their bytes, and the store never does.
func TestInspectedImagesAreLabelledByPathAndBoundedInMemory(t *testing.T) {
	picture := tools.ImageAttachment{MIMEType: "image/png", Base64Data: "AAAA"}
	inspected := imageMessage("view_image", []tools.ImageAttachment{picture}, inspectedImagePath("view_image", `{"path":"shots/a.png"}`))
	if len(inspected.ContentParts) != 2 || inspected.Role != "user" {
		t.Fatalf("inspected picture = %+v", inspected)
	}
	if inspected.ContentParts[0].Text != "Attached image(s) for visual inspection: shots/a.png" {
		t.Fatalf("label = %q", inspected.ContentParts[0].Text)
	}
	if url := inspected.ContentParts[1].ImageURL.URL; url != "data:image/png;base64,AAAA" {
		t.Fatalf("url = %q", url)
	}
	// MCP output keeps its tool label; only view_image/read_file name a file.
	mcp := imageMessage("mcp__cam__shot", []tools.ImageAttachment{picture}, inspectedImagePath("mcp__cam__shot", `{"path":"a.png"}`))
	if mcp.ContentParts[0].Text != "Image output from tool mcp__cam__shot:" {
		t.Fatalf("mcp label = %q", mcp.ContentParts[0].Text)
	}
	if inspectedImagePath("read_file", `not json`) != "" || inspectedImagePath("shell", `{"path":"a.png"}`) != "" {
		t.Fatal("only a well-formed view_image/read_file call names a file")
	}

	st, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatalf("store.OpenDir: %v", err)
	}
	meta, err := st.Create(t.TempDir(), "mock-model", "inspect")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	e := &Engine{Store: st, SessionID: meta.ID, Model: "mock-model"}
	paths := []string{"a.png", "b.png", "c.png", "d.png", "e.png"}
	for _, path := range paths {
		msg := imageMessage("view_image", []tools.ImageAttachment{picture}, inspectedImagePath("view_image", `{"path":"`+path+`"}`))
		if err := e.appendPendingImages([]model.Message{msg}); err != nil {
			t.Fatalf("appendPendingImages(%s): %v", path, err)
		}
	}
	// Every picture of the turn stays in the request with its name; only the
	// newest four keep their bytes, so comparing two never reopens either.
	if len(e.Messages) != len(paths) {
		t.Fatalf("len(Messages) = %d, want %d", len(e.Messages), len(paths))
	}
	for i, path := range paths {
		msg := e.Messages[i]
		// A trimmed picture keeps its label as plain text, exactly as stored.
		label := msg.Content
		if len(msg.ContentParts) > 0 {
			label = msg.ContentParts[0].Text
		}
		if !strings.HasPrefix(label, "Attached image(s) for visual inspection: "+path) {
			t.Fatalf("message %d label = %q", i, label)
		}
		if hasImageParts(msg) != (i >= 1) {
			t.Fatalf("picture %s: carries bytes = %v, want %v", path, hasImageParts(msg), i >= 1)
		}
	}
	if got := e.Messages[0].Content; got != "Attached image(s) for visual inspection: a.png [image omitted from persisted session history]" {
		t.Fatalf("trimmed picture = %q", got)
	}
	saved, err := st.LoadMessages(meta.ID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	if len(saved) != len(paths) {
		t.Fatalf("store has %d messages, want %d", len(saved), len(paths))
	}
	for i, msg := range saved {
		if hasImageParts(msg) || strings.Contains(msg.Content, "base64") {
			t.Fatalf("stored message %d carries picture data: %+v", i, msg)
		}
		if !strings.Contains(msg.Content, "Attached image(s) for visual inspection: "+paths[i]) {
			t.Fatalf("stored message %d lost its label: %q", i, msg.Content)
		}
	}
}
