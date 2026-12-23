package agent

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestSchedulerReadReuseAndRouting(t *testing.T) {
	isolateAgentTest(t)
	cfg := config.DefaultSchedule()
	cfg.Explore = "fast"
	cfg.Audit = "review"
	cfg.Core = "main"
	cfg.Batch = 3
	fs := newFakeServer(t, respondChat("a", "", nil, model.Usage{}), respondChat("b", "", nil, model.Usage{}), respondChat("c", "", nil, model.Usage{}))
	e := &Engine{Model: "parent", Client: fs.client(), Workspace: t.TempDir(), Scheduler: NewScheduler(cfg)}
	req := tools.DelegateRequest{Tasks: []tools.DelegateTask{{Title: "A", Prompt: "same"}, {Title: "B", Prompt: "same"}, {Role: "audit", Prompt: "same"}}}
	ctx := withDelegateWave(t.Context())
	out, err := e.delegate(ctx, req)
	if err != nil || fs.callCount() != 2 || strings.Count(out, "### Task") != 3 {
		t.Fatalf("%s %v calls=%d", out, err, fs.callCount())
	}
	if retry, err := e.delegate(ctx, req); err != nil || retry != out || fs.callCount() != 2 {
		t.Fatalf("repeated successful batch: %v calls=%d", err, fs.callCount())
	}
	both := string(fs.requestBody(0)) + string(fs.requestBody(1))
	for _, want := range []string{`"model":"fast"`, `"model":"review"`} {
		if !strings.Contains(both, want) {
			t.Error(want)
		}
	}
	if _, err = e.delegate(t.Context(), tools.DelegateRequest{Prompt: "same", Role: "core"}); err != nil || !strings.Contains(string(fs.requestBody(2)), `"model":"main"`) {
		t.Fatalf("new wave %v", err)
	}
	req.Tasks = append(req.Tasks, req.Tasks[0])
	if _, err = e.delegate(t.Context(), req); err == nil || fs.callCount() != 3 {
		t.Fatal("oversize batch dispatched")
	}
}

func TestSchedulerChildNoImplicitFile(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "private.txt"), []byte("private-payload-719"), 0600); err != nil {
		t.Fatal(err)
	}
	fs := newFakeServer(t, respondChat("ok", "", nil, model.Usage{}))
	e := &Engine{Client: fs.client(), Workspace: ws, Model: "m"}
	if _, err := e.delegate(t.Context(), tools.DelegateRequest{Prompt: "Read private.txt"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(fs.requestBody(0)), "private-payload-719") {
		t.Fatal("implicit child read")
	}
}

func TestSchedulerSharedHTTPBudget(t *testing.T) {
	isolateAgentTest(t)
	const child, parent = 500_000, 1000
	responses := func() []fakeResponseFunc {
		return []fakeResponseFunc{
			respondChat("", "", []model.ToolCall{makeToolCall("d", "delegate", `{"prompt":"child"}`)}, model.Usage{TotalTokens: child}),
			respondChat("child done", "", nil, model.Usage{PromptTokens: child}),
			respondChat("parent done", "", nil, model.Usage{TotalTokens: parent}),
		}
	}
	run := func(requests, tokens int) (*TurnResult, int, []byte) {
		t.Helper()
		cfg := config.DefaultSchedule()
		cfg.Requests, cfg.Tokens = requests, tokens
		fs := newFakeServer(t, responses()...)
		e := &Engine{Client: fs.client(), Model: "mock", Workspace: t.TempDir(), Registry: tools.NewDefaultRegistry(), Scheduler: NewScheduler(cfg)}
		res, err := e.RunTurn(t.Context(), "parent", Hooks{})
		if err != nil {
			t.Fatal(err)
		}
		return res, fs.callCount(), fs.requestBody(2)
	}
	if res, calls, _ := run(2, 0); res.StopReason != "request_limit" || calls != 2 {
		t.Fatalf("attempts: %+v calls=%d", res, calls)
	}
	// The token cap has to leave room for what an admitted request reserves while in
	// flight: the usage of the first two requests plus the reserve of the third admits
	// exactly that one, and one token less refuses it.
	_, _, body := run(8, 1<<30)
	exact := 2*child + model.EstimateTokens(int64(len(body)))
	if res, calls, _ := run(8, exact); res.StopReason != "" || calls != 3 {
		t.Fatalf("exact: %+v calls=%d", res, calls)
	}
	if res, calls, _ := run(8, exact-1); res.StopReason != "token_limit" || calls != 2 {
		t.Fatalf("one short: %+v calls=%d", res, calls)
	}
}

func TestSchedulerRetryAndReset(t *testing.T) {
	isolateAgentTest(t)
	cfg := config.DefaultSchedule()
	cfg.Requests = 1
	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) { http.Error(w, "retry", 503) }, respondChat("ok", "", nil, model.Usage{}))
	c := fs.client()
	c.MaxRetries = 2
	e := &Engine{Client: c, Model: "mock", Workspace: t.TempDir(), Scheduler: NewScheduler(cfg)}
	for i, stop := range []string{"request_limit", ""} {
		res, err := e.RunTurn(t.Context(), "go", Hooks{})
		if err != nil || res.StopReason != stop || fs.callCount() != i+1 {
			t.Fatalf("%+v %v calls=%d", res, err, fs.callCount())
		}
	}
}

