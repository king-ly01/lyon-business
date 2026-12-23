package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sharing"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
	"github.com/king-ly01/lyon-business/internal/ui"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestResumeAndSessionsSwitchWhileTurnActive(t *testing.T) {
	for _, cmdPrefix := range []string{"/resume ", "/sessions "} {
		t.Run(strings.TrimSpace(cmdPrefix), func(t *testing.T) {
			ws, _, _ := setupEnv(t, "en")
			t.Setenv("LYON_BUSINESS_NO_BG_REFRESH", "1")

			st, err := store.Open()
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			activeMeta, err := st.Create(ws, "mock-model", "busy session")
			if err != nil {
				t.Fatalf("Create active: %v", err)
			}
			targetMeta, err := st.Create(ws, "mock-model", "target session")
			if err != nil {
				t.Fatalf("Create target: %v", err)
			}
			if err := st.AppendMessage(targetMeta.ID, model.Message{Role: "user", Content: "target-user-history"}); err != nil {
				t.Fatalf("AppendMessage user: %v", err)
			}
			if err := st.AppendMessage(targetMeta.ID, model.Message{Role: "assistant", Content: "target-assistant-history"}); err != nil {
				t.Fatalf("AppendMessage assistant: %v", err)
			}

			streamStarted := make(chan struct{})
			serverCanceled := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"stale-before-switch\"}}]}\n\n")
				if fl != nil {
					fl.Flush()
				}
				close(streamStarted)
				<-r.Context().Done()
				close(serverCanceled)
			}))
			// Cleanups, newest first: settle the parked turn, close the sharing
			// host it broadcasts on, close the server its stream rides on, and
			// only then does t.TempDir remove the data directory.
			t.Cleanup(srv.Close)

			var out lockedBuffer
			client := model.NewClient(srv.URL, "test-key", "chat", "en")
			a := &app{
				term:      ui.NewTestTerminal(strings.NewReader(""), &out, 80, 24, false),
				stdout:    &out,
				stderr:    io.Discard,
				lang:      "en",
				workspace: ws,
				store:     st,
				signals:   &turnSignalState{},
				bgCtx:     context.Background(),
				engine: &agent.Engine{
					Client:    client,
					Store:     st,
					SessionID: activeMeta.ID,
					Model:     "mock-model",
					Workspace: ws,
					Lang:      "en",
				},
			}
			a.joinSessionSharing()
			t.Cleanup(a.leaveSessionSharing)

			turnDone := make(chan struct{})
			go func() {
				defer close(turnDone)
				a.executeTurnOnForeground(context.Background(), sharing.TurnRequest{
					Actor:  "host",
					Prompt: "long running prompt",
					Local:  true,
				})
			}()
			// Newest first: the turn (parked or not) is cancelled and has
			// finished writing before the sharing host, the server and the
			// TempDir go, whether the test passed or failed further down.
			t.Cleanup(func() {
				settleTurns(t, a)
				<-turnDone
			})

			select {
			case <-streamStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for active turn stream to start")
			}

			// Wait briefly so the initial chunk is processed before switching.
			deadline := time.Now().Add(2 * time.Second)
			for !strings.Contains(out.String(), "stale-before-switch") && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}

			if exit := a.handleSlashCommand(cmdPrefix + targetMeta.ID); exit {
				t.Fatalf("handleSlashCommand returned exit=true")
			}

			// v0.6.6+: /resume parks the active turn in the background instead of killing it.
			select {
			case <-serverCanceled:
				t.Fatal("in-flight turn should continue running in background after /resume switch")
			case <-time.After(50 * time.Millisecond):
			}

			if a.isTurnActive() {
				t.Fatal("expected isTurnActive() == false after switch")
			}
			if a.engine.SessionID != targetMeta.ID {
				t.Fatalf("SessionID = %q, want %q", a.engine.SessionID, targetMeta.ID)
			}
			if len(a.engine.Messages) != 2 {
				t.Fatalf("len(Messages) = %d, want 2", len(a.engine.Messages))
			}

			got := out.String()
			resumedLine := i18n.T("en", "session_resumed", targetMeta.ID, 2)
			idx := strings.Index(got, resumedLine)
			if idx < 0 {
				t.Fatalf("output missing resumed notice %q:\n%s", resumedLine, got)
			}
			afterResume := got[idx:]
			if !strings.Contains(afterResume, "target-user-history") || !strings.Contains(afterResume, "target-assistant-history") {
				t.Fatalf("output after resume missing replayed history:\n%s", afterResume)
			}
			if strings.Contains(afterResume, i18n.T("en", "cancelled")) {
				t.Fatalf("stale cancelled notice leaked after resume:\n%s", afterResume)
			}
			if strings.Contains(afterResume, "stale-before-switch") {
				t.Fatalf("stale turn output leaked after resume:\n%s", afterResume)
			}
		})
	}
}

