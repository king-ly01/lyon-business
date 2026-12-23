package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/skills"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

type fakeResponseFunc func(w http.ResponseWriter, r *http.Request, body []byte)

type fakeServer struct {
	mu        sync.Mutex
	calls     int
	bodies    [][]byte
	responses []fakeResponseFunc
	srv       *httptest.Server
}

func newFakeServer(t *testing.T, responses ...fakeResponseFunc) *fakeServer {
	t.Helper()
	fs := &fakeServer{responses: responses}
	fs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fs.mu.Lock()
		idx := fs.calls
		fs.calls++
		fs.bodies = append(fs.bodies, append([]byte(nil), body...))
		var resp fakeResponseFunc
		if idx < len(fs.responses) {
			resp = fs.responses[idx]
		}
		fs.mu.Unlock()
		if resp == nil {
			http.Error(w, "unexpected model call", http.StatusInternalServerError)
			return
		}
		resp(w, r, body)
	}))
	t.Cleanup(fs.srv.Close)
	return fs
}

func (fs *fakeServer) client() *model.Client {
	c := model.NewClient(fs.srv.URL, "", "chat", "en")
	c.MaxRetries = 0
	c.RetryBaseDelay = time.Millisecond
	return c
}

func (fs *fakeServer) callCount() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.calls
}

func (fs *fakeServer) requestBody(i int) []byte {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if i < 0 || i >= len(fs.bodies) {
		return nil
	}
	return append([]byte(nil), fs.bodies[i]...)
}

func writeSSE(w http.ResponseWriter, chunks ...map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, chunk := range chunks {
		b, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func deltaChunk(content, reasoning string, calls []map[string]any) map[string]any {
	delta := map[string]any{}
	if content != "" {
		delta["content"] = content
	}
	if reasoning != "" {
		delta["reasoning_content"] = reasoning
	}
	if len(calls) > 0 {
		delta["tool_calls"] = calls
	}
	return map[string]any{"choices": []any{map[string]any{"delta": delta}}}
}

func writeChat(w http.ResponseWriter, content, reasoning string, calls []model.ToolCall, usage model.Usage) {
	var chunks []map[string]any
	if reasoning != "" {
		chunks = append(chunks, deltaChunk("", reasoning, nil))
	}
	if content != "" {
		chunks = append(chunks, deltaChunk(content, "", nil))
	}
	if len(calls) > 0 {
		parts := make([]map[string]any, 0, len(calls))
		for i, tc := range calls {
			parts = append(parts, map[string]any{
				"index": i,
				"id":    tc.ID,
				"type":  "function",
				"function": map[string]any{
					"name":      tc.Function.Name,
					"arguments": tc.Function.Arguments,
				},
			})
		}
		chunks = append(chunks, deltaChunk("", "", parts))
	}
	if usage.PromptTokens != 0 || usage.CompletionTokens != 0 || usage.TotalTokens != 0 {
		chunks = append(chunks, map[string]any{
			"choices": []any{},
			"usage":   usage,
		})
	}
	writeSSE(w, chunks...)
}

func respondChat(content, reasoning string, calls []model.ToolCall, usage model.Usage) fakeResponseFunc {
	return func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeChat(w, content, reasoning, calls, usage)
	}
}

func makeToolCall(id, name, args string) model.ToolCall {
	return model.ToolCall{
		ID:   id,
		Type: "function",
		Function: model.FunctionCall{
			Name:      name,
			Arguments: args,
		},
	}
}

type echoTool struct{}

func (echoTool) Name() string                       { return "echo" }
func (echoTool) Description() string                { return "Echo text." }
func (echoTool) Capability() permissions.Capability { return permissions.CapRead }
func (echoTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}}}`)
}
func (echoTool) Execute(_ context.Context, raw json.RawMessage, _ *tools.Env) (string, error) {
	var args struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	return "echo:" + args.Text, nil
}

type testRichTool struct{}

func (testRichTool) Name() string                       { return "mcp_image" }
func (testRichTool) Description() string                { return "Return an image." }
func (testRichTool) Capability() permissions.Capability { return permissions.CapMCP }
func (testRichTool) Parameters() json.RawMessage        { return json.RawMessage(`{"type":"object"}`) }
func (testRichTool) Execute(_ context.Context, _ json.RawMessage, _ *tools.Env) (string, error) {
	return "plain output", nil
}
func (testRichTool) ExecuteRich(_ context.Context, _ json.RawMessage, _ *tools.Env) (tools.RichOutput, error) {
	return tools.RichOutput{
		Text: "image output",
		Images: []tools.ImageAttachment{
			{MIMEType: "image/png", Base64Data: "iVBORw0KGgo="},
		},
	}, nil
}

func decodeRequest(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	return m
}

func requestRoles(t *testing.T, body []byte) []string {
	t.Helper()
	m := decodeRequest(t, body)
	rawMsgs, ok := m["messages"].([]any)
	if !ok {
		t.Fatalf("request has no messages array: %s", string(body))
	}
	roles := make([]string, 0, len(rawMsgs))
	for _, raw := range rawMsgs {
		msg, _ := raw.(map[string]any)
		role, _ := msg["role"].(string)
		roles = append(roles, role)
	}
	return roles
}

func isolateAgentTest(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
}

func TestRunTurnMultiStepHooksAndStore(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	st, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatalf("store.OpenDir: %v", err)
	}
	meta, err := st.Create(ws, "mock-model", "test")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatalf("permissions.NewManager: %v", err)
	}
	reg := tools.NewRegistry()
	reg.Register(echoTool{})

	fs := newFakeServer(t,
		respondChat("", "think1", []model.ToolCall{
			makeToolCall("call_1", "echo", `{"text":"hi"}`),
		}, model.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}),
		respondChat("final answer", "think2", nil, model.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30}),
	)

	e := &Engine{
		Client:    fs.client(),
		Registry:  reg,
		Perms:     perms,
		Store:     st,
		SessionID: meta.ID,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
	}

	var (
		thinkingDeltas []string
		thinkingDone   []int
		elapsedSeen    []time.Duration
		textDeltas     []string
		toolStarts     []string
		toolEnds       []string
		usageEvents    []model.Usage
	)
	hooks := Hooks{
		OnThinkingDelta: func(delta string) { thinkingDeltas = append(thinkingDeltas, delta) },
		OnThinkingDone: func(totalChars int, elapsed time.Duration) {
			thinkingDone = append(thinkingDone, totalChars)
			elapsedSeen = append(elapsedSeen, elapsed)
		},
		OnTextDelta: func(delta string) { textDeltas = append(textDeltas, delta) },
		OnToolStart: func(name string, args json.RawMessage) {
			toolStarts = append(toolStarts, name+":"+string(args))
		},
		OnToolEnd: func(name string, output string, err error) {
			if err != nil {
				toolEnds = append(toolEnds, name+":err:"+err.Error())
				return
			}
			toolEnds = append(toolEnds, name+":"+output)
		},
		OnUsage: func(u model.Usage) { usageEvents = append(usageEvents, u) },
	}

	res, err := e.RunTurn(context.Background(), "say hi", hooks)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "final answer" {
		t.Errorf("Response = %q, want %q", res.Response, "final answer")
	}
	if res.Reasoning != "think2" {
		t.Errorf("Reasoning = %q, want %q", res.Reasoning, "think2")
	}
	if res.Steps != 2 {
		t.Errorf("Steps = %d, want 2", res.Steps)
	}
	wantUsage := model.Usage{PromptTokens: 30, CompletionTokens: 15, TotalTokens: 45}
	if res.Usage != wantUsage {
		t.Errorf("Usage = %+v, want %+v", res.Usage, wantUsage)
	}
	if e.TotalUsage != wantUsage {
		t.Errorf("TotalUsage = %+v, want %+v", e.TotalUsage, wantUsage)
	}

	if !reflect.DeepEqual(thinkingDeltas, []string{"think1", "think2"}) {
		t.Errorf("thinkingDeltas = %v", thinkingDeltas)
	}
	if !reflect.DeepEqual(thinkingDone, []int{6, 6}) {
		t.Errorf("thinkingDone chars = %v, want [6 6]", thinkingDone)
	}
	if len(elapsedSeen) != 2 {
		t.Errorf("elapsedSeen len = %d, want 2", len(elapsedSeen))
	}
	if !reflect.DeepEqual(textDeltas, []string{"final answer"}) {
		t.Errorf("textDeltas = %v", textDeltas)
	}
	if len(toolStarts) != 1 || toolStarts[0] != `echo:{"text":"hi"}` {
		t.Errorf("toolStarts = %v", toolStarts)
	}
	if len(toolEnds) != 1 || toolEnds[0] != "echo:echo:hi" {
		t.Errorf("toolEnds = %v", toolEnds)
	}
	if len(usageEvents) != 2 {
		t.Errorf("usageEvents len = %d, want 2", len(usageEvents))
	}

	if len(e.Messages) != 4 {
		t.Fatalf("e.Messages len = %d, want 4", len(e.Messages))
	}
	loaded, err := st.LoadMessages(meta.ID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	if !reflect.DeepEqual(loaded, e.Messages) {
		t.Errorf("stored messages differ from in-memory messages:\nstored=%+v\nmemory=%+v", loaded, e.Messages)
	}
	if len(loaded) != 4 || loaded[0].Role != "user" || loaded[1].Role != "assistant" ||
		loaded[2].Role != "tool" || loaded[3].Role != "assistant" {
		t.Fatalf("unexpected stored roles: %+v", loaded)
	}
	if len(loaded[1].ToolCalls) != 1 || loaded[1].ToolCalls[0].ID != "call_1" {
		t.Errorf("assistant tool calls not stored: %+v", loaded[1].ToolCalls)
	}
	if loaded[2].ToolCallID != "call_1" || loaded[2].Name != "echo" || loaded[2].Content != "echo:hi" {
		t.Errorf("tool message not stored correctly: %+v", loaded[2])
	}

	if fs.callCount() != 2 {
		t.Fatalf("model calls = %d, want 2", fs.callCount())
	}
	roles := requestRoles(t, fs.requestBody(1))
	wantRoles := []string{"system", "user", "assistant", "tool"}
	if !reflect.DeepEqual(roles, wantRoles) {
		t.Errorf("second request roles = %v, want %v", roles, wantRoles)
	}
	if e.StoreRevision != meta.Revision+4 || loaded[1].LyonThinking != "think1" || loaded[1].ReasoningSource != fs.srv.URL+"|chat|mock-model" {
		t.Fatalf("unexpected persisted tool turn at revision %d: %+v", e.StoreRevision, loaded[1])
	}
	body := string(fs.requestBody(1))
	if !strings.Contains(body, `"reasoning_content":"think1"`) || strings.Contains(body, "lyon_thinking") || strings.Contains(body, "reasoning_source") {
		t.Fatalf("unexpected tool-loop replay: %s", body)
	}
	other := newFakeServer(t, respondChat("next", "", nil, model.Usage{}))
	e.Messages = loaded
	e.SetClient(other.client())
	e.SetModel("model-b")
	if _, err := e.RunTurn(t.Context(), "continue", Hooks{}); err != nil {
		t.Fatal(err)
	}
	body = string(other.requestBody(0))
	if !strings.Contains(body, "final answer") || !strings.Contains(body, `"model":"model-b"`) || strings.Contains(body, "reasoning_content") || strings.Contains(body, "think1") || strings.Contains(body, "think2") {
		t.Fatalf("unexpected cross-provider history: %s", body)
	}
	if e.Messages[1].LyonThinking != "think1" || e.Messages[3].LyonThinking != "think2" {
		t.Fatal("switching clients erased local thinking")
	}
}

func TestRunTurnMaxSteps(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatalf("permissions.NewManager: %v", err)
	}
	reg := tools.NewRegistry()
	reg.Register(echoTool{})

	responses := make([]fakeResponseFunc, MaxSteps)
	for i := range responses {
		responses[i] = respondChat("", "", []model.ToolCall{
			makeToolCall(fmt.Sprintf("call_%d", i), "echo", `{"text":"loop"}`),
		}, model.Usage{})
	}
	fs := newFakeServer(t, responses...)
	e := &Engine{
		Client:    fs.client(),
		Registry:  reg,
		Perms:     perms,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
	}

	res, err := e.RunTurn(context.Background(), "loop forever", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	want := i18n.T("en", "max_steps_reached", MaxSteps)
	if res.Response != want {
		t.Errorf("Response = %q, want %q", res.Response, want)
	}
	if res.Steps != MaxSteps {
		t.Errorf("Steps = %d, want %d", res.Steps, MaxSteps)
	}
	if fs.callCount() != MaxSteps {
		t.Errorf("model calls = %d, want %d", fs.callCount(), MaxSteps)
	}
}

// countingTool counts its executions so a test can tell which calls were
// dispatched. Each instance picks its own name and capability.
type countingTool struct {
	name       string
	capability permissions.Capability
	runs       atomic.Int32
}

func (c *countingTool) Name() string                       { return c.name }
func (c *countingTool) Description() string                { return "Count its own executions." }
func (c *countingTool) Capability() permissions.Capability { return c.capability }
func (c *countingTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}}}`)
}

