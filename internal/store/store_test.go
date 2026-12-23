package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/model"
)

// newTestStore opens a store isolated in temporary XDG directories.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	st, err := Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return st
}

func newTestSession(t *testing.T, st *Store) string {
	t.Helper()
	meta, err := st.Create(t.TempDir(), "test-model", "wal test")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return meta.ID
}

func walFile(st *Store, id string) string {
	return filepath.Join(st.dir, id+walSuffix)
}

// writeRawWAL writes a WAL file verbatim to simulate foreign or damaged content.
func writeRawWAL(t *testing.T, st *Store, id, content string) {
	t.Helper()
	if err := os.WriteFile(walFile(st, id), []byte(content), 0o600); err != nil {
		t.Fatalf("write WAL: %v", err)
	}
}

func mustRecord(t *testing.T, st *Store, id string, entry WALEntry) {
	t.Helper()
	if err := st.RecordWAL(id, entry); err != nil {
		t.Fatalf("RecordWAL %s: %v", entry.ToolCallID, err)
	}
}

func mustAppend(t *testing.T, st *Store, id string, msg model.Message) {
	t.Helper()
	if err := st.AppendMessage(id, msg); err != nil {
		t.Fatalf("AppendMessage %s: %v", msg.Role, err)
	}
}

func assertNoTempFiles(t *testing.T, st *Store) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(st.dir, ".tmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("temporary files left behind: %v", matches)
	}
}

func assertFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", filepath.Base(path), err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != want {
		t.Fatalf("%s has mode %v, want %v", filepath.Base(path), info.Mode().Perm(), want)
	}
}

func assertWALRemoved(t *testing.T, st *Store, id string) {
	t.Helper()
	if _, err := os.Stat(walFile(st, id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WAL for %s still present: %v", id, err)
	}
	if entries, err := st.ReadWAL(id); err != nil || entries != nil {
		t.Fatalf("ReadWAL after removal: %+v, %v", entries, err)
	}
}

func transcriptFile(st *Store, id string) string {
	return filepath.Join(st.dir, id+".jsonl")
}

// readSnapshot returns the bytes of a transcript and of index.json, so a
// test can prove a rejected write changed neither.
func readSnapshot(t *testing.T, st *Store, id string) (transcript, index []byte) {
	t.Helper()
	transcript, err := os.ReadFile(transcriptFile(st, id))
	if err != nil {
		t.Fatal(err)
	}
	index, err = os.ReadFile(st.indexPath())
	if err != nil {
		t.Fatal(err)
	}
	return transcript, index
}

func assertUnchanged(t *testing.T, st *Store, id string, transcript, index []byte) {
	t.Helper()
	gotTranscript, gotIndex := readSnapshot(t, st, id)
	if !bytes.Equal(gotTranscript, transcript) || !bytes.Equal(gotIndex, index) {
		t.Fatalf("rejected write changed files:\n transcript same=%v\n index same=%v", bytes.Equal(gotTranscript, transcript), bytes.Equal(gotIndex, index))
	}
	assertNoTempFiles(t, st)
}

func assertRevision(t *testing.T, st *Store, id string, want int64) {
	t.Helper()
	meta, err := st.Get(id)
	if err != nil {
		t.Fatalf("Get %s: %v", id, err)
	}
	if meta.Revision != want {
		t.Fatalf("%s: revision = %d, want %d", id, meta.Revision, want)
	}
}

func toolCall(id, name, args string) model.ToolCall {
	return model.ToolCall{ID: id, Type: "function", Function: model.FunctionCall{Name: name, Arguments: args}}
}

func sameMessages(a, b []model.Message) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Role != y.Role || x.Content != y.Content || x.ToolCallID != y.ToolCallID || x.Name != y.Name || len(x.ToolCalls) != len(y.ToolCalls) {
			return false
		}
		for j := range x.ToolCalls {
			if x.ToolCalls[j].ID != y.ToolCalls[j].ID || x.ToolCalls[j].Function != y.ToolCalls[j].Function {
				return false
			}
		}
	}
	return true
}

const (
	runningResult = "Recovered from interrupted session: tool shell was running when session ended (possible partial side effects)."
	missingResult = "Recovered from interrupted session: tool unknown_tool did not complete before session ended."
)

