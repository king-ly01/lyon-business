package sharing

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func setup(t *testing.T) context.Context {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func start(t *testing.T, cfg HostConfig) *Host {
	t.Helper()
	h, err := NewHost(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
	})
	return h
}

func receive[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v, ok := <-ch:
		if !ok {
			t.Fatal("channel closed early")
		}
		return v
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		panic("unreachable")
	}
}

func TestDescriptorAndAuth(t *testing.T) {
	ctx := setup(t)
	for _, id := range []string{"", " ", "a b", "a/b", `a\b`, "a..b"} {
		if validateSessionID(id) == nil {
			t.Fatalf("accepted %q", id)
		}
	}
	link, err := AcquireOrAttach(ctx, "demo", time.Second, func() (*Host, error) { return NewHost(HostConfig{SessionID: "demo"}) })
	if err != nil {
		t.Fatal(err)
	}
	defer link.Host.Close()
	d, err := LoadDescriptor("demo")
	if err != nil || d != link.Descriptor {
		t.Fatalf("descriptor round trip: %v", err)
	}
	ip, _, err := net.SplitHostPort(d.Addr)
	if err != nil || ip != "127.0.0.1" || len(d.Token) != 64 {
		t.Fatal("invalid host descriptor")
	}
	dir, err := RuntimeDir()
	if err != nil {
		t.Fatal(err)
	}
	for file, mode := range map[string]os.FileMode{"": 0700, "demo.lock": 0600, "demo.host.lock": 0600, "demo.json": 0600} {
		info, err := os.Stat(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Errorf("%s: %o", file, info.Mode().Perm())
		}
	}
	for _, path := range []string{"state", "events", "messages", "approvals", "questions", "cancel", "compact", "effort"} {
		method := "POST"
		if path == "state" || path == "events" {
			method = "GET"
		}
		req, err := http.NewRequestWithContext(ctx, method, "http://"+d.Addr+"/v1/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 401 {
			t.Errorf("%s: %s", path, res.Status)
		}
	}
	if _, ok := ProbeDescriptor(ctx, d); !ok {
		t.Fatal("live host failed probe")
	}
	d.SessionID = "other"
	if _, ok := ProbeDescriptor(ctx, d); ok {
		t.Fatal("wrong session passed probe")
	}
	d.SessionID = "demo"
	d.Token = ""
	if _, ok := ProbeDescriptor(ctx, d); ok {
		t.Fatal("missing token passed probe")
	}
}