func (c *countingTool) Execute(context.Context, json.RawMessage, *tools.Env) (string, error) {
	c.runs.Add(1)
	return "ran " + c.name, nil
}

func (c *countingTool) ran() int { return int(c.runs.Load()) }

// stepCalls builds n calls to tool for model step step, with IDs "s<step>_<k>".
func stepCalls(step, n int, tool string) []model.ToolCall {
	calls := make([]model.ToolCall, n)
	for k := range calls {
		calls[k] = makeToolCall(fmt.Sprintf("s%d_%d", step, k), tool, `{}`)
	}
	return calls
}

// toolCallSteps scripts stepCount model answers that each request callsPerStep
// calls to tool.
func toolCallSteps(stepCount, callsPerStep int, tool string) []fakeResponseFunc {
	responses := make([]fakeResponseFunc, 0, stepCount)
	for s := 0; s < stepCount; s++ {
		responses = append(responses, respondChat("", "", stepCalls(s, callsPerStep, tool), model.Usage{}))
	}
	return responses
}

// newBudgetEngine builds a stored engine whose turns may dispatch at most
// maxToolCalls tool calls, with 0 selecting the MaxTurnToolCalls default.
func newBudgetEngine(t *testing.T, maxToolCalls int, fs *fakeServer, registered ...tools.Tool) (*Engine, *store.Store) {
	t.Helper()
	isolateAgentTest(t)
	ws := t.TempDir()
	st, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatalf("store.OpenDir: %v", err)
	}
	meta, err := st.Create(ws, "mock-model", "budget")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatalf("permissions.NewManager: %v", err)
	}
	reg := tools.NewRegistry()
	for _, tool := range registered {
		reg.Register(tool)
	}
	return &Engine{
		Client:               fs.client(),
		Registry:             reg,
		Perms:                perms,
		Store:                st,
		SessionID:            meta.ID,
		Model:                "mock-model",
		Workspace:            ws,
		Lang:                 "en",
		MaxToolCallsOverride: maxToolCalls,
	}, st
}

// walHighWater returns hooks that record the most WAL entries the turn held
// at once, so an empty WAL afterwards is proven cleared rather than never
// written.
func walHighWater(t *testing.T, st *store.Store, sessionID string) (Hooks, *int) {
	t.Helper()
	high := 0
	return Hooks{OnToolEnd: func(string, string, error) {
		entries, err := st.ReadWAL(sessionID)
		if err != nil {
			t.Errorf("ReadWAL: %v", err)
			return
		}
		if len(entries) > high {
			high = len(entries)
		}
	}}, &high
}