func TestSessionPersistence(t *testing.T) {
	st := newTestStore(t)

	meta, err := st.Create("/tmp/ws", "gpt-4o", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := st.AppendMessage(meta.ID, model.Message{Role: "user", Content: "Fix the build error in main.go"}); err != nil {
		t.Fatalf("AppendMessage user: %v", err)
	}
	if err := st.AppendMessage(meta.ID, model.Message{Role: "assistant", Content: "Looking at main.go..."}); err != nil {
		t.Fatalf("AppendMessage assistant: %v", err)
	}

	msgs, err := st.LoadMessages(meta.ID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Content != "Fix the build error in main.go" {
		t.Fatalf("unexpected messages: %+v", msgs)
	}

	list, err := st.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("List: %v, len=%d", err, len(list))
	}
	if list[0].MessageCount != 2 || list[0].Title != "Fix the build error in main.go" {
		t.Errorf("unexpected meta: %+v", list[0])
	}

	// ReplaceMessages for /compact, checked against the revision just loaded.
	_, rev, err := st.LoadMessagesWithRevision(meta.ID)
	if err != nil || rev != 3 {
		t.Fatalf("LoadMessagesWithRevision: %v, revision %d, want 3 (create + 2 appends)", err, rev)
	}
	if newRev, err := st.ReplaceMessages(meta.ID, []model.Message{{Role: "user", Content: "[Compacted Summary] Fixed main.go"}}, rev); err != nil || newRev != rev+1 {
		t.Fatalf("ReplaceMessages: revision %d, %v", newRev, err)
	}
	msgs2, err := st.LoadMessages(meta.ID)
	if err != nil || len(msgs2) != 1 {
		t.Fatalf("after compact: %v, len=%d", err, len(msgs2))
	}
	if list, _ := st.List(); len(list) != 1 || list[0].MessageCount != 1 {
		t.Fatalf("index not updated by ReplaceMessages: %+v", list)
	}
}

func TestSessionRevisionJSONShape(t *testing.T) {
	newTestStore(t)
	// omitempty keeps an index.json written before the field existed readable,
	// and such an entry reads as revision 0.
	data, err := json.Marshal(SessionMeta{ID: "s", Title: "t", CreatedAt: time.Unix(1, 0), UpdatedAt: time.Unix(1, 0)})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "revision") {
		t.Fatalf("zero revision serialized: %s", data)
	}
	if strings.Contains(string(data), "total_usage") {
		t.Fatalf("nil total_usage serialized: %s", data)
	}
	data, err = json.Marshal(SessionMeta{ID: "s", Revision: 3, TotalUsage: &model.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"revision":3`) || !strings.Contains(string(data), `"total_usage":{"prompt_tokens":10,"cached_tokens":0,"completion_tokens":5,"reasoning_tokens":0,"total_tokens":15}`) {
		t.Fatalf("revision or total_usage missing from %s", data)
	}
	var legacy SessionMeta
	if err := json.Unmarshal([]byte(`{"id":"s","message_count":4}`), &legacy); err != nil || legacy.Revision != 0 {
		t.Fatalf("entry without a revision: %+v, %v", legacy, err)
	}
	if ErrRevisionConflict.Error() != "session store revision conflict" {
		t.Fatalf("sentinel text: %q", ErrRevisionConflict)
	}
}

func TestRevisionMethods(t *testing.T) {
	st := newTestStore(t)
	meta, err := st.Create(t.TempDir(), "test-model", "revisions")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if meta.Revision != 1 {
		t.Fatalf("Create: revision = %d, want 1", meta.Revision)
	}
	msgs, rev, err := st.LoadMessagesWithRevision(meta.ID)
	if err != nil || msgs != nil || rev != 1 {
		t.Fatalf("fresh session: %+v, revision %d, %v", msgs, rev, err)
	}
	if data, err := os.ReadFile(st.indexPath()); err != nil || !strings.Contains(string(data), `"revision": 1`) {
		t.Fatalf("index.json lacks the revision: %s, %v", data, err)
	}

	// Every append returns one more and stores it.
	for want := int64(2); want <= 3; want++ {
		content := fmt.Sprintf("message %d", want)
		if rev, err := st.AppendMessageWithRevision(meta.ID, model.Message{Role: "user", Content: content}); err != nil || rev != want {
			t.Fatalf("AppendMessageWithRevision: revision %d, %v, want %d", rev, err, want)
		}
		msgs, rev, err = st.LoadMessagesWithRevision(meta.ID)
		if err != nil || rev != want || len(msgs) != int(want)-1 || msgs[len(msgs)-1].Content != content {
			t.Fatalf("after append %d: %d messages, revision %d, %v", want, len(msgs), rev, err)
		}
		assertRevision(t, st, meta.ID, want)
	}

	// The wrappers behave as before and move the revision too.
	if err := st.AppendMessage(meta.ID, model.Message{Role: "assistant", Content: "done"}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if loaded, err := st.LoadMessages(meta.ID); err != nil || len(loaded) != 3 {
		t.Fatalf("LoadMessages: %d messages, %v, want 3", len(loaded), err)
	}
	assertRevision(t, st, meta.ID, 4)

	// A session the index does not list reads as revision 0 and its first append returns 1.
	const ghost = "ghost"
	ghostLine, err := json.Marshal(model.Message{Role: "user", Content: "orphan"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcriptFile(st, ghost), append(ghostLine, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if msgs, rev, err = st.LoadMessagesWithRevision(ghost); err != nil || len(msgs) != 1 || rev != 0 {
		t.Fatalf("unlisted session: %d messages, revision %d, %v", len(msgs), rev, err)
	}
	if rev, err = st.AppendMessageWithRevision(ghost, model.Message{Role: "assistant", Content: "hi"}); err != nil || rev != 1 {
		t.Fatalf("first append to unlisted session: revision %d, %v", rev, err)
	}
	// Append has never added an index entry and still does not: only the transcript grows.
	if _, err := st.Get(ghost); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("append created an index entry for an unlisted session: %v", err)
	}
	if loaded, err := st.LoadMessages(ghost); err != nil || len(loaded) != 2 {
		t.Fatalf("unlisted transcript: %d messages, %v", len(loaded), err)
	}

	// A missing session is still an error, at revision 0, and so is an invalid id.
	if msgs, rev, err = st.LoadMessagesWithRevision("no-such-session"); !errors.Is(err, os.ErrNotExist) || msgs != nil || rev != 0 {
		t.Fatalf("missing session: %+v, revision %d, %v", msgs, rev, err)
	}
	for _, bad := range []string{"", "a/b", "..", `a\b`} {
		if _, rev, err := st.LoadMessagesWithRevision(bad); err == nil || rev != 0 {
			t.Errorf("LoadMessagesWithRevision(%q): revision %d, %v", bad, rev, err)
		}
		if rev, err := st.AppendMessageWithRevision(bad, model.Message{Role: "user"}); err == nil || rev != 0 {
			t.Errorf("AppendMessageWithRevision(%q): revision %d, %v", bad, rev, err)
		}
		if rev, err := st.ReplaceMessages(bad, nil, 0); err == nil || rev != 0 {
			t.Errorf("ReplaceMessages(%q): revision %d, %v", bad, rev, err)
		}
		if _, _, rev, err := st.RecoverWALWithRevision(bad); err == nil || rev != 0 {
			t.Errorf("RecoverWALWithRevision(%q): revision %d, %v", bad, rev, err)
		}
	}

	// A broken index leaves the revision unknown: the snapshot fails, plain LoadMessages does not.
	if err := os.WriteFile(st.indexPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if msgs, rev, err = st.LoadMessagesWithRevision(meta.ID); err == nil || msgs != nil || rev != 0 {
		t.Fatalf("broken index: %+v, revision %d, %v", msgs, rev, err)
	}
	if _, rev, err = st.LoadMessagesWithRevision("no-such-session"); err == nil || rev != 0 {
		t.Fatalf("broken index hid by a missing session: revision %d, %v", rev, err)
	}
	if loaded, err := st.LoadMessages(meta.ID); err != nil || len(loaded) != 3 {
		t.Fatalf("LoadMessages with a broken index: %d messages, %v", len(loaded), err)
	}
	assertNoTempFiles(t, st)
}

func TestReplaceMessagesCompareAndSwap(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	mustAppend(t, st, id, model.Message{Role: "user", Content: "go"})
	compacted := []model.Message{{Role: "user", Content: "[Compacted] went"}}

	// A matching revision rewrites the transcript and moves the revision by one.
	rev, err := st.ReplaceMessages(id, compacted, 2)
	if err != nil || rev != 3 {
		t.Fatalf("ReplaceMessages: revision %d, %v, want 3", rev, err)
	}
	if msgs, err := st.LoadMessages(id); err != nil || !sameMessages(msgs, compacted) {
		t.Fatalf("transcript after replace: %+v, %v", msgs, err)
	}
	if meta, err := st.Get(id); err != nil || meta.Revision != 3 || meta.MessageCount != 1 || meta.Title != "wal test" {
		t.Fatalf("index after replace: %+v, %v", meta, err)
	}
	if data, err := os.ReadFile(st.indexPath()); err != nil || !strings.Contains(string(data), `"revision": 3`) {
		t.Fatalf("index.json lacks the new revision: %s, %v", data, err)
	}
	assertFileMode(t, transcriptFile(st, id), 0o600)
	assertFileMode(t, st.indexPath(), 0o600)

	// A stale or ahead-of-time revision is rejected before any file is touched.
	transcript, index := readSnapshot(t, st, id)
	for _, expected := range []int64{2, 9, -1} {
		got, err := st.ReplaceMessages(id, []model.Message{{Role: "user", Content: "stale"}}, expected)
		if !errors.Is(err, ErrRevisionConflict) {
			t.Fatalf("ReplaceMessages(…, %d): %v, want ErrRevisionConflict", expected, err)
		}
		if want := fmt.Sprintf("session store revision conflict: got 3, want %d", expected); err.Error() != want {
			t.Errorf("conflict text = %q, want %q", err, want)
		}
		if got != 0 {
			t.Errorf("conflict returned revision %d", got)
		}
	}
	assertUnchanged(t, st, id, transcript, index)
	assertRevision(t, st, id, 3)

	// An entry saved before revisions existed reads as 0, and that is the only thing it accepts.
	var list []SessionMeta
	if err := json.Unmarshal(index, &list); err != nil || len(list) != 1 {
		t.Fatalf("parse index: %v, %+v", err, list)
	}
	list[0].Revision = 0
	legacy, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.indexPath(), append(legacy, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, rev, err := st.LoadMessagesWithRevision(id); err != nil || rev != 0 {
		t.Fatalf("legacy entry: revision %d, %v, want 0", rev, err)
	}
	if _, err := st.ReplaceMessages(id, compacted, 3); !errors.Is(err, ErrRevisionConflict) || err.Error() != "session store revision conflict: got 0, want 3" {
		t.Fatalf("legacy entry with a stale token: %v", err)
	}
	if rev, err := st.ReplaceMessages(id, compacted, 0); err != nil || rev != 1 {
		t.Fatalf("legacy entry with token 0: revision %d, %v, want 1", rev, err)
	}
	assertRevision(t, st, id, 1)
	assertNoTempFiles(t, st)
}

func TestReplaceMessagesMissingSessionCompareAndSwap(t *testing.T) {
	st := newTestStore(t)
	other := newTestSession(t, st)
	msgs := []model.Message{{Role: "user", Content: "orphan"}}
	_, index := readSnapshot(t, st, other)

	// A session the index does not list has revision 0; any other token is a conflict.
	rev, err := st.ReplaceMessages("orphan", msgs, 1)
	if !errors.Is(err, ErrRevisionConflict) || rev != 0 {
		t.Fatalf("unlisted session with token 1: revision %d, %v", rev, err)
	}
	if err.Error() != "session store revision conflict: session missing (got 0, want 1)" {
		t.Errorf("conflict text = %q", err)
	}
	if _, err := os.Stat(transcriptFile(st, "orphan")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected replace created a transcript: %v", err)
	}
	if got, _ := os.ReadFile(st.indexPath()); !bytes.Equal(got, index) {
		t.Fatalf("rejected replace changed index.json: %s", got)
	}
	assertNoTempFiles(t, st)

	// Token 0 creates the session at revision 1, as ReplaceMessages always did.
	if rev, err = st.ReplaceMessages("orphan", msgs, 0); err != nil || rev != 1 {
		t.Fatalf("unlisted session with token 0: revision %d, %v, want 1", rev, err)
	}
	if meta, err := st.Get("orphan"); err != nil || meta.Revision != 1 || meta.MessageCount != 1 || meta.Title != "New Session" {
		t.Fatalf("created entry: %+v, %v", meta, err)
	}
	if _, err := st.ReplaceMessages("orphan", msgs, 0); !errors.Is(err, ErrRevisionConflict) || err.Error() != "session store revision conflict: got 1, want 0" {
		t.Fatalf("second replace with token 0: %v", err)
	}
	if _, err := st.ReplaceMessages("orphan", msgs, 1); err != nil {
		t.Fatalf("second replace with token 1: %v", err)
	}

	// A listed session whose transcript is gone keeps its index revision as the token.
	id := newTestSession(t, st)
	if err := os.Remove(transcriptFile(st, id)); err != nil {
		t.Fatal(err)
	}
	if loaded, rev, err := st.LoadMessagesWithRevision(id); !errors.Is(err, os.ErrNotExist) || loaded != nil || rev != 0 {
		t.Fatalf("gone transcript: %+v, revision %d, %v", loaded, rev, err)
	}
	if _, err := st.ReplaceMessages(id, msgs, 2); !errors.Is(err, ErrRevisionConflict) || err.Error() != "session store revision conflict: got 1, want 2" {
		t.Fatalf("gone transcript with a stale token: %v", err)
	}
	if _, err := os.Stat(transcriptFile(st, id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected replace recreated the transcript: %v", err)
	}
	if rev, err := st.ReplaceMessages(id, msgs, 1); err != nil || rev != 2 {
		t.Fatalf("gone transcript with token 1: revision %d, %v, want 2", rev, err)
	}
	if n := countTranscriptLines(t, transcriptFile(st, id)); n != 1 {
		t.Fatalf("recreated transcript has %d lines, want 1", n)
	}

	// A broken index is read first: the error surfaces and the transcript is untouched.
	transcript, _ := readSnapshot(t, st, id)
	if err := os.WriteFile(st.indexPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReplaceMessages(id, msgs, 2); err == nil || errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("ReplaceMessages with a broken index: %v", err)
	}
	if got, _ := os.ReadFile(transcriptFile(st, id)); !bytes.Equal(got, transcript) {
		t.Fatalf("broken index let the transcript be rewritten: %q", got)
	}
	if broken, _ := os.ReadFile(st.indexPath()); string(broken) != "{" {
		t.Fatalf("broken index was overwritten: %q", broken)
	}
	assertNoTempFiles(t, st)
}

func TestReplaceMessagesConcurrentCompareAndSwap(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	mustAppend(t, st, id, model.Message{Role: "user", Content: "go"})
	_, rev, err := st.LoadMessagesWithRevision(id)
	if err != nil {
		t.Fatal(err)
	}

	// Every writer read the same revision; the lock lets exactly one of them win.
	const writers = 8
	results := make([]error, writers)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, results[i] = st.ReplaceMessages(id, []model.Message{{Role: "user", Content: fmt.Sprintf("writer %d", i)}}, rev)
		}(i)
	}
	wg.Wait()

	conflict := fmt.Sprintf("session store revision conflict: got %d, want %d", rev+1, rev)
	winners := 0
	for i, err := range results {
		switch {
		case err == nil:
			winners++
		case errors.Is(err, ErrRevisionConflict) && err.Error() == conflict:
		default:
			t.Fatalf("writer %d: %v", i, err)
		}
	}
	if winners != 1 {
		t.Fatalf("%d writers succeeded, want 1: %v", winners, results)
	}
	msgs, err := st.LoadMessages(id)
	if err != nil || len(msgs) != 1 || !strings.HasPrefix(msgs[0].Content, "writer ") {
		t.Fatalf("transcript after the race: %+v, %v", msgs, err)
	}
	assertRevision(t, st, id, rev+1)

	// The winner's revision is the token the next writer needs.
	if _, err := st.ReplaceMessages(id, msgs, rev); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale token after the race: %v", err)
	}
	if got, err := st.ReplaceMessages(id, msgs, rev+1); err != nil || got != rev+2 {
		t.Fatalf("fresh token after the race: revision %d, %v", got, err)
	}
	assertNoTempFiles(t, st)
}

func TestListOrdersByUpdatedAtRegardlessOfPins(t *testing.T) {
	st := newTestStore(t)
	pinned := SessionMeta{ID: newTestSession(t, st), UpdatedAt: time.Unix(1, 0)}
	middle := SessionMeta{ID: newTestSession(t, st), UpdatedAt: time.Unix(2, 0)}
	newest := SessionMeta{ID: newTestSession(t, st), UpdatedAt: time.Unix(3, 0)}
	if err := config.SavePinned([]string{pinned.ID}); err != nil {
		t.Fatalf("SavePinned: %v", err)
	}

	// Write directly because saveIndexLocked sorts before writing.
	data, err := json.Marshal([]SessionMeta{pinned, newest, middle})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.indexPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	checkOrder := func(first, second string) {
		t.Helper()
		got, err := st.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(got) != 3 || got[0].ID != first || got[1].ID != second || got[2].ID != pinned.ID {
			t.Fatalf("List = %+v, want IDs [%s %s %s]", got, first, second, pinned.ID)
		}
	}
	checkOrder(newest.ID, middle.ID)
	if err := st.UpdateModel(middle.ID, "new-model"); err != nil {
		t.Fatalf("UpdateModel: %v", err)
	}
	checkOrder(middle.ID, newest.ID)
}

func TestUpdateModel(t *testing.T) {
	st := newTestStore(t)
	first, err := st.Create("/tmp/ws", "old-model", "switch me")
	if err != nil {
		t.Fatalf("Create first: %v", err)
	}
	mustAppend(t, st, first.ID, model.Message{Role: "user", Content: "keep this message"})
	if err := st.AppendMessage(first.ID, model.Message{Role: "assistant", Content: "ok"}); err != nil {
		t.Fatalf("AppendMessage assistant: %v", err)
	}
	// A newer session starts first in the list until the switch refreshes UpdatedAt.
	second, err := st.Create("/tmp/ws", "other-model", "newer session")
	if err != nil {
		t.Fatalf("Create second: %v", err)
	}
	if list, _ := st.List(); len(list) != 2 || list[0].ID != second.ID {
		t.Fatalf("setup order: %+v", list)
	}
	transcript, err := os.ReadFile(filepath.Join(st.dir, first.ID+".jsonl"))
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}

	before := time.Now().UTC()
	if err := st.UpdateModel(first.ID, "new-model"); err != nil {
		t.Fatalf("UpdateModel: %v", err)
	}
	after := time.Now().UTC()

	got, err := st.Get(first.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Model != "new-model" || got.MessageCount != 2 || got.Title != "switch me" || got.WorkDir != "/tmp/ws" {
		t.Errorf("meta after UpdateModel = %+v", got)
	}
	if got.UpdatedAt.Before(before) || got.UpdatedAt.After(after) {
		t.Errorf("UpdatedAt %v not refreshed between %v and %v", got.UpdatedAt, before, after)
	}
	if list, _ := st.List(); len(list) != 2 || list[0].ID != first.ID || list[0].Model != "new-model" || list[1].ID != second.ID || list[1].Model != "other-model" {
		t.Errorf("List after UpdateModel = %+v, want %s first", list, first.ID)
	}
	assertFileMode(t, st.indexPath(), 0o600)
	assertNoTempFiles(t, st)

	// The switch is persisted in index.json and leaves the transcript alone.
	data, err := os.ReadFile(st.indexPath())
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	var parsed []SessionMeta
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("parse index: %v", err)
	}
	if len(parsed) != 2 || parsed[0].ID != first.ID || parsed[0].Model != "new-model" || parsed[1].Model != "other-model" {
		t.Errorf("index.json = %+v", parsed)
	}
	if again, err := os.ReadFile(filepath.Join(st.dir, first.ID+".jsonl")); err != nil || string(again) != string(transcript) {
		t.Errorf("transcript changed by UpdateModel: %q (err=%v)", again, err)
	}
	if msgs, err := st.LoadMessages(first.ID); err != nil || len(msgs) != 2 || msgs[0].Content != "keep this message" {
		t.Errorf("messages after UpdateModel = %+v, %v", msgs, err)
	}

	// Idempotent, and the second session is untouched.
	if err := st.UpdateModel(first.ID, "new-model"); err != nil {
		t.Fatalf("repeat UpdateModel: %v", err)
	}
	if other, err := st.Get(second.ID); err != nil || other.Model != "other-model" || other.MessageCount != 0 {
		t.Errorf("second session changed: %+v, %v", other, err)
	}

	for _, bad := range []string{"", "a/b", `a\b`, "..", "a..b"} {
		if err := st.UpdateModel(bad, "x"); err == nil {
			t.Errorf("UpdateModel accepted id %q", bad)
		}
	}
	for _, missing := range []string{"no-such-session", first.ID[:len(first.ID)-1]} {
		if err := st.UpdateModel(missing, "x"); err == nil || !errors.Is(err, os.ErrNotExist) {
			t.Errorf("UpdateModel(%q) = %v, want os.ErrNotExist (prefix must not match)", missing, err)
		}
	}
	if list, err := st.List(); err != nil || len(list) != 2 || list[0].Model != "new-model" || list[1].Model != "other-model" {
		t.Errorf("rejected updates changed the index: %+v, %v", list, err)
	}
	if ents, err := os.ReadDir(st.dir); err != nil || len(ents) != 4 {
		t.Errorf("store directory has %d entries, want 4 (index + 2 transcripts + lock file): %v", len(ents), err)
	}
	assertFileMode(t, filepath.Join(st.dir, ".lock"), 0o600)

	// A broken index surfaces the read error and writes nothing.
	indexData := data
	if err := os.WriteFile(st.indexPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateModel(second.ID, "x"); err == nil {
		t.Fatal("UpdateModel with a broken index succeeded")
	}
	if broken, _ := os.ReadFile(st.indexPath()); string(broken) != "{" {
		t.Errorf("broken index was overwritten: %q", broken)
	}
	if err := os.WriteFile(st.indexPath(), indexData, 0o600); err != nil {
		t.Fatal(err)
	}
	assertNoTempFiles(t, st)
}

func TestWALEntryJSONShape(t *testing.T) {
	newTestStore(t)
	if WALStatusRunning != "running" || WALStatusOK != "ok" || WALStatusError != "error" {
		t.Fatalf("unexpected status values: %q %q %q", WALStatusRunning, WALStatusOK, WALStatusError)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	minimal, err := json.Marshal(WALEntry{ToolCallID: "c1", ToolName: "shell", Status: WALStatusRunning, UpdatedAt: at})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"tool_call_id":"c1","tool_name":"shell","status":"running","updated_at":"2026-01-02T03:04:05Z"}`; string(minimal) != want {
		t.Fatalf("minimal JSON:\n got %s\nwant %s", minimal, want)
	}

	full, err := json.Marshal(WALEntry{ToolCallID: "c1", ToolName: "shell", Args: `{"command":"ls"}`, Status: WALStatusError, Output: "out", Error: "boom", UpdatedAt: at})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"tool_call_id":"c1","tool_name":"shell","args":"{\"command\":\"ls\"}","status":"error","output":"out","error":"boom","updated_at":"2026-01-02T03:04:05Z"}`
	if string(full) != want {
		t.Fatalf("full JSON:\n got %s\nwant %s", full, want)
	}

	var back WALEntry
	if err := json.Unmarshal(full, &back); err != nil {
		t.Fatal(err)
	}
	if back.ToolCallID != "c1" || back.ToolName != "shell" || back.Args != `{"command":"ls"}` || back.Status != WALStatusError || back.Output != "out" || back.Error != "boom" || !back.UpdatedAt.Equal(at) {
		t.Fatalf("round trip mismatch: %+v", back)
	}
}

func TestRecordWALCollapseAndRead(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)

	before := time.Now().UTC()
	mustRecord(t, st, id, WALEntry{ToolCallID: "a", ToolName: "shell", Args: `{"command":"ls"}`, Status: WALStatusRunning})
	after := time.Now().UTC()

	entries, err := st.ReadWAL(id)
	if err != nil || len(entries) != 1 {
		t.Fatalf("ReadWAL: %v, %+v", err, entries)
	}
	got := entries[0]
	if got.ToolCallID != "a" || got.ToolName != "shell" || got.Args != `{"command":"ls"}` || got.Status != WALStatusRunning || got.Output != "" || got.Error != "" {
		t.Fatalf("unexpected entry: %+v", got)
	}
	if got.UpdatedAt.Before(before) || got.UpdatedAt.After(after) {
		t.Fatalf("UpdatedAt %v not defaulted to now between %v and %v", got.UpdatedAt, before, after)
	}
	if _, offset := got.UpdatedAt.Zone(); offset != 0 {
		t.Fatalf("UpdatedAt not in UTC: %v", got.UpdatedAt)
	}

	// A second call keeps first-seen order; finishing the first omits name and args.
	mustRecord(t, st, id, WALEntry{ToolCallID: "b", ToolName: "read_file", Args: `{"path":"x"}`, Status: WALStatusRunning})
	mustRecord(t, st, id, WALEntry{ToolCallID: "a", Status: WALStatusOK, Output: "a.txt"})
	entries, err = st.ReadWAL(id)
	if err != nil || len(entries) != 2 {
		t.Fatalf("ReadWAL: %v, %+v", err, entries)
	}
	if a := entries[0]; a.ToolCallID != "a" || a.ToolName != "shell" || a.Args != `{"command":"ls"}` || a.Status != WALStatusOK || a.Output != "a.txt" || a.UpdatedAt.Before(got.UpdatedAt) {
		t.Fatalf("first entry not updated in place: %+v", a)
	}
	if b := entries[1]; b.ToolCallID != "b" || b.ToolName != "read_file" || b.Args != `{"path":"x"}` || b.Status != WALStatusRunning {
		t.Fatalf("second entry moved or changed: %+v", b)
	}

	// An explicit UpdatedAt is kept.
	at := time.Date(2025, 5, 6, 7, 8, 9, 0, time.UTC)
	mustRecord(t, st, id, WALEntry{ToolCallID: "b", Status: WALStatusError, Error: "boom", UpdatedAt: at})
	entries, err = st.ReadWAL(id)
	if err != nil || len(entries) != 2 || !entries[1].UpdatedAt.Equal(at) || entries[1].Status != WALStatusError || entries[1].Error != "boom" || entries[1].ToolName != "read_file" || entries[1].Args != `{"path":"x"}` {
		t.Fatalf("explicit UpdatedAt or preserved fields lost: %+v, %v", entries, err)
	}

	// The file holds exactly one current line per entry.
	data, err := os.ReadFile(walFile(st, id))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("WAL has %d lines, want 2: %q", len(lines), data)
	}
	for i, line := range lines {
		var e WALEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil || e.ToolCallID != entries[i].ToolCallID || e.Status != entries[i].Status {
			t.Fatalf("line %d = %q does not match %+v: %v", i, line, entries[i], err)
		}
	}
	assertNoTempFiles(t, st)
}

func TestReadWALIgnoresBadLines(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)

	if entries, err := st.ReadWAL(id); err != nil || entries != nil {
		t.Fatalf("missing WAL: %+v, %v", entries, err)
	}
	writeRawWAL(t, st, id, "")
	if entries, err := st.ReadWAL(id); err != nil || entries != nil {
		t.Fatalf("empty WAL: %+v, %v", entries, err)
	}
	writeRawWAL(t, st, id, "\n\n   \n{not json}\n[1,2]\n{\"tool_call_id\":\"\",\"tool_name\":\"x\",\"status\":\"ok\"}\n{\"tool_call_id\":\"y\",\"status\":5}\n")
	if entries, err := st.ReadWAL(id); err != nil || entries != nil {
		t.Fatalf("WAL with only unusable lines: %+v, %v", entries, err)
	}

	const a1 = `{"tool_call_id":"a","tool_name":"shell","args":"{\"c\":1}","status":"running","updated_at":"2026-01-01T00:00:00Z"}`
	const b1 = `{"tool_call_id":"b","tool_name":"read","status":"running","updated_at":"2026-01-01T00:00:01Z"}`
	const a2 = `{"tool_call_id":"a","status":"ok","output":"done","updated_at":"2026-01-01T00:00:02Z"}`
	const c1 = `{"tool_call_id":"c","tool_name":"w","status":"ok","updated_at":"2026-01-01T00:00:03Z"}`
	// Bad lines between good ones, a duplicate collapsed to the latest at its first position, and a final line without a newline.
	writeRawWAL(t, st, id, "{corrupt}\n"+a1+"\n\n"+b1+"\n"+a2+"\n"+c1)
	entries, err := st.ReadWAL(id)
	if err != nil || len(entries) != 3 {
		t.Fatalf("ReadWAL: %v, %+v", err, entries)
	}
	if a := entries[0]; a.ToolCallID != "a" || a.ToolName != "shell" || a.Args != `{"c":1}` || a.Status != WALStatusOK || a.Output != "done" || !a.UpdatedAt.Equal(time.Date(2026, 1, 1, 0, 0, 2, 0, time.UTC)) {
		t.Fatalf("duplicate not collapsed to latest with name/args preserved: %+v", a)
	}
	if b := entries[1]; b.ToolCallID != "b" || b.ToolName != "read" || b.Status != WALStatusRunning {
		t.Fatalf("entry order changed: %+v", entries)
	}
	if c := entries[2]; c.ToolCallID != "c" || c.ToolName != "w" || c.Status != WALStatusOK || !c.UpdatedAt.Equal(time.Date(2026, 1, 1, 0, 0, 3, 0, time.UTC)) {
		t.Fatalf("last line without newline not parsed: %+v", c)
	}

	// A truncated tail is dropped without losing what precedes it.
	writeRawWAL(t, st, id, a1+"\n"+`{"tool_call_id":"b","tool_name":"re`)
	entries, err = st.ReadWAL(id)
	if err != nil || len(entries) != 1 || entries[0].ToolCallID != "a" || entries[0].Status != WALStatusRunning {
		t.Fatalf("truncated tail: %+v, %v", entries, err)
	}

	// Recording rewrites a clean file that drops the bad lines.
	writeRawWAL(t, st, id, "{corrupt}\n"+a1+"\n")
	mustRecord(t, st, id, WALEntry{ToolCallID: "z", ToolName: "x", Status: WALStatusOK, UpdatedAt: time.Date(2026, 1, 1, 0, 0, 4, 0, time.UTC)})
	data, err := os.ReadFile(walFile(st, id))
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"); len(lines) != 2 {
		t.Fatalf("WAL not rewritten cleanly: %q", data)
	}
	var first, last WALEntry
	_ = json.Unmarshal([]byte(strings.Split(string(data), "\n")[0]), &first)
	_ = json.Unmarshal([]byte(strings.Split(string(data), "\n")[1]), &last)
	if first.ToolCallID != "a" || first.Status != WALStatusRunning || first.Args != `{"c":1}` || last.ToolCallID != "z" || last.Status != WALStatusOK {
		t.Fatalf("unexpected rewritten entries: %+v, %+v", first, last)
	}
}

func TestWALValidation(t *testing.T) {
	st := newTestStore(t)
	for _, id := range []string{"", "a/b", `a\b`, "..", "a..b", "./x"} {
		if err := st.RecordWAL(id, WALEntry{ToolCallID: "c", ToolName: "t", Status: WALStatusOK}); err == nil {
			t.Errorf("RecordWAL accepted id %q", id)
		}
		if entries, err := st.ReadWAL(id); err == nil || entries != nil {
			t.Errorf("ReadWAL accepted id %q: %+v, %v", id, entries, err)
		}
		if err := st.ClearWAL(id); err == nil {
			t.Errorf("ClearWAL accepted id %q", id)
		}
		if msgs, entries, err := st.RecoverWAL(id); err == nil || msgs != nil || entries != nil {
			t.Errorf("RecoverWAL accepted id %q: %+v, %+v, %v", id, msgs, entries, err)
		}
		if err := st.AppendMessage(id, model.Message{Role: "user", Content: "x"}); err == nil {
			t.Errorf("AppendMessage accepted id %q", id)
		}
		if _, err := st.LoadMessages(id); err == nil {
			t.Errorf("LoadMessages accepted id %q", id)
		}
		if _, err := st.ReplaceMessages(id, nil, 0); err == nil {
			t.Errorf("ReplaceMessages accepted id %q", id)
		}
	}
	if ents, err := os.ReadDir(st.dir); err != nil || len(ents) != 0 {
		t.Fatalf("rejected ids touched the store directory: %v, %v", ents, err)
	}

	id := newTestSession(t, st)
	for name, entry := range map[string]WALEntry{
		"no id":              {ToolName: "t", Status: WALStatusOK},
		"blank id":           {ToolCallID: "  ", ToolName: "t", Status: WALStatusOK},
		"no status":          {ToolCallID: "c", ToolName: "t"},
		"bad status":         {ToolCallID: "c", ToolName: "t", Status: "pending"},
		"interrupted status": {ToolCallID: "c", ToolName: "t", Status: WALStatusInterrupted},
		"no name":            {ToolCallID: "c", Status: WALStatusOK},
	} {
		if err := st.RecordWAL(id, entry); err == nil {
			t.Errorf("%s: accepted %+v", name, entry)
		}
	}
	if entries, err := st.ReadWAL(id); err != nil || entries != nil {
		t.Fatalf("rejected entries were written: %+v, %v", entries, err)
	}
	if _, err := os.Stat(walFile(st, id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WAL file created for rejected entries: %v", err)
	}

	// Once a named entry exists, updates may omit the name.
	mustRecord(t, st, id, WALEntry{ToolCallID: "c", ToolName: "shell", Status: WALStatusRunning})
	mustRecord(t, st, id, WALEntry{ToolCallID: "c", Status: WALStatusOK})
	if entries, err := st.ReadWAL(id); err != nil || len(entries) != 1 || entries[0].ToolName != "shell" {
		t.Fatalf("name not preserved on update: %+v, %v", entries, err)
	}
}

func TestWALFilesArePrivateAndAtomic(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	session := filepath.Join(st.dir, id+".jsonl")

	mustRecord(t, st, id, WALEntry{ToolCallID: "a", ToolName: "shell", Status: WALStatusRunning})
	assertFileMode(t, walFile(st, id), 0o600)
	mustRecord(t, st, id, WALEntry{ToolCallID: "a", Status: WALStatusOK, Output: "done"})
	assertFileMode(t, walFile(st, id), 0o600)

	mustAppend(t, st, id, model.Message{Role: "user", Content: "hi"})
	assertFileMode(t, session, 0o600)
	assertFileMode(t, st.indexPath(), 0o600)
	_, rev, err := st.LoadMessagesWithRevision(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReplaceMessages(id, []model.Message{{Role: "user", Content: "replaced"}}, rev); err != nil {
		t.Fatal(err)
	}
	assertFileMode(t, session, 0o600)
	assertFileMode(t, st.indexPath(), 0o600)
	assertNoTempFiles(t, st)

	// A WAL left by a failure is overwritten atomically, not appended to.
	writeRawWAL(t, st, id, "garbage\n")
	mustRecord(t, st, id, WALEntry{ToolCallID: "b", ToolName: "read_file", Status: WALStatusRunning})
	data, err := os.ReadFile(walFile(st, id))
	if err != nil || strings.Count(string(data), "\n") != 1 || strings.HasPrefix(string(data), "garbage") {
		t.Fatalf("WAL not rewritten atomically: %q, %v", data, err)
	}
	assertNoTempFiles(t, st)
}

func TestRecordWALConcurrent(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	const n = 16

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			call := fmt.Sprintf("call_%02d", i)
			if err := st.RecordWAL(id, WALEntry{ToolCallID: call, ToolName: "shell", Args: fmt.Sprintf(`{"i":%d}`, i), Status: WALStatusRunning}); err != nil {
				t.Errorf("RecordWAL start %s: %v", call, err)
				return
			}
			if _, err := st.ReadWAL(id); err != nil {
				t.Errorf("ReadWAL during recording: %v", err)
			}
			if err := st.RecordWAL(id, WALEntry{ToolCallID: call, Status: WALStatusOK, Output: "done " + call}); err != nil {
				t.Errorf("RecordWAL end %s: %v", call, err)
			}
		}(i)
	}
	wg.Wait()

	entries, err := st.ReadWAL(id)
	if err != nil || len(entries) != n {
		t.Fatalf("ReadWAL: %v, len=%d", err, len(entries))
	}
	seen := make(map[string]bool, n)
	for _, e := range entries {
		if e.Status != WALStatusOK || e.ToolName != "shell" || e.Args == "" || e.Output != "done "+e.ToolCallID || e.UpdatedAt.IsZero() {
			t.Errorf("lost update: %+v", e)
		}
		seen[e.ToolCallID] = true
	}
	if len(seen) != n {
		t.Fatalf("duplicates after concurrent recording: %d unique ids", len(seen))
	}
	data, err := os.ReadFile(walFile(st, id))
	if err != nil || strings.Count(string(data), "\n") != n {
		t.Fatalf("WAL lines: %q, %v", data, err)
	}
	assertNoTempFiles(t, st)
}

func TestStoreCrossProcessLock(t *testing.T) {
	const (
		workers = 6
		lines   = 5
	)
	if os.Getenv("LYONEX_TEST_FLOCK_WORKER") != "" {
		lockWorker(t, lines)
		return
	}

	st := newTestStore(t)
	shared := []string{newTestSession(t, st), newTestSession(t, st)}
	type child struct {
		cmd *exec.Cmd
		out *bytes.Buffer
	}
	children := make([]child, 0, workers)
	for w := 0; w < workers; w++ {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStoreCrossProcessLock$")
		cmd.Env = append(os.Environ(),
			fmt.Sprintf("LYONEX_TEST_FLOCK_WORKER=%d", w),
			"LYONEX_TEST_FLOCK_DIR="+st.dir,
			"LYONEX_TEST_FLOCK_SHARED="+strings.Join(shared, " "),
		)
		c := child{cmd: cmd, out: &bytes.Buffer{}}
		cmd.Stdout, cmd.Stderr = c.out, c.out
		if err := cmd.Start(); err != nil {
			t.Fatalf("start worker %d: %v", w, err)
		}
		children = append(children, c)
	}
	for i, c := range children {
		if err := c.cmd.Wait(); err != nil {
			t.Errorf("worker %d: %v\n%s", i, err, c.out.String())
		}
	}

	list, err := st.List()
	if err != nil || len(list) != workers+len(shared) {
		t.Fatalf("List: %d sessions, want %d: %v %+v", len(list), workers+len(shared), err, list)
	}
	titles := make(map[string]bool, len(list))
	for _, m := range list {
		titles[m.Title] = true
	}
	for w := 0; w < workers; w++ {
		if title := fmt.Sprintf("worker %d", w); !titles[title] {
			t.Errorf("index lacks session %q: %+v", title, list)
		}
	}

	data, err := os.ReadFile(st.indexPath())
	if err != nil {
		t.Fatal(err)
	}
	var parsed []SessionMeta
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("parse index: %v", err)
	}
	if len(parsed) != len(list) {
		t.Errorf("index.json holds %d entries, want %d", len(parsed), len(list))
	}
	for _, m := range list {
		want := lines
		for _, id := range shared {
			if m.ID == id {
				want = lines * workers
			}
		}
		if m.MessageCount != want {
			t.Errorf("%s: MessageCount = %d, want %d", m.Title, m.MessageCount, want)
		}
		if n := countTranscriptLines(t, filepath.Join(st.dir, m.ID+".jsonl")); n != want {
			t.Errorf("%s: transcript has %d lines, want %d", m.Title, n, want)
		}
	}

	// Every worker appended each of its lines exactly once to every shared session.
	for _, id := range shared {
		msgs, err := st.LoadMessages(id)
		if err != nil {
			t.Fatal(err)
		}
		seen := make(map[string]bool, len(msgs))
		for _, m := range msgs {
			seen[m.Content] = true
		}
		for w := 0; w < workers; w++ {
			for i := 0; i < lines; i++ {
				if line := fmt.Sprintf("worker %d line %d", w, i); !seen[line] {
					t.Errorf("session %s lost %q", id, line)
				}
			}
		}
	}
	assertNoTempFiles(t, st)
}

