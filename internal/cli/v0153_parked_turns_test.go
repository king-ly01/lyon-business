package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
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

// twoProfileBusyApp is an app on profile "test" (srvA) with profile "other"
// (srvB) beside it, running a turn that is blocked mid-way so /model, /fork
// and /language can be typed while it is busy.
type twoProfileBusyApp struct {
	a    *app
	keys *io.PipeWriter
	srvA *scriptedChatServer
	srvB *scriptedChatServer
	out  lockedBuffer
	st   *store.Store
	meta *store.SessionMeta
}

// newTwoProfileBusyApp starts the first turn with a reply script: a step that
// asks for a tool makes the turn go on to another request, which the server
// holds until letGo, so the turn is busy at a known request.
func newTwoProfileBusyApp(t *testing.T, script func(idx int) (string, []model.ToolCall)) *twoProfileBusyApp {
	t.Helper()
	ws, _, _ := setupEnv(t, "en")
	t.Setenv("LYONEX_NO_BG_REFRESH", "1")
	t.Setenv("LYONEX_TEST_API_KEY", "key-a")
	t.Setenv("LYONEX_OTHER_API_KEY", "key-b")
	p := &twoProfileBusyApp{
		srvA: newScriptedChatServer(t, script),
		srvB: newScriptedChatServer(t, func(idx int) (string, []model.ToolCall) {
			return fmt.Sprintf("done other %d\n", idx), nil
		}),
	}
	pf := &config.ProfilesFile{Active: "test", Profiles: []config.Profile{
		{Name: "test", Provider: "custom", BaseURL: p.srvA.URL(), Model: "old", API: "chat", APIKeyEnv: "LYONEX_TEST_API_KEY"},
		{Name: "other", Provider: "custom", BaseURL: p.srvB.URL(), Model: "alpha", API: "chat", APIKeyEnv: "LYONEX_OTHER_API_KEY"},
	}}
	if err := config.SaveProfiles(pf); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}
	st, err := store.Open()
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	p.st = st
	meta, err := st.Create(ws, "old", "parked turn")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	p.meta = meta
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	term, keys := liveInputTerminal(t, &p.out)
	p.keys = keys
	a := &app{
		term:           term,
		stdout:         &p.out,
		stderr:         io.Discard,
		lang:           "en",
		workspace:      ws,
		store:          st,
		profile:        pf.Profiles[0],
		client:         model.NewClient(p.srvA.URL(), "key-a", "chat", "en"),
		signals:        &turnSignalState{},
		bgCtx:          context.Background(),
		foregroundWake: make(chan struct{}, 1),
		perms:          perms,
		engine: &agent.Engine{
			Client:    model.NewClient(p.srvA.URL(), "key-a", "chat", "en"),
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
	// /fork joins sharing for the fresh session; closing that host is
	// cleanup, after every parked turn has finished writing.
	t.Cleanup(a.leaveSessionSharing)
	t.Cleanup(func() { settleTurns(t, a) })
	p.a = a
	return p
}

func (p *twoProfileBusyApp) runTurn(prompt string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.a.executeTurnOnForeground(context.Background(), sharing.TurnRequest{Actor: "host", Prompt: prompt, Local: true})
	}()
	return done
}

func (p *twoProfileBusyApp) waitDone(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("turn %s never finished", what)
	}
}