func TestResumeInvalidIDDoesNotCancelActiveTurn(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	t.Setenv("LYON_BUSINESS_NO_BG_REFRESH", "1")

	st, err := store.Open()
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	activeMeta, err := st.Create(ws, "mock-model", "busy session")
	if err != nil {
		t.Fatalf("Create active: %v", err)
	}

	turnStarted := make(chan struct{})
	releaseTurn := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		close(turnStarted)
		select {
		case <-releaseTurn:
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"still-alive\"}}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			if fl != nil {
				fl.Flush()
			}
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	var out lockedBuffer
	client := model.NewClient(srv.URL, "test-key", "chat", "en")
	a := &app{
		term:      ui.NewTestTerminal(strings.NewReader(""), &out, 80, 24, false),
		stdout:    &out,
		stderr:    io.Discard,
		lang:      "en",
		workspace: ws,
		store:     st,
		signals:   &turnSignalState{},
		engine: &agent.Engine{
			Client:    client,
			Store:     st,
			SessionID: activeMeta.ID,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		},
	}

	turnDone := make(chan struct{})
	go func() {
		defer close(turnDone)
		a.executeTurnOnForeground(context.Background(), sharing.TurnRequest{
			Actor:  "host",
			Prompt: "keep going",
			Local:  true,
		})
	}()

	<-turnStarted
	a.handleSlashCommand("/resume nonexistent-session-id")
	close(releaseTurn)
	<-turnDone

	got := out.String()
	if !strings.Contains(got, "Failed to resume session") {
		t.Fatalf("expected error for invalid session ID, got:\n%s", got)
	}
	if !strings.Contains(got, "still-alive") {
		t.Fatalf("invalid /resume unexpectedly cancelled active turn, got:\n%s", got)
	}
	if a.engine.SessionID != activeMeta.ID {
		t.Fatalf("SessionID changed to %q, want %q", a.engine.SessionID, activeMeta.ID)
	}
}

func TestParkedSessionNotice(t *testing.T) {
	var out bytes.Buffer
	a := &app{stdout: &out, engine: &agent.Engine{SessionID: "test-session"}, foregroundWake: make(chan struct{}, 1)}
	seq, done := a.beginActiveTurn(func() {})
	if !a.parkActiveTurnForSwitch() {
		t.Fatal("not parked")
	}
	a.printBackgroundTurns()
	if !strings.Contains(out.String(), `Background sessions: 1  "test-session"`) {
		t.Fatal(out.String())
	}
	a.endActiveTurn(seq, done)
	select {
	case <-a.foregroundWake:
	case <-time.After(2 * time.Second):
		t.Fatal("foreground not notified")
	}
	out.Reset()
	a.flushNotices()
	a.printBackgroundTurns()
	if !strings.Contains(out.String(), "/resume test-session") || !strings.Contains(out.String(), "Background sessions: 0") {
		t.Fatal(out.String())
	}
}

// liveInputTerminal returns a terminal whose keys arrive as they are typed,
// through a pipe, so the busy-command reader treats them as live input the
// way a real keyboard is.
func liveInputTerminal(t *testing.T, out io.Writer) (*ui.Terminal, *io.PipeWriter) {
	t.Helper()
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	return ui.NewTestTerminal(pr, out, 80, 24, false), pw
}