func TestStreamingAndTurns(t *testing.T) {
	ctx := setup(t)
	turns := make(chan TurnRequest, 18)
	release := make(chan struct{})
	canceled := make(chan bool, 1)
	h := start(t, HostConfig{SessionID: "live", OnCancel: func() { canceled <- true }, OnTurn: func(c context.Context, r TurnRequest) {
		turns <- r
		select {
		case <-release:
		case <-c.Done():
		}
	}})
	c := NewAttachClient(h.Descriptor())
	a, ae := c.Subscribe(ctx)
	b, be := NewAttachClient(h.Descriptor()).Subscribe(ctx)
	for _, ch := range []<-chan Event{a, b} {
		if ev := receive(t, ctx, ch); ev.Type != EventSnapshot || ev.SessionID != "live" {
			t.Fatal(ev)
		}
	}
	h.Broadcast(Event{Type: EventTextDelta, Delta: "one\ntwo"})
	for _, ch := range []<-chan Event{a, b} {
		if ev := receive(t, ctx, ch); ev.Seq != 1 || ev.Delta != "one\ntwo" {
			t.Fatal(ev)
		}
	}
	if _, err := c.SendPrompt(ctx, "  "); err == nil {
		t.Fatal("accepted empty prompt")
	}
	if queued, err := c.SendPrompt(ctx, "peer"); queued || err != nil {
		t.Fatalf("first prompt: %v %v", queued, err)
	}
	if r := receive(t, ctx, turns); r.Local || r.Actor != c.ActorID || r.Prompt != "peer" {
		t.Fatal(r)
	}
	if err := h.SubmitLocalPrompt("local"); err != nil {
		t.Fatal(err)
	}
	for range 15 {
		if queued, err := c.SendPrompt(ctx, "later"); !queued || err != nil {
			t.Fatalf("queue: %v %v", queued, err)
		}
	}
	if _, err := c.SendPrompt(ctx, "overflow"); !errors.Is(err, ErrQueueFull) {
		t.Fatal(err)
	}
	if err := c.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	receive(t, ctx, canceled)
	close(release)
	if r := receive(t, ctx, turns); !r.Local || r.Prompt != "local" {
		t.Fatal(r)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []<-chan Event{a, b} {
		if ev := receive(t, ctx, ch); ev.Type != EventHostClosing {
			t.Fatal(ev)
		}
	}
	for _, ch := range []<-chan error{ae, be} {
		if err := receive(t, ctx, ch); !errors.Is(err, ErrHostClosed) {
			t.Fatal(err)
		}
	}
}

func TestFirstResponder(t *testing.T) {
	ctx := setup(t)
	h := start(t, HostConfig{SessionID: "race"})
	a, b := NewAttachClient(h.Descriptor()), NewAttachClient(h.Descriptor())
	events, _ := a.Subscribe(ctx)
	receive(t, ctx, events)
	local := make(chan context.Context, 1)
	done := make(chan bool, 1)
	go func() {
		d, actor, err := h.RequestApproval(ctx, "write", "write", "file", func(c context.Context) (int, error) {
			local <- c
			<-c.Done()
			return 0, c.Err()
		})
		done <- d == 2 && actor == a.ActorID && err == nil
	}()
	promptCtx := receive(t, ctx, local)
	ev := receive(t, ctx, events)
	if ev.Type != EventApprovalRequest || ev.Approval == nil {
		t.Fatal(ev)
	}
	id := ev.Approval.ID
	for _, choice := range []int{5, 6} {
		if err := a.SendApproval(ctx, id, choice); err == nil {
			t.Fatal("peer was allowed to approve unsandboxed execution", choice)
		}
	}
	if err := a.SendApproval(ctx, id, 2); err != nil {
		t.Fatal(err)
	}
	if promptCtx.Err() != context.Canceled {
		t.Fatal("local prompt still running")
	}
	if err := b.SendApproval(ctx, id, 1); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if !receive(t, ctx, done) {
		t.Fatal("wrong approval winner")
	}
	if ev := receive(t, ctx, events); ev.Type != EventApprovalResolved || ev.Actor != a.ActorID || ev.Decision != 2 {
		t.Fatal(ev)
	}
	go func() {
		answer, actor, err := h.RequestQuestion(ctx, tools.QuestionRequest{Question: "name?"}, nil)
		done <- answer.Custom == "peer" && actor == b.ActorID && err == nil
	}()
	ev = receive(t, ctx, events)
	if ev.Type != EventQuestionRequest || ev.Question == nil {
		t.Fatal(ev)
	}
	if err := b.SendQuestion(ctx, ev.Question.ID, tools.QuestionResponse{Custom: "peer"}); err != nil {
		t.Fatal(err)
	}
	if !receive(t, ctx, done) {
		t.Fatal("wrong answer")
	}
	if ev := receive(t, ctx, events); ev.Type != EventQuestionResolved {
		t.Fatal(ev)
	}
	d, actor, err := h.RequestApproval(ctx, "read", "read", "", func(context.Context) (int, error) { return 1, nil })
	if err != nil || d != 1 || actor != "host" {
		t.Fatal(d, actor, err)
	}
	s, err := a.State(ctx)
	if err != nil || s.PendingApproval != nil || s.PendingQuestion != nil {
		t.Fatal(s, err)
	}
}

func TestLifecycleHostLockPreventsSplitBrainOnProbeTimeout(t *testing.T) {
	ctx := setup(t)
	const id = "lifecycle"
	checkHeld := func(want bool) {
		t.Helper()
		if held, err := IsHostLockHeld(id); err != nil || held != want {
			t.Fatalf("held = %v, want %v, err = %v", held, want, err)
		}
	}
	checkHeld(false)
	first, err := AcquireOrAttach(ctx, id, time.Second, func() (*Host, error) {
		return NewHost(HostConfig{SessionID: id})
	})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Host.Close()
	checkHeld(true)
	if _, err := AcquireHostLock(id); !errors.Is(err, ErrHostLockHeld) {
		t.Fatalf("competing lock: %v", err)
	}
	calls := 0
	makeHost := func() (*Host, error) {
		calls++
		return start(t, HostConfig{SessionID: id}), nil
	}
	probeWhileStateBlocked := func() error {
		first.Host.mu.Lock()
		defer first.Host.mu.Unlock()
		_, err := AcquireOrAttach(ctx, id, 25*time.Millisecond, makeHost)
		return err
	}
	err = probeWhileStateBlocked()
	if !errors.Is(err, ErrHostLockHeld) || calls != 0 {
		t.Fatalf("slow probe: calls=%d err=%v", calls, err)
	}
	if d, err := LoadDescriptor(id); err != nil || d != first.Descriptor {
		t.Fatalf("lost live descriptor: %v", err)
	}
	if err := first.Host.Close(); err != nil {
		t.Fatal(err)
	}
	checkHeld(false)
	dir, err := RuntimeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, id+".host.lock")); err != nil {
		t.Fatal(err)
	}
	release, err := AcquireHostLock(id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	checkHeld(true)
	if _, err := AcquireOrAttach(ctx, id, time.Second, makeHost); !errors.Is(err, ErrHostLockHeld) || calls != 0 {
		t.Fatalf("lock without descriptor: calls=%d err=%v", calls, err)
	}
	path := filepath.Join(dir, id+".json")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireOrAttach(ctx, id, time.Second, makeHost); !errors.Is(err, ErrHostLockHeld) || calls != 0 {
		t.Fatalf("lock with invalid descriptor: calls=%d err=%v", calls, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "{" {
		t.Fatalf("changed invalid descriptor while lock held: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	next, err := AcquireOrAttach(ctx, id, time.Second, makeHost)
	if err != nil || next.Mode != ModeHost || calls != 1 {
		t.Fatalf("takeover: calls=%d err=%v", calls, err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	checkHeld(true)
}

func TestHostFactoryFailureReleasesLock(t *testing.T) {
	ctx := setup(t)
	dir, err := RuntimeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, factory := range []func() (*Host, error){
		func() (*Host, error) { return nil, errors.New("failed to start") },
		func() (*Host, error) { return nil, nil },
		func() (*Host, error) { return NewHost(HostConfig{SessionID: "wrong"}) },
		func() (*Host, error) {
			if err := os.Mkdir(filepath.Join(dir, "retry.json"), 0700); err != nil {
				t.Fatal(err)
			}
			return NewHost(HostConfig{SessionID: "retry"})
		},
	} {
		if _, err := AcquireOrAttach(ctx, "retry", time.Second, factory); err == nil {
			t.Fatal("accepted invalid factory result")
		}
		if held, err := IsHostLockHeld("retry"); err != nil || held {
			t.Fatalf("lock after failed start: held=%v err=%v", held, err)
		}
	}
}

func TestCompactAndEffortRPC(t *testing.T) {
	ctx := setup(t)
	h := start(t, HostConfig{SessionID: "rpc",
		OnCompact: func(_ context.Context, actor string) (int, int, error) {
			if actor != "peer" {
				return 9, 8, errors.New("compact failed")
			}
			return 9, 2, nil
		},
		OnEffort: func(effort string) error {
			if effort != "high" {
				return errors.New("unsupported effort")
			}
			return nil
		},
	})
	c := NewAttachClient(h.Descriptor())
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"compact", "", 200}, {"cancel", "", 200}, {"effort", "", 400},
		{"compact", "{", 400}, {"cancel", "{", 400}, {"effort", "{", 400},
		{"compact", "{}x", 400}, {"cancel", "{}{}", 400}, {"effort", `{"effort":"high"}x`, 400},
	} {
		d := h.Descriptor()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+d.Addr+"/v1/"+tc.path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+d.Token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.status {
			t.Errorf("%s body %q: %s", tc.path, tc.body, res.Status)
		}
	}
	if before, after, err := c.Compact(ctx); before != 9 || after != 8 || err == nil || err.Error() != "compact failed" {
		t.Fatal(before, after, err)
	}
	c.ActorID = "peer"
	if before, after, err := c.Compact(ctx); before != 9 || after != 2 || err != nil {
		t.Fatal(before, after, err)
	}
	if err := c.SetEffort(ctx, "high"); err != nil {
		t.Fatal(err)
	}
	for _, effort := range []string{"unknown", ""} {
		if err := c.SetEffort(ctx, effort); err == nil || !strings.Contains(err.Error(), "unsupported effort") {
			t.Fatalf("lost effort error: %v", err)
		}
	}
	bare := NewAttachClient(start(t, HostConfig{SessionID: "bare"}).Descriptor())
	_, _, err := bare.Compact(ctx)
	for _, err := range []error{err, bare.SetEffort(ctx, "high")} {
		if err == nil || !strings.Contains(err.Error(), "501") {
			t.Fatalf("missing callback: %v", err)
		}
	}
	events, _ := c.Subscribe(ctx)
	receive(t, ctx, events)
	for _, terminal := range []string{"post", EventCancel, EventTurnDone} {
		done := make(chan error, 2)
		go func() {
			_, _, err := h.RequestApproval(ctx, "write", "write", "", nil)
			done <- err
		}()
		go func() {
			_, _, err := h.RequestQuestion(ctx, tools.QuestionRequest{Question: "name?"}, nil)
			done <- err
		}()
		for range 2 {
			if ev := receive(t, ctx, events); ev.Type != EventApprovalRequest && ev.Type != EventQuestionRequest {
				t.Fatal(ev)
			}
		}
		switch terminal {
		case "post":
			if err := c.Cancel(ctx); err != nil {
				t.Fatal(err)
			}
		case EventCancel:
			h.BroadcastCancel(c.ActorID)
		case EventTurnDone:
			h.Broadcast(Event{Type: terminal, Actor: c.ActorID})
		}
		want := map[string]bool{EventApprovalResolved: true, EventQuestionResolved: true}
		for range 2 {
			if err := receive(t, ctx, done); !errors.Is(err, context.Canceled) {
				t.Fatalf("%s: %v", terminal, err)
			}
			ev := receive(t, ctx, events)
			if !want[ev.Type] || ev.Actor != c.ActorID || ev.Error != context.Canceled.Error() {
				t.Fatal(terminal, ev)
			}
			delete(want, ev.Type)
		}
		if terminal != "post" {
			if ev := receive(t, ctx, events); ev.Type != terminal || ev.Actor != c.ActorID {
				t.Fatal(ev)
			}
		}
		if s, err := c.State(ctx); err != nil || s.PendingApproval != nil || s.PendingQuestion != nil {
			t.Fatalf("%s: pending state %+v err=%v", terminal, s, err)
		}
	}
}

func TestCompactDuringShutdown(t *testing.T) {
	ctx := setup(t)
	drained := make(chan struct{})
	turn := make(chan struct{}, 1)
	compact := make(chan context.Context, 1)
	cfg := HostConfig{SessionID: "shutdown",
		OnTurn: func(context.Context, TurnRequest) {
			turn <- struct{}{}
			<-drained
		},
		OnCompact: func(c context.Context, _ string) (int, int, error) {
			compact <- c
			<-c.Done()
			return 0, 0, c.Err()
		},
	}
	link, err := AcquireOrAttach(ctx, cfg.SessionID, time.Second, func() (*Host, error) { return NewHost(cfg) })
	if err != nil {
		t.Fatal(err)
	}
	h := link.Host
	defer h.Close()
	defer close(drained)
	if err := h.SubmitLocalPrompt("work"); err != nil {
		t.Fatal(err)
	}
	receive(t, ctx, turn)
	c := NewAttachClient(h.Descriptor())
	done := make(chan error, 1)
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _, err := c.Compact(request)
		done <- err
	}()
	clientCall := receive(t, ctx, compact)
	cancel()
	if err := receive(t, ctx, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("client cancellation: %v", err)
	}
	select {
	case <-clientCall.Done():
	case <-ctx.Done():
		t.Fatal("client cancellation did not reach compact")
	}
	go func() {
		_, _, err := c.Compact(ctx)
		done <- err
	}()
	inflight := receive(t, ctx, compact)
	go h.Close()
	if err := receive(t, ctx, done); err == nil || inflight.Err() != context.Canceled {
		t.Fatalf("compact not canceled by shutdown: %v", err)
	}
	if held, err := IsHostLockHeld(cfg.SessionID); err != nil || !held {
		t.Fatalf("lock lost while draining: %v", err)
	}
	_, _, err = c.Compact(ctx)
	for _, err := range []error{err, c.SetEffort(ctx, "high"), c.Cancel(ctx)} {
		if !errors.Is(err, ErrHostClosed) {
			t.Fatalf("during shutdown: %v", err)
		}
	}
}

func TestStreamSeqDedup(t *testing.T) {
	ctx := setup(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(typ string, seq int) {
			fmt.Fprintf(w, "data: {\"type\":%q,\"seq\":%d}\n\n", typ, seq)
		}
		send(EventSnapshot, 2)
		for _, seq := range []int{1, 2, 3, 3, 4} {
			send(EventTextDelta, seq)
		}
		send(EventHostClosing, 5)
	}))
	defer srv.Close()
	events, errs := NewAttachClient(Descriptor{Addr: srv.Listener.Addr().String()}).Subscribe(ctx)
	for i, typ := range []string{EventSnapshot, EventTextDelta, EventTextDelta, EventHostClosing} {
		if ev := receive(t, ctx, events); ev.Type != typ || ev.Seq != uint64(i+2) {
			t.Fatalf("event %d: %s seq=%d", i, ev.Type, ev.Seq)
		}
	}
	if err := receive(t, ctx, errs); !errors.Is(err, ErrHostClosed) {
		t.Fatal(err)
	}
}

func TestTakeover(t *testing.T) {
	ctx := setup(t)
	makeHost := func() (*Host, error) { return NewHost(HostConfig{SessionID: "election"}) }
	old, err := AcquireOrAttach(ctx, "election", time.Second, makeHost)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Host.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDescriptor("election"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	// Simulate a crash by restoring the descriptor of the stopped listener.
	if err := WithSessionLock("election", func(dir string) error { return SaveDescriptorLocked(dir, old.Descriptor) }); err != nil {
		t.Fatal(err)
	}
	const n = 8
	results := make(chan *Link, n)
	gate := make(chan struct{})
	for range n {
		go func() {
			<-gate
			link, err := AcquireOrAttach(ctx, "election", time.Second, makeHost)
			if err != nil {
				t.Error(err)
			}
			results <- link
		}()
	}
	close(gate)
	hosts, clients := 0, 0
	var token string
	for range n {
		link := receive(t, ctx, results)
		if link == nil {
			continue
		}
		if link.Mode == ModeHost {
			hosts++
			defer link.Host.Close()
		} else if link.Mode == ModeClient && link.Client != nil {
			clients++
		}
		if token != "" && token != link.Descriptor.Token {
			t.Error("split election")
		}
		token = link.Descriptor.Token
	}
	if hosts != 1 || clients != n-1 || token == old.Descriptor.Token {
		t.Fatalf("hosts=%d clients=%d", hosts, clients)
	}
	if err := WithSessionLock("election", func(dir string) error { return RemoveDescriptorIfMatchLocked(dir, "election", old.Descriptor.Token) }); err != nil {
		t.Fatal(err)
	}
	if d, err := LoadDescriptor("election"); err != nil || d.Token != token {
		t.Fatal("replacement descriptor lost")
	}
}

func TestCumulativeUsageSyncAndTakeover(t *testing.T) {
	ctx := setup(t)
	var mu sync.Mutex
	hostUsage := model.Usage{PromptTokens: 120, CompletionTokens: 30, TotalTokens: 150}
	getHostUsage := func() model.Usage {
		mu.Lock()
		defer mu.Unlock()
		return hostUsage
	}

	const sid = "usage-sync"
	oldLink, err := AcquireOrAttach(ctx, sid, time.Second, func() (*Host, error) {
		return NewHost(HostConfig{SessionID: sid, CurrentUsage: getHostUsage})
	})
	if err != nil || oldLink.Mode != ModeHost || oldLink.Host == nil {
		t.Fatalf("acquire host: %+v err=%v", oldLink, err)
	}
	defer oldLink.Host.Close()

	// Mid-session peer attaches BEFORE any new turn runs and receives prior usage immediately.
	peerLink, err := AcquireOrAttach(ctx, sid, time.Second, func() (*Host, error) {
		t.Fatal("unexpected second host creation")
		return nil, nil
	})
	if err != nil || peerLink.Mode != ModeClient || peerLink.Client == nil {
		t.Fatalf("attach peer: %+v err=%v", peerLink, err)
	}
	if got := peerLink.Client.TotalUsage(); got != hostUsage {
		t.Fatalf("initial peer TotalUsage = %+v, want %+v", got, hostUsage)
	}

	events, errs := peerLink.Client.Subscribe(ctx)
	snapEv := receive(t, ctx, events)
	if snapEv.Type != EventSnapshot || snapEv.TotalUsage == nil || *snapEv.TotalUsage != hostUsage {
		t.Fatalf("snapshot event = %+v, want TotalUsage %+v", snapEv, hostUsage)
	}

	// Host finishes a turn and broadcasts EventTurnDone without explicitly populating TotalUsage:
	// Host populates TotalUsage from CurrentUsage while step Usage stays distinct.
	stepUsage := model.Usage{PromptTokens: 80, CompletionTokens: 20, TotalTokens: 100}
	mu.Lock()
	hostUsage = model.Usage{PromptTokens: 200, CompletionTokens: 50, TotalTokens: 250}
	wantAfterTurn := hostUsage
	mu.Unlock()
	oldLink.Host.Broadcast(Event{Type: EventUsage, Usage: &stepUsage})
	oldLink.Host.Broadcast(Event{Type: EventTurnDone, Actor: "host"})

	evUsage := receive(t, ctx, events)
	if evUsage.Type != EventUsage || evUsage.Usage == nil || *evUsage.Usage != stepUsage || evUsage.TotalUsage != nil {
		t.Fatalf("step usage event = %+v", evUsage)
	}
	evDone := receive(t, ctx, events)
	if evDone.Type != EventTurnDone || evDone.TotalUsage == nil || *evDone.TotalUsage != wantAfterTurn {
		t.Fatalf("turn_done event = %+v, want TotalUsage %+v", evDone, wantAfterTurn)
	}
	if got := peerLink.Client.TotalUsage(); got != wantAfterTurn {
		t.Fatalf("peer TotalUsage after turn = %+v, want %+v", got, wantAfterTurn)
	}

	// Host closes; peer sees EventHostClosing with TotalUsage and takes over preserving cumulative totals.
	if err := oldLink.Host.Close(); err != nil {
		t.Fatal(err)
	}
	evClose := receive(t, ctx, events)
	if evClose.Type != EventHostClosing || evClose.TotalUsage == nil || *evClose.TotalUsage != wantAfterTurn {
		t.Fatalf("closing event = %+v, want TotalUsage %+v", evClose, wantAfterTurn)
	}
	if err := receive(t, ctx, errs); !errors.Is(err, ErrHostClosed) {
		t.Fatalf("stream err = %v, want ErrHostClosed", err)
	}

	inheritedUsage := peerLink.Client.TotalUsage()
	if inheritedUsage != wantAfterTurn {
		t.Fatalf("inherited usage = %+v, want %+v", inheritedUsage, wantAfterTurn)
	}
	newLink, err := AcquireOrAttach(ctx, sid, time.Second, func() (*Host, error) {
		h, err := NewHost(HostConfig{SessionID: sid})
		if err == nil {
			h.SetTotalUsage(inheritedUsage)
		}
		return h, err
	})
	if err != nil || newLink.Mode != ModeHost || newLink.Host == nil {
		t.Fatalf("takeover host: %+v err=%v", newLink, err)
	}
	defer newLink.Host.Close()

	observer := NewAttachClient(newLink.Descriptor)
	snap, err := observer.State(ctx)
	if err != nil || snap.TotalUsage == nil || *snap.TotalUsage != wantAfterTurn {
		t.Fatalf("takeover host State = %+v err=%v, want TotalUsage %+v", snap, err, wantAfterTurn)
	}

	// Without CurrentUsage callback, Host accumulates EventUsage and respects explicit TotalUsage overrides.
	accHost := start(t, HostConfig{SessionID: "acc-only"})
	accClient := NewAttachClient(accHost.Descriptor())
	accEvents, _ := accClient.Subscribe(ctx)
	if ev := receive(t, ctx, accEvents); ev.Type != EventSnapshot || ev.TotalUsage != nil {
		t.Fatalf("expected nil initial TotalUsage on fresh host, got %+v", ev)
	}
	accHost.Broadcast(Event{Type: EventUsage, Usage: &model.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}})
	accHost.Broadcast(Event{Type: EventUsage, Usage: &model.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30}})
	accHost.Broadcast(Event{Type: EventTurnDone, Actor: "host"})
	receive(t, ctx, accEvents)
	receive(t, ctx, accEvents)
	doneAcc := receive(t, ctx, accEvents)
	wantAcc := model.Usage{PromptTokens: 30, CompletionTokens: 15, TotalTokens: 45}
	if doneAcc.TotalUsage == nil || *doneAcc.TotalUsage != wantAcc {
		t.Fatalf("accumulated turn_done = %+v, want %+v", doneAcc, wantAcc)
	}
	override := model.Usage{PromptTokens: 99, CompletionTokens: 1, TotalTokens: 100}
	accHost.Broadcast(Event{Type: EventTurnDone, Actor: "host", TotalUsage: &override})
	doneOverride := receive(t, ctx, accEvents)
	if doneOverride.TotalUsage == nil || *doneOverride.TotalUsage != override || accClient.TotalUsage() != override {
		t.Fatalf("override turn_done = %+v client=%+v, want %+v", doneOverride, accClient.TotalUsage(), override)
	}
}