func TestSchedulerSiblingAttempts(t *testing.T) {
	isolateAgentTest(t)
	cfg := config.DefaultSchedule()
	cfg.Requests = 2
	fs := newFakeServer(t, respondChat("", "", []model.ToolCall{makeToolCall("d", "delegate", `{"tasks":[{"prompt":"first"},{"prompt":"second"}]}`)}, model.Usage{}), respondChat("ok", "", nil, model.Usage{}))
	e := &Engine{Client: fs.client(), Model: "mock", Workspace: t.TempDir(), Registry: tools.NewDefaultRegistry(), Scheduler: NewScheduler(cfg)}
	res, err := e.RunTurn(t.Context(), "parent", Hooks{})
	if err != nil || res.StopReason != "request_limit" || fs.callCount() != 2 {
		t.Fatalf("%+v %v calls=%d", res, err, fs.callCount())
	}
}

func TestSchedulerRateLimitAndRecovery(t *testing.T) {
	isolateAgentTest(t)
	var count atomic.Int32
	c := newRoutingFakeClient(t, func(w http.ResponseWriter, r *http.Request, body string) {
		if count.Add(1) == 1 {
			http.Error(w, "busy", 429)
			return
		}
		writeChat(w, "ok", "", nil, model.Usage{})
	})
	c.MaxRetries = 1
	e := &Engine{Model: "parent", Client: c, Workspace: t.TempDir()}
	if _, err := e.delegate(t.Context(), tools.DelegateRequest{Prompt: "retry"}); err != nil {
		t.Fatal(err)
	}
	s := e.DelegateScheduler()
	if _, active, _, n := s.Snapshot(); active != 0 || n != 2 {
		t.Fatalf("active=%d target=%d", active, n)
	}
	s.cooldown = time.Time{}
	for range 2 {
		if _, err := e.delegate(t.Context(), tools.DelegateRequest{Prompt: "recover"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, n := s.Snapshot(); n != 3 {
		t.Fatalf("target=%d", n)
	}
}

func TestSchedulerDemandAndExclusive(t *testing.T) {
	s := NewScheduler(config.DefaultSchedule())
	for range 4 {
		if err := s.acquire(t.Context(), false); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan error, 5)
	for range 5 {
		go func() { done <- s.acquire(ctx, false) }()
	}
	for {
		_, _, waiting, _ := s.Snapshot()
		if waiting == 5 {
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(time.Millisecond)
	}
	for range 4 {
		s.release(true)
	}
	for range 5 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if _, active, _, n := s.Snapshot(); active != 5 || n != 5 {
		t.Fatalf("active=%d slots=%d", active, n)
	}
	for range 5 {
		s.release(true)
	}
	if _, _, _, n := s.Snapshot(); n != 4 {
		t.Fatalf("idle slots=%d", n)
	}
	if err := s.acquire(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	blocked, stop := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer stop()
	if s.acquire(blocked, false) == nil {
		t.Fatal("admitted during exclusive edit")
	}
	s.release(true)
}

func TestSchedulerBudgetFailureReachesParent(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{makeToolCall("d", "delegate", `{"tasks":[{"prompt":"check","max_read_calls":0},{"prompt":"missing","agent":"missing"}]}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("r", "read_file", `{"path":"a.txt"}`)}, model.Usage{}),
		respondChat("done", "", nil, model.Usage{}), respondChat("done", "", nil, model.Usage{}))
	e := &Engine{Model: "parent", Client: fs.client(), Workspace: ws, Perms: perms, Registry: tools.NewDefaultRegistry()}
	res, err := e.RunTurn(t.Context(), "delegate", Hooks{})
	if err != nil || res.StopReason != "delegate_failed" || !strings.Contains(findToolMessage(t, e, "d").Content, "budget_guard") {
		t.Fatalf("result=%+v err=%v", res, err)
	}
}

func TestSchedulerSiblingsShareToolBudget(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	c := newRoutingFakeClient(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		switch {
		case strings.Contains(body, `"tool_call_id":"r"`):
			reads.Add(1)
			writeChat(w, "read ok", "", nil, model.Usage{})
		case strings.Contains(body, `"tool_call_id":"d"`):
			writeChat(w, "finished", "", nil, model.Usage{})
		case strings.Contains(body, `"content":"parent"`):
			writeChat(w, "", "", []model.ToolCall{makeToolCall("d", "delegate", `{"tasks":[{"prompt":"one"},{"prompt":"two"}]}`)}, model.Usage{})
		default:
			writeChat(w, "", "", []model.ToolCall{makeToolCall("r", "list_dir", `{"path":"."}`)}, model.Usage{})
		}
	})
	e := &Engine{Model: "parent", Client: c, Workspace: ws, Perms: perms, Registry: tools.NewDefaultRegistry(), MaxToolCallsOverride: 2}
	res, err := e.RunTurn(t.Context(), "parent", Hooks{})
	if err != nil || res.StopReason != "delegate_failed" || reads.Load() != 1 {
		t.Fatalf("result=%+v err=%v reads=%d", res, err, reads.Load())
	}
}