func assertWALCleared(t *testing.T, st *store.Store, sessionID string, high *int) {
	t.Helper()
	if *high == 0 {
		t.Errorf("the turn never held a WAL entry, so an empty WAL proves nothing")
	}
	entries, err := st.ReadWAL(sessionID)
	if err != nil {
		t.Fatalf("ReadWAL: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("WAL holds %d entries after the turn: %+v", len(entries), entries)
	}
}

// assertToolCallsPaired fails when an assistant tool call lacks exactly one
// tool reply directly after its message, or a tool reply answers no tool call.
func assertToolCallsPaired(t *testing.T, msgs []model.Message) {
	t.Helper()
	for i, m := range msgs {
		switch m.Role {
		case "tool":
			if i == 0 || (msgs[i-1].Role != "assistant" && msgs[i-1].Role != "tool") {
				t.Errorf("message %d: tool reply %q follows a %s message", i, m.ToolCallID, msgs[i-1].Role)
			}
		case "assistant":
			declared := map[string]bool{}
			for _, tc := range m.ToolCalls {
				declared[tc.ID] = true
			}
			replies := 0
			for j := i + 1; j < len(msgs) && msgs[j].Role == "tool"; j++ {
				if !declared[msgs[j].ToolCallID] {
					t.Errorf("message %d: tool reply %q answers no tool call of assistant message %d", j, msgs[j].ToolCallID, i)
				}
				replies++
			}
			if replies != len(declared) {
				t.Errorf("assistant message %d declares %d tool calls but %d tool replies follow", i, len(declared), replies)
			}
		}
	}
}

// toolReplies maps every tool call ID to the content of its tool reply.
func toolReplies(msgs []model.Message) map[string]string {
	out := map[string]string{}
	for _, m := range msgs {
		if m.Role == "tool" {
			out[m.ToolCallID] = m.Content
		}
	}
	return out
}

func skipNotice(limit int) string {
	return fmt.Sprintf("Skipped: reached maximum tool call limit (%d) for this turn.", limit)
}

// budgetStop is what a turn looks like when it ends on its tool call budget.
type budgetStop struct {
	limit   int // budget in effect
	steps   int // model steps taken, which is also the model request count
	skipped int // tool calls answered with the skip notice
}

func assertStoppedOnToolBudget(t *testing.T, e *Engine, fs *fakeServer, res *TurnResult, want budgetStop) {
	t.Helper()
	if res.StopReason != "tool_limit" {
		t.Errorf("stop reason = %q, want tool_limit", res.StopReason)
	}
	if got := i18n.T("en", "max_tool_calls_reached", want.limit); res.Response != got {
		t.Errorf("Response = %q, want %q", res.Response, got)
	}
	if res.Steps != want.steps {
		t.Errorf("Steps = %d, want %d", res.Steps, want.steps)
	}
	if fs.callCount() != want.steps {
		t.Errorf("model requests = %d, want %d", fs.callCount(), want.steps)
	}
	skipped := 0
	for id, content := range toolReplies(e.Messages) {
		if content == skipNotice(want.limit) {
			skipped++
		} else if strings.HasPrefix(content, "Skipped: reached maximum tool call limit") {
			t.Errorf("tool reply %s carries a skip notice for another limit: %q", id, content)
		}
	}
	if skipped != want.skipped {
		t.Errorf("skipped tool replies = %d, want %d", skipped, want.skipped)
	}
	assertToolCallsPaired(t, e.Messages)
}

func TestTurnLimits(t *testing.T) {
	if MaxSteps != 128 {
		t.Errorf("MaxSteps = %d, want 128", MaxSteps)
	}
	if MaxTurnToolCalls != 256 {
		t.Errorf("MaxTurnToolCalls = %d, want 256", MaxTurnToolCalls)
	}

	t.Run("seventy tool steps complete", func(t *testing.T) {
		const steps = 70
		echo := &countingTool{name: "echo", capability: permissions.CapRead}
		script := append(toolCallSteps(steps, 1, "echo"), respondChat("done after seventy", "", nil, model.Usage{}))
		fs := newFakeServer(t, script...)
		e, _ := newBudgetEngine(t, 0, fs, echo)

		res, err := e.RunTurn(context.Background(), "seventy steps", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "done after seventy" {
			t.Errorf("Response = %q, want the final answer", res.Response)
		}
		if res.Steps != steps+1 || fs.callCount() != steps+1 {
			t.Errorf("steps = %d, model requests = %d, want %d", res.Steps, fs.callCount(), steps+1)
		}
		if echo.ran() != steps {
			t.Errorf("tool ran %d times, want %d", echo.ran(), steps)
		}
		assertToolCallsPaired(t, e.Messages)
	})
}

func TestRunTurnMaxToolCalls(t *testing.T) {
	t.Run("last allowed call then final answer", func(t *testing.T) {
		const budget = 3
		echo := &countingTool{name: "echo", capability: permissions.CapRead}
		script := append(toolCallSteps(budget, 1, "echo"), respondChat("final answer", "", nil, model.Usage{}))
		fs := newFakeServer(t, script...)
		e, st := newBudgetEngine(t, budget, fs, echo)
		hooks, high := walHighWater(t, st, e.SessionID)

		res, err := e.RunTurn(context.Background(), "three calls", hooks)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "final answer" {
			t.Errorf("Response = %q, want the final answer", res.Response)
		}
		if res.Steps != budget+1 || fs.callCount() != budget+1 {
			t.Errorf("steps = %d, model requests = %d, want %d", res.Steps, fs.callCount(), budget+1)
		}
		if echo.ran() != budget {
			t.Errorf("tool ran %d times, want %d", echo.ran(), budget)
		}
		if got := toolReplies(e.Messages); len(got) != budget {
			t.Errorf("tool replies = %d, want %d", len(got), budget)
		}
		assertToolCallsPaired(t, e.Messages)
		assertWALCleared(t, st, e.SessionID, high)
	})

	t.Run("call after the budget is skipped", func(t *testing.T) {
		const budget = 3
		echo := &countingTool{name: "echo", capability: permissions.CapRead}
		script := append(toolCallSteps(budget, 1, "echo"), respondChat("", "", stepCalls(budget, 3, "echo"), model.Usage{}))
		fs := newFakeServer(t, script...)
		e, st := newBudgetEngine(t, budget, fs, echo)
		hooks, high := walHighWater(t, st, e.SessionID)

		res, err := e.RunTurn(context.Background(), "keep calling", hooks)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		assertStoppedOnToolBudget(t, e, fs, res, budgetStop{limit: budget, steps: budget + 1, skipped: 3})
		if echo.ran() != budget {
			t.Errorf("tool ran %d times, want %d", echo.ran(), budget)
		}
		assertWALCleared(t, st, e.SessionID, high)
	})

	t.Run("parallel batch stops at the remaining budget", func(t *testing.T) {
		cases := []struct {
			name        string
			firstStep   int
			lastStep    int
			wantSkipped int
		}{
			{"batch cut to the remainder", 2, 4, 1},
			{"single call left runs alone", 4, 4, 3},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				const budget = 5
				echo := &countingTool{name: "echo", capability: permissions.CapRead}
				fs := newFakeServer(t,
					respondChat("", "", stepCalls(0, tc.firstStep, "echo"), model.Usage{}),
					respondChat("", "", stepCalls(1, tc.lastStep, "echo"), model.Usage{}),
				)
				e, st := newBudgetEngine(t, budget, fs, echo)
				hooks, high := walHighWater(t, st, e.SessionID)

				res, err := e.RunTurn(context.Background(), "fan out", hooks)
				if err != nil {
					t.Fatalf("RunTurn: %v", err)
				}
				assertStoppedOnToolBudget(t, e, fs, res, budgetStop{limit: budget, steps: 2, skipped: tc.wantSkipped})
				if echo.ran() != budget {
					t.Errorf("tool ran %d times, want %d", echo.ran(), budget)
				}
				assertWALCleared(t, st, e.SessionID, high)
			})
		}
	})

	t.Run("unknown and denied calls count", func(t *testing.T) {
		const budget = 4
		echo := &countingTool{name: "echo", capability: permissions.CapRead}
		denied := &countingTool{name: "denied", capability: permissions.CapWrite}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("u1", "missing", `{}`),
				makeToolCall("e1", "echo", `{}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "denied", `{}`),
				makeToolCall("e2", "echo", `{}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("e3", "echo", `{}`),
			}, model.Usage{}),
		)
		e, st := newBudgetEngine(t, budget, fs, echo, denied)
		approveCalls := 0
		e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
			approveCalls++
			return ApproveDeny, nil
		}
		hooks, high := walHighWater(t, st, e.SessionID)

		res, err := e.RunTurn(context.Background(), "mixed calls", hooks)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		assertStoppedOnToolBudget(t, e, fs, res, budgetStop{limit: budget, steps: 3, skipped: 1})
		if echo.ran() != 2 || denied.ran() != 0 {
			t.Errorf("ran echo %d times and denied %d times, want 2 and 0", echo.ran(), denied.ran())
		}
		if approveCalls != 1 {
			t.Errorf("approve called %d times, want 1", approveCalls)
		}
		replies := toolReplies(e.Messages)
		for id, want := range map[string]string{
			"u1": "unknown tool: missing",
			"d1": i18n.T("en", "approval_denied_msg", "denied"),
			"e3": skipNotice(budget),
		} {
			if replies[id] != want {
				t.Errorf("tool reply %s = %q, want %q", id, replies[id], want)
			}
		}
		assertWALCleared(t, st, e.SessionID, high)
	})
}

func TestRunTurnMaxTurnToolCalls(t *testing.T) {
	cases := []struct {
		name      string
		perStep   int // calls the model requests per step
		steps     int // steps that spend the whole budget
		ranInLast int // calls that still run in the step that spends the last of it
	}{
		{"batches land exactly on the budget", 8, 32, 0},
		{"final batch is cut to the remainder", 7, 36, 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const budget, lastCalls = MaxTurnToolCalls, 7
			echo := &countingTool{name: "echo", capability: permissions.CapRead}
			script := append(toolCallSteps(tc.steps, tc.perStep, "echo"), respondChat("", "", stepCalls(tc.steps, lastCalls, "echo"), model.Usage{}))
			fs := newFakeServer(t, script...)
			e, st := newBudgetEngine(t, 0, fs, echo)
			hooks, high := walHighWater(t, st, e.SessionID)

			res, err := e.RunTurn(context.Background(), "fan out forever", hooks)
			if err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			assertStoppedOnToolBudget(t, e, fs, res, budgetStop{limit: budget, steps: tc.steps + 1, skipped: lastCalls - tc.ranInLast})
			if echo.ran() != budget {
				t.Errorf("tool ran %d times, want %d", echo.ran(), budget)
			}
			replies := toolReplies(e.Messages)
			for k := 0; k < lastCalls; k++ {
				id := fmt.Sprintf("s%d_%d", tc.steps, k)
				want := skipNotice(budget)
				if k < tc.ranInLast {
					want = "ran echo"
				}
				if replies[id] != want {
					t.Errorf("reply to call #%d (%s) = %q, want %q", budget+k+1, id, replies[id], want)
				}
			}
			assertWALCleared(t, st, e.SessionID, high)
		})
	}
}