// lockWorker is the child half of TestStoreCrossProcessLock: it creates its
// own session and appends lines user messages to it and to every shared session.
func lockWorker(t *testing.T, lines int) {
	t.Helper()
	w, err := strconv.Atoi(os.Getenv("LYONEX_TEST_FLOCK_WORKER"))
	if err != nil {
		t.Fatal(err)
	}
	dir := os.Getenv("LYONEX_TEST_FLOCK_DIR")
	st, err := OpenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(dir, "test", fmt.Sprintf("worker %d", w))
	if err != nil {
		t.Fatal(err)
	}
	ids := append(strings.Fields(os.Getenv("LYONEX_TEST_FLOCK_SHARED")), meta.ID)
	for i := 0; i < lines; i++ {
		for _, id := range ids {
			if err := st.AppendMessage(id, model.Message{Role: "user", Content: fmt.Sprintf("worker %d line %d", w, i)}); err != nil {
				t.Fatalf("append to %s: %v", id, err)
			}
		}
	}
}

// countTranscriptLines counts the non-blank lines of a session JSONL file.
func countTranscriptLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func TestClearWAL(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	other := newTestSession(t, st)

	if err := st.ClearWAL(id); err != nil {
		t.Fatalf("ClearWAL of missing WAL: %v", err)
	}
	mustRecord(t, st, id, WALEntry{ToolCallID: "a", ToolName: "shell", Status: WALStatusRunning})
	mustRecord(t, st, other, WALEntry{ToolCallID: "b", ToolName: "read_file", Status: WALStatusRunning})
	if err := st.ClearWAL(id); err != nil {
		t.Fatalf("ClearWAL: %v", err)
	}
	assertWALRemoved(t, st, id)
	if err := st.ClearWAL(id); err != nil {
		t.Fatalf("second ClearWAL: %v", err)
	}
	if entries, err := st.ReadWAL(other); err != nil || len(entries) != 1 {
		t.Fatalf("other session's WAL affected: %+v, %v", entries, err)
	}
}

