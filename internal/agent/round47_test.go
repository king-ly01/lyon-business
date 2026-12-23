package agent

import (
	"fmt"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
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

// The window is eight tool results, not sixteen messages of any role: a history
// of two batches of eight parallel results holds two assistant messages in all,
// and counting messages found nothing to compact however large it grew.
func TestPruneStaleToolOutputsIfLargeCountsToolResultsNotMessages(t *testing.T) {
	big := strings.Repeat("x", 7000)
	batch := func(msgs []model.Message, id string) []model.Message {
		calls := make([]model.ToolCall, 0, staleToolGroup)
		for i := 0; i < staleToolGroup; i++ {
			calls = append(calls, model.ToolCall{ID: fmt.Sprintf("%s-%d", id, i), Type: "function", Function: model.FunctionCall{Name: "shell", Arguments: "{}"}})
		}
		msgs = append(msgs, model.Message{Role: "assistant", ToolCalls: calls})
		for _, call := range calls {
			msgs = append(msgs, model.Message{Role: "tool", ToolCallID: call.ID, Content: big})
		}
		return msgs
	}
	msgs := []model.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "go"}}
	msgs = batch(msgs, "a")
	// One batch is the window itself: nothing is compacted, whatever the size.
	pruneStaleToolOutputsIfLarge(msgs, 1)
	if !verbatim(msgs, big) {
		t.Fatal("eight tool results alone were compacted")
	}
	msgs = batch(msgs, "b")
	// Sixteen results of 7000 bytes cross the 96 KiB gate; the first eight form
	// one group beyond the window and are compacted, the newest eight stay.
	pruneStaleToolOutputsIfLarge(msgs, 96*1024)
	end := prefixPastTool(msgs, 8)
	if end < 0 || verbatim(msgs[:end], big) {
		t.Fatalf("the first batch of eight parallel results was not compacted (end=%d)", end)
	}
	if !verbatim(msgs[end:], big) {
		t.Fatal("the newest eight tool results must stay verbatim")
	}
	// Fifteen results leave seven beyond the window, short of a group.
	msgs = []model.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "go"}}
	msgs = batch(msgs, "a")
	calls := make([]model.ToolCall, 0, staleToolGroup-1)
	for i := 0; i < staleToolGroup-1; i++ {
		calls = append(calls, model.ToolCall{ID: fmt.Sprintf("b-%d", i), Type: "function", Function: model.FunctionCall{Name: "shell", Arguments: "{}"}})
	}
	msgs = append(msgs, model.Message{Role: "assistant", ToolCalls: calls})
	for _, call := range calls {
		msgs = append(msgs, model.Message{Role: "tool", ToolCallID: call.ID, Content: big})
	}
	pruneStaleToolOutputsIfLarge(msgs, 1)
	if !verbatim(msgs, big) {
		t.Fatal("seven results beyond the window are not a group: nothing was to be compacted")
	}
}

// The cap counts pictures, not the messages carrying them: an MCP call may
// return five pictures on one message, and four is how many keep their bytes
// however they are grouped.
func TestInspectedImagesCapCountsPicturesNotMessages(t *testing.T) {
	pictures := func(n int, tag string) []tools.ImageAttachment {
		out := make([]tools.ImageAttachment, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, tools.ImageAttachment{MIMEType: "image/png", Base64Data: fmt.Sprintf("%s-%d", tag, i)})
		}
		return out
	}
	count := func(m model.Message) (parts int, urls []string) {
		for _, cp := range m.ContentParts {
			if isImagePart(cp) {
				parts++
				urls = append(urls, cp.ImageURL.URL)
			}
		}
		return parts, urls
	}
	// Five pictures on one message: the newest four keep their bytes, the
	// first loses its, and the label stays.
	e := &Engine{}
	if err := e.appendPendingImages([]model.Message{imageMessage("mcp__cam__burst", pictures(5, "one"), "")}); err != nil {
		t.Fatal(err)
	}
	parts, urls := count(e.Messages[0])
	if parts != maxRetainedImages || len(urls) != 4 || urls[0] != "data:image/png;base64,one-1" || urls[3] != "data:image/png;base64,one-4" {
		t.Fatalf("one message of five: %d pictures keep their bytes %v", parts, urls)
	}
	if e.Messages[0].ContentParts[0].Text != "Image output from tool mcp__cam__burst:" {
		t.Fatalf("label = %q", e.Messages[0].ContentParts[0].Text)
	}
	// Two then three pictures on two messages: the oldest picture of the first
	// message is the one past the cap.
	e = &Engine{}
	older := imageMessage("view_image", pictures(2, "old"), inspectedImagePath("view_image", `{"path":"old.png"}`))
	newer := imageMessage("view_image", pictures(3, "new"), inspectedImagePath("view_image", `{"path":"new.png"}`))
	if err := e.appendPendingImages([]model.Message{older, newer}); err != nil {
		t.Fatal(err)
	}
	if parts, _ := count(e.Messages[0]); parts != 1 {
		t.Fatalf("older message keeps %d pictures, want 1", parts)
	}
	if parts, _ := count(e.Messages[1]); parts != 3 {
		t.Fatalf("newer message keeps %d pictures, want 3", parts)
	}
	if e.Messages[0].ContentParts[0].Text != "Attached image(s) for visual inspection: old.png" || e.Messages[0].ContentParts[1].ImageURL.URL != "data:image/png;base64,old-1" {
		t.Fatalf("older message = %+v", e.Messages[0].ContentParts)
	}
	// A message of only text parts is never touched by the count.
	if hasImageParts(model.Message{ContentParts: []model.ContentPart{{Type: "text", Text: "label"}}}) {
		t.Fatal("a text part counted as a picture")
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