func TestRunTurnContextCancellation(t *testing.T) {
	isolateAgentTest(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ws := t.TempDir()
	st, err := store.Open()
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	meta, err := st.Create(ws, "mock-model", "cancel-session")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fs := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		cancel()
		<-r.Context().Done()
	}, respondChat("done", "", nil, model.Usage{}))
	e := &Engine{
		Client:    fs.client(),
		Registry:  tools.NewRegistry(),
		Model:     "mock-model",
		Lang:      "en",
		Store:     st,
		SessionID: meta.ID,
		Workspace: ws,
	}

	res, err := e.RunTurn(ctx, "cancel me", Hooks{})
	if res != nil {
		t.Errorf("expected nil result on cancellation, got %+v", res)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	// Nothing of the model arrived, so the prompt stays with the marker saying why
	// the turn stopped: exactly two messages, in memory and in the store.
	want := []model.Message{
		{Role: "user", Content: "cancel me"},
		{Role: "assistant", Content: "[cancelled]", LyonInterruption: "cancelled"},
	}
	if !reflect.DeepEqual(e.Messages, want) {
		t.Fatalf("history = %+v, want %+v", e.Messages, want)
	}
	saved, err := st.LoadMessages(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(saved, want) {
		t.Fatalf("stored = %+v, want %+v", saved, want)
	}
	// A reopened session shows the model the prompt and the marker as the turn it
	// is; the metadata stays home like every other `lyon_*` field.
	reopened := &Engine{Client: fs.client(), Registry: tools.NewRegistry(), Model: "mock-model", Lang: "en", Store: st, SessionID: meta.ID, Workspace: ws}
	if reopened.Messages, err = st.LoadMessages(meta.ID); err != nil {
		t.Fatal(err)
	}
	if res, err = reopened.RunTurn(context.Background(), "and now", Hooks{}); err != nil || res == nil {
		t.Fatalf("reopened turn: %v", err)
	}
	var req struct{ Messages []model.Message }
	if err := json.Unmarshal(fs.requestBody(1), &req); err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 4 || req.Messages[0].Role != "system" || req.Messages[1].Content != "cancel me" ||
		req.Messages[2].Role != "assistant" || req.Messages[2].Content != "[cancelled]" || req.Messages[3].Content != "and now" {
		t.Fatalf("reopened request: %+v", req.Messages)
	}
	if body := string(fs.requestBody(1)); strings.Contains(body, "lyon_interruption") {
		t.Fatalf("interruption metadata leaked upstream: %s", body)
	}
	// A prompt cancelled before any reply keeps its marker after an earlier reply too.
	earlier := []model.Message{{Role: "user", Content: "earlier"}, {Role: "assistant", Content: "reply"}}
	lateCtx, lateCancel := context.WithCancel(context.Background())
	defer lateCancel()
	late := &Engine{
		Client:   newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) { lateCancel(); <-r.Context().Done() }).client(),
		Registry: tools.NewRegistry(),
		Model:    "mock-model",
		Lang:     "en",
		Messages: append([]model.Message(nil), earlier...),
	}
	if _, err := late.RunTurn(lateCtx, "cancel me again", Hooks{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(late.Messages) != 4 || late.Messages[2].Content != "cancel me again" ||
		late.Messages[3].Role != "assistant" || late.Messages[3].Content != "[cancelled]" || late.Messages[3].LyonInterruption != "cancelled" {
		t.Fatalf("history after a cancelled prompt: %+v", late.Messages)
	}
}

// A prompt cancelled before the first token keeps its marker when an automatic
// compaction ran in between: the history around the prompt was replaced and is
// shorter than before, yet nothing of an assistant was emitted, so the tail is
// still the prompt alone, in memory and in the store.
func TestRunTurnCancelBeforeFirstTokenAfterAutoCompact(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	st, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatalf("store.OpenDir: %v", err)
	}
	meta, err := st.Create(ws, "mock-model", "compact-cancel-session")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fs := newFakeServer(t,
		respondChat("Compacted summary of older work.", "", nil, model.Usage{}),
		func(w http.ResponseWriter, r *http.Request, _ []byte) {
			cancel()
			<-r.Context().Done()
		},
	)
	e := &Engine{
		Client:           fs.client(),
		Registry:         tools.NewRegistry(),
		Model:            "mock-model",
		Lang:             "en",
		Store:            st,
		SessionID:        meta.ID,
		Workspace:        ws,
		AutoCompactChars: 200,
	}
	var history []model.Message
	for i := 0; i < 8; i++ {
		history = append(history,
			model.Message{Role: "user", Content: strings.Repeat("verbose context ", 10)},
			model.Message{Role: "assistant", Content: "short reply"})
	}
	for _, m := range history {
		if err := e.appendMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	res, err := e.RunTurn(ctx, "cancel me after compaction", Hooks{})
	if res != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("res=%+v err=%v, want nil and context.Canceled", res, err)
	}
	if fs.callCount() != 2 {
		t.Fatalf("requests = %d, want the compaction summary and the cancelled turn", fs.callCount())
	}
	n := len(e.Messages)
	if n >= len(history)+2 || e.Messages[0].Role != "system" || !strings.Contains(e.Messages[0].Content, "Compacted summary of older work.") {
		t.Fatalf("history was not compacted: %d messages, head %+v", n, e.Messages[0])
	}
	if tail := e.Messages[n-2:]; tail[0].Role != "user" || tail[0].Content != "cancel me after compaction" ||
		tail[1].Role != "assistant" || tail[1].Content != "[cancelled]" || tail[1].LyonInterruption != "cancelled" {
		t.Fatalf("tail after a cancelled prompt: %+v", tail)
	}
	saved, err := st.LoadMessages(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != n || !reflect.DeepEqual(saved[n-2:], []model.Message{
		{Role: "user", Content: "cancel me after compaction"},
		{Role: "assistant", Content: "[cancelled]", LyonInterruption: "cancelled"},
	}) {
		t.Fatalf("stored tail: %+v", saved[max(n-2, 0):])
	}
}

func TestPlanModeBlocking(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{Plan: true})
	if err != nil {
		t.Fatalf("permissions.NewManager: %v", err)
	}
	reg := tools.NewDefaultRegistry()
	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{
			makeToolCall("w1", "write_file", `{"path":"blocked.txt","content":"nope"}`),
			makeToolCall("s1", "shell", `{"command":"touch shell-ran.txt"}`),
		}, model.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}),
		respondChat("plan done", "", nil, model.Usage{}),
	)
	approveCalled := 0
	toolStarted := 0
	e := &Engine{
		Client:    fs.client(),
		Registry:  reg,
		Perms:     perms,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
		Approve: func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
			approveCalled++
			return ApproveOnce, nil
		},
	}

	res, err := e.RunTurn(context.Background(), "write and run", Hooks{
		OnToolStart: func(string, json.RawMessage) { toolStarted++ },
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "plan done" {
		t.Errorf("Response = %q, want plan done", res.Response)
	}
	if approveCalled != 0 {
		t.Errorf("approve called %d times in plan mode, want 0", approveCalled)
	}
	if toolStarted != 0 {
		t.Errorf("tool start hook called %d times in plan mode, want 0", toolStarted)
	}
	if len(e.Messages) < 4 {
		t.Fatalf("expected tool messages, got %+v", e.Messages)
	}
	wantWrite := i18n.T("en", "plan_mode_blocked", "write_file")
	wantShell := i18n.T("en", "plan_mode_blocked", "shell")
	if e.Messages[2].Role != "tool" || e.Messages[2].Content != wantWrite {
		t.Errorf("write tool message = %+v, want content %q", e.Messages[2], wantWrite)
	}
	if e.Messages[3].Role != "tool" || e.Messages[3].Content != wantShell {
		t.Errorf("shell tool message = %+v, want content %q", e.Messages[3], wantShell)
	}
	for _, name := range []string{"blocked.txt", "shell-ran.txt"} {
		if _, err := os.Stat(filepath.Join(ws, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("plan mode created %s (stat err = %v)", name, err)
		}
	}
}

func TestApprovalChoices(t *testing.T) {
	isolateAgentTest(t)

	t.Run("ApproveOnce asks again", func(t *testing.T) {
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("c1", "write_file", `{"path":"a.txt","content":"one"}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("c2", "write_file", `{"path":"b.txt","content":"two"}`),
			}, model.Usage{}),
			respondChat("done", "", nil, model.Usage{}),
		)
		approveCalls := 0
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
			Approve: func(_ context.Context, toolName string, cap permissions.Capability, args json.RawMessage) (ApprovalChoice, error) {
				approveCalls++
				if toolName != "write_file" || cap != permissions.CapWrite {
					t.Errorf("approve got name=%q cap=%q", toolName, cap)
				}
				var parsed map[string]any
				if err := json.Unmarshal(args, &parsed); err != nil {
					t.Errorf("approve args invalid JSON: %v", err)
				}
				return ApproveOnce, nil
			},
		}
		res, err := e.RunTurn(context.Background(), "write two files", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "done" {
			t.Errorf("Response = %q, want done", res.Response)
		}
		if approveCalls != 2 {
			t.Errorf("approve calls = %d, want 2", approveCalls)
		}
		for name, want := range map[string]string{"a.txt": "one", "b.txt": "two"} {
			data, err := os.ReadFile(filepath.Join(ws, name))
			if err != nil {
				t.Errorf("read %s: %v", name, err)
				continue
			}
			if string(data) != want {
				t.Errorf("%s content = %q, want %q", name, string(data), want)
			}
		}
	})

	t.Run("ApproveSession allows for session", func(t *testing.T) {
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("c1", "write_file", `{"path":"a.txt","content":"one"}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("c2", "write_file", `{"path":"b.txt","content":"two"}`),
			}, model.Usage{}),
			respondChat("done", "", nil, model.Usage{}),
		)
		approveCalls := 0
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
			Approve: func(_ context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
				approveCalls++
				return ApproveSession, nil
			},
		}
		res, err := e.RunTurn(context.Background(), "write two files", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "done" {
			t.Errorf("Response = %q, want done", res.Response)
		}
		if approveCalls != 1 {
			t.Errorf("approve calls = %d, want 1", approveCalls)
		}
		if decision, _ := perms.Evaluate(permissions.CapWrite); decision != permissions.Allow {
			t.Errorf("CapWrite decision = %q, want allow", decision)
		}
		for _, name := range []string{"a.txt", "b.txt"} {
			if _, err := os.Stat(filepath.Join(ws, name)); err != nil {
				t.Errorf("%s not created: %v", name, err)
			}
		}
	})

	t.Run("ApproveDeny skips execution", func(t *testing.T) {
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("c1", "write_file", `{"path":"denied.txt","content":"no"}`),
			}, model.Usage{}),
			respondChat("ok", "", nil, model.Usage{}),
		)
		approveCalls := 0
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
			Approve: func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
				approveCalls++
				return ApproveDeny, nil
			},
		}
		res, err := e.RunTurn(context.Background(), "write denied", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "ok" {
			t.Errorf("Response = %q, want ok", res.Response)
		}
		if approveCalls != 1 {
			t.Errorf("approve calls = %d, want 1", approveCalls)
		}
		if _, err := os.Stat(filepath.Join(ws, "denied.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("denied file exists or stat failed: %v", err)
		}
		wantMsg := i18n.T("en", "approval_denied_msg", "write_file")
		if len(e.Messages) < 3 || e.Messages[2].Role != "tool" || e.Messages[2].Content != wantMsg {
			t.Errorf("tool message = %+v, want content %q", e.Messages[2], wantMsg)
		}
	})
}