func TestWALUnreadable(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	mustAppend(t, st, id, model.Message{Role: "user", Content: "hi"})
	if err := os.Mkdir(walFile(st, id), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReadWAL(id); err == nil {
		t.Fatal("ReadWAL of a directory succeeded")
	}
	if err := st.RecordWAL(id, WALEntry{ToolCallID: "a", ToolName: "shell", Status: WALStatusRunning}); err == nil {
		t.Fatal("RecordWAL over a directory succeeded")
	}
	if msgs, entries, err := st.RecoverWAL(id); err == nil || msgs != nil || entries != nil {
		t.Fatalf("RecoverWAL of a directory: %+v, %+v, %v", msgs, entries, err)
	}
	if msgs, err := st.LoadMessages(id); err != nil || len(msgs) != 1 {
		t.Fatalf("transcript changed by failed recovery: %+v, %v", msgs, err)
	}
}

func TestRecoverWALWithoutWAL(t *testing.T) {
	// dangling leaves an assistant reply whose two calls never got a result and no WAL.
	dangling := func(t *testing.T, st *Store) string {
		t.Helper()
		id := newTestSession(t, st)
		mustAppend(t, st, id, model.Message{Role: "user", Content: "hi"})
		mustAppend(t, st, id, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{toolCall("a", "shell", `{}`), toolCall("b", "read_file", `{"path":"notes.txt"}`)}})
		return id
	}
	wantTail := []model.Message{
		{Role: "tool", ToolCallID: "a", Name: "shell", Content: "Recovered from interrupted session: tool shell did not complete before session ended."},
		{Role: "tool", ToolCallID: "b", Name: "read_file", Content: "Recovered from interrupted session: tool read_file did not complete before session ended."},
		{Role: "system", Content: "Recovered from an interrupted session. 2 unpaired tool call(s) were awaiting approval or interrupted before execution:\n- shell (a) interrupted\n- read_file (b) interrupted"},
	}

	t.Run("dangling calls are repaired without a WAL", func(t *testing.T) {
		st := newTestStore(t)
		id := dangling(t, st)
		before, err := st.LoadMessages(id)
		if err != nil {
			t.Fatal(err)
		}

		msgs, entries, err := st.RecoverWAL(id)
		if err != nil || len(entries) != 2 || len(msgs) != 5 {
			t.Fatalf("RecoverWAL: %d entries, %d messages, %v", len(entries), len(msgs), err)
		}
		for i, want := range []WALEntry{{ToolCallID: "a", ToolName: "shell", Status: WALStatusInterrupted}, {ToolCallID: "b", ToolName: "read_file", Status: WALStatusInterrupted}} {
			if got := entries[i]; got.ToolCallID != want.ToolCallID || got.ToolName != want.ToolName || got.Status != want.Status || got.Args != "" || got.Output != "" || got.Error != "" {
				t.Errorf("entry %d = %+v, want %+v", i, got, want)
			}
		}
		if !sameMessages(msgs[:2], before) || !sameMessages(msgs[2:], wantTail) {
			t.Fatalf("repaired transcript:\n got %+v\nwant tail %+v", msgs, wantTail)
		}
		if persisted, err := st.LoadMessages(id); err != nil || !sameMessages(persisted, msgs) {
			t.Fatalf("repaired transcript not persisted: %+v, %v", persisted, err)
		}
		if meta, err := st.Get(id); err != nil || meta.MessageCount != 5 || meta.Revision != 4 || meta.Title != "wal test" {
			t.Fatalf("index not updated: %+v, %v", meta, err)
		}
		if _, err := os.Stat(walFile(st, id)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("recovery without a WAL created one: %v", err)
		}
		assertNoTempFiles(t, st)
	})

	t.Run("a clean session is left alone", func(t *testing.T) {
		st := newTestStore(t)
		id := newTestSession(t, st)
		mustAppend(t, st, id, model.Message{Role: "user", Content: "hi"})
		mustAppend(t, st, id, model.Message{Role: "assistant", Content: "hello"})
		before, err := os.ReadFile(filepath.Join(st.dir, id+".jsonl"))
		if err != nil {
			t.Fatal(err)
		}

		msgs, entries, err := st.RecoverWAL(id)
		if err != nil || entries != nil || len(msgs) != 2 || msgs[1].Content != "hello" {
			t.Fatalf("RecoverWAL on a clean session: %+v, %+v, %v", msgs, entries, err)
		}
		if after, err := os.ReadFile(filepath.Join(st.dir, id+".jsonl")); err != nil || string(after) != string(before) {
			t.Errorf("clean transcript rewritten: %q (err=%v)", after, err)
		}
	})

	t.Run("an empty or corrupt WAL does not hide dangling calls", func(t *testing.T) {
		for _, content := range []string{"", "{corrupt}\n"} {
			st := newTestStore(t)
			id := dangling(t, st)
			writeRawWAL(t, st, id, content)

			msgs, entries, err := st.RecoverWAL(id)
			if err != nil || len(entries) != 2 || len(msgs) != 5 || !sameMessages(msgs[2:], wantTail) {
				t.Fatalf("RecoverWAL with WAL %q: %+v, %+v, %v", content, msgs, entries, err)
			}
			assertWALRemoved(t, st, id)
		}
	})

	t.Run("recovery is idempotent", func(t *testing.T) {
		st := newTestStore(t)
		id := dangling(t, st)
		first, entries, err := st.RecoverWAL(id)
		if err != nil || len(entries) != 2 {
			t.Fatalf("first recovery: %+v, %+v, %v", first, entries, err)
		}
		again, entries, err := st.RecoverWAL(id)
		if err != nil || entries != nil || !sameMessages(again, first) {
			t.Fatalf("second recovery changed the session: %+v, %+v, %v", again, entries, err)
		}
		if persisted, err := st.LoadMessages(id); err != nil || !sameMessages(persisted, first) {
			t.Fatalf("persisted transcript diverged: %+v, %v", persisted, err)
		}
	})

	t.Run("a missing session is still missing", func(t *testing.T) {
		st := newTestStore(t)
		msgs, entries, err := st.RecoverWAL("no-such-session")
		if !errors.Is(err, os.ErrNotExist) || msgs != nil || entries != nil {
			t.Fatalf("RecoverWAL without WAL or session: %+v, %+v, %v", msgs, entries, err)
		}
	})
}

