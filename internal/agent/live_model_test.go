package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/king-ly01/lyon-business/internal/agents"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func requestModel(t *testing.T, body []byte) string {
	t.Helper()
	m, ok := decodeRequest(t, body)["model"].(string)
	if !ok {
		t.Fatalf("request has no model: %s", body)
	}
	return m
}

func newEchoEngine(t *testing.T, client *model.Client) *Engine {
	t.Helper()
	ws := t.TempDir()
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatalf("permissions.NewManager: %v", err)
	}
	reg := tools.NewRegistry()
	reg.Register(echoTool{})
	return &Engine{
		Client:    client,
		Registry:  reg,
		Perms:     perms,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
	}
}

// A switch made while a request is streaming must reach the very next step.
func TestRunTurnMidTurnSetModelAppliesNextStep(t *testing.T) {
	isolateAgentTest(t)
	var e *Engine
	fs := newFakeServer(t,
		func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			e.SetModel("switched-model")
			writeChat(w, "", "", []model.ToolCall{makeToolCall("c1", "echo", `{"text":"switch"}`)}, model.Usage{})
		},
		respondChat("done", "", nil, model.Usage{}),
	)
	e = newEchoEngine(t, fs.client())

	res, err := e.RunTurn(context.Background(), "switch mid turn", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "done" || res.Steps != 2 {
		t.Fatalf("result = %+v", res)
	}
	if got := requestModel(t, fs.requestBody(0)); got != "mock-model" {
		t.Errorf("first request model = %q, want mock-model", got)
	}
	if got := requestModel(t, fs.requestBody(1)); got != "switched-model" {
		t.Errorf("second request model = %q, want switched-model", got)
	}
	if got := e.CurrentModel(); got != "switched-model" {
		t.Errorf("CurrentModel = %q, want switched-model", got)
	}
}

// A client swapped while a request is streaming must serve the very next step.
func TestRunTurnMidTurnSetClientAppliesNextStep(t *testing.T) {
	isolateAgentTest(t)
	var e *Engine
	serverB := newFakeServer(t, respondChat("from server b", "", nil, model.Usage{}))
	clientB := serverB.client()
	serverA := newFakeServer(t,
		func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			e.SetClient(clientB)
			writeChat(w, "", "", []model.ToolCall{makeToolCall("c1", "echo", `{"text":"switch"}`)}, model.Usage{})
		},
	)
	e = newEchoEngine(t, serverA.client())

	res, err := e.RunTurn(context.Background(), "swap client mid turn", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "from server b" || res.Steps != 2 {
		t.Fatalf("result = %+v", res)
	}
	if serverA.callCount() != 1 || serverB.callCount() != 1 {
		t.Errorf("calls: serverA=%d serverB=%d, want 1 and 1", serverA.callCount(), serverB.callCount())
	}
	if got := requestModel(t, serverB.requestBody(0)); got != "mock-model" {
		t.Errorf("request on the new client lost the model: %q", got)
	}
	if e.CurrentClient() != clientB {
		t.Errorf("CurrentClient = %p, want the swapped client %p", e.CurrentClient(), clientB)
	}
}