func TestHostVersionAndPIDPropagation(t *testing.T) {
	ctx := setup(t)
	link, err := AcquireOrAttach(ctx, "ver-session", time.Second, func() (*Host, error) {
		return NewHost(HostConfig{SessionID: "ver-session", Version: "0.16.2"})
	})
	if err != nil || link.Mode != ModeHost || link.Host == nil {
		t.Fatalf("acquire host: link=%+v err=%v", link, err)
	}
	defer link.Host.Close()
	if link.Descriptor.Version != "0.16.2" || link.Descriptor.PID != os.Getpid() {
		t.Fatalf("host descriptor = %+v", link.Descriptor)
	}

	peer, err := AcquireOrAttach(ctx, "ver-session", time.Second, func() (*Host, error) {
		t.Fatal("peer should attach instead of creating a host")
		return nil, nil
	})
	if err != nil || peer.Mode != ModeClient || peer.Client == nil {
		t.Fatalf("attach peer: link=%+v err=%v", peer, err)
	}
	if peer.Client.HostVersion() != "0.16.2" || peer.Client.HostPID() != os.Getpid() {
		t.Fatalf("peer host info = (%q, %d), want (%q, %d)", peer.Client.HostVersion(), peer.Client.HostPID(), "0.16.2", os.Getpid())
	}

	// Legacy host omitting version keeps HostVersion empty while still reporting HostPID.
	legacy, err := AcquireOrAttach(ctx, "legacy-session", time.Second, func() (*Host, error) {
		return NewHost(HostConfig{SessionID: "legacy-session"})
	})
	if err != nil || legacy.Mode != ModeHost || legacy.Host == nil {
		t.Fatalf("acquire legacy host: link=%+v err=%v", legacy, err)
	}
	defer legacy.Host.Close()
	legacyPeer, err := AcquireOrAttach(ctx, "legacy-session", time.Second, func() (*Host, error) {
		t.Fatal("legacy peer should attach")
		return nil, nil
	})
	if err != nil || legacyPeer.Mode != ModeClient || legacyPeer.Client == nil {
		t.Fatalf("attach legacy peer: link=%+v err=%v", legacyPeer, err)
	}
	if legacyPeer.Client.HostVersion() != "" || legacyPeer.Client.HostPID() != os.Getpid() {
		t.Fatalf("legacy peer host info = (%q, %d), want (%q, %d)", legacyPeer.Client.HostVersion(), legacyPeer.Client.HostPID(), "", os.Getpid())
	}
}