func typeKeys(t *testing.T, keys *io.PipeWriter, text string) {
	t.Helper()
	if _, err := io.WriteString(keys, text); err != nil {
		t.Fatalf("type %q: %v", text, err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (a *app) backgroundTurns() int {
	a.bgTurnsMu.Lock()
	defer a.bgTurnsMu.Unlock()
	return len(a.bgTurns)
}

// settleTurns cancels every parked background turn (and the foreground turn if
// a failed assertion left it streaming), then waits until each has finished its
// final store writes. A parked turn keeps running on its own goroutine after
// executeTurnOnForeground returns, and a store write recreates the data
// directory, so t.TempDir's RemoveAll must not start before the turn is done.
//
// The signal is endActiveTurn, the last step of the turn's finish: it clears
// activeTurnDone for a foreground turn, and for a parked one closes the done
// channel that makes parkActiveTurnForSwitch drop the bgTurns entry. Register
// it after setupEnv: LIFO cleanup runs it before the TempDir removals.
func settleTurns(t *testing.T, a *app) {
	t.Helper()
	a.cancelBackgroundTurns()
	a.signals.cancelActive()
	waitFor(t, "turns to finish", func() bool { return a.backgroundTurns() == 0 && !a.isTurnActive() })
}

// busyApp starts a local turn that streams one chunk and then waits on
// release; the returned function lets it finish and waits for the parked
// turn to complete.
func busyApp(t *testing.T, out *lockedBuffer, release chan struct{}) (*app, *io.PipeWriter, *store.SessionMeta, func(), func()) {
	t.Helper()
	ws, _, _ := setupEnv(t, "en")
	t.Setenv("LYON_BUSINESS_NO_BG_REFRESH", "1")
	st, err := store.Open()
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	activeMeta, err := st.Create(ws, "mock-model", "busy session")
	if err != nil {
		t.Fatalf("Create active: %v", err)
	}
	streamStarted := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		// Each chunk ends a line so the markdown renderer shows it at once.
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"streaming-before-switch\\n\"}}]}\n\n")
		if fl != nil {
			fl.Flush()
		}
		close(streamStarted)
		select {
		case <-release:
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"streaming-after-switch\\n\"}}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	// Let the stream end before the server closes: a test that failed before
	// releasing it would otherwise leave Close waiting on the handler forever.
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	term, keys := liveInputTerminal(t, out)
	client := model.NewClient(srv.URL, "test-key", "chat", "en")
	a := &app{
		term:           term,
		stdout:         out,
		stderr:         io.Discard,
		lang:           "en",
		workspace:      ws,
		store:          st,
		signals:        &turnSignalState{},
		bgCtx:          context.Background(),
		foregroundWake: make(chan struct{}, 1),
		engine: &agent.Engine{
			Client:    client,
			Store:     st,
			SessionID: activeMeta.ID,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		},
	}
	a.fgLoopActive.Store(true)
	// /new joins sharing for the fresh session; closing that host is cleanup,
	// after the parked turn has been settled.
	t.Cleanup(a.leaveSessionSharing)

	returned := make(chan struct{})
	wait := func(what string) {
		select {
		case <-returned:
		case <-time.After(10 * time.Second):
			t.Fatalf("foreground %s never returned", what)
		}
	}
	// Newest first, whoever ends the test: the turn (parked or not) is
	// cancelled and has finished writing before the sharing host, the stream,
	// the server and the TempDirs go.
	t.Cleanup(func() {
		settleTurns(t, a)
		wait("turn")
	})
	go func() {
		defer close(returned)
		a.executeTurnOnForeground(context.Background(), sharing.TurnRequest{Actor: "host", Prompt: "long running prompt", Local: true})
	}()
	select {
	case <-streamStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the active turn to start streaming")
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "streaming-before-switch") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	firstChunk := out.String()
	// switched waits for the busy command to finish and the interactive
	// goroutine to come back, after which the app fields are its own again.
	switched := func() { wait("turn after the switch") }
	finish := func() {
		settleTurns(t, a)
		wait("turn")
	}
	if !strings.Contains(firstChunk, "streaming-before-switch") {
		t.Fatalf("first chunk never reached the screen; screen so far:\n%q", firstChunk)
	}
	return a, keys, activeMeta, finish, switched
}

func TestBusyNewParksTurnAndFreesThePromptAtOnce(t *testing.T) {
	release := make(chan struct{})
	var out lockedBuffer
	a, keys, activeMeta, finish, switched := busyApp(t, &out, release)
	defer finish()

	typeKeys(t, keys, "/new\r")
	switched()
	if a.engine.SessionID == activeMeta.ID {
		t.Fatalf("session %s not switched", activeMeta.ID)
	}

	// The prompt is free while the old turn still streams in the background.
	if a.isTurnActive() {
		t.Fatal("turn still marked active after /new")
	}
	if a.backgroundTurns() != 1 {
		t.Fatalf("background turns = %d, want 1", a.backgroundTurns())
	}
	got := out.String()
	for _, want := range []string{"Previous task moved to background.", "Started new session:", "Lyon Business "} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, i18n.T("en", "cancelled")) {
		t.Errorf("parked turn reported cancelled:\n%s", got)
	}
	if len(a.engine.Messages) != 0 || a.engine.CurrentModel() != "mock-model" {
		t.Errorf("fresh engine inherited history: %v", a.engine.Messages)
	}

	close(release)
	waitFor(t, "background turn to finish", func() bool { return a.backgroundTurns() == 0 })
	after := out.String()
	if strings.Contains(after, "streaming-after-switch") {
		t.Errorf("parked turn output leaked into the new session:\n%s", after)
	}
	// The parked turn saved its own session; the new one stayed empty.
	saved, err := a.store.LoadMessages(activeMeta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 2 || saved[0].Content != "long running prompt" || saved[1].Content != "streaming-before-switch\nstreaming-after-switch\n" {
		t.Errorf("parked session messages = %+v", saved)
	}
	fresh, err := a.store.LoadMessages(a.engine.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh) != 0 {
		t.Errorf("new session has messages: %+v", fresh)
	}
	a.flushNotices()
	if !strings.Contains(out.String(), "/resume "+activeMeta.ID) {
		t.Errorf("background completion notice missing:\n%s", out.String())
	}
}

func TestBusyForkCopiesSavedHistoryAndResetsUndo(t *testing.T) {
	release := make(chan struct{})
	var out lockedBuffer
	a, keys, activeMeta, finish, switched := busyApp(t, &out, release)
	defer finish()
	a.undoStack = append(a.undoStack, undoRecord{before: nil, after: []model.Message{{Role: "user", Content: "earlier"}}})

	typeKeys(t, keys, "/fork busy branch\r")
	switched()

	if a.isTurnActive() || a.backgroundTurns() != 1 {
		t.Fatalf("turn not parked: active=%v background=%d", a.isTurnActive(), a.backgroundTurns())
	}
	if a.engine.SessionID == activeMeta.ID {
		t.Fatal("fork did not switch the session")
	}
	if len(a.undoStack) != 0 || len(a.redoStack) != 0 {
		t.Errorf("undo/redo inherited by the fork: %d/%d", len(a.undoStack), len(a.redoStack))
	}
	msgs := a.engine.Messages
	if len(msgs) != 1 || msgs[0].Role != "user" || msgs[0].Content != "long running prompt" {
		t.Errorf("fork history = %+v, want the saved user message only", msgs)
	}
	saved, err := a.store.LoadMessages(a.engine.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 || saved[0].Content != "long running prompt" {
		t.Errorf("fork store = %+v", saved)
	}
	got := out.String()
	for _, want := range []string{"Forked session:", "you> long running prompt", "Lyon Business "} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	idx := strings.Index(got, "Forked session:")
	if idx >= 0 && strings.Contains(got[idx:], "streaming-before-switch") {
		t.Errorf("stale turn output replayed after fork:\n%s", got[idx:])
	}
}

func TestBusyKeysKeepApprovalOwnershipAndHandOtherTextToThePrompt(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	t.Setenv("LYON_BUSINESS_NO_BG_REFRESH", "1")
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "approval")
	if err != nil {
		t.Fatal(err)
	}
	approvalAsked := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var body struct {
			Messages []model.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		hasResult := false
		for _, m := range body.Messages {
			if m.Role == "tool" {
				hasResult = true
			}
		}
		if !hasResult {
			close(approvalAsked)
			sseHandler("", "", []model.ToolCall{toolCall("s1", "write_file", `{"path":"owned.txt","content":"owned"}`)})(w, r)
			return
		}
		sseHandler("tool ran", "", nil)(w, r)
	}))
	defer srv.Close()
	release := make(chan struct{})
	var out lockedBuffer
	term, keys := liveInputTerminal(t, &out)
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	a := &app{
		term:           term,
		stdout:         &out,
		stderr:         io.Discard,
		lang:           "en",
		workspace:      ws,
		store:          st,
		signals:        &turnSignalState{},
		bgCtx:          context.Background(),
		foregroundWake: make(chan struct{}, 1),
		perms:          perms,
		engine: &agent.Engine{
			Client:    model.NewClient(srv.URL, "test-key", "chat", "en"),
			Store:     st,
			SessionID: meta.ID,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
			Registry:  tools.NewDefaultRegistry(),
		},
	}
	a.engine.Perms = a.perms
	a.engine.Approve = a.approveTool
	a.fgLoopActive.Store(true)
	_ = release

	done := make(chan struct{})
	go func() {
		defer close(done)
		a.executeTurnOnForeground(context.Background(), sharing.TurnRequest{Actor: "host", Prompt: "write a file", Local: true})
	}()
	// Text that is not a session command is only echoed, as a terminal in
	// raw mode does not echo itself, and waits for the prompt.
	typeKeys(t, keys, "not a command")
	select {
	case <-approvalAsked:
	case <-time.After(5 * time.Second):
		t.Fatal("turn never asked for approval")
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "capability:") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "capability:") {
		t.Fatalf("approval prompt never shown; screen:\n%q", out.String())
	}
	// The approval owns the keyboard: its keys never reach the busy reader.
	typeKeys(t, keys, "\r")
	waitFor(t, "tool result", func() bool { return strings.Contains(out.String(), "tool ran") })
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not finish")
	}
	if n := strings.Count(out.String(), "not a command"); n != 1 {
		t.Errorf("typed text appears %d times, want only its echo:\n%s", n, out.String())
	}
	// The partial line comes back through the terminal for the next prompt.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var got strings.Builder
	for got.Len() < len("not a command") {
		ke, err := term.ReadKeyContext(ctx)
		if err != nil {
			break
		}
		switch ke.Kind {
		case ui.KeyRune:
			got.WriteRune(ke.Rune)
		case ui.KeySpace:
			got.WriteByte(' ')
		}
	}
	if got.String() != "not a command" {
		t.Errorf("prompt received %q, want the typed text back", got.String())
	}
}