func TestRunTurnClientRemovedMidTurn(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	st, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatalf("store.OpenDir: %v", err)
	}
	meta, err := st.Create(ws, "mock-model", "client removed")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	var e *Engine
	fs := newFakeServer(t,
		func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			e.SetClient(nil)
			writeChat(w, "", "", []model.ToolCall{makeToolCall("c1", "echo", `{"text":"last"}`)}, model.Usage{})
		},
		respondChat("back online", "", nil, model.Usage{}),
	)
	e = newEchoEngine(t, fs.client())
	e.Store, e.SessionID = st, meta.ID

	res, err := e.RunTurn(context.Background(), "lose the client", Hooks{})
	if res != nil {
		t.Errorf("result = %+v, want nil", res)
	}
	if !errors.Is(err, errModelClientNotConfigured) {
		t.Fatalf("err = %v, want errModelClientNotConfigured", err)
	}
	// The tool that already ran keeps its answer, so no call is left dangling,
	// and the WAL is cleared like on every other aborted turn.
	if len(e.Messages) != 3 || e.Messages[1].Role != "assistant" || e.Messages[2].Role != "tool" || e.Messages[2].ToolCallID != "c1" {
		t.Fatalf("messages after the aborted turn = %+v", e.Messages)
	}
	if entries, err := st.ReadWAL(meta.ID); err != nil || len(entries) != 0 {
		t.Errorf("WAL not cleared: %+v, %v", entries, err)
	}
	if fs.callCount() != 1 {
		t.Errorf("model calls = %d, want 1 (the step after the removal must not dial)", fs.callCount())
	}

	// Without a client the next turn fails before anything is appended.
	if res, err := e.RunTurn(context.Background(), "still gone", Hooks{}); res != nil || !errors.Is(err, errModelClientNotConfigured) {
		t.Errorf("turn without client = (%+v, %v)", res, err)
	}
	if len(e.Messages) != 3 {
		t.Errorf("failed turn appended messages: %+v", e.Messages[3:])
	}

	// Restoring the client makes the engine usable again on the same history.
	e.SetClient(fs.client())
	res, err = e.RunTurn(context.Background(), "back", Hooks{})
	if err != nil || res == nil || res.Response != "back online" {
		t.Fatalf("turn after restoring the client = (%+v, %v)", res, err)
	}
	if got := requestModel(t, fs.requestBody(1)); got != "mock-model" {
		t.Errorf("restored request model = %q", got)
	}
	if len(e.Messages) != 5 {
		t.Errorf("messages = %d, want 5", len(e.Messages))
	}
}

func TestEngineModelAccessors(t *testing.T) {
	isolateAgentTest(t)
	clientA := model.NewClient("http://a.invalid", "", "chat", "en")
	clientB := model.NewClient("http://b.invalid", "", "chat", "en")
	e := &Engine{Model: "initial", Client: clientA}

	if e.CurrentModel() != "initial" || e.CurrentClient() != clientA {
		t.Fatalf("fresh engine = (%q, %v)", e.CurrentModel(), e.CurrentClient())
	}
	e.SetModel("changed")
	e.SetClient(clientB)
	if e.CurrentModel() != "changed" || e.CurrentClient() != clientB {
		t.Fatalf("after setters = (%q, %v)", e.CurrentModel(), e.CurrentClient())
	}
	e.SetClient(nil)
	if e.CurrentClient() != nil || e.CurrentModel() != "changed" {
		t.Fatalf("after SetClient(nil) = (%q, %v)", e.CurrentModel(), e.CurrentClient())
	}
}

// Everything that touches the live pair goes through the accessors: a turn
// running while other goroutines flip the model and client never sends an
// empty or torn value.
func TestEngineModelAccessorsUnderConcurrentSwitch(t *testing.T) {
	isolateAgentTest(t)
	const steps = 12
	responses := make([]fakeResponseFunc, steps)
	for i := range responses {
		responses[i] = respondChat("", "", []model.ToolCall{makeToolCall(fmt.Sprintf("c%d", i), "echo", `{"text":"x"}`)}, model.Usage{})
	}
	fs := newFakeServer(t, responses...)
	clientA, clientB := fs.client(), fs.client()
	e := newEchoEngine(t, clientA)
	e.MaxStepOverride = steps
	e.SetModel("a")

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			models := [...]string{"a", "b", "c"}
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if g%2 == 0 {
					e.SetModel(models[i%len(models)])
					_ = e.CurrentModel()
					continue
				}
				if i%2 == 0 {
					e.SetClient(clientB)
				} else {
					e.SetClient(clientA)
				}
				_ = e.CurrentClient()
			}
		}(g)
	}

	res, err := e.RunTurn(context.Background(), "keep switching", Hooks{})
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Steps != steps || fs.callCount() != steps {
		t.Fatalf("steps=%d calls=%d, want %d", res.Steps, fs.callCount(), steps)
	}
	allowed := map[string]bool{"a": true, "b": true, "c": true}
	for i := 0; i < steps; i++ {
		if got := requestModel(t, fs.requestBody(i)); !allowed[got] {
			t.Errorf("request %d carried model %q, want one of a/b/c", i, got)
		}
	}
	if got := e.CurrentModel(); !allowed[got] {
		t.Errorf("final CurrentModel = %q", got)
	}
	if got := e.CurrentClient(); got != clientA && got != clientB {
		t.Errorf("final CurrentClient = %v, want one of the two live clients", got)
	}
}