func TestRichToolImagePropagation(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatalf("permissions.NewManager: %v", err)
	}
	if err := perms.SetRule(permissions.ScopeSession, permissions.CapMCP, permissions.Allow); err != nil {
		t.Fatalf("SetRule: %v", err)
	}
	reg := tools.NewRegistry()
	reg.Register(testRichTool{})
	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{
			makeToolCall("img1", "mcp_image", `{}`),
		}, model.Usage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7}),
		respondChat("got image", "", nil, model.Usage{PromptTokens: 8, CompletionTokens: 3, TotalTokens: 11}),
	)
	e := &Engine{
		Client:    fs.client(),
		Registry:  reg,
		Perms:     perms,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
	}

	res, err := e.RunTurn(context.Background(), "render image", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "got image" {
		t.Errorf("Response = %q, want got image", res.Response)
	}

	roles := make([]string, 0, len(e.Messages))
	for _, msg := range e.Messages {
		roles = append(roles, msg.Role)
	}
	wantRoles := []string{"user", "assistant", "tool", "user", "assistant"}
	if !reflect.DeepEqual(roles, wantRoles) {
		t.Fatalf("message roles = %v, want %v", roles, wantRoles)
	}

	imageMsg := e.Messages[3]
	if len(imageMsg.ContentParts) != 2 {
		t.Fatalf("image message parts = %+v, want 2 parts", imageMsg.ContentParts)
	}
	if imageMsg.ContentParts[0].Type != "text" || !strings.Contains(imageMsg.ContentParts[0].Text, "mcp_image") {
		t.Errorf("image label part = %+v", imageMsg.ContentParts[0])
	}
	wantURL := "data:image/png;base64,iVBORw0KGgo="
	gotPart := imageMsg.ContentParts[1]
	if gotPart.Type != "image_url" || gotPart.ImageURL == nil || gotPart.ImageURL.URL != wantURL {
		t.Errorf("image part = %+v, want URL %q", gotPart, wantURL)
	}

	if fs.callCount() != 2 {
		t.Fatalf("model calls = %d, want 2", fs.callCount())
	}
	body := decodeRequest(t, fs.requestBody(1))
	rawMsgs := body["messages"].([]any)
	if len(rawMsgs) != 5 {
		t.Fatalf("second request messages len = %d, want 5", len(rawMsgs))
	}
	wantWireRoles := []string{"system", "user", "assistant", "tool", "user"}
	for i, raw := range rawMsgs {
		msg := raw.(map[string]any)
		if msg["role"] != wantWireRoles[i] {
			t.Errorf("wire message %d role = %v, want %q", i, msg["role"], wantWireRoles[i])
		}
	}
	lastUser := rawMsgs[4].(map[string]any)
	parts, ok := lastUser["content"].([]any)
	if !ok {
		t.Fatalf("last user content is not multimodal array: %#v", lastUser["content"])
	}
	foundImage := false
	for _, rawPart := range parts {
		part := rawPart.(map[string]any)
		if part["type"] != "image_url" {
			continue
		}
		imageURL, _ := part["image_url"].(map[string]any)
		if imageURL["url"] == wantURL {
			foundImage = true
		}
	}
	if !foundImage {
		t.Errorf("next request did not include image data URI: %#v", parts)
	}
}

func TestRichToolParallelOrdering(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatalf("permissions.NewManager: %v", err)
	}
	if err := perms.SetRule(permissions.ScopeSession, permissions.CapMCP, permissions.Allow); err != nil {
		t.Fatalf("SetRule: %v", err)
	}
	reg := tools.NewRegistry()
	reg.Register(testRichTool{})
	reg.Register(echoTool{})
	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{
			makeToolCall("img1", "mcp_image", ""),
			makeToolCall("echo1", "echo", `{"text":"after"}`),
		}, model.Usage{}),
		respondChat("done", "", nil, model.Usage{}),
	)
	e := &Engine{
		Client:    fs.client(),
		Registry:  reg,
		Perms:     perms,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
	}

	res, err := e.RunTurn(context.Background(), "parallel", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "done" {
		t.Fatalf("Response = %q, want done", res.Response)
	}
	wantRoles := []string{"system", "user", "assistant", "tool", "tool", "user"}
	if got := requestRoles(t, fs.requestBody(1)); !reflect.DeepEqual(got, wantRoles) {
		t.Fatalf("second request wire roles = %v, want %v", got, wantRoles)
	}
}