// A /language on the foreground rewrites the client's Lang while a turn
// parked by /fork is still streaming through a client of its own: the fresh
// engine must hold a clone, never the parked engine's client, or the parked
// turn's next request reads Lang under the write. Run under -race.
func TestBusyForkThenLanguageDoesNotRaceParkedClient(t *testing.T) {
	p := newTwoProfileBusyApp(t, func(idx int) (string, []model.ToolCall) {
		if idx == 0 {
			return "", []model.ToolCall{toolCall("c0", "read_file", `{"path":"notes.txt"}`)}
		}
		return fmt.Sprintf("done %d\n", idx), nil
	})
	a := p.a
	done := p.runTurn("first")
	if got := p.srvA.requestModel(0); got != "old" {
		t.Fatalf("first request model = %q, want old", got)
	}
	p.srvA.letGo()
	// The tool ran; the turn now waits on its second request, which the
	// server holds: errStyle(), and with it the read of Lang, comes only
	// once that request is answered.
	if got := p.srvA.requestModel(1); got != "old" {
		t.Fatalf("second request model = %q, want old", got)
	}
	parked := a.engine
	parkedClient := a.engine.CurrentClient()
	if parkedClient == nil {
		t.Fatal("no client on the engine")
	}

	typeKeys(t, p.keys, "/fork language race\r")
	p.waitDone(t, done, "parked by /fork")
	if a.isTurnActive() || a.backgroundTurns() != 1 {
		t.Fatalf("turn not parked: active=%v background=%d", a.isTurnActive(), a.backgroundTurns())
	}
	freshClient := a.engine.CurrentClient()
	if freshClient == parkedClient {
		t.Fatal("fresh engine aliases the parked engine's client")
	}
	if freshClient.BaseURL != parkedClient.BaseURL || freshClient.APIKey != parkedClient.APIKey {
		t.Fatalf("clone changed the endpoint: %+v vs %+v", freshClient, parkedClient)
	}

	// A turn parked by /fork keeps streaming through its own client, and
	// errStyle reads that client's Lang for every request it makes. The
	// reads below stand in for them while the foreground switches language:
	// with a clone they touch another word, with an alias the race detector
	// reports the pair.
	stopReads := make(chan struct{})
	readsDone := make(chan struct{})
	go func() {
		defer close(readsDone)
		for {
			select {
			case <-stopReads:
				return
			default:
				_ = parkedClient.Lang
			}
		}
	}()
	if exit := a.handleSlashCommand("/language de"); exit {
		t.Fatal("handleSlashCommand returned exit=true")
	}
	close(stopReads)
	<-readsDone
	if a.lang != "de" || a.engine.Lang != "de" || freshClient.Lang != "de" {
		t.Fatalf("foreground language = %q/%q/%q, want de", a.lang, a.engine.Lang, freshClient.Lang)
	}
	if parked.Lang != "en" || parkedClient.Lang != "en" {
		t.Fatalf("parked turn's language = %q/%q, want it untouched (en)", parked.Lang, parkedClient.Lang)
	}

	// The parked turn reads Lang on its own client for its second request,
	// after the write above, and finishes on the language it started with.
	p.srvA.letGo()
	waitFor(t, "parked turn to finish", func() bool { return a.backgroundTurns() == 0 })
	if parkedClient.Lang != "en" {
		t.Fatalf("parked client's language = %q, want en", parkedClient.Lang)
	}
}

// Two /model choices during one busy turn: the first switches profile, the
// second picks another model within that new profile and carries no client
// of its own. The pending selection must keep the new profile's client, or
// the next request sends the new profile's model to the old endpoint.
func TestBusyConsecutiveModelSwitchesKeepNewProfileClient(t *testing.T) {
	p := newTwoProfileBusyApp(t, func(idx int) (string, []model.ToolCall) {
		return fmt.Sprintf("done %d\n", idx), nil
	})
	a := p.a
	done := p.runTurn("first")
	if got := p.srvA.requestModel(0); got != "old" {
		t.Fatalf("first request model = %q, want old", got)
	}
	pendingNotice := i18n.T("en", "models_switch_pending")

	typeKeys(t, p.keys, "/model other/alpha\r")
	waitFor(t, "first pending notice", func() bool { return strings.Count(p.out.String(), pendingNotice) == 1 })
	if a.profile.Name != "other" || a.client == nil || a.client.BaseURL != p.srvB.URL() {
		t.Fatalf("profile after the first switch = %q %v, want other on %s", a.profile.Name, a.client, p.srvB.URL())
	}
	typeKeys(t, p.keys, "/model other/gamma\r")
	waitFor(t, "second pending notice", func() bool { return strings.Count(p.out.String(), pendingNotice) == 2 })
	if a.profile.Model != "gamma" {
		t.Fatalf("profile model after the second switch = %q, want gamma", a.profile.Model)
	}
	// Still the first turn's model until the turn ends.
	if got := a.engine.CurrentModel(); got != "old" {
		t.Fatalf("engine switched mid-turn: %q", got)
	}

	p.srvA.letGo()
	p.waitDone(t, done, "one")
	if got := a.engine.CurrentModel(); got != "gamma" {
		t.Fatalf("model after the turn = %q, want gamma", got)
	}
	engineClient := a.engine.CurrentClient()
	if engineClient == nil || engineClient.BaseURL != p.srvB.URL() || engineClient.APIKey != "key-b" {
		t.Fatalf("engine client after the turn = %+v, want profile other on %s with key-b", engineClient, p.srvB.URL())
	}

	// The next message goes to the new profile with the new model.
	done = p.runTurn("second")
	if got := p.srvB.requestModel(0); got != "gamma" {
		t.Fatalf("request after the two switches used %q on the other profile, want gamma", got)
	}
	p.srvB.letGo()
	p.waitDone(t, done, "two")
	if !strings.Contains(p.out.String(), "done other 0") {
		t.Errorf("answer from the other provider missing:\n%s", p.out.String())
	}
}