// A delegate snapshots the live pair when it starts, so a switch made just
// before reaches the child and the parent's own next step alike.
func TestDelegateUsesLiveModelAtDelegationTime(t *testing.T) {
	isolateAgentTest(t)
	var e *Engine
	fs := newFakeServer(t,
		func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			e.SetModel("switched-model")
			writeChat(w, "", "", []model.ToolCall{makeToolCall("d1", "delegate", `{"agent":"worker","prompt":"look around"}`)}, model.Usage{})
		},
		respondChat("child done", "", nil, model.Usage{}),
		respondChat("parent finished", "", nil, model.Usage{}),
	)
	e = newEchoEngine(t, fs.client())
	e.Registry = tools.NewDefaultRegistry()
	e.Agents = []agents.AgentDef{{Name: "worker", Description: "general helper", Mode: "plan"}}

	res, err := e.RunTurn(context.Background(), "delegate it", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "parent finished" || fs.callCount() != 3 {
		t.Fatalf("result = %+v, calls = %d", res, fs.callCount())
	}
	for i, want := range []string{"mock-model", "switched-model", "switched-model"} {
		if got := requestModel(t, fs.requestBody(i)); got != want {
			t.Errorf("request %d model = %q, want %q", i, got, want)
		}
	}
}

func TestCompactUsesLiveModelAndClient(t *testing.T) {
	isolateAgentTest(t)
	msgs := makeMessages(8)
	stale := newFakeServer(t)
	live := newFakeServer(t, respondChat("summary from live", "", nil, model.Usage{TotalTokens: 1}))
	e := &Engine{Client: stale.client(), Model: "old-model", Messages: cloneMessages(msgs)}
	e.SetClient(live.client())
	e.SetModel("new-model")

	before, after, err := e.Compact(context.Background())
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if before != 8 || after != 5 || e.Messages[0].Content != "summary from live" {
		t.Fatalf("compact = %d -> %d, summary = %q", before, after, e.Messages[0].Content)
	}
	if stale.callCount() != 0 || live.callCount() != 1 {
		t.Errorf("calls: stale=%d live=%d, want 0 and 1", stale.callCount(), live.callCount())
	}
	if got := requestModel(t, live.requestBody(0)); got != "new-model" {
		t.Errorf("summarizer model = %q, want new-model", got)
	}

	// Removing the client after a switch keeps compaction working: the
	// deterministic summary is used and nothing is dialed.
	e.SetClient(nil)
	e.Messages = cloneMessages(msgs)
	before, after, err = e.Compact(context.Background())
	if err != nil {
		t.Fatalf("Compact without client: %v", err)
	}
	if before != 8 || after != 5 || e.Messages[0].Role != "system" || e.Messages[0].Content == "summary from live" {
		t.Fatalf("fallback compact = %d -> %d, summary = %+v", before, after, e.Messages[0])
	}
	if live.callCount() != 1 || stale.callCount() != 0 {
		t.Errorf("fallback dialed a model: stale=%d live=%d", stale.callCount(), live.callCount())
	}
}