func TestQuotaErrorPropagation(t *testing.T) {
	isolateAgentTest(t)
	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"insufficient quota","code":"insufficient_quota"}}`)
	})
	e := &Engine{
		Client:   fs.client(),
		Registry: tools.NewRegistry(),
		Model:    "mock-model",
		Lang:     "en",
	}

	res, err := e.RunTurn(context.Background(), "hello", Hooks{})
	if res != nil {
		t.Errorf("expected nil result, got %+v", res)
	}
	var quotaErr *model.QuotaError
	if !errors.As(err, &quotaErr) {
		t.Fatalf("err = %v, want *model.QuotaError", err)
	}
	if quotaErr.Code != "insufficient_quota" {
		t.Errorf("QuotaError.Code = %q, want insufficient_quota", quotaErr.Code)
	}
}

func makeMessages(n int) []model.Message {
	msgs := make([]model.Message, 0, n)
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, model.Message{
			Role:    role,
			Content: fmt.Sprintf("message %d", i),
		})
	}
	return msgs
}

func TestCompact(t *testing.T) {
	isolateAgentTest(t)
	t.Run("no-op for one message", func(t *testing.T) {
		e := &Engine{Messages: makeMessages(1)}
		before, after, err := e.Compact(context.Background())
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if before != 1 || after != 1 || len(e.Messages) != 1 {
			t.Errorf("before=%d after=%d len=%d, want 1/1/1", before, after, len(e.Messages))
		}
	})

	t.Run("mock LLM summary persists to store", func(t *testing.T) {
		ws := t.TempDir()
		st, err := store.OpenDir(t.TempDir())
		if err != nil {
			t.Fatalf("store.OpenDir: %v", err)
		}
		meta, err := st.Create(ws, "mock-model", "compact")
		if err != nil {
			t.Fatalf("store.Create: %v", err)
		}
		msgs := makeMessages(8)
		rev, err := st.ReplaceMessages(meta.ID, msgs, meta.Revision)
		if err != nil {
			t.Fatalf("ReplaceMessages: %v", err)
		}
		fs := newFakeServer(t, respondChat("summary from model", "", nil, model.Usage{
			PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10,
		}))
		e := &Engine{
			Client:        fs.client(),
			Model:         "mock-model",
			Store:         st,
			SessionID:     meta.ID,
			StoreRevision: rev,
			Messages:      append([]model.Message(nil), msgs...),
		}
		before, after, err := e.Compact(context.Background())
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if e.StoreRevision != rev+1 {
			t.Fatalf("compact revision = %d, want %d", e.StoreRevision, rev+1)
		}
		if before != 8 || after != 5 || len(e.Messages) != 5 {
			t.Errorf("before=%d after=%d len=%d, want 8/5/5", before, after, len(e.Messages))
		}
		if fs.callCount() != 1 {
			t.Errorf("model calls = %d, want 1", fs.callCount())
		}
		if e.TotalUsage.TotalTokens != 10 {
			t.Errorf("TotalUsage.TotalTokens = %d, want 10", e.TotalUsage.TotalTokens)
		}
		if e.Messages[0].Role != "system" || !strings.Contains(e.Messages[0].Content, "summary from model") {
			t.Errorf("summary message = %+v", e.Messages[0])
		}
		if !reflect.DeepEqual(e.Messages[1:], msgs[4:]) {
			t.Errorf("recent messages = %+v, want %+v", e.Messages[1:], msgs[4:])
		}
		loaded, err := st.LoadMessages(meta.ID)
		if err != nil {
			t.Fatalf("LoadMessages: %v", err)
		}
		if !reflect.DeepEqual(loaded, e.Messages) {
			t.Errorf("stored messages differ from engine messages:\nstored=%+v\nengine=%+v", loaded, e.Messages)
		}
	})

	t.Run("deterministic fallback with nil client", func(t *testing.T) {
		msgs := makeMessages(8)
		e := &Engine{Model: "mock-model", Messages: append([]model.Message(nil), msgs...)}
		before, after, err := e.Compact(context.Background())
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if before != 8 || after != 5 || len(e.Messages) != 5 {
			t.Errorf("before=%d after=%d len=%d, want 8/5/5", before, after, len(e.Messages))
		}
		if e.Messages[0].Role != "system" {
			t.Errorf("summary role = %q, want system", e.Messages[0].Role)
		}
		if !strings.Contains(e.Messages[0].Content, "compacted") || !strings.Contains(e.Messages[0].Content, "message 0") {
			t.Errorf("unexpected deterministic summary: %q", e.Messages[0].Content)
		}
		if !reflect.DeepEqual(e.Messages[1:], msgs[4:]) {
			t.Errorf("recent messages = %+v, want %+v", e.Messages[1:], msgs[4:])
		}
	})

	t.Run("deterministic fallback with failing client", func(t *testing.T) {
		fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			http.Error(w, "upstream failure", http.StatusInternalServerError)
		})
		msgs := makeMessages(8)
		e := &Engine{
			Client:   fs.client(),
			Model:    "mock-model",
			Messages: append([]model.Message(nil), msgs...),
		}
		before, after, err := e.Compact(context.Background())
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if before != 8 || after != 5 || len(e.Messages) != 5 {
			t.Errorf("before=%d after=%d len=%d, want 8/5/5", before, after, len(e.Messages))
		}
		if e.Messages[0].Role != "system" || !strings.Contains(e.Messages[0].Content, "compacted") {
			t.Errorf("summary message = %+v", e.Messages[0])
		}
		if e.TotalUsage != (model.Usage{}) {
			t.Errorf("TotalUsage = %+v, want zero", e.TotalUsage)
		}
	})

	t.Run("deterministic fallback with empty model response", func(t *testing.T) {
		fs := newFakeServer(t, respondChat("   ", "", nil, model.Usage{}))
		msgs := makeMessages(8)
		e := &Engine{
			Client:   fs.client(),
			Model:    "mock-model",
			Messages: append([]model.Message(nil), msgs...),
		}
		before, after, err := e.Compact(context.Background())
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if before != 8 || after != 5 {
			t.Errorf("before=%d after=%d, want 8/5", before, after)
		}
		if e.Messages[0].Role != "system" || !strings.Contains(e.Messages[0].Content, "compacted") {
			t.Errorf("summary message = %+v", e.Messages[0])
		}
	})
}

// checkSkillInstallGuidance verifies the prompt establishes Lyon Business's own identity
// and names the directories where Lyon Business actually installs skills.
func checkSkillInstallGuidance(t *testing.T, prompt, workspace string) {
	t.Helper()
	for _, want := range []string{
		"You are Lyon Business",
		"not Codex",
		"not Claude Code",
		"not OpenCode",
		"## Skills Directories & Installation",
		"Global skills directory: " + skills.GlobalDir() + " ",
		"Project skills directory: " + skills.ProjectDir(workspace) + " ",
		"<dir>/<skill-name>/SKILL.md",
		"NEVER write to .codex/skills or .claude/skills",
		"run /plugins reload",
		"run /skills",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q\nprompt:\n%s", want, prompt)
		}
	}

	// Every line naming another coding agent must negate it, so the model never
	// adopts that identity or sends the user to restart that tool.
	for _, line := range strings.Split(prompt, "\n") {
		for _, name := range []string{"Codex", "Claude Code", "OpenCode"} {
			if !strings.Contains(line, name) {
				continue
			}
			lower := strings.ToLower(line)
			if !strings.Contains(lower, "not ") && !strings.Contains(lower, "never") && !strings.Contains(lower, "no ") {
				t.Errorf("line names %q without negating it: %q", name, line)
			}
		}
	}
}

func TestBuildSystemPrompt(t *testing.T) {
	isolateAgentTest(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	ws := t.TempDir()
	agentsContent := "AGENTS-RULES-XYZ"
	LyonBusinessContent := "LYONEX-RULES-ABC"
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte(agentsContent), 0o644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, "LYONEX.md"), []byte(LyonBusinessContent), 0o644); err != nil {
		t.Fatalf("write LYONEX.md: %v", err)
	}
	loaded := []skills.Skill{
		{
			Name:        "demo",
			Description: "Demo skill description",
			Path:        filepath.Join(ws, ".lyon-business", "skills", "demo", "SKILL.md"),
			Body:        "Follow the demo steps.",
			Scope:       "project",
		},
	}

	prompt := BuildSystemPrompt(ws, "en", loaded)
	for _, want := range []string{
		ws,
		runtime.GOOS,
		runtime.GOARCH,
		"Platform: " + runtime.GOOS + "/" + runtime.GOARCH,
		"## Workspace Execution Guide",
		"OS: " + runtime.GOOS,
		"python3",
		"edit_file",
		i18n.SystemPromptHint("en"),
		agentsContent,
		LyonBusinessContent,
		"## Available Skills",
		"demo",
		"Demo skill description",
		"Follow the demo steps.",
		// Every directory Discover scans is named, so the model knows where skills come from.
		".lyon-business/skills",
		".agents/skills",
		"~/.agents/skills",
		"~/.codex/skills",
		"~/.claude/skills",
		// ... and how to use them.
		"/skills",
		"load_skill",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q\nprompt:\n%s", want, prompt)
		}
	}
	checkSkillInstallGuidance(t, prompt, ws)
	if strings.Contains(prompt, "does not read") {
		t.Errorf("prompt still claims Lyon Business ignores other tools' skills:\n%s", prompt)
	}
	if strings.Contains(strings.ToLower(prompt), "verifier") {
		t.Errorf("default system prompt must not reference non-existent verifier agent:\n%s", prompt)
	}

	t.Run("skill installation guidance", func(t *testing.T) {
		t.Run("without skills", func(t *testing.T) {
			prompt := BuildSystemPrompt(ws, "en", nil)
			checkSkillInstallGuidance(t, prompt, ws)
			if strings.Contains(prompt, "## Available Skills") {
				t.Errorf("prompt lists skills when none are loaded:\n%s", prompt)
			}
		})

		t.Run("custom XDG_CONFIG_HOME", func(t *testing.T) {
			xdg := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", xdg)

			prompt := BuildSystemPrompt(ws, "en", loaded)
			checkSkillInstallGuidance(t, prompt, ws)
			if want := "Global skills directory: " + filepath.Join(xdg, "lyon-business", "skills") + " "; !strings.Contains(prompt, want) {
				t.Errorf("prompt missing %q\nprompt:\n%s", want, prompt)
			}
			if strings.Contains(prompt, "Global skills directory: ~/.config") {
				t.Errorf("prompt reports the default global dir instead of %s:\n%s", xdg, prompt)
			}
		})

		t.Run("empty workspace", func(t *testing.T) {
			prompt := BuildSystemPrompt("", "en", nil)
			checkSkillInstallGuidance(t, prompt, "")
			if strings.Contains(prompt, "Workspace:") {
				t.Errorf("prompt reports a workspace when none is active:\n%s", prompt)
			}
			if strings.Contains(prompt, "Top-level files:") {
				t.Errorf("prompt reports a workspace snapshot when none is active:\n%s", prompt)
			}
		})
	})

	t.Run("bounded instruction files", func(t *testing.T) {
		ws := t.TempDir()
		long := "START-UTF8-" + strings.Repeat("界", 9000) + "-END-MARKER"
		if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte(long), 0o644); err != nil {
			t.Fatalf("write AGENTS.md: %v", err)
		}
		if err := os.WriteFile(filepath.Join(ws, "LYONEX.md"), []byte(long), 0o644); err != nil {
			t.Fatalf("write LYONEX.md: %v", err)
		}

		prompt := BuildSystemPrompt(ws, "zh-CN", nil)
		if !utf8.ValidString(prompt) {
			t.Errorf("prompt is not valid UTF-8")
		}
		if !strings.Contains(prompt, "START-UTF8-") {
			t.Errorf("prompt missing beginning of instruction file")
		}
		if strings.Contains(prompt, "-END-MARKER") {
			t.Errorf("prompt was not truncated")
		}
		if strings.Count(prompt, "[truncated]") != 2 {
			t.Errorf("truncation markers = %d, want 2", strings.Count(prompt, "[truncated]"))
		}
		for _, name := range []string{"AGENTS.md", "LYONEX.md"} {
			header := "## " + name + "\n\n"
			idx := strings.Index(prompt, header)
			if idx < 0 {
				t.Fatalf("prompt missing %s section", name)
			}
			section := prompt[idx+len(header):]
			if next := strings.Index(section, "\n## "); next >= 0 {
				section = section[:next]
			}
			section = strings.TrimSpace(section)
			if len([]byte(section)) > maxPromptFileBytes {
				t.Errorf("%s section size = %d bytes, want <= %d", name, len([]byte(section)), maxPromptFileBytes)
			}
		}
	})

	t.Run("workspace snapshot", func(t *testing.T) {
		extractSnapshotLine := func(t *testing.T, prompt string) string {
			t.Helper()
			var found string
			count := 0
			for _, line := range strings.Split(prompt, "\n") {
				if strings.HasPrefix(line, workspaceSnapshotPrefix) {
					found = line
					count++
				}
			}
			if count != 1 {
				t.Fatalf("snapshot line count = %d, want 1\nprompt:\n%s", count, prompt)
			}
			if len(found) > maxWorkspaceSnapshotBytes {
				t.Errorf("snapshot line bytes = %d, want <= %d: %q", len(found), maxWorkspaceSnapshotBytes, found)
			}
			if !utf8.ValidString(found) {
				t.Errorf("snapshot line is not valid UTF-8: %q", found)
			}
			return found
		}

		t.Run("empty directory and git-only directory", func(t *testing.T) {
			emptyDir := t.TempDir()
			prompt := BuildSystemPrompt(emptyDir, "en", nil)
			if got, want := extractSnapshotLine(t, prompt), "Top-level files: (empty directory)"; got != want {
				t.Errorf("empty dir snapshot = %q, want %q", got, want)
			}

			gitOnly := t.TempDir()
			if err := os.Mkdir(filepath.Join(gitOnly, ".git"), 0o755); err != nil {
				t.Fatalf("mkdir .git: %v", err)
			}
			if err := os.WriteFile(filepath.Join(gitOnly, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
				t.Fatalf("write HEAD: %v", err)
			}
			promptGit := BuildSystemPrompt(gitOnly, "en", nil)
			line := extractSnapshotLine(t, promptGit)
			if line != "Top-level files: (empty directory)" {
				t.Errorf("git-only snapshot = %q, want %q", line, "Top-level files: (empty directory)")
			}
			if strings.Contains(line, ".git") {
				t.Errorf("snapshot line must exclude .git: %q", line)
			}
		})

		t.Run("sorted dirs and files deterministic across calls", func(t *testing.T) {
			dir := t.TempDir()
			for _, sub := range []string{".git", ".lyon-business", "docs", "alpha"} {
				if err := os.Mkdir(filepath.Join(dir, sub), 0o755); err != nil {
					t.Fatalf("mkdir %s: %v", sub, err)
				}
			}
			for _, file := range []string{"zeta.txt", "beta.go"} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte("x"), 0o644); err != nil {
					t.Fatalf("write %s: %v", file, err)
				}
			}

			first := BuildSystemPrompt(dir, "en", nil)
			line := extractSnapshotLine(t, first)
			want := "Top-level files: .lyon-business/, alpha/, beta.go, docs/, zeta.txt"
			if line != want {
				t.Errorf("snapshot = %q, want %q", line, want)
			}
			if strings.Contains(line, ".git") {
				t.Errorf("snapshot must skip .git: %q", line)
			}

			idxWS := strings.Index(first, "Workspace: "+dir)
			idxPlat := strings.Index(first, "Platform: ")
			idxSnap := strings.Index(first, line)
			idxGuide := strings.Index(first, "## Workspace Execution Guide")
			if !(idxPlat >= 0 && idxPlat < idxGuide && idxGuide < idxWS && idxWS < idxSnap) {
				t.Errorf("unexpected prompt section order: ws=%d plat=%d snap=%d guide=%d", idxWS, idxPlat, idxSnap, idxGuide)
			}

			for i := 0; i < 4; i++ {
				if again := BuildSystemPrompt(dir, "en", nil); again != first {
					t.Fatalf("call %d produced different prompt (prompt cache stability broken)", i)
				}
			}
		})

		t.Run("caps entries at 24 with more suffix", func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
				t.Fatalf("mkdir .git: %v", err)
			}
			for i := 1; i <= 28; i++ {
				name := fmt.Sprintf("f%02d.txt", i)
				if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}

			line := extractSnapshotLine(t, BuildSystemPrompt(dir, "en", nil))
			const wantSuffix = ", ... (+4 more)"
			if !strings.HasSuffix(line, wantSuffix) {
				t.Fatalf("snapshot = %q, want suffix %q", line, wantSuffix)
			}
			if !strings.Contains(line, "f24.txt") || strings.Contains(line, "f25.txt") {
				t.Errorf("snapshot entry boundary wrong: %q", line)
			}
			body := strings.TrimSuffix(strings.TrimPrefix(line, workspaceSnapshotPrefix), wantSuffix)
			parts := strings.Split(body, ", ")
			if len(parts) != maxWorkspaceSnapshotEntries {
				t.Errorf("displayed entries = %d, want %d (%q)", len(parts), maxWorkspaceSnapshotEntries, line)
			}
		})

		t.Run("byte cap and CJK multibyte UTF-8 safety", func(t *testing.T) {
			dir := t.TempDir()
			for i := 1; i <= 14; i++ {
				name := fmt.Sprintf("模块_%02d_%s.go", i, strings.Repeat("界", 18))
				if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}
			line := extractSnapshotLine(t, BuildSystemPrompt(dir, "en", nil))
			idx := strings.Index(line, ", ... (+")
			if idx < 0 {
				t.Fatalf("expected truncation suffix in %q", line)
			}
			body := line[len(workspaceSnapshotPrefix):idx]
			parts := strings.Split(body, ", ")
			if len(parts) == 0 || len(parts) >= 14 {
				t.Fatalf("displayed entries = %d, want 1..13 (%q)", len(parts), line)
			}
			if wantSuffix := fmt.Sprintf(", ... (+%d more)", 14-len(parts)); !strings.HasSuffix(line, wantSuffix) {
				t.Errorf("snapshot = %q, want suffix %q", line, wantSuffix)
			}
			if !strings.Contains(line, "模块_01_") {
				t.Errorf("expected first entry in %q", line)
			}

			// Directly cover huge single-entry (>450 byte) UTF-8 truncation as well.
			singleHuge := formatWorkspaceEntries([]string{strings.Repeat("界", 180)})
			if len(singleHuge) > maxWorkspaceSnapshotBytes || !utf8.ValidString(singleHuge) {
				t.Errorf("singleHuge invalid: len=%d valid=%v %q", len(singleHuge), utf8.ValidString(singleHuge), singleHuge)
			}
			if !strings.HasSuffix(singleHuge, "...") {
				t.Errorf("singleHuge missing ellipsis: %q", singleHuge)
			}

			hugeWithMore := formatWorkspaceEntries([]string{strings.Repeat("界", 165), "next.txt"})
			if len(hugeWithMore) > maxWorkspaceSnapshotBytes || !utf8.ValidString(hugeWithMore) {
				t.Errorf("hugeWithMore invalid: len=%d valid=%v %q", len(hugeWithMore), utf8.ValidString(hugeWithMore), hugeWithMore)
			}
			if !strings.HasSuffix(hugeWithMore, ", ... (+1 more)") {
				t.Errorf("hugeWithMore missing suffix: %q", hugeWithMore)
			}
		})

		t.Run("missing workspace directory", func(t *testing.T) {
			missing := filepath.Join(t.TempDir(), "does-not-exist")
			prompt := BuildSystemPrompt(missing, "en", nil)
			if !strings.Contains(prompt, "Workspace: "+missing) {
				t.Errorf("prompt missing Workspace line:\n%s", prompt)
			}
			if strings.Contains(prompt, workspaceSnapshotPrefix) {
				t.Errorf("missing dir must not emit snapshot line:\n%s", prompt)
			}
		})
	})
}

// Background tasks started through the engine's tool env are attributed to the
// engine's session, so each session can list and manage its own tasks.
func TestToolEnvSessionID(t *testing.T) {
	isolateAgentTest(t)
	e := &Engine{Workspace: t.TempDir(), SessionID: "session-abc", Tasks: tools.NewTaskManager()}

	env := e.toolEnv()
	if env.SessionID != "session-abc" || env.Workspace != e.Workspace || env.Tasks != e.Tasks {
		t.Errorf("toolEnv() = workspace %q session %q tasks %p, want workspace %q session %q tasks %p",
			env.Workspace, env.SessionID, env.Tasks, e.Workspace, "session-abc", e.Tasks)
	}
	e.SessionID = ""
	if env := e.toolEnv(); env.SessionID != "" {
		t.Errorf("toolEnv().SessionID = %q, want empty when the engine has no session", env.SessionID)
	}
}

func TestRecoverableToolErrorContinuesTurn(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "fallback.txt"), []byte("ok-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{
			makeToolCall("c1", "read_file", `{"path":"missing.txt"}`),
		}, model.Usage{}),
		respondChat("", "", []model.ToolCall{
			makeToolCall("c2", "read_file", `{"path":"fallback.txt"}`),
		}, model.Usage{}),
		respondChat("Recovered via fallback.txt", "", nil, model.Usage{}),
	)

	var toolEndErrs []error
	e := &Engine{
		Client:    fs.client(),
		Registry:  tools.NewDefaultRegistry(),
		Perms:     perms,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
	}
	res, err := e.RunTurn(context.Background(), "read missing then fallback", Hooks{
		OnToolEnd: func(_ string, _ string, err error) {
			toolEndErrs = append(toolEndErrs, err)
		},
	})
	if err != nil {
		t.Fatalf("RunTurn should recover from tool error, got err: %v", err)
	}
	if res.Response != "Recovered via fallback.txt" || res.Steps != 3 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(toolEndErrs) != 2 || toolEndErrs[0] == nil || toolEndErrs[1] != nil {
		t.Fatalf("expected [err, nil] tool errors, got %+v", toolEndErrs)
	}
}

func TestToolTimerStartsAfterApproval(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{
			makeToolCall("c1", "write_file", `{"path":"timed.txt","content":"hi"}`),
		}, model.Usage{}),
		respondChat("done", "", nil, model.Usage{}),
	)

	var approvedAt, startedAt, endedAt time.Time
	e := &Engine{
		Client:    fs.client(),
		Registry:  tools.NewDefaultRegistry(),
		Perms:     perms,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
		Approve: func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
			time.Sleep(150 * time.Millisecond)
			approvedAt = time.Now()
			return ApproveOnce, nil
		},
	}
	res, err := e.RunTurn(context.Background(), "write timed", Hooks{
		OnToolStart: func(string, json.RawMessage) {
			startedAt = time.Now()
		},
		OnToolEnd: func(string, string, error) {
			endedAt = time.Now()
		},
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "done" {
		t.Fatalf("Response = %q, want done", res.Response)
	}
	if startedAt.Before(approvedAt) {
		t.Fatalf("OnToolStart (%v) fired before approval finished (%v)", startedAt, approvedAt)
	}
	if d := endedAt.Sub(startedAt); d >= 120*time.Millisecond {
		t.Fatalf("tool elapsed %v unexpectedly included approval wait", d)
	}
}

func TestLyonThinkingPersistedAndStrippedFromNextRequest(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "thinking replay")
	if err != nil {
		t.Fatal(err)
	}
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}

	var reqBodies []string
	var mu sync.Mutex
	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqBodies = append(reqBodies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if step.Add(1) == 1 {
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"plan step A\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"answer 1\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"answer 2\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	e := &Engine{
		Client:    model.NewClient(srv.URL+"/v1", "k", "chat", "en"),
		Registry:  tools.NewDefaultRegistry(),
		Perms:     perms,
		Store:     st,
		SessionID: meta.ID,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
	}
	res1, err := e.RunTurn(context.Background(), "first", Hooks{})
	if err != nil {
		t.Fatalf("first RunTurn: %v", err)
	}
	if res1.Reasoning != "plan step A" {
		t.Fatalf("TurnResult.Reasoning = %q, want %q", res1.Reasoning, "plan step A")
	}

	msgs, _, err := st.RecoverWAL(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) < 2 || msgs[1].LyonThinking != "plan step A" {
		t.Fatalf("persisted messages = %+v, want assistant LyonThinking", msgs)
	}

	if _, err := e.RunTurn(context.Background(), "second", Hooks{}); err != nil {
		t.Fatalf("second RunTurn: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reqBodies) != 2 {
		t.Fatalf("captured %d requests, want 2", len(reqBodies))
	}
	if strings.Contains(reqBodies[1], "lyon_thinking") {
		t.Fatalf("second request leaked lyon_thinking: %s", reqBodies[1])
	}
}

func TestCircuitBreakerRepeatedIdenticalFailure(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "cb repeat")
	if err != nil {
		t.Fatal(err)
	}
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}

	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{makeToolCall("c1", "read_file", `{"path":"missing.txt"}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("c2", "read_file", `{ "path" : "missing.txt" }`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("c3", "read_file", `{"path":"missing.txt"}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("c4", "read_file", `{"path":"missing.txt"}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("c5", "read_file", `{"path":"missing.txt"}`)}, model.Usage{}),
		respondChat("should never reach step 6", "", nil, model.Usage{}),
	)

	e := &Engine{
		Client:    fs.client(),
		Registry:  tools.NewDefaultRegistry(),
		Perms:     perms,
		Store:     st,
		SessionID: meta.ID,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
	}
	_, turnErr := e.RunTurn(context.Background(), "keep reading missing", Hooks{})
	if !errors.Is(turnErr, ErrCircuitBreaker) {
		t.Fatalf("err = %v, want ErrCircuitBreaker", turnErr)
	}
	if fs.calls != 5 {
		t.Fatalf("model calls = %d, want 5 (aborted cleanly after 5th repeat failure)", fs.calls)
	}

	steeringCount := 0
	for _, m := range e.Messages {
		if m.Role == "user" && strings.Contains(m.Content, "[Loop Steering Notice]") {
			steeringCount++
		}
	}
	if steeringCount != 2 {
		t.Fatalf("steering notices = %d, want 2 (at 3rd and 4th repeat failures)", steeringCount)
	}

	recovered, wal, err := st.RecoverWAL(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(wal) != 0 {
		t.Fatalf("unexpected WAL leftovers: %+v", wal)
	}
	if len(recovered) == 0 || recovered[len(recovered)-1].Role != "tool" {
		t.Fatalf("expected paired terminal tool message on abort, last=%+v", recovered[len(recovered)-1])
	}
}

