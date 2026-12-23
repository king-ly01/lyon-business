package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sharing"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

// scriptedChatServer answers chat completions one request at a time: each
// request records the model it carried and then waits to be released before
// the scripted reply goes back, so a test can act while a turn is mid-step.
type scriptedChatServer struct {
	t       *testing.T
	mu      sync.Mutex
	models  []string
	release chan struct{}
	stopped bool
	srv     *httptest.Server
	reply   func(idx int) (string, []model.ToolCall)
}

func newScriptedChatServer(t *testing.T, reply func(idx int) (string, []model.ToolCall)) *scriptedChatServer {
	t.Helper()
	s := &scriptedChatServer{t: t, release: make(chan struct{}), reply: reply}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		idx := len(s.models)
		s.models = append(s.models, body.Model)
		release, stopped := s.release, s.stopped
		s.mu.Unlock()
		if !stopped {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		content, calls := s.reply(idx)
		w.Header().Set("Content-Type", "text/event-stream")
		sseHandler(content, "", calls)(w, r)
	}))
	t.Cleanup(s.srv.Close)
	t.Cleanup(func() {
		// Let a request still waiting through, or Close waits on it forever.
		s.mu.Lock()
		s.stopped = true
		close(s.release)
		s.mu.Unlock()
	})
	return s
}

func (s *scriptedChatServer) URL() string { return s.srv.URL }

