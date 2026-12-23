package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/hooks"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func walEngine(t *testing.T, calls ...model.ToolCall) *Engine {
	t.Helper()
	isolateAgentTest(t)
	ws := t.TempDir()
	s, err := store.OpenDir(ws)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := s.Create(ws, "test", "recovery")
	if err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	reg.Register(echoTool{})
	fs := newFakeServer(t, respondChat("", "", calls, model.Usage{}), respondChat("done", "", nil, model.Usage{}))
	return &Engine{Client: fs.client(), Model: meta.Model, Registry: reg, Workspace: ws, Store: s, SessionID: meta.ID}
}

func walEntries(t *testing.T, e *Engine, count int) []store.WALEntry {
	t.Helper()
	entries, err := e.Store.ReadWAL(e.SessionID)
	if err != nil || len(entries) != count {
		t.Fatalf("read WAL: got %d entries, want %d: %v", len(entries), count, err)
	}
	return entries
}

func crashTurn(t *testing.T, e *Engine, callbacks Hooks) {
	t.Helper()
	defer func() {
		if got := recover(); got != "interrupt" {
			t.Fatalf("expected simulated interruption, got %v", got)
		}
	}()
	_, _ = e.RunTurn(t.Context(), "run", callbacks)
}

func TestWALCrashBeforeExecution(t *testing.T) {
	args := `{"text":"` + strings.Repeat("界", 2000) + `"}`
	e := walEngine(t, makeToolCall("one", "echo", args))
	crashTurn(t, e, Hooks{OnToolStart: func(string, json.RawMessage) { panic("interrupt") }})
	s, err := store.OpenDir(e.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	msgs, entries, err := s.RecoverWAL(e.SessionID)
	if err != nil || len(entries) != 1 || len(msgs) != 4 {
		t.Fatalf("recovered %d entries and %d messages: %v", len(entries), len(msgs), err)
	}
	x := entries[0]
	if x.Status != store.WALStatusRunning || x.ToolName != "echo" || len(x.Args) > 4096 || len(x.Args) < 4094 || !strings.HasPrefix(args, x.Args) {
		t.Fatalf("unexpected running record: %s %s (%d bytes)", x.ToolName, x.Status, len(x.Args))
	}
	if msgs[2].ToolCallID != "one" || !strings.Contains(msgs[2].Content, "possible partial side effects") || msgs[3].Role != "system" {
		t.Fatalf("incorrect recovery: %+v", msgs[2:])
	}
	walEntries(t, e, 0)
}

func TestWALProcessKilledAfterWrite(t *testing.T) {
	isolateAgentTest(t)
	if os.Getenv("LYON_BUSINESS_TEST_WAL_CHILD") == "1" {
		dir := t.TempDir()
		st, err := store.OpenDir(filepath.Join(os.TempDir(), "sessions"))
		if err != nil {
			t.Fatal(err)
		}
		meta, err := st.Create(dir, "test", "killed")
		if err != nil {
			t.Fatal(err)
		}
		call := makeToolCall("write", "write_file", `{"path":"result.txt","content":"written"}`)
		fs := newFakeServer(t, respondChat("", "", []model.ToolCall{call}, model.Usage{}))
		e := Engine{Store: st, SessionID: meta.ID, Workspace: dir, Registry: tools.NewDefaultRegistry(), Model: meta.Model, Client: fs.client()}
		_, err = e.RunTurn(t.Context(), "write", Hooks{OnToolEnd: func(_ string, _ string, err error) {
			if err != nil {
				t.Fatal(err)
			}
			self, err := os.FindProcess(os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			_ = self.Kill()
		}})
		t.Fatalf("child survived write: %v", err)
	}
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWALProcessKilledAfterWrite$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LYON_BUSINESS_TEST_WAL_CHILD=1", "TMPDIR="+dir, "TMP="+dir, "TEMP="+dir)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || (runtime.GOOS != "windows" && exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL) {
		t.Fatalf("expected killed child, got %v: %s", err, out)
	}
	st, err := store.OpenDir(filepath.Join(dir, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	list, err := st.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("session index: %+v, %v", list, err)
	}
	if data, err := os.ReadFile(filepath.Join(list[0].WorkDir, "result.txt")); err != nil || string(data) != "written" {
		t.Fatalf("missing write: %q, %v", data, err)
	}
	msgs, entries, err := st.RecoverWAL(list[0].ID)
	if err != nil || len(entries) != 1 || entries[0].Status != store.WALStatusOK || len(msgs) != 4 || msgs[2].ToolCallID != "write" || !strings.Contains(msgs[2].Content, "wrote") {
		t.Fatalf("unexpected recovery: %+v, %+v, %v", msgs, entries, err)
	}
}

func TestWALParallelCrashBeforePublishing(t *testing.T) {
	text := strings.Repeat("界", 4000)
	e := walEngine(t, makeToolCall("a", "echo", `{"text":"`+text+`"}`), makeToolCall("b", "echo", `{"text":42}`))
	starts := 0
	crashTurn(t, e, Hooks{
		OnToolStart: func(string, json.RawMessage) {
			starts++
			if starts == 2 {
				for _, x := range walEntries(t, e, 2) {
					if x.Status != store.WALStatusRunning {
						t.Errorf("batch started too early: %s", x.Status)
					}
				}
			}
		},
		OnToolEnd: func(string, string, error) { panic("interrupt") },
	})
	x := walEntries(t, e, 2)
	if x[0].ToolCallID != "a" || x[0].Status != store.WALStatusOK || len(x[0].Output) < 8190 || len(x[0].Output) > 8192 || !strings.HasPrefix("echo:"+text, x[0].Output) {
		t.Fatalf("unexpected first result: %s %s (%d bytes)", x[0].ToolCallID, x[0].Status, len(x[0].Output))
	}
	if x[1].ToolCallID != "b" || x[1].Status != store.WALStatusError || x[1].Error == "" {
		t.Fatalf("unexpected second result: %+v", x[1])
	}
	msgs, _, err := e.Store.RecoverWAL(e.SessionID)
	if err != nil || len(msgs) != 5 || !strings.Contains(msgs[2].Content, x[0].Output) || !strings.Contains(msgs[3].Content, x[1].Error) {
		t.Fatalf("missing recovered results: %d messages, %v", len(msgs), err)
	}
}

func setWALHooks(t *testing.T, e *Engine, data string) {
	t.Helper()
	path := filepath.Join(e.Workspace, ".lyon-business", "hooks.json")
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := hooks.Load(e.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	e.HooksManager = m
}

func TestWALHookResults(t *testing.T) {
	e := walEngine(t, makeToolCall("one", "echo", `{}`))
	setWALHooks(t, e, `{"pre_tool":[{"command":"printf '%010000d' 1; exit 1"}]}`)
	crashTurn(t, e, Hooks{OnToolEnd: func(string, string, error) { panic("interrupt") }})
	x := walEntries(t, e, 1)[0]
	if x.Status != store.WALStatusError || !strings.Contains(x.Error, "blocked by pre_tool") || len(x.Error) != 8192 || x.Output != "" {
		t.Fatalf("wrong hook failure: %s (%d bytes)", x.Status, len(x.Error))
	}
}

func TestPostHookOutputBudget(t *testing.T) {
	e := walEngine(t, makeToolCall("two", "echo", `{}`))
	setWALHooks(t, e, `{"post_tool":[{"command":"printf '%030000d' 1; echo end"}]}`)
	if _, err := e.RunTurn(t.Context(), "run", Hooks{}); err != nil {
		t.Fatal(err)
	}
	got := e.Messages[2].Content
	if utf8.RuneCountInString(got) > DefaultMaxToolOutputChars || !strings.HasPrefix(got, "echo:") || !strings.HasSuffix(got, "end") || !strings.Contains(got, "[trimmed ") {
		t.Fatalf("incorrect post-hook trimming (%d bytes)", len(got))
	}
}

func TestWALHandledExits(t *testing.T) {
	for _, exit := range []string{"success", "max steps", "stream error", "cancel"} {
		t.Run(exit, func(t *testing.T) {
			call := makeToolCall("a", "echo", `{}`)
			e := walEngine(t, call)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch exit {
			case "max steps":
				e.MaxStepOverride = 1
			case "stream error":
				e.Client = newFakeServer(t, respondChat("", "", []model.ToolCall{call}, model.Usage{})).client()
			}
			ended := false
			_, err := e.RunTurn(ctx, "run", Hooks{OnToolEnd: func(string, string, error) {
				ended = true
				if walEntries(t, e, 1)[0].Status != store.WALStatusOK {
					t.Error("completion not durable at callback")
				}
				if exit == "cancel" {
					cancel()
				}
			}})
			if !ended || (err != nil) != (exit == "cancel" || exit == "stream error") || (exit == "cancel" && !errors.Is(err, context.Canceled)) {
				t.Fatalf("tool ended = %v, turn error = %v", ended, err)
			}
			walEntries(t, e, 0)
		})
	}
}

func TestWALCancelDuringRepair(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "persisted"
		if fail {
			name = "write failed"
		}
		t.Run(name, func(t *testing.T) {
			e := walEngine(t, makeToolCall("a", "echo", `{}`), makeToolCall("b", "write_file", `{}`))
			e.Registry = tools.NewDefaultRegistry()
			e.Registry.Register(echoTool{})
			perms, err := permissions.NewManager(e.Workspace, permissions.CLIOverrides{})
			if err != nil {
				t.Fatal(err)
			}
			e.Perms = perms
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
				walEntries(t, e, 1)
				cancel()
				if fail {
					if err := os.WriteFile(filepath.Join(e.Workspace, "index.json"), []byte("{"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				return ApproveDeny, ctx.Err()
			}
			_, err = e.RunTurn(ctx, "run", Hooks{})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected cancellation, got %v", err)
			}
			if fail {
				walEntries(t, e, 1)
				return
			}
			walEntries(t, e, 0)
			msgs, err := e.Store.LoadMessages(e.SessionID)
			if err != nil || len(msgs) != 4 || msgs[2].ToolCallID != "a" || msgs[3].ToolCallID != "b" || !strings.Contains(msgs[3].Content, "interrupted") {
				t.Fatalf("incomplete cancellation repair: %+v (%v)", msgs, err)
			}
		})
	}
}

func TestWALCrashDuringApprovalWithoutWAL(t *testing.T) {
	calls := []model.ToolCall{
		makeToolCall("w1", "write_file", `{"path":"a.txt","content":"one"}`),
		makeToolCall("w2", "write_file", `{"path":"b.txt","content":"two"}`),
	}
	e := walEngine(t, calls...)
	e.Registry = tools.NewDefaultRegistry()
	e.Registry.Register(echoTool{})
	perms, err := permissions.NewManager(e.Workspace, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	e.Perms = perms
	// A crash inside the approval prompt ends the turn before any WAL entry exists.
	e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
		panic("interrupt")
	}
	crashTurn(t, e, Hooks{})

	walEntries(t, e, 0)
	if _, err := os.Stat(filepath.Join(e.Workspace, e.SessionID+".wal.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("crash during approval left a WAL: %v", err)
	}
	msgs, err := e.Store.LoadMessages(e.SessionID)
	if err != nil || len(msgs) != 2 || msgs[1].Role != "assistant" || len(msgs[1].ToolCalls) != 2 {
		t.Fatalf("expected a dangling assistant reply: %+v (%v)", msgs, err)
	}

	s, err := store.OpenDir(e.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	msgs, entries, err := s.RecoverWAL(e.SessionID)
	if err != nil || len(entries) != 2 || len(msgs) != 5 {
		t.Fatalf("recovered %d entries and %d messages: %v", len(entries), len(msgs), err)
	}
	for i, want := range []string{"w1", "w2"} {
		if x := entries[i]; x.ToolCallID != want || x.ToolName != "write_file" || x.Status != store.WALStatusInterrupted {
			t.Errorf("entry %d = %+v, want %s interrupted", i, x, want)
		}
	}

	resumed := newFakeServer(t, respondChat("done", "", nil, model.Usage{}))
	e2 := &Engine{
		Client:    resumed.client(),
		Registry:  tools.NewDefaultRegistry(),
		Store:     s,
		SessionID: e.SessionID,
		Model:     e.Model,
		Workspace: e.Workspace,
		Messages:  msgs,
	}
	res, err := e2.RunTurn(t.Context(), "continue", Hooks{})
	if err != nil || res == nil || res.Response != "done" {
		t.Fatalf("RunTurn after recovery: res=%+v err=%v", res, err)
	}
	body := resumed.requestBody(0)
	if !strings.Contains(string(body), "Recovered from an interrupted session. 2 unpaired tool call(s)") {
		t.Fatalf("recovered request body lacks the unpaired summary:\n%s", body)
	}
	var req struct {
		Messages []model.Message `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	answered := make(map[string]bool)
	for _, m := range req.Messages {
		if m.Role == "tool" {
			answered[m.ToolCallID] = true
		}
	}
	for _, m := range req.Messages {
		if m.Role != "assistant" {
			continue
		}
		for _, tc := range m.ToolCalls {
			if !answered[tc.ID] {
				t.Errorf("tool call %s has no tool message in the request", tc.ID)
			}
		}
	}
	if !answered["w1"] || !answered["w2"] || len(answered) != 2 {
		t.Errorf("tool messages in request = %v, want exactly w1 and w2", answered)
	}
}

type blockingTool struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingTool) Name() string                       { return "blocking_tool" }
func (b *blockingTool) Description() string                { return "Blocks until released" }
func (b *blockingTool) Capability() permissions.Capability { return permissions.CapRead }
func (b *blockingTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (b *blockingTool) Execute(ctx context.Context, _ json.RawMessage, _ *tools.Env) (string, error) {
	close(b.started)
	select {
	case <-b.release:
		return "unblocked-ok", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestWALLiveDiskTransitionAndCleanup(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	st, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "live-wal")
	if err != nil {
		t.Fatal(err)
	}

	bt := &blockingTool{started: make(chan struct{}), release: make(chan struct{})}
	reg := tools.NewRegistry()
	reg.Register(bt)

	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{makeToolCall("live_1", "blocking_tool", `{"k":"v"}`)}, model.Usage{}),
		respondChat("all done", "", nil, model.Usage{}),
	)
	e := &Engine{
		Client:    fs.client(),
		Registry:  reg,
		Store:     st,
		SessionID: meta.ID,
		Model:     "mock-model",
		Workspace: ws,
	}

	type turnRes struct {
		res *TurnResult
		err error
	}
	doneCh := make(chan turnRes, 1)
	var statusAtToolEnd string
	go func() {
		res, err := e.RunTurn(context.Background(), "run blocking tool", Hooks{
			OnToolEnd: func(_ string, _ string, _ error) {
				entries, rerr := st.ReadWAL(meta.ID)
				if rerr == nil && len(entries) == 1 {
					statusAtToolEnd = entries[0].Status
				}
			},
		})
		doneCh <- turnRes{res: res, err: err}
	}()

	<-bt.started
	entries, err := st.ReadWAL(meta.ID)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 running WAL entry while blocked, got %+v, err=%v", entries, err)
	}
	if entries[0].ToolCallID != "live_1" || entries[0].ToolName != "blocking_tool" || entries[0].Status != store.WALStatusRunning {
		t.Fatalf("unexpected running WAL entry: %+v", entries[0])
	}
	close(bt.release)

	got := <-doneCh
	if got.err != nil || got.res == nil || got.res.Response != "all done" {
		t.Fatalf("RunTurn failed: res=%+v err=%v", got.res, got.err)
	}
	if statusAtToolEnd != store.WALStatusOK {
		t.Fatalf("WAL status at OnToolEnd = %q, want %q", statusAtToolEnd, store.WALStatusOK)
	}
	walEntries(t, e, 0)
}

func TestWALCrashRecoveryFollowedByRunTurn(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	stDir := t.TempDir()
	st, err := store.OpenDir(stDir)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "crash-resume")
	if err != nil {
		t.Fatal(err)
	}

	if err := st.AppendMessage(meta.ID, model.Message{Role: "user", Content: "create file and run shell"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendMessage(meta.ID, model.Message{
		Role: "assistant",
		ToolCalls: []model.ToolCall{
			makeToolCall("c_write", "write_file", `{"path":"a.txt","content":"hi"}`),
			makeToolCall("c_shell", "shell", `{"command":"sleep 10"}`),
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordWAL(meta.ID, store.WALEntry{
		ToolCallID: "c_write",
		ToolName:   "write_file",
		Args:       `{"path":"a.txt","content":"hi"}`,
		Status:     store.WALStatusOK,
		Output:     "wrote 2 bytes to a.txt",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordWAL(meta.ID, store.WALEntry{
		ToolCallID: "c_shell",
		ToolName:   "shell",
		Args:       `{"command":"sleep 10"}`,
		Status:     store.WALStatusRunning,
	}); err != nil {
		t.Fatal(err)
	}

	msgs, recovered, err := st.RecoverWAL(meta.ID)
	if err != nil || len(recovered) != 2 {
		t.Fatalf("RecoverWAL: recovered=%+v err=%v", recovered, err)
	}
	if entries, err := st.ReadWAL(meta.ID); err != nil || entries != nil {
		t.Fatalf("WAL not deleted after RecoverWAL: %+v, %v", entries, err)
	}

	fs := newFakeServer(t, respondChat("continued cleanly", "", nil, model.Usage{}))
	e := &Engine{
		Client:    fs.client(),
		Registry:  tools.NewDefaultRegistry(),
		Store:     st,
		SessionID: meta.ID,
		Model:     "mock-model",
		Workspace: ws,
		Messages:  msgs,
	}
	res, err := e.RunTurn(context.Background(), "what happened before the crash?", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn after recovery: %v", err)
	}
	if res.Response != "continued cleanly" {
		t.Fatalf("Response = %q, want %q", res.Response, "continued cleanly")
	}
	body := string(fs.requestBody(0))
	for _, want := range []string{"wrote 2 bytes to a.txt", "possible partial side effects", "write_file (c_write) ok", "shell (c_shell) running"} {
		if !strings.Contains(body, want) {
			t.Errorf("recovered request body missing %q:\n%s", want, body)
		}
	}
}