func TestRecoverWALEmptyWAL(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	mustAppend(t, st, id, model.Message{Role: "user", Content: "hi"})
	before, err := st.LoadMessages(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"", "\n \n{corrupt}\n"} {
		writeRawWAL(t, st, id, content)
		msgs, entries, err := st.RecoverWAL(id)
		if err != nil || entries != nil || !sameMessages(msgs, before) {
			t.Fatalf("RecoverWAL with WAL %q: %+v, %+v, %v", content, msgs, entries, err)
		}
		assertWALRemoved(t, st, id)
	}

	// An empty WAL next to a session that was never created just disappears.
	writeRawWAL(t, st, "ghost", "")
	msgs, entries, err := st.RecoverWAL("ghost")
	if err != nil || entries != nil || msgs != nil {
		t.Fatalf("RecoverWAL empty WAL without session: %+v, %+v, %v", msgs, entries, err)
	}
	assertWALRemoved(t, st, "ghost")
	if _, err := os.Stat(filepath.Join(st.dir, "ghost.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty WAL recovery created a session file: %v", err)
	}
}

func TestRecoverWALMissingSession(t *testing.T) {
	st := newTestStore(t)
	mustRecord(t, st, "ghost", WALEntry{ToolCallID: "a", ToolName: "shell", Args: `{"command":"ls"}`, Status: WALStatusRunning})

	msgs, entries, err := st.RecoverWAL("ghost")
	if err != nil || len(entries) != 1 || entries[0].ToolCallID != "a" || entries[0].Status != WALStatusRunning || entries[0].ToolName != "shell" || entries[0].Args != `{"command":"ls"}` {
		t.Fatalf("entries: %+v, %v", entries, err)
	}
	if len(msgs) != 1 || msgs[0].Role != "system" || !strings.Contains(msgs[0].Content, "shell (a) running") {
		t.Fatalf("messages: %+v", msgs)
	}
	assertWALRemoved(t, st, "ghost")
	persisted, err := st.LoadMessages("ghost")
	if err != nil || !sameMessages(persisted, msgs) {
		t.Fatalf("summary not persisted: %+v, %v", persisted, err)
	}
	meta, err := st.Get("ghost")
	if err != nil || meta.MessageCount != 1 || meta.UpdatedAt.IsZero() {
		t.Fatalf("missing recovery metadata: %+v, %v", meta, err)
	}
	if msgs, entries, err := st.RecoverWAL("ghost"); err != nil || entries != nil || !sameMessages(msgs, persisted) {
		t.Fatalf("second recovery changed the session: %+v, %+v, %v", msgs, entries, err)
	}
}