func TestCircuitBreakerConsecutiveFailureStepsAndReset(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "ok.txt"), []byte("good"), 0o644); err != nil {
		t.Fatal(err)
	}
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowShell: true, Sandbox: sandbox.ModeOff})
	if err != nil {
		t.Fatal(err)
	}

	// Fail 2 steps -> succeed step 3 (resets consecutive counter) -> fail 8 consecutive
	// steps with distinct args (includes shell non-zero exit code) -> abort at 8.
	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{makeToolCall("s1", "read_file", `{"path":"miss-a.txt"}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("s2", "read_file", `{"path":"miss-b.txt"}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("s3", "read_file", `{"path":"ok.txt"}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("f1", "shell", `{"command":"exit 1"}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("f2", "read_file", `{"path":"miss-2.txt"}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("f3", "read_file", `{"path":"miss-3.txt"}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("f4", "read_file", `{"path":"miss-4.txt"}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("f5", "read_file", `{"path":"miss-5.txt"}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("f6", "read_file", `{"path":"miss-6.txt"}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("f7", "read_file", `{"path":"miss-7.txt"}`)}, model.Usage{}),
		respondChat("", "", []model.ToolCall{makeToolCall("f8", "read_file", `{"path":"miss-8.txt"}`)}, model.Usage{}),
		respondChat("should never run", "", nil, model.Usage{}),
	)

	e := &Engine{
		Client:    fs.client(),
		Registry:  tools.NewDefaultRegistry(),
		Perms:     perms,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
	}
	_, turnErr := e.RunTurn(context.Background(), "consecutive failures", Hooks{})
	if !errors.Is(turnErr, ErrCircuitBreaker) {
		t.Fatalf("err = %v, want ErrCircuitBreaker", turnErr)
	}
	var cbErr *CircuitBreakerError
	if !errors.As(turnErr, &cbErr) || cbErr.ConsecutiveFailSteps != 8 {
		t.Fatalf("CircuitBreakerError = %+v, want ConsecutiveFailSteps=8", cbErr)
	}
	if fs.calls != 11 {
		t.Fatalf("model calls = %d, want 11 (2 fail + 1 reset + 8 consecutive fail)", fs.calls)
	}

	steeringCount := 0
	for _, m := range e.Messages {
		if m.Role == "user" && strings.Contains(m.Content, "[Loop Steering Notice]") {
			steeringCount++
		}
	}
	if steeringCount != 4 {
		t.Fatalf("steering notices = %d, want 4 (at consecutive fail steps 4, 5, 6, 7)", steeringCount)
	}
}

func TestEngineExtraDirsAndUsageHooks(t *testing.T) {
	isolateAgentTest(t)

	t.Run("SetExtraDirs and ExtraDirsSnapshot are thread-safe and injected into system prompt", func(t *testing.T) {
		ws := t.TempDir()
		e := &Engine{Workspace: ws, Lang: "en"}

		input := []ExtraDir{{Alias: "shared", Path: "/opt/shared-lib"}}
		e.SetExtraDirs(input)
		input[0].Alias = "mutated-caller"

		snap := e.ExtraDirsSnapshot()
		if len(snap) != 1 || snap[0].Alias != "shared" || snap[0].Path != "/opt/shared-lib" {
			t.Fatalf("ExtraDirsSnapshot = %+v, want [{Alias:shared Path:/opt/shared-lib}]", snap)
		}
		snap[0].Path = "/mutated-snapshot"
		if again := e.ExtraDirsSnapshot(); again[0].Path != "/opt/shared-lib" {
			t.Fatalf("snapshot mutation leaked into Engine: %+v", again)
		}

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				e.SetExtraDirs([]ExtraDir{
					{Alias: fmt.Sprintf("dir-%d", idx), Path: fmt.Sprintf("/path/%d", idx)},
				})
				_ = e.ExtraDirsSnapshot()
				_ = e.buildRequestMessages()
			}(i)
		}
		wg.Wait()

		e.SetExtraDirs([]ExtraDir{
			{Alias: "docs", Path: "/srv/docs"},
			{Alias: "@libs", Path: "/srv/libs"},
		})
		msgs := e.buildRequestMessages()
		if len(msgs) == 0 || msgs[0].Role != "system" {
			t.Fatalf("expected system message first, got %+v", msgs)
		}
		sys := msgs[0].Content
		for _, want := range []string{"## Extra Directories", "- @docs: /srv/docs", "- @libs: /srv/libs"} {
			if !strings.Contains(sys, want) {
				t.Errorf("system prompt missing %q:\n%s", want, sys)
			}
		}
		if strings.Contains(sys, "@@libs") {
			t.Errorf("double-@ in extra dirs prompt:\n%s", sys)
		}
		if strings.Contains(strings.ToLower(sys), "verifier") {
			t.Errorf("system prompt must not mention verifier:\n%s", sys)
		}

		e.SetExtraDirs(nil)
		msgsNoExtra := e.buildRequestMessages()
		if strings.Contains(msgsNoExtra[0].Content, "## Extra Directories") {
			t.Errorf("empty ExtraDirs should omit Extra Directories section:\n%s", msgsNoExtra[0].Content)
		}
	})

	t.Run("AddUsage and SnapshotUsage are concurrency-safe", func(t *testing.T) {
		e := &Engine{}
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				e.AddUsage(model.Usage{PromptTokens: 2, CompletionTokens: 3, TotalTokens: 5})
				_ = e.SnapshotUsage()
			}()
		}
		wg.Wait()
		got := e.SnapshotUsage()
		want := model.Usage{PromptTokens: 40, CompletionTokens: 60, TotalTokens: 100}
		if got != want {
			t.Fatalf("SnapshotUsage = %+v, want %+v", got, want)
		}
	})
}
