package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/king-ly01/lyonex/internal/agent"
	"github.com/king-ly01/lyonex/internal/i18n"
	"github.com/king-ly01/lyonex/internal/model"
	"github.com/king-ly01/lyonex/internal/sharing"
	"github.com/king-ly01/lyonex/internal/store"
	"github.com/king-ly01/lyonex/internal/ui"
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
			t.Setenv("LYONEX_NO_BG_REFRESH", "1")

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
			defer a.leaveSessionSharing()

			turnDone := make(chan struct{})
			go func() {
				defer close(turnDone)
				a.executeTurnOnForeground(context.Background(), sharing.TurnRequest{
					Actor:  "host",
					Prompt: "long running prompt",
					Local:  true,
				})
			}()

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
			defer func() {
				a.cancelBackgroundTurns()
				<-turnDone
			}()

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
	t.Setenv("LYONEX_NO_BG_REFRESH", "1")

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