func TestRecoverWALRepairsTrailingCalls(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	mustAppend(t, st, id, model.Message{Role: "user", Content: "run the task"})
	mustAppend(t, st, id, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
		toolCall("ok_call", "shell", `{"command":"make"}`),
		toolCall("empty_call", "read_file", `{"path":"notes.txt"}`),
		toolCall("err_call", "write_file", `{"path":"out.txt"}`),
		toolCall("run_call", "shell", "{\n  \"command\": \"sleep 10\"\n}"),
		toolCall("missing_call", "unknown_tool", `{"x":1}`),
	}})
	original, err := st.LoadMessages(id)
	if err != nil || len(original) != 2 {
		t.Fatalf("setup: %v, %+v", err, original)
	}

	// The engine records a start, then an end that omits name and args.
	start := func(call, name, args string) {
		mustRecord(t, st, id, WALEntry{ToolCallID: call, ToolName: name, Args: args, Status: WALStatusRunning})
	}
	start("ok_call", "shell", `{"command":"make"}`)
	mustRecord(t, st, id, WALEntry{ToolCallID: "ok_call", Status: WALStatusOK, Output: "wrote 3 lines"})
	start("empty_call", "read_file", `{"path":"notes.txt"}`)
	mustRecord(t, st, id, WALEntry{ToolCallID: "empty_call", Status: WALStatusOK})
	start("err_call", "write_file", `{"path":"out.txt"}`)
	mustRecord(t, st, id, WALEntry{ToolCallID: "err_call", Status: WALStatusError, Error: "exit status 1", Output: "partial\noutput"})
	start("run_call", "shell", "{\n  \"command\": \"sleep 10\"\n}")
	pending, err := st.ReadWAL(id)
	if err != nil || len(pending) != 4 {
		t.Fatalf("setup WAL: %v, %+v", err, pending)
	}

	since := time.Now().UTC()
	msgs, entries, err := st.RecoverWAL(id)
	if err != nil || len(entries) != 4 || len(msgs) != 8 {
		t.Fatalf("RecoverWAL: %d entries, %d messages, %v", len(entries), len(msgs), err)
	}
	if !sameMessages(msgs[:2], original) {
		t.Fatalf("existing messages changed: %+v", msgs[:2])
	}
	want := []model.Message{
		{Role: "tool", ToolCallID: "ok_call", Name: "shell", Content: "Recovered from interrupted session: tool shell completed before session ended.\n\nwrote 3 lines"},
		{Role: "tool", ToolCallID: "empty_call", Name: "read_file", Content: "Recovered from interrupted session: tool read_file completed before session ended (no output)."},
		{Role: "tool", ToolCallID: "err_call", Name: "write_file", Content: "Recovered from interrupted session: tool write_file failed before session ended.\n\nError: exit status 1\n\nOutput: partial\noutput"},
		{Role: "tool", ToolCallID: "run_call", Name: "shell", Content: runningResult},
		{Role: "tool", ToolCallID: "missing_call", Name: "unknown_tool", Content: missingResult},
	}
	if !sameMessages(msgs[2:7], want) {
		t.Fatalf("repaired tool results:\n got %+v\nwant %+v", msgs[2:7], want)
	}
	if entries[0].Status != WALStatusOK || entries[1].Status != WALStatusOK || entries[2].Status != WALStatusError || entries[3].Status != WALStatusRunning || entries[3].ToolName != "shell" || entries[2].ToolName != "write_file" {
		t.Fatalf("returned entries: %+v", entries)
	}

	summary := msgs[7]
	if summary.Role != "system" {
		t.Fatalf("last message is %q, want the system summary", summary.Role)
	}
	lines := strings.Split(summary.Content, "\n")
	if len(lines) != 5 {
		t.Fatalf("summary should have a header and one line per entry: %q", summary.Content)
	}
	if lines[0] != "Recovered from an interrupted session. 4 tool call(s) were recorded before it ended:" {
		t.Fatalf("summary header: %q", lines[0])
	}
	for _, want := range []string{
		`- shell (ok_call) ok; args: {"command":"make"}; output: wrote 3 lines`,
		`- read_file (empty_call) ok; args: {"path":"notes.txt"}`,
		`- write_file (err_call) error; args: {"path":"out.txt"}; error: exit status 1; output: partial output`,
		`- shell (run_call) running; args: { "command": "sleep 10" }`,
	} {
		if !containsLine(lines, want) {
			t.Errorf("summary lacks %q: %q", want, summary.Content)
		}
	}

	assertWALRemoved(t, st, id)
	persisted, err := st.LoadMessages(id)
	if err != nil || !sameMessages(persisted, msgs) {
		t.Fatalf("repaired transcript not persisted: %+v, %v", persisted, err)
	}
	list, err := st.List()
	if err != nil || len(list) != 1 || list[0].MessageCount != 8 || list[0].UpdatedAt.Before(since) || list[0].Title != "wal test" {
		t.Fatalf("index not updated (count/time) or title changed: %+v, %v", list, err)
	}
	assertNoTempFiles(t, st)
}

func containsLine(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}

func TestRecoverWALTrailingOnly(t *testing.T) {
	t.Run("answered calls are left alone", func(t *testing.T) {
		st := newTestStore(t)
		id := newTestSession(t, st)
		mustAppend(t, st, id, model.Message{Role: "user", Content: "go"})
		mustAppend(t, st, id, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{toolCall("a", "shell", `{"command":"ls"}`), toolCall("b", "shell", `{"command":"make"}`)}})
		mustAppend(t, st, id, model.Message{Role: "tool", ToolCallID: "a", Name: "shell", Content: "already answered"})
		mustRecord(t, st, id, WALEntry{ToolCallID: "a", ToolName: "shell", Args: `{"command":"ls"}`, Status: WALStatusOK, Output: "done"})
		mustRecord(t, st, id, WALEntry{ToolCallID: "b", ToolName: "shell", Args: `{"command":"make"}`, Status: WALStatusRunning})

		msgs, entries, err := st.RecoverWAL(id)
		if err != nil || len(entries) != 2 || len(msgs) != 5 {
			t.Fatalf("RecoverWAL: %d entries, %d messages, %v", len(entries), len(msgs), err)
		}
		if msgs[2].Content != "already answered" || msgs[3].Role != "tool" || msgs[3].ToolCallID != "b" || msgs[3].Content != runningResult {
			t.Fatalf("wrong calls repaired: %+v", msgs[2:4])
		}
		if !strings.Contains(msgs[4].Content, "shell (a) ok") || !strings.Contains(msgs[4].Content, "shell (b) running") {
			t.Fatalf("summary must list every entry: %q", msgs[4].Content)
		}
		assertWALRemoved(t, st, id)
	})

	t.Run("a call abandoned by an earlier turn is repaired where it was issued", func(t *testing.T) {
		st := newTestStore(t)
		id := newTestSession(t, st)
		mustAppend(t, st, id, model.Message{Role: "user", Content: "go"})
		mustAppend(t, st, id, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{toolCall("c", "shell", `{}`)}})
		mustAppend(t, st, id, model.Message{Role: "user", Content: "never mind, just answer"})
		mustAppend(t, st, id, model.Message{Role: "assistant", Content: "sure"})
		mustRecord(t, st, id, WALEntry{ToolCallID: "c", ToolName: "shell", Status: WALStatusRunning})

		msgs, entries, err := st.RecoverWAL(id)
		if err != nil || len(entries) != 1 || len(msgs) != 6 {
			t.Fatalf("RecoverWAL: %d entries, %d messages, %v", len(entries), len(msgs), err)
		}
		// The placeholder follows its assistant message, before the later user turn.
		if msgs[2].Role != "tool" || msgs[2].ToolCallID != "c" || msgs[2].Content != runningResult || !msgs[2].ToolFailed {
			t.Fatalf("orphaned call not repaired in place: %+v", msgs[2])
		}
		if msgs[3].Role != "user" || msgs[3].Content != "never mind, just answer" || msgs[4].Role != "assistant" || msgs[4].Content != "sure" {
			t.Fatalf("later turn changed: %+v", msgs[3:5])
		}
		if msgs[5].Role != "system" || !strings.Contains(msgs[5].Content, "shell (c) running") {
			t.Fatalf("expected the summary last: %+v", msgs[5])
		}
		assertWALRemoved(t, st, id)
		persisted, err := st.LoadMessages(id)
		if err != nil || !sameMessages(persisted, msgs) {
			t.Fatalf("repaired transcript not persisted: %+v, %v", persisted, err)
		}
	})

	t.Run("fully answered turn still records a summary", func(t *testing.T) {
		st := newTestStore(t)
		id := newTestSession(t, st)
		mustAppend(t, st, id, model.Message{Role: "user", Content: "go"})
		mustAppend(t, st, id, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{toolCall("a", "shell", `{}`)}})
		mustAppend(t, st, id, model.Message{Role: "tool", ToolCallID: "a", Name: "shell", Content: "done"})
		mustRecord(t, st, id, WALEntry{ToolCallID: "a", ToolName: "shell", Status: WALStatusOK, Output: "done"})

		msgs, entries, err := st.RecoverWAL(id)
		if err != nil || len(entries) != 1 || len(msgs) != 4 || msgs[2].Content != "done" || msgs[3].Role != "system" {
			t.Fatalf("RecoverWAL: %+v, %+v, %v", msgs, entries, err)
		}
		assertWALRemoved(t, st, id)
	})
}