// requestModel waits for request idx to arrive and reports the model it carried.
func (s *scriptedChatServer) requestModel(idx int) string {
	s.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		n := len(s.models)
		var got string
		if idx < n {
			got = s.models[idx]
		}
		s.mu.Unlock()
		if idx < n {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.t.Fatalf("request %d never arrived", idx)
	return ""
}

// letGo lets the requests waiting now through.
func (s *scriptedChatServer) letGo() {
	s.mu.Lock()
	close(s.release)
	s.release = make(chan struct{})
	s.mu.Unlock()
}

// A model chosen while a turn runs reaches the engine with the next message
// only: the running turn finishes on the model it started with, a parked turn
// keeps it for good, the session that replaces it gets the new one, and an
// idle selection applies at once while a selection without a credential
// changes nothing.
func TestBusyModelSwitchAppliesToNextMessageOnly(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	t.Setenv("LYONEX_NO_BG_REFRESH", "1")
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "key-a")
	t.Setenv("LYONEX_OTHER_API_KEY", "key-b")

	// Steps 0 and 2 ask for a tool so the turn goes on to a second request.
	srvA := newScriptedChatServer(t, func(idx int) (string, []model.ToolCall) {
		switch idx {
		case 0, 2:
			return "", []model.ToolCall{toolCall(fmt.Sprintf("c%d", idx), "read_file", `{"path":"notes.txt"}`)}
		default:
			return fmt.Sprintf("done %d\n", idx), nil
		}
	})
	srvB := newScriptedChatServer(t, func(idx int) (string, []model.ToolCall) {
		return "done other\n", nil
	})
	pf := &config.ProfilesFile{Active: "test", Profiles: []config.Profile{
		{Name: "test", Provider: "custom", BaseURL: srvA.URL(), Model: "old", API: "chat", APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY"},
		{Name: "other", Provider: "custom", BaseURL: srvB.URL(), Model: "alpha", API: "chat", APIKeyEnv: "LYONEX_OTHER_API_KEY"},
		{Name: "nokey", Provider: "custom", BaseURL: srvB.URL(), Model: "x", API: "chat", APIKeyEnv: "LYONEX_MISSING_KEY"},
	}}
	if err := config.SaveProfiles(pf); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}
	st, err := store.Open()
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	meta, err := st.Create(ws, "old", "model switch")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}

	var out, errOut lockedBuffer
	term, keys := liveInputTerminal(t, &out)
	a := &app{
		term:           term,
		stdout:         &out,
		stderr:         &errOut,
		lang:           "en",
		workspace:      ws,
		store:          st,
		profile:        pf.Profiles[0],
		client:         model.NewClient(srvA.URL(), "key-a", "chat", "en"),
		signals:        &turnSignalState{},
		bgCtx:          context.Background(),
		foregroundWake: make(chan struct{}, 1),
		perms:          perms,
		engine: &agent.Engine{
			Client:    model.NewClient(srvA.URL(), "key-a", "chat", "en"),
			Store:     st,
			SessionID: meta.ID,
			Model:     "old",
			Workspace: ws,
			Lang:      "en",
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
		},
	}
	a.engine.Approve = a.approveTool
	a.fgLoopActive.Store(true)
	// /new joins sharing for the fresh session; closing that host is cleanup,
	// after a turn parked by a failed assertion has finished writing.
	t.Cleanup(a.leaveSessionSharing)
	t.Cleanup(func() { settleTurns(t, a) })

	runTurn := func(prompt string) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.executeTurnOnForeground(context.Background(), sharing.TurnRequest{Actor: "host", Prompt: prompt, Local: true})
		}()
		return done
	}
	waitDone := func(done <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("turn %s never finished", what)
		}
	}
	pendingNotice := i18n.T("en", "models_switch_pending")
	countNotice := func(text string) int { return strings.Count(out.String(), text) }
	sessionModel := func(id string) string {
		t.Helper()
		got, err := st.Get(id)
		if err != nil {
			t.Fatalf("Get session: %v", err)
		}
		return got.Model
	}

	// Turn 1 runs on old; beta chosen mid-turn waits for the next message.
	done := runTurn("first")
	if got := srvA.requestModel(0); got != "old" {
		t.Fatalf("first request model = %q, want old", got)
	}
	typeKeys(t, keys, "/model beta\r")
	waitFor(t, "pending notice", func() bool { return countNotice(pendingNotice) == 1 })
	if got := a.engine.CurrentModel(); got != "old" {
		t.Fatalf("engine switched mid-turn: %q", got)
	}
	srvA.letGo()
	if got := srvA.requestModel(1); got != "old" {
		t.Fatalf("second step of the running turn used %q, want old", got)
	}
	srvA.letGo()
	waitDone(done, "one")
	if got := a.engine.CurrentModel(); got != "beta" {
		t.Fatalf("model after the turn = %q, want beta", got)
	}
	if a.profile.Model != "beta" || sessionModel(meta.ID) != "beta" {
		t.Fatalf("profile/session model = %q/%q, want beta/beta", a.profile.Model, sessionModel(meta.ID))
	}
	if countNotice(i18n.T("en", "models_switched", "beta")) != 0 {
		t.Errorf("deferred switch was announced as immediate:\n%s", out.String())
	}

	// Turn 2 runs on beta; a provider switch waits too, and /new parks the
	// turn: the parked engine keeps beta, the fresh session takes the switch.
	done = runTurn("second")
	if got := srvA.requestModel(2); got != "beta" {
		t.Fatalf("first request of turn two used %q, want beta", got)
	}
	typeKeys(t, keys, "/model other/alpha\r")
	waitFor(t, "second pending notice", func() bool { return countNotice(pendingNotice) == 2 })
	if got := a.engine.CurrentModel(); got != "beta" {
		t.Fatalf("engine switched mid-turn: %q", got)
	}
	oldID := meta.ID
	typeKeys(t, keys, "/new\r")
	waitDone(done, "two, parked by /new")
	if a.engine.SessionID == oldID || a.engine.CurrentModel() != "alpha" {
		t.Fatalf("fresh session = %s on %q, want a new session on alpha", a.engine.SessionID, a.engine.CurrentModel())
	}
	if got := a.engine.CurrentClient(); got == nil || got.BaseURL != srvB.URL() {
		t.Fatalf("fresh engine client = %+v, want %s", got, srvB.URL())
	}
	srvA.letGo()
	if got := srvA.requestModel(3); got != "beta" {
		t.Fatalf("parked turn's second step used %q, want beta", got)
	}
	srvA.letGo()
	waitFor(t, "parked turn to finish", func() bool { return a.backgroundTurns() == 0 })
	idx := strings.Index(out.String(), i18n.T("en", "session_created", a.engine.SessionID))
	if idx < 0 {
		t.Fatalf("new session notice missing:\n%s", out.String())
	}
	if strings.Contains(out.String()[idx:], "done 3") {
		t.Errorf("parked turn output leaked into the new session:\n%s", out.String()[idx:])
	}
	if sessionModel(oldID) != "beta" {
		t.Errorf("parked session model = %q, want beta: the selection followed the user", sessionModel(oldID))
	}
	if got := sessionModel(a.engine.SessionID); got != "alpha" {
		t.Errorf("new session model = %q, want alpha", got)
	}

	// The next message goes to the other provider with alpha.
	done = runTurn("third")
	if got := srvB.requestModel(0); got != "alpha" {
		t.Fatalf("request on the other provider used %q, want alpha", got)
	}
	srvB.letGo()
	waitDone(done, "three")
	if !strings.Contains(out.String(), "done other") {
		t.Errorf("answer from the other provider missing:\n%s", out.String())
	}

	// Idle: a selection without a credential changes nothing; a valid one
	// applies at once.
	before := out.String()
	if exit := a.handleSlashCommand("/model nokey/x"); exit {
		t.Fatal("handleSlashCommand returned exit=true")
	}
	if !strings.Contains(errOut.String(), errModelCredential.Error()) {
		t.Errorf("missing credential not reported: stderr=%q", errOut.String())
	}
	if added := out.String()[len(before):]; strings.Contains(added, i18n.T("en", "models_switched", "x")) || strings.Contains(added, pendingNotice) {
		t.Errorf("invalid selection announced a switch: %q", added)
	}
	if got := a.engine.CurrentModel(); got != "alpha" {
		t.Fatalf("invalid selection changed the model to %q", got)
	}
	if exit := a.handleSlashCommand("/model test/old"); exit {
		t.Fatal("handleSlashCommand returned exit=true")
	}
	if !strings.Contains(out.String(), i18n.T("en", "models_switched", "old")) {
		t.Errorf("idle switch not announced:\n%s", out.String())
	}
	if got := a.engine.CurrentModel(); got != "old" {
		t.Fatalf("idle switch did not reach the engine: %q", got)
	}
	if got := a.engine.CurrentClient(); got == nil || got.BaseURL != srvA.URL() {
		t.Fatalf("idle switch did not reach the client: %+v", got)
	}

	// And the next message uses it.
	done = runTurn("fourth")
	if got := srvA.requestModel(4); got != "old" {
		t.Fatalf("request after the idle switch used %q, want old", got)
	}
	srvA.letGo()
	waitDone(done, "four")
	if !strings.Contains(out.String(), "done 4") {
		t.Errorf("answer after the idle switch missing:\n%s", out.String())
	}
}
