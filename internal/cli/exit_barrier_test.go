package cli

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/ui"
)

// A turn parked by a busy /new keeps running from a goroutine of its own after
// the switch closed the sharing host that dispatched it, and it writes its
// session on a context the session's own cancellation never reaches. /exit
// cancels it and waits for its last store write: Run returns, and the process
// with it, only once the parked session holds what the turn was asked and the
// marker that it was cancelled, never over a write still pending.
func TestExitWaitsForParkedBackgroundTurns(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	t.Setenv("LYONEX_NO_BG_REFRESH", "1")
	started := make(chan struct{})
	serverCanceled := make(chan struct{})
	srv := newCLIChatServer(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		// Stalls until the client gives up; a bounded wait keeps a regression
		// from holding the server open past the test's own report.
		select {
		case <-r.Context().Done():
			close(serverCanceled)
		case <-time.After(8 * time.Second):
		}
	})
	configureProfile(t, srv.URL(), "mock-model")
	// parkedSession is the session holding the prompt, read from the store.
	parkedSession := func() []model.Message {
		st, err := store.Open()
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		sessions, err := st.List()
		if err != nil {
			t.Fatalf("store.List: %v", err)
		}
		for _, meta := range sessions {
			msgs, err := st.LoadMessages(meta.ID)
			if err != nil {
				t.Fatalf("LoadMessages(%s): %v", meta.ID, err)
			}
			for _, m := range msgs {
				if m.Role == "user" && m.Content == "park me then exit" {
					return msgs
				}
			}
		}
		return nil
	}

	pr, pw := io.Pipe()
	var out lockedBuffer
	var stderr bytes.Buffer
	term := ui.NewTestTerminal(pr, &out, 100, 30, false)
	done := make(chan int, 1)
	go func() { done <- Run([]string{"-C", ws}, term, &out, &stderr) }()

	if _, err := io.WriteString(pw, "park me then exit\r"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("model turn did not start")
	}
	if _, err := io.WriteString(pw, "/new\r"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the turn to be parked behind a new session", func() bool {
		return strings.Contains(out.String(), "Started new session:")
	})
	// Parked is not cancelled: the switch closed the sharing host that
	// dispatched the turn, yet its request stays open and its session holds
	// no marker while it runs on.
	select {
	case <-serverCanceled:
		t.Fatal("the parked turn was cancelled by the session switch")
	case <-time.After(300 * time.Millisecond):
	}
	if msgs := parkedSession(); len(msgs) != 1 {
		t.Fatalf("parked session while the turn runs: %+v", msgs)
	}

	if _, err := io.WriteString(pw, "/exit\r"); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after /exit")
	}

	// Read at the moment Run returned: the parked turn's last write is in.
	parked := parkedSession()
	n := len(parked)
	if n != 2 || parked[0].Role != "user" || parked[0].Content != "park me then exit" ||
		parked[1].Role != "assistant" || parked[1].Content != "[cancelled]" || parked[1].LyonInterruption != "cancelled" {
		t.Fatalf("parked session as Run returned: %+v", parked)
	}
	select {
	case <-serverCanceled:
	default:
		t.Error("the parked turn's request was never cancelled")
	}
}

// The barrier is bounded: a parked turn that does not stop within the wait is
// left behind rather than holding the exit forever, while every parked turn is
// cancelled and one that ends, by that cancel or on its own, is waited for.
func TestExitBarrierWaitsForParkedTurnsWithinBound(t *testing.T) {
	if !(&app{}).settleBackgroundTurnsWith(50 * time.Millisecond) {
		t.Fatal("nothing parked, yet the barrier did not pass")
	}
	var cancels atomic.Int32
	stuck := make(chan struct{})
	ending := make(chan struct{})
	a := &app{bgTurns: map[uint64]parkedTurn{
		1: {sid: "stuck", cancel: func() { cancels.Add(1) }, done: stuck},
		2: {sid: "ending", cancel: func() { cancels.Add(1); close(ending) }, done: ending},
	}}
	if a.settleBackgroundTurnsWith(time.Second) {
		t.Fatal("a parked turn that overstayed the wait was reported as ended")
	}
	if cancels.Load() != 2 {
		t.Fatalf("cancels = %d, want both parked turns cancelled", cancels.Load())
	}
	a.bgTurns = map[uint64]parkedTurn{2: {sid: "ending", cancel: func() { cancels.Add(1) }, done: ending}}
	if !a.settleBackgroundTurnsWith(time.Second) {
		t.Fatal("the barrier did not pass once every parked turn had ended")
	}
	if cancels.Load() != 3 {
		t.Fatalf("cancels = %d, want the parked turn cancelled again", cancels.Load())
	}
}
