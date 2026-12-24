package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sharing"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
	"github.com/king-ly01/lyon-business/internal/ui"
)

// A turn parked into the background keeps asking its host for approvals and
// answers from its own goroutine while the session switch that parked it closes
// that host and installs the next session's. The callbacks take the host once,
// so the host checked is the host used, and a turn asks only through the host
// it began with: closed, it falls back to the local path, which denies a turn
// that no longer owns the terminal, and never through the new session's host.
func TestSharedCallbacksSurviveAConcurrentSessionSwitch(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	newHost := func(session string) *sharing.Host {
		t.Helper()
		host, err := sharing.NewHost(sharing.HostConfig{SessionID: session})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = host.Close() })
		return host
	}
	turnHost, nextHost := newHost("session-a"), newHost("session-b")
	var screen bytes.Buffer
	a := &app{
		term:      ui.NewTestTerminal(nil, &screen, 80, 24, false),
		stdout:    io.Discard,
		stderr:    io.Discard,
		lang:      "en",
		workspace: ws,
		engine:    &agent.Engine{SessionID: "session-b", Workspace: ws, Lang: "en"},
		signals:   &turnSignalState{},
	}
	a.setShareHost(nextHost)
	// The turn began under the first host, and has since been parked: it no
	// longer owns the terminal, and its host has been closed by the switch.
	turnCtx := agent.WithLocalTurn(withTurnShareHost(context.Background(), turnHost), func() bool { return false })
	_ = turnHost.Close()
	// A question or approval that reached the open host of the new session
	// would wait there for a decision until the context ran out.
	perCall := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(turnCtx, 2*time.Second)
	}
	question := tools.QuestionRequest{Question: "Which?", Options: []string{"one", "two"}}

	const rounds = 200
	var mu sync.Mutex
	var problems []string
	ask := func(name string, call func() error) {
		t.Helper()
		if err := call(); err != nil {
			mu.Lock()
			problems = append(problems, name+": "+err.Error())
			mu.Unlock()
		}
	}
	// The session switch runs for as long as the asking takes: the next
	// session's host, then none, over and over.
	stop := make(chan struct{})
	switched := make(chan struct{})
	go func() {
		defer close(switched)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				a.setShareHost(nextHost)
			} else {
				a.setShareHost(nil)
			}
			_ = a.sharingStatusLine()
			runtime.Gosched()
		}
	}()
	var askers sync.WaitGroup
	askers.Add(1)
	go func() {
		defer askers.Done()
		for i := 0; i < rounds; i++ {
			ask("approval", func() error {
				ctx, cancel := perCall()
				defer cancel()
				choice, err := a.sharedApproveTool(ctx, "read_file", permissions.CapRead, json.RawMessage(`{"path":"notes.txt"}`))
				if err != nil || choice != agent.ApproveDeny {
					return errors.New("got " + choiceLabel(choice) + ", " + errString(err))
				}
				return nil
			})
			ask("question", func() error {
				ctx, cancel := perCall()
				defer cancel()
				resp, err := a.sharedAskQuestion(ctx, question)
				// The local path of a turn without the terminal answers a
				// question with the context's cancellation, as defaultAskQuestion
				// does; a request that reached a host would have waited for a
				// decision until the per-call deadline.
				if !errors.Is(err, context.Canceled) || len(resp.Selected) != 0 || resp.Custom != "" || resp.Canceled {
					return errors.New("got " + errString(err) + ", resp=" + fmt.Sprint(resp))
				}
				return nil
			})
			if host := a.currentShareHost(); host != nil && host != nextHost {
				mu.Lock()
				problems = append(problems, "a host other than the next session's became current")
				mu.Unlock()
			}
		}
	}()
	done := make(chan struct{})
	go func() { askers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the callbacks did not finish")
	}
	close(stop)
	<-switched
	mu.Lock()
	defer mu.Unlock()
	if len(problems) != 0 {
		t.Fatalf("%d problems, first: %s", len(problems), problems[0])
	}
	// Outside any turn, the callbacks follow the current host: with none, the
	// local path answers. The context is one of a turn without the terminal,
	// so the local path denies at once rather than prompting.
	a.setShareHost(nil)
	noTerminal := agent.WithLocalTurn(context.Background(), func() bool { return false })
	choice, err := a.sharedApproveTool(noTerminal, "read_file", permissions.CapRead, json.RawMessage(`{"path":"notes.txt"}`))
	if err != nil || choice != agent.ApproveDeny {
		t.Fatalf("approval without a host: %d, %v", choice, err)
	}
	resp, err := a.sharedAskQuestion(noTerminal, question)
	if !errors.Is(err, context.Canceled) || len(resp.Selected) != 0 || resp.Custom != "" || resp.Canceled {
		t.Fatalf("question without a host: %+v, %v", resp, err)
	}
}

func choiceLabel(c agent.ApprovalChoice) string {
	if c == agent.ApproveDeny {
		return "deny"
	}
	return "another choice"
}

func errString(err error) string {
	if err == nil {
		return "no error"
	}
	return err.Error()
}

// An idle /fork switches the session like a busy one: the page is cleared and
// the fork's history replayed, so the screen shows the new session rather than
// the old one's output above a line saying a fork happened.
func TestIdleForkClearsTheScreenAndReplaysHistory(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "idle")
	if err != nil {
		t.Fatal(err)
	}
	history := []model.Message{
		{Role: "user", Content: "earlier question"},
		{Role: "assistant", Content: "earlier answer"},
	}
	rev, err := st.ReplaceMessages(meta.ID, persistableMessages(history), meta.Revision)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	a := &app{
		term:      ui.NewTestTerminal(nil, &out, 80, 24, false),
		stdout:    &out,
		stderr:    io.Discard,
		lang:      "en",
		workspace: ws,
		store:     st,
		signals:   &turnSignalState{},
		engine: &agent.Engine{
			Store:         st,
			SessionID:     meta.ID,
			Model:         "mock-model",
			Workspace:     ws,
			Lang:          "en",
			Messages:      cloneMessages(history),
			StoreRevision: rev,
		},
	}
	if a.isTurnActive() {
		t.Fatal("the session is not idle")
	}
	// The page holds the old session's output when the fork is typed.
	fmt.Fprint(&out, "stale output of the source session\n")

	if err := a.cmdFork("branch"); err != nil {
		t.Fatalf("cmdFork: %v", err)
	}
	if a.engine.SessionID == meta.ID {
		t.Fatal("fork did not switch the session")
	}
	got := out.String()
	announced := strings.Index(got, "Forked session:")
	if announced < 0 {
		t.Fatalf("fork was not announced:\n%s", got)
	}
	stale := strings.Index(got, "stale output of the source session")
	if cleared := strings.LastIndex(got[:announced], "\x1b[3J\x1b[2J\x1b[H"); cleared < 0 || cleared < stale {
		t.Fatalf("the old page was not cleared before the fork was announced:\n%q", got)
	}
	if after := got[announced:]; !strings.Contains(after, "you> earlier question") || !strings.Contains(after, "earlier answer") {
		t.Fatalf("the fork's history was not replayed:\n%s", after)
	}
	saved, err := st.LoadMessages(a.engine.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 2 || saved[1].Content != "earlier answer" {
		t.Fatalf("fork store = %+v", saved)
	}
}