// One session can be parked twice before its first turn ends: /new parks
// turn 1, /resume brings the session back, /new parks turn 2 as well. Both
// turns are tracked, turn 1's ending removes only turn 1, and the exit
// barrier waits for turn 2 too.
func TestParkedTurnsForSameSessionAreBothTrackedAndAwaited(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	a := &app{engine: &agent.Engine{SessionID: "same-session", Workspace: ws, Model: "mock-model"}}
	const sid = "same-session"
	var cancels [2]atomic.Int32
	park := func(i int) chan struct{} {
		t.Helper()
		_, done := a.beginActiveTurn(func() { cancels[i].Add(1) })
		if !a.parkActiveTurnForSwitch() {
			t.Fatal("parkActiveTurnForSwitch did not park the active turn")
		}
		// The switch that parked the turn left a session-less engine; the
		// user resumes the same session and prompts it again.
		a.engine.SessionID = sid
		return done
	}
	done1 := park(0)
	done2 := park(1)
	if a.engine.SessionID != sid {
		t.Fatalf("session = %q, want %s", a.engine.SessionID, sid)
	}
	if n := a.backgroundTurns(); n != 2 {
		t.Fatalf("parked turns for one session = %d, want 2", n)
	}
	a.bgTurnsMu.Lock()
	sids := make([]string, 0, len(a.bgTurns))
	for _, turn := range a.bgTurns {
		sids = append(sids, turn.sid)
	}
	a.bgTurnsMu.Unlock()
	if len(sids) != 2 || sids[0] != sid || sids[1] != sid {
		t.Fatalf("parked session ids = %q, want %q twice", sids, sid)
	}
	// The exit barrier cancels both and waits for both: with neither ended
	// it runs out of time, having cancelled each turn once.
	if a.settleBackgroundTurnsWith(50 * time.Millisecond) {
		t.Fatal("the exit barrier passed while both turns were still running")
	}
	if cancels[0].Load() != 1 || cancels[1].Load() != 1 {
		t.Fatalf("cancels = %d/%d, want each parked turn cancelled once", cancels[0].Load(), cancels[1].Load())
	}

	// Turn 1 ends: its cleanup removes its own entry only, and the next exit
	// still cancels and waits for turn 2.
	close(done1)
	waitFor(t, "turn 1 to leave the map", func() bool { return a.backgroundTurns() == 1 })
	if a.settleBackgroundTurnsWith(50 * time.Millisecond) {
		t.Fatal("the exit barrier passed while turn 2 was still running")
	}
	if cancels[0].Load() != 1 || cancels[1].Load() != 2 {
		t.Fatalf("cancels = %d/%d, want turn 1 untouched and turn 2 cancelled again", cancels[0].Load(), cancels[1].Load())
	}

	// Turn 2 ends as well: the barrier passes and the map is empty.
	close(done2)
	if !a.settleBackgroundTurns() {
		t.Fatal("the exit barrier did not pass once both turns had ended")
	}
	waitFor(t, "turn 2 to leave the map", func() bool { return a.backgroundTurns() == 0 })
	if !a.settleBackgroundTurns() {
		t.Fatal("the exit barrier did not pass with nothing parked")
	}
}