func TestRecoverWALRetryAndFailures(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	mustAppend(t, st, id, model.Message{Role: "user", Content: "go"})
	mustAppend(t, st, id, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{toolCall("a", "shell", `{"command":"make"}`)}})
	mustRecord(t, st, id, WALEntry{ToolCallID: "a", ToolName: "shell", Args: `{"command":"make"}`, Status: WALStatusRunning})
	mustRecord(t, st, id, WALEntry{ToolCallID: "a", Status: WALStatusError, Error: "boom", Output: "partial"})
	walData, err := os.ReadFile(walFile(st, id))
	if err != nil {
		t.Fatal(err)
	}
	index := st.indexPath()
	indexData, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}

	// Persisting fails: nothing is reported as recovered and the WAL is kept for a retry.
	if err := os.WriteFile(index, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	msgs, entries, err := st.RecoverWAL(id)
	if err == nil || msgs != nil || entries != nil {
		t.Fatalf("RecoverWAL with a broken index: %+v, %+v, %v", msgs, entries, err)
	}
	if entries, err := st.ReadWAL(id); err != nil || len(entries) != 1 || entries[0].Status != WALStatusError {
		t.Fatalf("WAL not kept after failure: %+v, %v", entries, err)
	}
	if _, err := os.Stat(walFile(st, id)); err != nil {
		t.Fatalf("WAL removed after failed persist: %v", err)
	}

	// The retry after the index is fixed repairs everything exactly once.
	if err := os.WriteFile(index, indexData, 0o600); err != nil {
		t.Fatal(err)
	}
	msgs, entries, err = st.RecoverWAL(id)
	if err != nil || len(entries) != 1 || len(msgs) != 4 {
		t.Fatalf("retry: %d entries, %d messages, %v", len(entries), len(msgs), err)
	}
	if msgs[2].Role != "tool" || msgs[2].ToolCallID != "a" || msgs[2].Content != "Recovered from interrupted session: tool shell failed before session ended.\n\nError: boom\n\nOutput: partial" || msgs[3].Role != "system" {
		t.Fatalf("retry repaired wrongly: %+v", msgs)
	}
	assertWALRemoved(t, st, id)

	// Retrying after success is a no-op.
	again, entries, err := st.RecoverWAL(id)
	if err != nil || entries != nil || !sameMessages(again, msgs) {
		t.Fatalf("repeat recovery changed the session: %+v, %+v, %v", again, entries, err)
	}

	// A crash between persisting and removing the WAL leaves the same WAL on disk; nothing is added twice.
	writeRawWAL(t, st, id, string(walData))
	again, entries, err = st.RecoverWAL(id)
	if err != nil || len(entries) != 1 || !sameMessages(again, msgs) {
		t.Fatalf("recovery after a crash before removal duplicated messages: %+v, %+v, %v", again, entries, err)
	}
	if persisted, err := st.LoadMessages(id); err != nil || !sameMessages(persisted, msgs) {
		t.Fatalf("persisted transcript diverged: %+v, %v", persisted, err)
	}
	if list, err := st.List(); err != nil || list[0].MessageCount != 4 {
		t.Fatalf("index count after retry: %+v, %v", list, err)
	}
	assertWALRemoved(t, st, id)
	assertNoTempFiles(t, st)
}

func TestRecoverySummaryPreviews(t *testing.T) {
	newTestStore(t)
	summary := recoverySummary([]WALEntry{{
		ToolCallID: "c", ToolName: "shell", Status: WALStatusError,
		Args:   "{\n\t\"cmd\": \"a   b\"\n}",
		Error:  "line one\nline two\ttabbed",
		Output: strings.Repeat("界", 400),
	}})
	lines := strings.Split(summary, "\n")
	if len(lines) != 2 {
		t.Fatalf("summary must be one line per entry: %q", summary)
	}
	if lines[0] != "Recovered from an interrupted session. 1 tool call(s) were recorded before it ended:" {
		t.Fatalf("header: %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], `- shell (c) error; args: { "cmd": "a b" }; error: line one line two tabbed; output: `) {
		t.Fatalf("values not flattened to one line: %q", lines[1])
	}
	if !strings.HasSuffix(lines[1], strings.Repeat("界", 159)+"…") || strings.Contains(lines[1], strings.Repeat("界", 160)) {
		t.Fatalf("long output not truncated with an ellipsis: %q", lines[1])
	}

	if got := recoverySummary(nil); got != "Recovered from an interrupted session. 0 tool call(s) were recorded before it ended:" {
		t.Fatalf("empty summary: %q", got)
	}
}

func TestRecoverWALWithRevision(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	mustAppend(t, st, id, model.Message{Role: "user", Content: "go"})
	mustAppend(t, st, id, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{toolCall("a", "shell", `{}`)}})
	mustRecord(t, st, id, WALEntry{ToolCallID: "a", ToolName: "shell", Status: WALStatusRunning})

	// A rewrite moves the revision by exactly one, and the compact that follows can match it.
	msgs, entries, rev, err := st.RecoverWALWithRevision(id)
	if err != nil || len(entries) != 1 || len(msgs) != 4 || rev != 4 {
		t.Fatalf("RecoverWALWithRevision: %d entries, %d messages, revision %d, %v", len(entries), len(msgs), rev, err)
	}
	assertRevision(t, st, id, 4)
	compacted := msgs[:3]
	if rev, err := st.ReplaceMessages(id, compacted, rev); err != nil || rev != 5 {
		t.Fatalf("compact after recovery: revision %d, %v", rev, err)
	}

	// A second recovery has nothing to do and reports the current revision.
	if _, entries, rev, err = st.RecoverWALWithRevision(id); err != nil || entries != nil || rev != 5 {
		t.Fatalf("second recovery: %+v, revision %d, %v", entries, rev, err)
	}
	if msgs, entries, err = st.RecoverWAL(id); err != nil || entries != nil || !sameMessages(msgs, compacted) {
		t.Fatalf("wrapper after recovery: %+v, %+v, %v", msgs, entries, err)
	}

	// An empty WAL on a clean session is removed and changes nothing.
	writeRawWAL(t, st, id, "")
	if _, entries, rev, err = st.RecoverWALWithRevision(id); err != nil || entries != nil || rev != 5 {
		t.Fatalf("empty WAL: %+v, revision %d, %v", entries, rev, err)
	}
	assertWALRemoved(t, st, id)
	assertRevision(t, st, id, 5)

	// A missing session is still missing, at revision 0.
	if msgs, entries, rev, err = st.RecoverWALWithRevision("no-such-session"); !errors.Is(err, os.ErrNotExist) || msgs != nil || entries != nil || rev != 0 {
		t.Fatalf("missing session: %+v, %+v, revision %d, %v", msgs, entries, rev, err)
	}

	// A WAL for a session that was never created starts that session at revision 1.
	mustRecord(t, st, "ghost", WALEntry{ToolCallID: "a", ToolName: "shell", Status: WALStatusRunning})
	if _, _, rev, err = st.RecoverWALWithRevision("ghost"); err != nil || rev != 1 {
		t.Fatalf("recovery without a session: revision %d, %v, want 1", rev, err)
	}
	assertRevision(t, st, "ghost", 1)
	if _, _, rev, err = st.RecoverWALWithRevision("ghost"); err != nil || rev != 1 {
		t.Fatalf("second recovery without a session: revision %d, %v, want 1", rev, err)
	}

	// A broken index does not hide a clean session: with nothing to rewrite the
	// messages come back and the revision reads as 0. A session that does need
	// a rewrite fails on it, keeps its WAL and reports no revision; the retry
	// after the repair catches up.
	clean := newTestSession(t, st)
	mustAppend(t, st, clean, model.Message{Role: "user", Content: "hi"})
	mustAppend(t, st, clean, model.Message{Role: "assistant", Content: "hello"})
	pending := newTestSession(t, st)
	mustAppend(t, st, pending, model.Message{Role: "user", Content: "go"})
	mustAppend(t, st, pending, model.Message{Role: "assistant", ToolCalls: []model.ToolCall{toolCall("b", "read_file", `{"path":"x"}`)}})
	mustRecord(t, st, pending, WALEntry{ToolCallID: "b", ToolName: "read_file", Status: WALStatusRunning})
	indexData, err := os.ReadFile(st.indexPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.indexPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if msgs, entries, rev, err = st.RecoverWALWithRevision(clean); err != nil || entries != nil || len(msgs) != 2 || rev != 0 {
		t.Fatalf("clean session with a broken index: %+v, %+v, revision %d, %v", msgs, entries, rev, err)
	}
	if _, _, rev, err = st.RecoverWALWithRevision(pending); err == nil || errors.Is(err, ErrRevisionConflict) || rev != 0 {
		t.Fatalf("rewrite with a broken index: revision %d, %v", rev, err)
	}
	if _, err := os.Stat(walFile(st, pending)); err != nil {
		t.Fatalf("WAL not kept after the failed rewrite: %v", err)
	}
	if err := os.WriteFile(st.indexPath(), indexData, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, rev, err = st.RecoverWALWithRevision(pending); err != nil || rev != 4 {
		t.Fatalf("retry after the index repair: revision %d, %v, want 4", rev, err)
	}
	assertWALRemoved(t, st, pending)
	assertNoTempFiles(t, st)
}

// oversizedReasoning is a reasoning string over 5 MiB, past the 4 MiB line
// cap LoadMessages used to impose. JSON escapes none of it, so the line is
// larger still.
var oversizedReasoning = strings.Repeat("reason ", 1<<20)

func TestLoadMessagesUnlimitedLines(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	big := model.Message{Role: "assistant", Content: "done", ReasoningContent: oversizedReasoning, LyonThinking: strings.Repeat("think ", 1<<20)}
	line, err := json.Marshal(big)
	if err != nil {
		t.Fatal(err)
	}
	if len(line) <= 5<<20 {
		t.Fatalf("fixture line is %d bytes, want over 5 MiB", len(line))
	}

	// A blank and a corrupt line around the oversized one are skipped.
	raw := append([]byte("\n{corrupt}\n"), line...)
	raw = append(raw, '\n')
	if err := os.WriteFile(transcriptFile(st, id), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	msgs, err := st.LoadMessages(id)
	if err != nil || len(msgs) != 1 || msgs[0].Content != "done" || msgs[0].ReasoningContent != oversizedReasoning || msgs[0].LyonThinking != big.LyonThinking {
		t.Fatalf("oversized message not read back intact: %d messages, %v", len(msgs), err)
	}

	// A rewrite through the store lands the same line and it reads back the same way.
	if rev, err := st.ReplaceMessages(id, []model.Message{big}, 1); err != nil || rev != 2 {
		t.Fatalf("rewrite of an oversized transcript: revision %d, %v", rev, err)
	}
	if msgs, rev, err := st.LoadMessagesWithRevision(id); err != nil || rev != 2 || len(msgs) != 1 || msgs[0].ReasoningContent != oversizedReasoning {
		t.Fatalf("after rewrite: %d messages, revision %d, %v", len(msgs), rev, err)
	}
	assertNoTempFiles(t, st)
}

func TestLoadMessagesFinalLineWithoutNewline(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	if msgs, err := st.LoadMessages(id); err != nil || msgs != nil {
		t.Fatalf("empty transcript: %+v, %v", msgs, err)
	}
	// Blank and corrupt lines are skipped, and the last line needs no newline.
	raw := "\n{corrupt}\n" + `{"role":"user","content":"first"}` + "\n  \n" + `{"role":"assistant","content":"last"}`
	if err := os.WriteFile(transcriptFile(st, id), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	msgs, err := st.LoadMessages(id)
	if err != nil || len(msgs) != 2 || msgs[0].Content != "first" || msgs[1].Content != "last" {
		t.Fatalf("LoadMessages: %+v, %v", msgs, err)
	}
}

func TestRecoverWALUnlimitedLines(t *testing.T) {
	st := newTestStore(t)
	id := newTestSession(t, st)
	mustAppend(t, st, id, model.Message{Role: "user", Content: "go"})
	mustAppend(t, st, id, model.Message{Role: "assistant", ReasoningContent: oversizedReasoning, ToolCalls: []model.ToolCall{toolCall("a", "shell", `{}`)}})
	mustRecord(t, st, id, WALEntry{ToolCallID: "a", ToolName: "shell", Status: WALStatusRunning})
	mustRecord(t, st, id, WALEntry{ToolCallID: "a", Status: WALStatusOK, Output: "done"})

	// Plain recovery reads the oversized transcript, repairs the call and moves the revision once.
	msgs, entries, err := st.RecoverWAL(id)
	if err != nil || len(entries) != 1 || len(msgs) != 4 {
		t.Fatalf("RecoverWAL: %d entries, %d messages, %v", len(entries), len(msgs), err)
	}
	if msgs[1].ReasoningContent != oversizedReasoning {
		t.Fatalf("oversized reasoning lost in memory: %d bytes", len(msgs[1].ReasoningContent))
	}
	if tool := msgs[2]; tool.Role != "tool" || tool.ToolCallID != "a" || tool.Content != "Recovered from interrupted session: tool shell completed before session ended.\n\ndone" {
		t.Fatalf("repaired result: %+v", tool)
	}
	assertWALRemoved(t, st, id)
	persisted, err := st.LoadMessages(id)
	if err != nil || !sameMessages(persisted, msgs) || persisted[1].ReasoningContent != oversizedReasoning {
		t.Fatalf("oversized repair not persisted: %d messages, %v", len(persisted), err)
	}
	assertRevision(t, st, id, 4)
	assertNoTempFiles(t, st)
}

func TestUpdateTitle(t *testing.T) {
	st := newTestStore(t)
	first, err := st.Create("/tmp/ws", "test-model", "initial title")
	if err != nil {
		t.Fatalf("Create first: %v", err)
	}
	mustAppend(t, st, first.ID, model.Message{Role: "user", Content: "keep me"})
	second, err := st.Create("/tmp/ws", "other-model", "newer session")
	if err != nil {
		t.Fatalf("Create second: %v", err)
	}
	if list, _ := st.List(); len(list) != 2 || list[0].ID != second.ID {
		t.Fatalf("setup order: %+v", list)
	}
	transcript, beforeIndex := readSnapshot(t, st, first.ID)
	revBefore := first.Revision + 1

	before := time.Now().UTC()
	if err := st.UpdateTitle(first.ID, "  Renamed Session  "); err != nil {
		t.Fatalf("UpdateTitle: %v", err)
	}
	after := time.Now().UTC()

	got, err := st.Get(first.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Title != "Renamed Session" || got.Model != "test-model" || got.MessageCount != 1 || got.Revision != revBefore || got.WorkDir != "/tmp/ws" {
		t.Fatalf("meta after UpdateTitle = %+v", got)
	}
	if got.UpdatedAt.Before(before) || got.UpdatedAt.After(after) {
		t.Errorf("UpdatedAt %v not refreshed between %v and %v", got.UpdatedAt, before, after)
	}
	if list, _ := st.List(); len(list) != 2 || list[0].ID != first.ID || list[0].Title != "Renamed Session" || list[1].ID != second.ID || list[1].Title != "newer session" {
		t.Errorf("List after UpdateTitle = %+v", list)
	}
	if again, err := os.ReadFile(transcriptFile(st, first.ID)); err != nil || !bytes.Equal(again, transcript) {
		t.Errorf("transcript changed by UpdateTitle: %q (err=%v)", again, err)
	}
	assertRevision(t, st, first.ID, revBefore)

	// Reject invalid IDs, empty/whitespace titles, and missing or prefix IDs without modifying files.
	snapT, snapI := readSnapshot(t, st, first.ID)
	if bytes.Equal(snapI, beforeIndex) {
		t.Fatal("expected index to change on valid UpdateTitle")
	}
	for _, badID := range []string{"", "a/b", `a\b`, "..", "a..b"} {
		if err := st.UpdateTitle(badID, "valid"); err == nil {
			t.Errorf("UpdateTitle accepted invalid id %q", badID)
		}
	}
	for _, empty := range []string{"", "   ", "\t\n "} {
		if err := st.UpdateTitle(first.ID, empty); err == nil {
			t.Errorf("UpdateTitle accepted empty title %q", empty)
		}
	}
	for _, missing := range []string{"no-such-session", first.ID[:len(first.ID)-1]} {
		if err := st.UpdateTitle(missing, "valid"); err == nil || !errors.Is(err, os.ErrNotExist) {
			t.Errorf("UpdateTitle(%q) = %v, want os.ErrNotExist", missing, err)
		}
	}
	assertUnchanged(t, st, first.ID, snapT, snapI)

	// A broken index surfaces the read error and writes nothing.
	if err := os.WriteFile(st.indexPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTitle(second.ID, "broken"); err == nil {
		t.Fatal("UpdateTitle with a broken index succeeded")
	}
	if broken, _ := os.ReadFile(st.indexPath()); string(broken) != "{" {
		t.Errorf("broken index was overwritten: %q", broken)
	}
	if err := os.WriteFile(st.indexPath(), snapI, 0o600); err != nil {
		t.Fatal(err)
	}
	assertNoTempFiles(t, st)
}

func TestUpdateUsage(t *testing.T) {
	st := newTestStore(t)
	meta, err := st.Create("/tmp/ws", "test-model", "usage")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	mustAppend(t, st, meta.ID, model.Message{Role: "user", Content: "hi"})
	transcript, _ := readSnapshot(t, st, meta.ID)

	want := model.Usage{PromptTokens: 120, CompletionTokens: 45, TotalTokens: 165}
	if err := st.UpdateUsage(meta.ID, want); err != nil {
		t.Fatalf("UpdateUsage: %v", err)
	}
	got, err := st.Get(meta.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.TotalUsage == nil || *got.TotalUsage != want || got.Revision != 2 {
		t.Fatalf("meta after UpdateUsage = %+v, want usage %+v and rev 2", got, want)
	}
	if again, err := os.ReadFile(transcriptFile(st, meta.ID)); err != nil || !bytes.Equal(again, transcript) {
		t.Errorf("transcript changed by UpdateUsage: %v", err)
	}

	// Clearing usage to zero omits total_usage from index.json cleanly.
	if err := st.UpdateUsage(meta.ID, model.Usage{}); err != nil {
		t.Fatalf("UpdateUsage zero: %v", err)
	}
	got, err = st.Get(meta.ID)
	if err != nil || got.TotalUsage != nil {
		t.Fatalf("expected nil TotalUsage after zero update: %+v, %v", got, err)
	}
	if data, err := os.ReadFile(st.indexPath()); err != nil || strings.Contains(string(data), "total_usage") {
		t.Fatalf("zero usage should be omitted from index.json: %s, %v", data, err)
	}
	for _, missing := range []string{"missing", meta.ID[:len(meta.ID)-1]} {
		if err := st.UpdateUsage(missing, want); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("UpdateUsage(%q) = %v, want os.ErrNotExist", missing, err)
		}
	}
	assertNoTempFiles(t, st)
}
