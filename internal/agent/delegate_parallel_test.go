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
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/agents"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/skills"
	"github.com/king-ly01/lyon-business/internal/tools"
)

type slowReadTestTool struct {
	delay time.Duration
}

func (*slowReadTestTool) Name() string                       { return "slow_read" }
func (*slowReadTestTool) Description() string                { return "Sleep then return text." }
func (*slowReadTestTool) Capability() permissions.Capability { return permissions.CapRead }
func (*slowReadTestTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}}}`)
}
func (t *slowReadTestTool) Execute(_ context.Context, raw json.RawMessage, _ *tools.Env) (string, error) {
	var args struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	time.Sleep(t.delay)
	return "slow:" + args.Text, nil
}

func findToolMessage(t *testing.T, e *Engine, id string) model.Message {
	t.Helper()
	for _, msg := range e.Messages {
		if msg.Role == "tool" && msg.ToolCallID == id {
			return msg
		}
	}
	t.Fatalf("tool message %q not found in %+v", id, e.Messages)
	return model.Message{}
}

func toolMessages(e *Engine) []model.Message {
	out := make([]model.Message, 0, len(e.Messages))
	for _, msg := range e.Messages {
		if msg.Role == "tool" {
			out = append(out, msg)
		}
	}
	return out
}

func runGitTest(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initGitTestRepo(t *testing.T, ws string) {
	t.Helper()
	runGitTest(t, "init", ws)
	runGitTest(t, "-C", ws, "config", "user.email", "test@example.com")
	runGitTest(t, "-C", ws, "config", "user.name", "Test User")
	runGitTest(t, "-C", ws, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGitTest(t, "-C", ws, "add", "README.md")
	runGitTest(t, "-C", ws, "commit", "-m", "initial commit")
}

func worktreeTempEntries(t *testing.T) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatalf("read temp dir: %v", err)
	}
	out := make(map[string]bool)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "lyon-business-wt-") {
			out[entry.Name()] = true
		}
	}
	return out
}

type waveProbe struct {
	echoTool
	name       string
	capability permissions.Capability
	run        func(json.RawMessage) tools.RichOutput
}

func (p waveProbe) Name() string                       { return p.name }
func (p waveProbe) Capability() permissions.Capability { return p.capability }
func (p waveProbe) ExecuteRich(_ context.Context, args json.RawMessage, _ *tools.Env) (tools.RichOutput, error) {
	return p.run(args), nil
}

func TestToolWaves(t *testing.T) {
	write := makeToolCall("a", "write_file", `{"path":"a"}`)
	edit := makeToolCall("b", "edit_file", `{"path":"b"}`)
	for _, test := range []struct {
		name   string
		calls  []model.ToolCall
		askCap permissions.Capability
		serial bool
	}{
		{"read and web", []model.ToolCall{makeToolCall("r", "read_file", `{}`), makeToolCall("w", "web_fetch", `{}`)}, "", false},
		{"read and web_search", []model.ToolCall{makeToolCall("r", "read_file", `{}`), makeToolCall("s", "web_search", `{}`)}, "", false},
		{"disjoint writes", []model.ToolCall{write, edit}, "", false},
		{"same target", []model.ToolCall{write, makeToolCall("b", "edit_file", `{"path":"./a"}`)}, "", true},
		{"outside workspace", []model.ToolCall{write, makeToolCall("b", "edit_file", `{"path":"../b"}`)}, "", true},
		{"missing target", []model.ToolCall{write, makeToolCall("b", "edit_file", `{}`)}, "", true},
		{"write session approval", []model.ToolCall{makeToolCall("first", "write_file", `{"path":"first"}`), write, edit}, permissions.CapWrite, false},
		{"web session approval", []model.ToolCall{makeToolCall("first", "web_fetch", `{"path":"first"}`), makeToolCall("r", "read_file", `{}`), makeToolCall("w", "web_fetch", `{}`)}, permissions.CapWeb, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			isolateAgentTest(t)
			ws := t.TempDir()
			perms, err := permissions.NewManager(ws, permissions.CLIOverrides{
				AllowWrite: test.askCap != permissions.CapWrite,
				AllowWeb:   test.askCap != permissions.CapWeb,
			})
			if err != nil {
				t.Fatal(err)
			}
			fs := newFakeServer(t, respondChat("", "", test.calls, model.Usage{}), respondChat("done", "", nil, model.Usage{}))
			e := &Engine{Client: fs.client(), Model: "mock-model", Workspace: ws, Perms: perms, Registry: tools.NewRegistry()}
			prompts := 0
			e.Approve = func(_ context.Context, _ string, cap permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
				prompts++
				if test.askCap == "" || cap != test.askCap || prompts != 1 {
					t.Error("unexpected permission prompt")
				}
				return ApproveSession, nil
			}
			// Neither member of a parallel pair can finish until both have entered ExecuteRich.
			var ready atomic.Int32
			var wroteA atomic.Bool
			both := make(chan struct{})
			run := func(args json.RawMessage) tools.RichOutput {
				if test.serial {
					if string(args) == write.Function.Arguments {
						defer wroteA.Store(true)
					} else if !wroteA.Load() {
						t.Error("edit started before write finished")
					}
				} else if string(args) != `{"path":"first"}` {
					if ready.Add(1) == 2 {
						close(both)
					}
					select {
					case <-both:
					case <-time.After(2 * time.Second):
						t.Error("tools did not overlap")
					}
				}
				return tools.RichOutput{Text: string(args)}
			}
			for name, cap := range map[string]permissions.Capability{"read_file": permissions.CapRead, "web_fetch": permissions.CapWeb, "web_search": permissions.CapWeb, "write_file": permissions.CapWrite, "edit_file": permissions.CapWrite} {
				e.Registry.Register(waveProbe{name: name, capability: cap, run: run})
			}
			var events []string
			_, err = e.RunTurn(context.Background(), "run tools", Hooks{
				OnToolStart: func(name string, _ json.RawMessage) { events = append(events, "+"+name) },
				OnToolEnd:   func(name, _ string, _ error) { events = append(events, "-"+name) },
			})
			if err != nil {
				t.Fatal(err)
			}
			pair := test.calls[len(test.calls)-2:]
			a, b := pair[0].Function.Name, pair[1].Function.Name
			want := []string{"+" + a, "+" + b, "-" + a, "-" + b}
			if test.serial {
				want = []string{"+" + a, "-" + a, "+" + b, "-" + b}
			}
			if test.askCap != "" {
				first := test.calls[0].Function.Name
				want = append([]string{"+" + first, "-" + first}, want...)
			}
			if !reflect.DeepEqual(events, want) || (prompts == 1) != (test.askCap != "") {
				t.Fatalf("events %v, prompts %d; want %v, ask=%v", events, prompts, want, test.askCap)
			}
			msgs := toolMessages(e)
			if len(msgs) != len(test.calls) {
				t.Fatalf("got %d tool messages", len(msgs))
			}
			for i, call := range test.calls {
				if msgs[i].ToolCallID != call.ID || msgs[i].Content != call.Function.Arguments {
					t.Fatalf("unexpected result %d: %+v", i, msgs[i])
				}
			}
		})
	}

	t.Run("real fs tools serialize same path and parallelize disjoint paths", func(t *testing.T) {
		isolateAgentTest(t)
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
		if err != nil {
			t.Fatal(err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("w1", "write_file", `{"path":"sub/one.txt","content":"alpha"}`),
				makeToolCall("w2", "write_file", `{"path":"sub/two.txt","content":"beta"}`),
				makeToolCall("e1", "edit_file", `{"path":"./sub/one.txt","target":"alpha","replacement":"omega"}`),
			}, model.Usage{}),
			respondChat("done", "", nil, model.Usage{}),
		)
		var events []string
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		if _, err := e.RunTurn(context.Background(), "write and edit", Hooks{
			OnToolStart: func(name string, _ json.RawMessage) { events = append(events, "+"+name) },
			OnToolEnd:   func(name, _ string, _ error) { events = append(events, "-"+name) },
		}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		wantEvents := []string{"+write_file", "+write_file", "-write_file", "-write_file", "+edit_file", "-edit_file"}
		if !reflect.DeepEqual(events, wantEvents) {
			t.Fatalf("events = %v, want %v", events, wantEvents)
		}
		oneData, err := os.ReadFile(filepath.Join(ws, "sub", "one.txt"))
		if err != nil || string(oneData) != "omega" {
			t.Fatalf("sub/one.txt = %q, err=%v; want omega", string(oneData), err)
		}
		twoData, err := os.ReadFile(filepath.Join(ws, "sub", "two.txt"))
		if err != nil || string(twoData) != "beta" {
			t.Fatalf("sub/two.txt = %q, err=%v; want beta", string(twoData), err)
		}
	})
}

func TestLiveReasoningEffortAndElapsed(t *testing.T) {
	isolateAgentTest(t)
	fs := newFakeServer(t, respondChat("", "", []model.ToolCall{makeToolCall("one", "echo", `{}`)}, model.Usage{}), respondChat("done", "thinking", nil, model.Usage{}))
	e := &Engine{Client: fs.client(), Workspace: t.TempDir(), Model: "mock-model", Registry: tools.NewRegistry()}
	e.Registry.Register(echoTool{})
	var elapsed time.Duration
	_, err := e.RunTurn(context.Background(), "think", Hooks{
		OnToolEnd:       func(string, string, error) { e.SetReasoningEffort("high") },
		OnThinkingDelta: func(string) { time.Sleep(3 * time.Millisecond) },
		OnThinkingDone:  func(_ int, d time.Duration) { elapsed = d },
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"", "high"} {
		var body map[string]any
		if err := json.Unmarshal(fs.requestBody(i), &body); err != nil {
			t.Fatal(err)
		}
		if got, ok := body["reasoning_effort"]; ok != (want != "") || ok && got != want {
			t.Fatalf("request %d effort = %v, want %q", i, got, want)
		}
	}
	last := e.Messages[len(e.Messages)-1]
	if last.Role != "assistant" || elapsed.Milliseconds() <= 0 || last.LyonElapsedMS != elapsed.Milliseconds() {
		t.Fatalf("assistant elapsed = %d ms, hook reported %v", last.LyonElapsedMS, elapsed)
	}
}

func TestTurnSessionCacheKey(t *testing.T) {
	isolateAgentTest(t)
	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeSSE(w, map[string]any{"type": "response.output_text.delta", "delta": "done"}, map[string]any{"type": "response.completed"})
	})
	client := fs.client()
	client.API = "responses"
	e := &Engine{Client: client, Workspace: t.TempDir(), Model: "mock-model", SessionID: "turn-session"}
	if _, err := e.RunTurn(context.Background(), "hello", Hooks{}); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(fs.requestBody(0), &body); err != nil {
		t.Fatal(err)
	}
	if got := body["prompt_cache_key"]; got != "lyon-business:"+e.cacheScope() || !strings.HasPrefix(e.cacheScope(), "ws:") {
		t.Fatalf("prompt_cache_key = %v", got)
	}
}

func TestStructuredToolFailure(t *testing.T) {
	isolateAgentTest(t)
	e := &Engine{Workspace: t.TempDir()}
	for _, out := range []tools.RichOutput{{Text: "exit code 2"}, {IsError: true}} {
		tool := waveProbe{name: "shell", capability: permissions.CapShell, run: func(json.RawMessage) tools.RichOutput { return out }}
		result := e.runApprovedTool(context.Background(), makeToolCall("one", "shell", `{}`), tool, json.RawMessage(`{}`))
		if isToolFailure(result, false) != out.IsError || !isToolFailure(result, true) {
			t.Fatalf("incorrect failure classification for %+v", out)
		}
	}
}

func TestEngineConcurrentReadOnlyTools(t *testing.T) {
	t.Run("three reads execute concurrently", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		reg := tools.NewRegistry()
		reg.Register(&slowReadTestTool{delay: 80 * time.Millisecond})
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("r1", "slow_read", `{"text":"one"}`),
				makeToolCall("r2", "slow_read", `{"text":"two"}`),
				makeToolCall("r3", "slow_read", `{"text":"three"}`),
			}, model.Usage{}),
			respondChat("all done", "", nil, model.Usage{}),
		)
		e := &Engine{
			Client:    fs.client(),
			Registry:  reg,
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}

		started := time.Now()
		res, err := e.RunTurn(context.Background(), "read three things", Hooks{})
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "all done" {
			t.Fatalf("Response = %q, want all done", res.Response)
		}
		if elapsed >= 200*time.Millisecond {
			t.Fatalf("elapsed = %v, want < 200ms for concurrent reads", elapsed)
		}

		msgs := toolMessages(e)
		if len(msgs) != 3 {
			t.Fatalf("tool messages = %d, want 3", len(msgs))
		}
		wantIDs := []string{"r1", "r2", "r3"}
		wantContents := []string{"slow:one", "slow:two", "slow:three"}
		for i := range msgs {
			if msgs[i].ToolCallID != wantIDs[i] || msgs[i].Content != wantContents[i] {
				t.Errorf("tool message %d = id %q content %q, want id %q content %q",
					i, msgs[i].ToolCallID, msgs[i].Content, wantIDs[i], wantContents[i])
			}
		}
	})

	t.Run("mixed batch ordering", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		reg := tools.NewDefaultRegistry()
		reg.Register(&slowReadTestTool{delay: 80 * time.Millisecond})
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("a1", "slow_read", `{"text":"a1"}`),
				makeToolCall("a2", "slow_read", `{"text":"a2"}`),
				makeToolCall("w1", "write_file", `{"path":"mixed.txt","content":"written"}`),
				makeToolCall("b1", "slow_read", `{"text":"b1"}`),
				makeToolCall("b2", "slow_read", `{"text":"b2"}`),
			}, model.Usage{}),
			respondChat("mixed done", "", nil, model.Usage{}),
		)
		var endOrder []string
		e := &Engine{
			Client:    fs.client(),
			Registry:  reg,
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}

		res, err := e.RunTurn(context.Background(), "mixed batch", Hooks{
			OnToolEnd: func(name string, _ string, _ error) {
				endOrder = append(endOrder, name)
			},
		})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "mixed done" {
			t.Fatalf("Response = %q, want mixed done", res.Response)
		}

		msgs := toolMessages(e)
		wantIDs := []string{"a1", "a2", "w1", "b1", "b2"}
		if len(msgs) != len(wantIDs) {
			t.Fatalf("tool messages = %d, want %d", len(msgs), len(wantIDs))
		}
		for i, id := range wantIDs {
			if msgs[i].ToolCallID != id {
				t.Errorf("tool message %d id = %q, want %q", i, msgs[i].ToolCallID, id)
			}
		}
		for id, want := range map[string]string{"a1": "slow:a1", "a2": "slow:a2", "b1": "slow:b1", "b2": "slow:b2"} {
			if got := findToolMessage(t, e, id).Content; got != want {
				t.Errorf("tool %s content = %q, want %q", id, got, want)
			}
		}
		wantEndOrder := []string{"slow_read", "slow_read", "write_file", "slow_read", "slow_read"}
		if !reflect.DeepEqual(endOrder, wantEndOrder) {
			t.Errorf("OnToolEnd order = %v, want %v", endOrder, wantEndOrder)
		}
		data, err := os.ReadFile(filepath.Join(ws, "mixed.txt"))
		if err != nil {
			t.Fatalf("read mixed.txt: %v", err)
		}
		if string(data) != "written" {
			t.Errorf("mixed.txt = %q, want written", string(data))
		}
	})
}

func TestEngineDelegateReadonlyModes(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	t.Run("delegate readonly blocks writes and accumulates usage", func(t *testing.T) {
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"explore workspace"}`),
			}, model.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("cw1", "write_file", `{"path":"child-blocked.txt","content":"no"}`),
			}, model.Usage{PromptTokens: 2, CompletionTokens: 2, TotalTokens: 4}),
			respondChat("child exploration complete", "", nil, model.Usage{PromptTokens: 3, CompletionTokens: 3, TotalTokens: 6}),
			respondChat("parent done", "", nil, model.Usage{PromptTokens: 4, CompletionTokens: 4, TotalTokens: 8}),
		)
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}

		res, err := e.RunTurn(context.Background(), "delegate exploration", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "parent done" {
			t.Fatalf("Response = %q, want parent done", res.Response)
		}
		if _, err := os.Stat(filepath.Join(ws, "child-blocked.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("child wrote file in readonly mode (stat err = %v)", err)
		}
		toolMsg := findToolMessage(t, e, "d1")
		if toolMsg.Content != "child exploration complete" {
			t.Errorf("delegate tool result = %q, want child exploration complete", toolMsg.Content)
		}
		wantPlanBlock := i18n.T("en", "plan_mode_blocked", "write_file")
		if !strings.Contains(string(fs.requestBody(2)), wantPlanBlock) {
			t.Errorf("child model request missing plan mode block message %q", wantPlanBlock)
		}
		wantUsage := model.Usage{PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20}
		if res.Usage != wantUsage {
			t.Errorf("result usage = %+v, want %+v", res.Usage, wantUsage)
		}
		if got := e.SnapshotUsage(); got != wantUsage {
			t.Errorf("SnapshotUsage = %+v, want %+v", got, wantUsage)
		}
		if fs.callCount() != 4 {
			t.Errorf("model calls = %d, want 4", fs.callCount())
		}
	})

	t.Run("task alias delegates in readonly mode", func(t *testing.T) {
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("t1", "task", `{"prompt":"inspect files"}`),
			}, model.Usage{}),
			respondChat("task alias result", "", nil, model.Usage{}),
			respondChat("alias done", "", nil, model.Usage{}),
		)
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}

		res, err := e.RunTurn(context.Background(), "use task alias", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "alias done" {
			t.Fatalf("Response = %q, want alias done", res.Response)
		}
		toolMsg := findToolMessage(t, e, "t1")
		if toolMsg.Name != "task" || toolMsg.Content != "task alias result" {
			t.Errorf("task tool message = %+v", toolMsg)
		}
		if !strings.Contains(string(fs.requestBody(1)), "inspect files") {
			t.Errorf("child request did not include task prompt")
		}
	})

	t.Run("delegate depth limit", func(t *testing.T) {
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"too deep"}`),
			}, model.Usage{}),
			respondChat("depth handled", "", nil, model.Usage{}),
		)
		e := &Engine{
			Client:        fs.client(),
			Registry:      tools.NewDefaultRegistry(),
			Perms:         perms,
			Model:         "mock-model",
			Workspace:     ws,
			Lang:          "en",
			DelegateDepth: 2,
		}

		res, err := e.RunTurn(context.Background(), "try deep delegate", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "depth handled" {
			t.Fatalf("Response = %q, want depth handled", res.Response)
		}
		toolMsg := findToolMessage(t, e, "d1")
		if !strings.Contains(toolMsg.Content, "delegate depth limit reached (max depth 2)") {
			t.Errorf("depth tool result = %q", toolMsg.Content)
		}

		direct := &Engine{DelegateDepth: 2, Workspace: ws, Lang: "en"}
		_, err = direct.delegate(context.Background(), tools.DelegateRequest{Prompt: "x"})
		if err == nil || !strings.Contains(err.Error(), "delegate depth limit reached (max depth 2)") {
			t.Errorf("direct delegate err = %v", err)
		}
	})
}

func worktreeFieldValue(content, prefix string) string {
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix))
		}
	}
	return ""
}

func TestEngineDelegateWorktreeMode(t *testing.T) {
	isolateAgentTest(t)

	t.Run("writes in isolated worktree and returns diff", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)

		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"create feature","mode":"worktree","max_steps":5}`),
			}, model.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("w1", "write_file", `{"path":"feature.txt","content":"feature-body-marker"}`),
			}, model.Usage{PromptTokens: 2, CompletionTokens: 2, TotalTokens: 4}),
			respondChat("child created feature", "", nil, model.Usage{PromptTokens: 3, CompletionTokens: 3, TotalTokens: 6}),
			respondChat("parent done", "", nil, model.Usage{PromptTokens: 4, CompletionTokens: 4, TotalTokens: 8}),
		)

		const approveWait = 1500 * time.Millisecond
		approveCalls := 0
		var approvedAt, startedAt, endedAt time.Time
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
			Approve: func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
				approveCalls++
				time.Sleep(approveWait)
				approvedAt = time.Now()
				return ApproveOnce, nil
			},
		}

		res, err := e.RunTurn(context.Background(), "delegate worktree task", Hooks{
			OnToolStart: func(name string, _ json.RawMessage) {
				if name == "delegate" {
					startedAt = time.Now()
				}
			},
			OnToolEnd: func(name string, _ string, _ error) {
				if name == "delegate" {
					endedAt = time.Now()
				}
			},
		})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "parent done" {
			t.Fatalf("Response = %q, want parent done", res.Response)
		}
		if _, err := os.Stat(filepath.Join(ws, "feature.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("main workspace contains feature.txt (stat err = %v)", err)
		}
		if approveCalls != 1 {
			t.Errorf("approveCalls = %d, want 1", approveCalls)
		}
		if startedAt.Before(approvedAt) {
			t.Errorf("OnToolStart (%v) fired before approval completed (%v)", startedAt, approvedAt)
		}
		if elapsed := endedAt.Sub(startedAt); elapsed >= approveWait {
			t.Errorf("delegate elapsed = %v, approval wait (%v) should be excluded", elapsed, approveWait)
		}

		toolMsg := findToolMessage(t, e, "d1")
		for _, want := range []string{"child created feature", "Worktree preserved:", "Worktree:", "Branch:", "Worktree changes:", "Diffstat:", "feature.txt", "+feature-body-marker"} {
			if !strings.Contains(toolMsg.Content, want) {
				t.Errorf("worktree tool result missing %q:\n%s", want, toolMsg.Content)
			}
		}

		wtDir := worktreeFieldValue(toolMsg.Content, "Worktree:")
		branch := worktreeFieldValue(toolMsg.Content, "Branch:")
		if wtDir == "" || !strings.HasPrefix(branch, "lyon-business-wt-") {
			t.Fatalf("invalid preserved metadata: wtDir=%q branch=%q", wtDir, branch)
		}

		data, err := os.ReadFile(filepath.Join(wtDir, "feature.txt"))
		if err != nil || string(data) != "feature-body-marker" {
			t.Errorf("preserved worktree feature.txt = %q, err=%v; want feature-body-marker", string(data), err)
		}
		commitMsg := runGitTest(t, "-C", ws, "log", "-1", "--pretty=%s", branch)
		if commitMsg != "lyon-business worktree changes" {
			t.Errorf("branch %s top commit = %q, want %q", branch, commitMsg, "lyon-business worktree changes")
		}
		if committed, err := exec.Command("git", "-C", ws, "show", branch+":feature.txt").Output(); err != nil || string(committed) != "feature-body-marker" {
			t.Errorf("branch %s feature.txt = %q, err=%v", branch, string(committed), err)
		}

		worktreeList := runGitTest(t, "-C", ws, "worktree", "list", "--porcelain")
		count := 0
		for _, line := range strings.Split(worktreeList, "\n") {
			if strings.HasPrefix(line, "worktree ") {
				count++
			}
		}
		if count != 2 {
			t.Errorf("git worktree list has %d worktrees, want 2 (main + preserved):\n%s", count, worktreeList)
		}
	})

	t.Run("clean worktree is auto-cleaned", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)
		beforeTemp := worktreeTempEntries(t)

		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"inspect repo only","mode":"worktree"}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("r1", "read_file", `{"path":"README.md"}`),
			}, model.Usage{}),
			respondChat("read only finished", "", nil, model.Usage{}),
			respondChat("parent clean done", "", nil, model.Usage{}),
		)
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		res, err := e.RunTurn(context.Background(), "clean worktree", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "parent clean done" {
			t.Fatalf("Response = %q, want parent clean done", res.Response)
		}
		toolMsg := findToolMessage(t, e, "d1")
		if strings.Contains(toolMsg.Content, "Worktree preserved:") {
			t.Errorf("clean worktree should not claim Worktree preserved:\n%s", toolMsg.Content)
		}
		worktreeList := runGitTest(t, "-C", ws, "worktree", "list", "--porcelain")
		count := 0
		for _, line := range strings.Split(worktreeList, "\n") {
			if strings.HasPrefix(line, "worktree ") {
				count++
			}
		}
		if count != 1 {
			t.Errorf("git worktree list has %d worktrees, want 1:\n%s", count, worktreeList)
		}
		if branches := runGitTest(t, "-C", ws, "branch", "--list", "lyon-business-wt-*"); branches != "" {
			t.Errorf("temporary worktree branches not deleted: %q", branches)
		}
		for entry := range worktreeTempEntries(t) {
			if !beforeTemp[entry] {
				t.Errorf("clean worktree temp dir %q was not cleaned up", entry)
			}
		}
	})

	t.Run("canceled dirty worktree is preserved with recovery info", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)

		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"write then cancel","mode":"worktree"}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("w1", "write_file", `{"path":"partial.txt","content":"wip"}`),
			}, model.Usage{}),
			func(w http.ResponseWriter, r *http.Request, _ []byte) {
				cancel()
				<-r.Context().Done()
			},
		)
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		_, err = e.RunTurn(ctx, "cancel worktree", Hooks{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunTurn err = %v, want context.Canceled", err)
		}

		toolMsg := findToolMessage(t, e, "d1")
		for _, want := range []string{
			"Worktree preserved after cancellation:",
			"Worktree:",
			"Branch:",
			"Status:",
			"Diffstat:",
			"partial.txt",
			"auto-commit skipped after cancellation",
		} {
			if !strings.Contains(toolMsg.Content, want) {
				t.Errorf("canceled worktree tool result missing %q:\n%s", want, toolMsg.Content)
			}
		}

		wtDir := worktreeFieldValue(toolMsg.Content, "Worktree:")
		branch := worktreeFieldValue(toolMsg.Content, "Branch:")
		if wtDir == "" || !strings.HasPrefix(branch, "lyon-business-wt-") {
			t.Fatalf("invalid preserved metadata after cancel: wtDir=%q branch=%q\n%s", wtDir, branch, toolMsg.Content)
		}
		data, readErr := os.ReadFile(filepath.Join(wtDir, "partial.txt"))
		if readErr != nil || string(data) != "wip" {
			t.Errorf("preserved partial.txt = %q, err=%v; want wip", string(data), readErr)
		}

		worktreeList := runGitTest(t, "-C", ws, "worktree", "list", "--porcelain")
		count := 0
		for _, line := range strings.Split(worktreeList, "\n") {
			if strings.HasPrefix(line, "worktree ") {
				count++
			}
		}
		if count != 2 {
			t.Errorf("git worktree list has %d worktrees after dirty cancel, want 2:\n%s", count, worktreeList)
		}
		if branches := runGitTest(t, "-C", ws, "branch", "--list", branch); branches == "" {
			t.Errorf("canceled dirty worktree branch %q was deleted", branch)
		}
	})

	t.Run("clean canceled worktree is auto-cleaned", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)
		beforeTemp := worktreeTempEntries(t)

		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"read then cancel","mode":"worktree"}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("r1", "read_file", `{"path":"README.md"}`),
			}, model.Usage{}),
			func(w http.ResponseWriter, r *http.Request, _ []byte) {
				cancel()
				<-r.Context().Done()
			},
		)
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		_, err = e.RunTurn(ctx, "cancel clean worktree", Hooks{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunTurn err = %v, want context.Canceled", err)
		}

		worktreeList := runGitTest(t, "-C", ws, "worktree", "list", "--porcelain")
		count := 0
		for _, line := range strings.Split(worktreeList, "\n") {
			if strings.HasPrefix(line, "worktree ") {
				count++
			}
		}
		if count != 1 {
			t.Errorf("git worktree list has %d worktrees after clean cancel, want 1:\n%s", count, worktreeList)
		}
		if branches := runGitTest(t, "-C", ws, "branch", "--list", "lyon-business-wt-*"); branches != "" {
			t.Errorf("clean canceled worktree branches not deleted: %q", branches)
		}
		for entry := range worktreeTempEntries(t) {
			if !beforeTemp[entry] {
				t.Errorf("clean canceled worktree temp dir %q was not cleaned up", entry)
			}
		}
	})

	t.Run("git state check failure conservatively preserves worktree", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)

		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		reg := tools.NewDefaultRegistry()
		reg.Register(corruptWorktreeGitTool{})

		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"write and break git","mode":"worktree"}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("c1", "corrupt_git", `{}`),
			}, model.Usage{}),
			respondChat("child done with broken git", "", nil, model.Usage{}),
			respondChat("parent done", "", nil, model.Usage{}),
		)
		e := &Engine{
			Client:    fs.client(),
			Registry:  reg,
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		res, err := e.RunTurn(context.Background(), "broken git state check", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "parent done" {
			t.Fatalf("Response = %q, want parent done", res.Response)
		}

		toolMsg := findToolMessage(t, e, "d1")
		for _, want := range []string{
			"child done with broken git",
			"Worktree preserved:",
			"Worktree:",
			"Branch:",
			"Warning:",
			"worktree state check failed",
		} {
			if !strings.Contains(toolMsg.Content, want) {
				t.Errorf("state-check-failure result missing %q:\n%s", want, toolMsg.Content)
			}
		}

		wtDir := worktreeFieldValue(toolMsg.Content, "Worktree:")
		branch := worktreeFieldValue(toolMsg.Content, "Branch:")
		if wtDir == "" || !strings.HasPrefix(branch, "lyon-business-wt-") {
			t.Fatalf("invalid preserved metadata: wtDir=%q branch=%q", wtDir, branch)
		}
		data, readErr := os.ReadFile(filepath.Join(wtDir, "saved.txt"))
		if readErr != nil || string(data) != "wip-data" {
			t.Errorf("preserved saved.txt = %q, err=%v; want wip-data", string(data), readErr)
		}
		if branches := runGitTest(t, "-C", ws, "branch", "--list", branch); branches == "" {
			t.Errorf("branch %q was deleted despite git state check failure", branch)
		}
	})

	t.Run("unparseable rev-list count and bounded git contexts preserve worktree", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)

		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("child clean turn", "", nil, model.Usage{}),
		)

		realGit := &Engine{}
		var unboundedCalls []string
		var deletedWorktree bool
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
			gitRunner: func(ctx context.Context, dir string, args ...string) (string, error) {
				if _, hasDeadline := ctx.Deadline(); !hasDeadline {
					unboundedCalls = append(unboundedCalls, strings.Join(args, " "))
				}
				if len(args) > 0 && args[0] == "rev-list" {
					return "not-a-number", nil
				}
				if len(args) >= 2 && ((args[0] == "worktree" && args[1] == "remove") || (args[0] == "branch" && args[1] == "-D")) {
					deletedWorktree = true
				}
				return realGit.runGit(ctx, dir, args...)
			},
		}

		out, err := e.delegate(context.Background(), tools.DelegateRequest{Prompt: "inspect", Worktree: true})
		if err != nil {
			t.Fatalf("delegate err = %v", err)
		}
		if len(unboundedCalls) > 0 {
			t.Errorf("gitRunner received unbounded contexts for: %v", unboundedCalls)
		}
		if deletedWorktree {
			t.Errorf("cleanup attempted deletion despite unparseable rev-list count")
		}
		for _, want := range []string{"Worktree preserved:", "Worktree:", "Branch:", "Warning:", "parse git rev-list count"} {
			if !strings.Contains(out, want) {
				t.Errorf("delegate output missing %q:\n%s", want, out)
			}
		}
		wtDir := worktreeFieldValue(out, "Worktree:")
		branch := worktreeFieldValue(out, "Branch:")
		if _, statErr := os.Stat(wtDir); statErr != nil {
			t.Errorf("worktree dir %q missing after rev-list parse failure: %v", wtDir, statErr)
		}
		if branches := runGitTest(t, "-C", ws, "branch", "--list", branch); branches == "" {
			t.Errorf("branch %q was deleted despite rev-list parse failure", branch)
		}
	})

	t.Run("plan mode blocks worktree delegation", func(t *testing.T) {
		ws := t.TempDir()
		initGitTestRepo(t, ws)
		beforeTemp := worktreeTempEntries(t)

		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{Plan: true})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"write file","worktree":true}`),
			}, model.Usage{}),
			respondChat("blocked done", "", nil, model.Usage{}),
		)
		approveCalls := 0
		toolStarts := 0
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
			Approve: func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
				approveCalls++
				return ApproveOnce, nil
			},
		}

		res, err := e.RunTurn(context.Background(), "blocked worktree", Hooks{
			OnToolStart: func(string, json.RawMessage) { toolStarts++ },
		})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "blocked done" {
			t.Fatalf("Response = %q, want blocked done", res.Response)
		}
		if approveCalls != 0 {
			t.Errorf("approveCalls = %d, want 0", approveCalls)
		}
		if toolStarts != 0 {
			t.Errorf("toolStarts = %d, want 0", toolStarts)
		}
		want := i18n.T("en", "plan_mode_blocked", "delegate(worktree)")
		toolMsg := findToolMessage(t, e, "d1")
		if toolMsg.Content != want {
			t.Errorf("tool result = %q, want %q", toolMsg.Content, want)
		}
		for entry := range worktreeTempEntries(t) {
			if !beforeTemp[entry] {
				t.Errorf("worktree temp dir %q was created in plan mode", entry)
			}
		}
	})
}

func TestEngineNativeToolsWiring(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	skillPath := filepath.Join(ws, "skills", "PathSkill.md")
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
		t.Fatalf("mkdir skills: %v", err)
	}
	if err := os.WriteFile(skillPath, []byte("DISK-SKILL-BODY-987\nline2"), 0o644); err != nil {
		t.Fatalf("write skill file: %v", err)
	}
	loadedSkills := []skills.Skill{
		{
			Name:        "BodySkill",
			Description: "Body description",
			Scope:       "project",
			Body:        "BODY-SKILL-MARKER-123",
			Path:        filepath.Join(ws, "skills", "BodySkill.md"),
		},
		{
			Name:        "PathSkill",
			Description: "Path description",
			Scope:       "global",
			Path:        skillPath,
		},
		{
			Name: "NoScopeSkill",
			Body: "Noscope body marker",
		},
	}

	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
	if err != nil {
		t.Fatalf("permissions.NewManager: %v", err)
	}
	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{
			makeToolCall("l1", "load_skill", `{"name":"  bodyskill  "}`),
			makeToolCall("l2", "load_skill", `{"name":"PATHSKILL"}`),
			makeToolCall("l3", "load_skill", `{"name":"missing"}`),
			makeToolCall("l4", "load_skill", `{"name":"NoScopeSkill"}`),
		}, model.Usage{}),
		respondChat("", "", []model.ToolCall{
			makeToolCall("m1", "remember", `{"key":"preference","content":"Use tabs for Go","tags":["style"]}`),
			makeToolCall("r1", "recall_memory", `{"key":"preference"}`),
		}, model.Usage{}),
		respondChat("", "", []model.ToolCall{
			makeToolCall("t1", "update_tasks", `{"todos":[{"id":"task-1","content":"Write engine tests","status":"in_progress","priority":"high"},{"id":"task-2","content":"Run verification","status":"pending"}]}`),
		}, model.Usage{}),
		respondChat("", "", []model.ToolCall{
			makeToolCall("tr1", "read_tasks", `{}`),
		}, model.Usage{}),
		respondChat("premature final", "", nil, model.Usage{}),
		respondChat("native tools done", "", nil, model.Usage{}),
	)
	e := &Engine{
		Client:    fs.client(),
		Registry:  tools.NewDefaultRegistry(),
		Perms:     perms,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
		Skills:    loadedSkills,
	}
	res, err := e.RunTurn(context.Background(), "exercise native tools", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "native tools done" {
		t.Fatalf("Response = %q, want native tools done", res.Response)
	}
	if e.Todos == nil {
		t.Fatalf("Engine.Todos was not auto-initialized")
	}

	bodyMsg := findToolMessage(t, e, "l1")
	for _, want := range []string{
		"Skill: BodySkill (project)",
		"Description: Body description",
		"BODY-SKILL-MARKER-123",
	} {
		if !strings.Contains(bodyMsg.Content, want) {
			t.Errorf("BodySkill result missing %q:\n%s", want, bodyMsg.Content)
		}
	}
	pathMsg := findToolMessage(t, e, "l2")
	for _, want := range []string{
		"Skill: PathSkill (global)",
		"Description: Path description",
		"DISK-SKILL-BODY-987",
		"line2",
	} {
		if !strings.Contains(pathMsg.Content, want) {
			t.Errorf("PathSkill result missing %q:\n%s", want, pathMsg.Content)
		}
	}
	missingMsg := findToolMessage(t, e, "l3")
	if !strings.Contains(missingMsg.Content, `not found`) ||
		!strings.Contains(missingMsg.Content, "available: BodySkill, NoScopeSkill, PathSkill") {
		t.Errorf("missing skill result = %q", missingMsg.Content)
	}
	noScopeMsg := findToolMessage(t, e, "l4")
	if !strings.HasPrefix(noScopeMsg.Content, "Skill: NoScopeSkill\n") ||
		strings.Contains(noScopeMsg.Content, "Description:") ||
		!strings.Contains(noScopeMsg.Content, "Noscope body marker") {
		t.Errorf("NoScopeSkill result = %q", noScopeMsg.Content)
	}

	rememberMsg := findToolMessage(t, e, "m1")
	if !strings.Contains(rememberMsg.Content, `remembered "preference"`) {
		t.Errorf("remember result = %q", rememberMsg.Content)
	}
	recallMsg := findToolMessage(t, e, "r1")
	if !strings.Contains(recallMsg.Content, "Use tabs for Go") || !strings.Contains(recallMsg.Content, "style") {
		t.Errorf("recall result = %q", recallMsg.Content)
	}

	updateMsg := findToolMessage(t, e, "t1")
	if !strings.Contains(updateMsg.Content, "Write engine tests") || !strings.Contains(updateMsg.Content, "[~]") {
		t.Errorf("update_tasks result = %q", updateMsg.Content)
	}
	readMsg := findToolMessage(t, e, "tr1")
	if !strings.Contains(readMsg.Content, "Write engine tests") ||
		!strings.Contains(readMsg.Content, "Run verification") ||
		!strings.Contains(readMsg.Content, "[~]") {
		t.Errorf("read_tasks result = %q", readMsg.Content)
	}

	empty := &Engine{}
	if _, err := empty.loadSkill("anything"); err == nil ||
		err.Error() != `skill "anything" not found (no skills loaded)` {
		t.Errorf("no-skills error = %v", err)
	}
}

func TestEngineEdgeCases(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	t.Run("MaxStepOverride caps steps", func(t *testing.T) {
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		reg := tools.NewRegistry()
		reg.Register(echoTool{})
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{makeToolCall("c1", "echo", `{"text":"1"}`)}, model.Usage{}),
			respondChat("", "", []model.ToolCall{makeToolCall("c2", "echo", `{"text":"2"}`)}, model.Usage{}),
		)
		e := &Engine{
			Client:          fs.client(),
			Registry:        reg,
			Perms:           perms,
			Model:           "mock-model",
			Workspace:       ws,
			Lang:            "en",
			MaxStepOverride: 2,
		}
		res, err := e.RunTurn(context.Background(), "cap steps", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		want := i18n.T("en", "max_steps_reached", 2)
		if res.Response != want || res.Steps != 2 {
			t.Fatalf("got (%q, %d), want (%q, 2)", res.Response, res.Steps, want)
		}
	})

	t.Run("load_skill returns full untruncated body", func(t *testing.T) {
		longBody := "START-SKILL-" + strings.Repeat("A", 3500) + "-END-SKILL"
		e := &Engine{
			Skills: []skills.Skill{
				{Name: "LargeSkill", Scope: "project", Path: "SKILL.md", Body: longBody},
			},
		}
		out, err := e.loadSkill("largeskill")
		if err != nil {
			t.Fatalf("loadSkill: %v", err)
		}
		if !strings.Contains(out, "-END-SKILL") || len(out) < 3500 {
			t.Errorf("loadSkill truncated output (len=%d)", len(out))
		}
	})

	t.Run("worktree requires git repository and enforces CapWrite Deny", func(t *testing.T) {
		emptyWs := &Engine{Workspace: ""}
		if _, err := emptyWs.delegate(context.Background(), tools.DelegateRequest{Prompt: "x", Worktree: true}); err == nil ||
			!strings.Contains(err.Error(), "worktree mode requires a git repository") {
			t.Errorf("empty workspace err = %v", err)
		}

		nonGitWs := t.TempDir()
		nonGit := &Engine{Workspace: nonGitWs}
		if _, err := nonGit.delegate(context.Background(), tools.DelegateRequest{Prompt: "x", Worktree: true}); err == nil ||
			!strings.Contains(err.Error(), "worktree mode requires a git repository") {
			t.Errorf("non-git workspace err = %v", err)
		}

		ws := t.TempDir()
		initGitTestRepo(t, ws)
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		if err := perms.SetRule(permissions.ScopeSession, permissions.CapWrite, permissions.Deny); err != nil {
			t.Fatalf("SetRule: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"write","worktree":true}`),
			}, model.Usage{}),
			respondChat("denied ok", "", nil, model.Usage{}),
		)
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		res, err := e.RunTurn(context.Background(), "worktree denied", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "denied ok" {
			t.Fatalf("Response = %q, want denied ok", res.Response)
		}
		msg := findToolMessage(t, e, "d1")
		if !strings.Contains(msg.Content, "worktree delegation denied by permission policy") {
			t.Errorf("tool msg = %q, want policy denial", msg.Content)
		}
	})

	t.Run("worktree diff bounds output at 8KB UTF-8 safely", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		bigContent := strings.Repeat("界", 4000) // 12,000 UTF-8 bytes
		argsJSON, _ := json.Marshal(map[string]any{"path": "big.txt", "content": bigContent})
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"write big","worktree":true}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("w1", "write_file", string(argsJSON)),
			}, model.Usage{}),
			respondChat("big done", "", nil, model.Usage{}),
			respondChat("parent big done", "", nil, model.Usage{}),
		)
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		res, err := e.RunTurn(context.Background(), "big worktree", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "parent big done" {
			t.Fatalf("Response = %q", res.Response)
		}
		msg := findToolMessage(t, e, "d1")
		if !strings.Contains(msg.Content, "[truncated]") {
			t.Errorf("expected diff truncation marker in:\n%s", msg.Content)
		}
		if !utf8.ValidString(msg.Content) {
			t.Errorf("truncated worktree output is not valid UTF-8")
		}
	})
}

// mcpProbeTool stands in for an MCP tool so tests can observe the mcp capability.
type mcpProbeTool struct{}

func (mcpProbeTool) Name() string                       { return "mcp_probe" }
func (mcpProbeTool) Description() string                { return "Stand-in for an MCP tool." }
func (mcpProbeTool) Capability() permissions.Capability { return permissions.CapMCP }
func (mcpProbeTool) Parameters() json.RawMessage        { return json.RawMessage(`{"type":"object"}`) }
func (mcpProbeTool) Execute(context.Context, json.RawMessage, *tools.Env) (string, error) {
	return "mcp-probe-ran", nil
}

const policyDenial = "Tool execution denied by permission policy."

func writeGlobalPolicy(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "lyon-business", "permissions.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// toolResultsByID maps every tool call ID in a model request body to the result the
// engine reported for it, which is the only view a test gets of a child engine.
func toolResultsByID(t *testing.T, body []byte) map[string]string {
	t.Helper()
	rawMsgs, ok := decodeRequest(t, body)["messages"].([]any)
	if !ok {
		t.Fatalf("request has no messages array: %s", string(body))
	}
	out := make(map[string]string)
	for _, raw := range rawMsgs {
		msg, _ := raw.(map[string]any)
		id, _ := msg["tool_call_id"].(string)
		if id != "" {
			content, _ := msg["content"].(string)
			out[id] = content
		}
	}
	return out
}

type delegateApproval struct {
	tool string
	cap  permissions.Capability
}

func TestEngineDelegatePermissionCeiling(t *testing.T) {
	t.Run("global off revokes automatic worktree writes", func(t *testing.T) {
		isolateAgentTest(t)
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)
		parent, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatal(err)
		}
		other, err := permissions.NewManager(t.TempDir(), permissions.CLIOverrides{})
		if err != nil {
			t.Fatal(err)
		}
		if err := other.SetGlobalAutoApprove(true); err != nil {
			t.Fatal(err)
		}
		fs := newFakeServer(t,
			func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				if err := other.SetGlobalAutoApprove(false); err != nil {
					t.Error(err)
				}
				writeChat(w, "", "", []model.ToolCall{
					makeToolCall("w", "write_file", `{"path":"child.txt","content":"blocked"}`),
				}, model.Usage{})
			},
			respondChat("done", "", nil, model.Usage{}),
		)
		e := &Engine{Client: fs.client(), Model: "model-a", Workspace: ws, Lang: "en", Perms: parent, Registry: tools.NewDefaultRegistry()}
		if _, err := e.delegate(t.Context(), tools.DelegateRequest{Mode: "worktree", Prompt: "try writing"}); err != nil {
			t.Fatal(err)
		}
		if got := toolResultsByID(t, fs.requestBody(1))["w"]; got != i18n.T("en", "approval_denied_msg", "write_file") {
			t.Fatalf("child write after off: %q", got)
		}
	})

	t.Run("plan mode still applies after worktree approval", func(t *testing.T) {
		isolateAgentTest(t)
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{Plan: true, AllowWrite: true, AllowShell: true})
		if err != nil {
			t.Fatal(err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("w", "write_file", `{"path":"child.txt","content":"blocked"}`),
				makeToolCall("s", "shell", `{"command":"true"}`),
			}, model.Usage{}),
			respondChat("done", "", nil, model.Usage{}),
		)
		e := &Engine{Client: fs.client(), Model: "model-a", Workspace: ws, Lang: "en", Perms: perms, Registry: tools.NewDefaultRegistry()}
		ctx := context.WithValue(t.Context(), worktreeApprovedKey{}, true)
		if _, err := e.delegate(ctx, tools.DelegateRequest{Mode: "worktree", Prompt: "try both"}); err != nil {
			t.Fatal(err)
		}
		results := toolResultsByID(t, fs.requestBody(1))
		for id, tool := range map[string]string{"w": "write_file", "s": "shell"} {
			if results[id] != i18n.T("en", "plan_mode_blocked", tool) {
				t.Errorf("worktree %s escaped plan mode: %q", tool, results[id])
			}
		}
	})

	t.Run("worktree child keeps a global shell deny despite write allow", func(t *testing.T) {
		isolateAgentTest(t)
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)
		writeGlobalPolicy(t, `{"rules":{"shell":"deny"}}`)
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"write and run","worktree":true}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("w1", "write_file", `{"path":"feature.txt","content":"feature-body-marker"}`),
				makeToolCall("s1", "shell", `{"command":"touch shell-ran.txt"}`),
			}, model.Usage{}),
			respondChat("child done", "", nil, model.Usage{}),
			respondChat("parent done", "", nil, model.Usage{}),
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
				return ApproveOnce, nil
			},
		}

		res, err := e.RunTurn(context.Background(), "delegate worktree", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "parent done" {
			t.Fatalf("Response = %q, want parent done", res.Response)
		}
		if approveCalls != 0 {
			t.Errorf("approveCalls = %d, want 0: a denied shell is never asked", approveCalls)
		}
		results := toolResultsByID(t, fs.requestBody(2))
		if got := results["s1"]; got != policyDenial {
			t.Errorf("child shell result = %q, want %q", got, policyDenial)
		}
		if got := results["w1"]; !strings.Contains(got, "feature.txt") {
			t.Errorf("child write result = %q, want the worktree write to succeed", got)
		}
		toolMsg := findToolMessage(t, e, "d1")
		if !strings.Contains(toolMsg.Content, "+feature-body-marker") {
			t.Errorf("delegate result missing the worktree write:\n%s", toolMsg.Content)
		}
		if strings.Contains(toolMsg.Content, "shell-ran.txt") {
			t.Errorf("delegate result shows the denied shell command ran:\n%s", toolMsg.Content)
		}
	})

	t.Run("worktree child asks for shell and inherits web, read and session mcp denies", func(t *testing.T) {
		isolateAgentTest(t)
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)
		writeGlobalPolicy(t, `{"rules":{"web":"deny","read":"deny"}}`)
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		if err := perms.SetRule(permissions.ScopeSession, permissions.CapMCP, permissions.Deny); err != nil {
			t.Fatalf("SetRule: %v", err)
		}
		reg := tools.NewDefaultRegistry()
		reg.Register(mcpProbeTool{})
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"try everything","worktree":true}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("s1", "shell", `{"command":"touch shell-ran.txt"}`),
				makeToolCall("f1", "web_fetch", `{"url":"https://example.invalid/"}`),
				makeToolCall("r1", "read_file", `{"path":"README.md"}`),
				makeToolCall("m1", "mcp_probe", `{}`),
				makeToolCall("w1", "write_file", `{"path":"feature.txt","content":"feature-body-marker"}`),
			}, model.Usage{}),
			respondChat("child done", "", nil, model.Usage{}),
			respondChat("parent done", "", nil, model.Usage{}),
		)
		var approvals []delegateApproval
		e := &Engine{
			Client:    fs.client(),
			Registry:  reg,
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
			Approve: func(_ context.Context, tool string, cap permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
				approvals = append(approvals, delegateApproval{tool, cap})
				return ApproveDeny, nil
			},
		}

		res, err := e.RunTurn(context.Background(), "delegate worktree", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "parent done" {
			t.Fatalf("Response = %q, want parent done", res.Response)
		}
		wantApprovals := []delegateApproval{{"shell", permissions.CapShell}}
		if !reflect.DeepEqual(approvals, wantApprovals) {
			t.Errorf("approvals = %+v, want only %+v: shell asks, denies never do", approvals, wantApprovals)
		}
		results := toolResultsByID(t, fs.requestBody(2))
		if got, want := results["s1"], i18n.T("en", "approval_denied_msg", "shell"); got != want {
			t.Errorf("child shell result = %q, want %q", got, want)
		}
		for _, id := range []string{"f1", "r1", "m1"} {
			if got := results[id]; got != policyDenial {
				t.Errorf("child %s result = %q, want %q", id, got, policyDenial)
			}
		}
		if got := results["w1"]; !strings.Contains(got, "feature.txt") {
			t.Errorf("child write result = %q, want the worktree write to succeed", got)
		}
		toolMsg := findToolMessage(t, e, "d1")
		if !strings.Contains(toolMsg.Content, "+feature-body-marker") || strings.Contains(toolMsg.Content, "shell-ran.txt") {
			t.Errorf("delegate result should carry only the worktree write:\n%s", toolMsg.Content)
		}
		if got := perms.EffectiveRule(permissions.CapShell); got != permissions.Ask {
			t.Errorf("parent shell after the child asked = %s, want ask", got)
		}
		if got := perms.EffectiveRule(permissions.CapMCP); got != permissions.Deny {
			t.Errorf("parent mcp after the child ran = %s, want deny", got)
		}
	})

	t.Run("plan child is capped below a parent that allows write and shell", func(t *testing.T) {
		isolateAgentTest(t)
		ws := t.TempDir()
		writeGlobalPolicy(t, `{"rules":{"web":"deny"}}`)
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		for _, cap := range []permissions.Capability{permissions.CapWrite, permissions.CapShell} {
			if err := perms.SetRule(permissions.ScopeSession, cap, permissions.Allow); err != nil {
				t.Fatalf("SetRule(%s): %v", cap, err)
			}
		}
		if err := perms.SetRule(permissions.ScopeSession, permissions.CapMCP, permissions.Deny); err != nil {
			t.Fatalf("SetRule(mcp): %v", err)
		}
		reg := tools.NewDefaultRegistry()
		reg.Register(mcpProbeTool{})
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"write and run"}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("w1", "write_file", `{"path":"child.txt","content":"nope"}`),
				makeToolCall("s1", "shell", `{"command":"touch shell-ran.txt"}`),
				makeToolCall("m1", "mcp_probe", `{}`),
				makeToolCall("f1", "web_fetch", `{"url":"https://example.invalid/"}`),
			}, model.Usage{}),
			respondChat("child done", "", nil, model.Usage{}),
			respondChat("parent done", "", nil, model.Usage{}),
		)
		approveCalls := 0
		e := &Engine{
			Client:    fs.client(),
			Registry:  reg,
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
			Approve: func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
				approveCalls++
				return ApproveOnce, nil
			},
		}

		res, err := e.RunTurn(context.Background(), "delegate plan", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "parent done" {
			t.Fatalf("Response = %q, want parent done", res.Response)
		}
		if approveCalls != 0 {
			t.Errorf("approveCalls = %d, want 0: plan mode and denies never ask", approveCalls)
		}
		results := toolResultsByID(t, fs.requestBody(2))
		wantResults := map[string]string{
			"w1": i18n.T("en", "plan_mode_blocked", "write_file"),
			"s1": i18n.T("en", "plan_mode_blocked", "shell"),
			"m1": i18n.T("en", "plan_mode_blocked", "mcp_probe"),
			"f1": i18n.T("en", "plan_mode_blocked", "web_fetch"),
		}
		for id, want := range wantResults {
			if got := results[id]; got != want {
				t.Errorf("child %s result = %q, want %q", id, got, want)
			}
		}
		for _, name := range []string{"child.txt", "shell-ran.txt"} {
			if _, err := os.Stat(filepath.Join(ws, name)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("plan child created %s (stat err = %v)", name, err)
			}
		}
		// The parent keeps the rights the child was denied.
		for _, cap := range []permissions.Capability{permissions.CapWrite, permissions.CapShell} {
			if d, blocked := perms.Evaluate(cap); d != permissions.Allow || blocked {
				t.Errorf("parent Evaluate(%s) = (%s, %v), want (allow, false)", cap, d, blocked)
			}
		}
	})

	t.Run("nil parent permissions fall back to a fresh manager", func(t *testing.T) {
		isolateAgentTest(t)
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)
		var approvals []delegateApproval
		approve := func(_ context.Context, tool string, cap permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
			approvals = append(approvals, delegateApproval{tool, cap})
			return ApproveOnce, nil
		}

		// Worktree: the fallback manager asks for the write, and approving it lands
		// the file in the worktree only.
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"write","worktree":true}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("w1", "write_file", `{"path":"feature.txt","content":"feature-body-marker"}`),
			}, model.Usage{}),
			respondChat("child done", "", nil, model.Usage{}),
			respondChat("parent done", "", nil, model.Usage{}),
		)
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
			Approve:   approve,
		}
		res, err := e.RunTurn(context.Background(), "delegate worktree", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "parent done" {
			t.Fatalf("Response = %q, want parent done", res.Response)
		}
		if want := []delegateApproval{{"write_file", permissions.CapWrite}}; !reflect.DeepEqual(approvals, want) {
			t.Errorf("approvals = %+v, want %+v", approvals, want)
		}
		if toolMsg := findToolMessage(t, e, "d1"); !strings.Contains(toolMsg.Content, "+feature-body-marker") {
			t.Errorf("delegate result missing the worktree write:\n%s", toolMsg.Content)
		}
		if _, err := os.Stat(filepath.Join(ws, "feature.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("main workspace contains feature.txt (stat err = %v)", err)
		}

		// Plan: the fallback manager is in plan mode, so the write is blocked and
		// nothing is asked.
		fsPlan := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d2", "delegate", `{"prompt":"write"}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("w2", "write_file", `{"path":"child.txt","content":"nope"}`),
			}, model.Usage{}),
			respondChat("child done", "", nil, model.Usage{}),
			respondChat("parent done", "", nil, model.Usage{}),
		)
		ePlan := &Engine{
			Client:    fsPlan.client(),
			Registry:  tools.NewDefaultRegistry(),
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
			Approve:   approve,
		}
		res, err = ePlan.RunTurn(context.Background(), "delegate plan", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn(plan): %v", err)
		}
		if res.Response != "parent done" {
			t.Fatalf("Response = %q, want parent done", res.Response)
		}
		results := toolResultsByID(t, fsPlan.requestBody(2))
		if got, want := results["w2"], i18n.T("en", "plan_mode_blocked", "write_file"); got != want {
			t.Errorf("plan child write result = %q, want %q", got, want)
		}
		if got, want := len(approvals), 1; got != want {
			t.Errorf("approvals after plan child = %d, want still %d", got, want)
		}
		if _, err := os.Stat(filepath.Join(ws, "child.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("plan child created child.txt (stat err = %v)", err)
		}
	})
}

func newRoutingFakeClient(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body string)) *model.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		handler(w, r, string(raw))
	}))
	t.Cleanup(srv.Close)
	c := model.NewClient(srv.URL, "", "chat", "en")
	c.MaxRetries = 0
	c.RetryBaseDelay = time.Millisecond
	return c
}

func TestConcurrentDelegateWaves(t *testing.T) {
	isolateAgentTest(t)

	t.Run("three concurrent delegate calls complete in one parallel wave", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}

		var inFlight, maxInFlight atomic.Int32
		client := newRoutingFakeClient(t, func(w http.ResponseWriter, _ *http.Request, body string) {
			if strings.Contains(body, `"role":"tool"`) {
				writeChat(w, "all three done", "", nil, model.Usage{PromptTokens: 4, CompletionTokens: 2, TotalTokens: 6})
				return
			}
			for _, id := range []string{"worker-1", "worker-2", "worker-3"} {
				if strings.Contains(body, `"`+id+`"`) {
					cur := inFlight.Add(1)
					for {
						prev := maxInFlight.Load()
						if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					time.Sleep(400 * time.Millisecond)
					inFlight.Add(-1)
					writeChat(w, "output:"+id, "", nil, model.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2})
					return
				}
			}
			writeChat(w, "", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"worker-1"}`),
				makeToolCall("d2", "delegate", `{"prompt":"worker-2"}`),
				makeToolCall("d3", "delegate", `{"prompt":"worker-3"}`),
			}, model.Usage{PromptTokens: 2, CompletionTokens: 2, TotalTokens: 4})
		})

		e := &Engine{
			Client:    client,
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}

		started := time.Now()
		res, err := e.RunTurn(context.Background(), "run three delegates", Hooks{})
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "all three done" {
			t.Fatalf("Response = %q, want all three done", res.Response)
		}
		if elapsed >= 800*time.Millisecond {
			t.Fatalf("3 delayed delegates took %v, expected < 800ms concurrent execution", elapsed)
		}
		if maxInFlight.Load() < 3 {
			t.Errorf("maxInFlight = %d, want 3 concurrent delegate calls", maxInFlight.Load())
		}
		for i, id := range []string{"d1", "d2", "d3"} {
			want := fmt.Sprintf("output:worker-%d", i+1)
			if got := findToolMessage(t, e, id).Content; got != want {
				t.Errorf("%s content = %q, want %q", id, got, want)
			}
		}
		wantUsage := model.Usage{PromptTokens: 9, CompletionTokens: 7, TotalTokens: 16}
		if res.Usage != wantUsage {
			t.Errorf("usage = %+v, want %+v", res.Usage, wantUsage)
		}
	})

	t.Run("concurrent worktree delegate wave preserves all dirty worktrees", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}

		var inFlight, maxInFlight atomic.Int32
		client := newRoutingFakeClient(t, func(w http.ResponseWriter, _ *http.Request, body string) {
			if strings.Contains(body, `"tool_call_id":"d1"`) {
				writeChat(w, "worktree wave complete", "", nil, model.Usage{})
				return
			}
			for _, child := range []struct {
				id   string
				file string
			}{
				{"cw1", "one.txt"},
				{"cw2", "two.txt"},
				{"cw3", "three.txt"},
			} {
				if strings.Contains(body, `"tool_call_id":"`+child.id+`"`) {
					writeChat(w, "wrote "+child.file, "", nil, model.Usage{})
					return
				}
			}
			for _, child := range []struct {
				marker string
				id     string
				file   string
			}{
				{"wt-task-1", "cw1", "one.txt"},
				{"wt-task-2", "cw2", "two.txt"},
				{"wt-task-3", "cw3", "three.txt"},
			} {
				if strings.Contains(body, `"`+child.marker+`"`) {
					cur := inFlight.Add(1)
					for {
						prev := maxInFlight.Load()
						if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					time.Sleep(300 * time.Millisecond)
					inFlight.Add(-1)
					args, _ := json.Marshal(map[string]any{"path": child.file, "content": "content-" + child.marker})
					writeChat(w, "", "", []model.ToolCall{
						makeToolCall(child.id, "write_file", string(args)),
					}, model.Usage{})
					return
				}
			}
			writeChat(w, "", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"wt-task-1","worktree":true}`),
				makeToolCall("d2", "delegate", `{"prompt":"wt-task-2","worktree":true}`),
				makeToolCall("d3", "delegate", `{"prompt":"wt-task-3","worktree":true}`),
			}, model.Usage{})
		})

		e := &Engine{
			Client:    client,
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		started := time.Now()
		res, err := e.RunTurn(context.Background(), "parallel worktrees", Hooks{})
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "worktree wave complete" {
			t.Fatalf("Response = %q", res.Response)
		}
		if elapsed >= 800*time.Millisecond {
			t.Fatalf("3 parallel worktree delegates took %v, expected < 800ms", elapsed)
		}
		if maxInFlight.Load() < 3 {
			t.Errorf("maxInFlight = %d, want 3", maxInFlight.Load())
		}

		branches := make(map[string]bool)
		for i, id := range []string{"d1", "d2", "d3"} {
			msg := findToolMessage(t, e, id)
			wtDir := worktreeFieldValue(msg.Content, "Worktree:")
			branch := worktreeFieldValue(msg.Content, "Branch:")
			if wtDir == "" || !strings.HasPrefix(branch, "lyon-business-wt-") {
				t.Fatalf("%s missing preserved metadata:\n%s", id, msg.Content)
			}
			branches[branch] = true
			fileName := []string{"one.txt", "two.txt", "three.txt"}[i]
			data, err := os.ReadFile(filepath.Join(wtDir, fileName))
			if err != nil || string(data) != fmt.Sprintf("content-wt-task-%d", i+1) {
				t.Errorf("%s preserved file %s = %q, err=%v", id, fileName, string(data), err)
			}
			if _, err := os.Stat(filepath.Join(ws, fileName)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("main workspace should not contain %s", fileName)
			}
		}
		if len(branches) != 3 {
			t.Errorf("unique preserved branches = %d, want 3", len(branches))
		}
	})

	t.Run("delegate wave enforces semaphore bound and CapWrite ask policy", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)

		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		var inFlight, maxInFlight atomic.Int32
		client := newRoutingFakeClient(t, func(w http.ResponseWriter, _ *http.Request, body string) {
			if strings.Contains(body, `"role":"tool"`) {
				writeChat(w, "bounded done", "", nil, model.Usage{})
				return
			}
			for i := 1; i <= 6; i++ {
				marker := fmt.Sprintf("slot-%d", i)
				if strings.Contains(body, `"`+marker+`"`) {
					cur := inFlight.Add(1)
					for {
						prev := maxInFlight.Load()
						if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					time.Sleep(80 * time.Millisecond)
					inFlight.Add(-1)
					writeChat(w, "ok:"+marker, "", nil, model.Usage{})
					return
				}
			}
			var calls []model.ToolCall
			for i := 1; i <= 6; i++ {
				calls = append(calls, makeToolCall(fmt.Sprintf("d%d", i), "delegate", fmt.Sprintf(`{"prompt":"slot-%d"}`, i)))
			}
			writeChat(w, "", "", calls, model.Usage{})
		})
		e := &Engine{
			Client:    client,
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		res, err := e.RunTurn(context.Background(), "six delegates", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "bounded done" {
			t.Fatalf("Response = %q", res.Response)
		}
		if got := maxInFlight.Load(); got > maxConcurrentDelegates || got < 2 {
			t.Errorf("maxInFlight = %d, want between 2 and %d", got, maxConcurrentDelegates)
		}

		// Worktree delegates under CapWrite=Ask must not bypass approval in toolWave.
		var wtApproveCalls atomic.Int32
		wtPerms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatal(err)
		}
		wtClient := newRoutingFakeClient(t, func(w http.ResponseWriter, _ *http.Request, body string) {
			if strings.Contains(body, `"role":"tool"`) {
				writeChat(w, "wt ask done", "", nil, model.Usage{})
				return
			}
			if strings.Contains(body, `"wt-ask-1"`) || strings.Contains(body, `"wt-ask-2"`) {
				writeChat(w, "clean child", "", nil, model.Usage{})
				return
			}
			writeChat(w, "", "", []model.ToolCall{
				makeToolCall("wa1", "delegate", `{"prompt":"wt-ask-1","worktree":true}`),
				makeToolCall("wa2", "delegate", `{"prompt":"wt-ask-2","worktree":true}`),
			}, model.Usage{})
		})
		eWT := &Engine{
			Client:    wtClient,
			Registry:  tools.NewDefaultRegistry(),
			Perms:     wtPerms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
			Approve: func(_ context.Context, tool string, cap permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
				wtApproveCalls.Add(1)
				if tool != "delegate" || cap != permissions.CapWrite {
					t.Errorf("unexpected approval (%q, %v)", tool, cap)
				}
				return ApproveDeny, nil
			},
		}
		if _, err := eWT.RunTurn(context.Background(), "ask wave", Hooks{}); err != nil {
			t.Fatalf("RunTurn wt ask: %v", err)
		}
		if wtApproveCalls.Load() != 2 {
			t.Errorf("wtApproveCalls = %d, want 2 (no bypass in toolWave)", wtApproveCalls.Load())
		}
	})
}

func TestDelegateBatchTasks(t *testing.T) {
	isolateAgentTest(t)

	t.Run("batch tasks execute concurrently and preserve worktree outputs", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)

		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}

		var inFlight, maxInFlight atomic.Int32
		var mu sync.Mutex
		var approvals []delegateApproval
		client := newRoutingFakeClient(t, func(w http.ResponseWriter, _ *http.Request, body string) {
			if strings.Contains(body, `"tool_call_id":"d_batch"`) {
				writeChat(w, "batch parent complete", "", nil, model.Usage{})
				return
			}
			for _, tc := range []struct {
				id    string
				reply string
			}{
				{"wa", "done A"},
				{"wb", "done B"},
			} {
				if strings.Contains(body, `"tool_call_id":"`+tc.id+`"`) {
					writeChat(w, tc.reply, "", nil, model.Usage{})
					return
				}
			}
			for _, tc := range []struct {
				marker string
				id     string
				file   string
				delay  time.Duration
			}{
				{"batch-a", "wa", "a.txt", 400 * time.Millisecond},
				{"batch-b", "wb", "b.txt", 400 * time.Millisecond},
			} {
				if strings.Contains(body, `"`+tc.marker+`"`) {
					cur := inFlight.Add(1)
					for {
						prev := maxInFlight.Load()
						if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					time.Sleep(tc.delay)
					inFlight.Add(-1)
					args, _ := json.Marshal(map[string]any{"path": tc.file, "content": "body-" + tc.marker})
					writeChat(w, "", "", []model.ToolCall{
						makeToolCall(tc.id, "write_file", string(args)),
					}, model.Usage{})
					return
				}
			}
			if strings.Contains(body, `"batch-c"`) {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(400 * time.Millisecond)
				inFlight.Add(-1)
				writeChat(w, "readonly C output", "", nil, model.Usage{})
				return
			}
			writeChat(w, "", "", []model.ToolCall{
				makeToolCall("d_batch", "delegate", `{
					"tasks": [
						{"title": "Feature A", "prompt": "batch-a", "worktree": true},
						{"title": "Feature B", "prompt": "batch-b", "worktree": true},
						{"title": "Inspect C", "prompt": "batch-c", "mode": "readonly"}
					]
				}`),
			}, model.Usage{})
		})

		e := &Engine{
			Client:    client,
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
			Approve: func(_ context.Context, tool string, cap permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
				mu.Lock()
				approvals = append(approvals, delegateApproval{tool, cap})
				mu.Unlock()
				return ApproveOnce, nil
			},
		}

		started := time.Now()
		res, err := e.RunTurn(context.Background(), "run batch tasks", Hooks{})
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "batch parent complete" {
			t.Fatalf("Response = %q", res.Response)
		}
		if elapsed >= 800*time.Millisecond {
			t.Fatalf("batch tasks took %v, expected < 800ms concurrent execution", elapsed)
		}
		if maxInFlight.Load() < 3 {
			t.Errorf("maxInFlight = %d, want 3 concurrent subtasks", maxInFlight.Load())
		}
		if len(approvals) != 1 || approvals[0] != (delegateApproval{"delegate", permissions.CapWrite}) {
			t.Errorf("approvals = %+v, want single delegate CapWrite approval", approvals)
		}

		msg := findToolMessage(t, e, "d_batch")
		idx1 := strings.Index(msg.Content, "### Task 1: Feature A")
		idx2 := strings.Index(msg.Content, "### Task 2: Feature B")
		idx3 := strings.Index(msg.Content, "### Task 3: Inspect C")
		if idx1 < 0 || idx2 <= idx1 || idx3 <= idx2 {
			t.Fatalf("missing or misordered task sections:\n%s", msg.Content)
		}
		for _, want := range []string{"done A", "done B", "readonly C output", "a.txt", "b.txt", "Worktree preserved:", "Branch:", "Diffstat:"} {
			if !strings.Contains(msg.Content, want) {
				t.Errorf("batch result missing %q:\n%s", want, msg.Content)
			}
		}
		for _, name := range []string{"a.txt", "b.txt"} {
			if _, err := os.Stat(filepath.Join(ws, name)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("main workspace contains %s", name)
			}
		}
	})

	t.Run("batch error resilience reports failed subtask alongside success", func(t *testing.T) {
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		client := newRoutingFakeClient(t, func(w http.ResponseWriter, _ *http.Request, body string) {
			if strings.Contains(body, `"role":"tool"`) {
				writeChat(w, "handled partial batch", "", nil, model.Usage{})
				return
			}
			if strings.Contains(body, `"good-subtask"`) {
				writeChat(w, "subtask two ok", "", nil, model.Usage{})
				return
			}
			writeChat(w, "", "", []model.ToolCall{
				makeToolCall("d_err", "delegate", `{
					"tasks": [
						{"title": "Missing Agent", "prompt": "fail-subtask", "agent": "does-not-exist"},
						{"title": "Healthy Task", "prompt": "good-subtask"}
					]
				}`),
			}, model.Usage{})
		})

		e := &Engine{
			Client:    client,
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		res, err := e.RunTurn(context.Background(), "partial failure batch", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "handled partial batch" {
			t.Fatalf("Response = %q", res.Response)
		}
		msg := findToolMessage(t, e, "d_err")
		for _, want := range []string{
			"### Task 1: Missing Agent",
			"Error: custom agent \"does-not-exist\" not found",
			"### Task 2: Healthy Task",
			"subtask two ok",
		} {
			if !strings.Contains(msg.Content, want) {
				t.Errorf("batch error output missing %q:\n%s", want, msg.Content)
			}
		}
	})

	t.Run("batch custom agent worktree mode triggers CapWrite", func(t *testing.T) {
		e := &Engine{
			Agents: []agents.AgentDef{
				{Name: "wt-coder", Mode: "worktree"},
			},
		}
		tool := &tools.DelegateTool{}
		raw := json.RawMessage(`{"tasks":[{"prompt":"do readonly"},{"prompt":"do code","agent":"wt-coder"}]}`)
		if got := e.effectiveCapability(tool, raw); got != permissions.CapWrite {
			t.Errorf("effectiveCapability = %v, want CapWrite", got)
		}
		rawRead := json.RawMessage(`{"tasks":[{"prompt":"do readonly"}]}`)
		if got := e.effectiveCapability(tool, rawRead); got != permissions.CapRead {
			t.Errorf("effectiveCapability(readonly batch) = %v, want CapRead", got)
		}
	})

	t.Run("worktree child commits itself and preserves worktree", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true, AllowShell: true, Sandbox: sandbox.ModeOff})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"commit in worktree","worktree":true}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("w1", "write_file", `{"path":"committed.txt","content":"already-committed\n"}`),
			}, model.Usage{}),
			respondChat("", "", []model.ToolCall{
				makeToolCall("s1", "shell", `{"command":"git add committed.txt && git commit -m 'child commit'"}`),
			}, model.Usage{}),
			respondChat("child committed cleanly", "", nil, model.Usage{}),
			respondChat("parent done", "", nil, model.Usage{}),
		)
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		res, err := e.RunTurn(context.Background(), "child commits", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "parent done" {
			t.Fatalf("Response = %q", res.Response)
		}
		msg := findToolMessage(t, e, "d1")
		for _, want := range []string{"Worktree preserved:", "Worktree:", "Branch:", "Diffstat:", "committed.txt", "+already-committed"} {
			if !strings.Contains(msg.Content, want) {
				t.Errorf("committed worktree output missing %q:\n%s", want, msg.Content)
			}
		}
		branch := worktreeFieldValue(msg.Content, "Branch:")
		if logMsg := runGitTest(t, "-C", ws, "log", "-1", "--pretty=%s", branch); logMsg != "child commit" {
			t.Errorf("branch %s top commit = %q, want child commit", branch, logMsg)
		}
	})

	t.Run("non-cancel child error preserves dirty worktree", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		initGitTestRepo(t, ws)
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		fs := newFakeServer(t,
			respondChat("", "", []model.ToolCall{
				makeToolCall("w1", "write_file", `{"path":"salvaged.txt","content":"keep-me"}`),
			}, model.Usage{}),
			func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				http.Error(w, "upstream 500", http.StatusInternalServerError)
			},
		)
		e := &Engine{
			Client:    fs.client(),
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		out, err := e.delegate(context.Background(), tools.DelegateRequest{Prompt: "fail after write", Worktree: true})
		if err == nil || !strings.Contains(err.Error(), "worktree preserved at") {
			t.Fatalf("delegate err = %v, want preserved worktree error", err)
		}
		wt := worktreeFieldValue(out, "Worktree:")
		if wt == "" || !strings.Contains(out, "auto-commit skipped after failure") {
			t.Fatal(out)
		}
		if runGitTest(t, "-C", wt, "rev-parse", "HEAD") != runGitTest(t, "-C", ws, "rev-parse", "HEAD") || strings.TrimSpace(runGitTest(t, "-C", wt, "status", "--porcelain")) != "?? salvaged.txt" {
			t.Fatal("failed worktree was staged or committed")
		}
		branches := runGitTest(t, "-C", ws, "branch", "--list", "lyon-business-wt-*")
		if strings.TrimSpace(branches) == "" {
			t.Errorf("expected preserved lyon-business-wt-* branch after non-cancel error")
		}
	})

	t.Run("nested delegate batches share unified engine semaphore bound", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}

		var inFlight, maxInFlight atomic.Int32
		client := newRoutingFakeClient(t, func(w http.ResponseWriter, _ *http.Request, body string) {
			if strings.Contains(body, `"role":"tool"`) {
				writeChat(w, "unified batches done", "", nil, model.Usage{})
				return
			}
			for i := 1; i <= 6; i++ {
				marker := fmt.Sprintf("leaf-%d", i)
				if strings.Contains(body, `"`+marker+`"`) {
					cur := inFlight.Add(1)
					for {
						prev := maxInFlight.Load()
						if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					time.Sleep(120 * time.Millisecond)
					inFlight.Add(-1)
					writeChat(w, "ok:"+marker, "", nil, model.Usage{})
					return
				}
			}
			writeChat(w, "", "", []model.ToolCall{
				makeToolCall("d_batch_1", "delegate", `{"tasks":[{"title":"T1","prompt":"leaf-1"},{"title":"T2","prompt":"leaf-2"},{"title":"T3","prompt":"leaf-3"}]}`),
				makeToolCall("d_batch_2", "delegate", `{"tasks":[{"title":"T4","prompt":"leaf-4"},{"title":"T5","prompt":"leaf-5"},{"title":"T6","prompt":"leaf-6"}]}`),
			}, model.Usage{})
		})

		e := &Engine{
			Client:    client,
			Registry:  tools.NewDefaultRegistry(),
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		res, err := e.RunTurn(context.Background(), "run nested delegate batches", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "unified batches done" {
			t.Fatalf("Response = %q, want unified batches done", res.Response)
		}
		if got := maxInFlight.Load(); got > maxConcurrentDelegates || got < 2 {
			t.Errorf("maxInFlight = %d, want between 2 and %d across outer+inner batches", got, maxConcurrentDelegates)
		}
		for _, pair := range []struct {
			id    string
			wants []string
		}{
			{"d_batch_1", []string{"ok:leaf-1", "ok:leaf-2", "ok:leaf-3"}},
			{"d_batch_2", []string{"ok:leaf-4", "ok:leaf-5", "ok:leaf-6"}},
		} {
			msg := findToolMessage(t, e, pair.id)
			for _, want := range pair.wants {
				if !strings.Contains(msg.Content, want) {
					t.Errorf("%s missing %q:\n%s", pair.id, want, msg.Content)
				}
			}
		}
	})

	t.Run("acquireDelegateSlot handles nil engine and nested depth yield without deadlock", func(t *testing.T) {
		var nilEng *Engine
		releaseNil, err := nilEng.acquireDelegateSlot(context.Background())
		if err != nil {
			t.Fatalf("nil acquireDelegateSlot err = %v", err)
		}
		releaseNil()

		zeroEng := &Engine{}
		releaseZero, err := zeroEng.acquireDelegateSlot(context.Background())
		if err != nil {
			t.Fatalf("zero Engine acquireDelegateSlot err = %v", err)
		}
		releaseZero()

		// 4 concurrent Depth-1 delegates each invoking a Depth-2 sub-delegate must not deadlock.
		ws := t.TempDir()
		perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
		if err != nil {
			t.Fatalf("permissions.NewManager: %v", err)
		}
		reg := tools.NewDefaultRegistry()
		reg.Register(subDelegateTestTool{})

		var inFlight, maxInFlight atomic.Int32
		client := newRoutingFakeClient(t, func(w http.ResponseWriter, _ *http.Request, body string) {
			if strings.Contains(body, `"tool_call_id":"d1"`) {
				writeChat(w, "all depths done", "", nil, model.Usage{})
				return
			}
			for i := 1; i <= 4; i++ {
				subToolID := fmt.Sprintf("sub-%d", i)
				if strings.Contains(body, `"tool_call_id":"`+subToolID+`"`) {
					writeChat(w, fmt.Sprintf("depth1-done-%d", i), "", nil, model.Usage{})
					return
				}
				grandMarker := fmt.Sprintf("grand-%d", i)
				if strings.Contains(body, `"`+grandMarker+`"`) {
					cur := inFlight.Add(1)
					for {
						prev := maxInFlight.Load()
						if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					time.Sleep(80 * time.Millisecond)
					inFlight.Add(-1)
					writeChat(w, "ok:"+grandMarker, "", nil, model.Usage{})
					return
				}
				depth1Marker := fmt.Sprintf("depth1-%d", i)
				if strings.Contains(body, `"`+depth1Marker+`"`) {
					writeChat(w, "", "", []model.ToolCall{
						makeToolCall(subToolID, "sub_delegate", fmt.Sprintf(`{"prompt":"%s"}`, grandMarker)),
					}, model.Usage{})
					return
				}
			}
			writeChat(w, "", "", []model.ToolCall{
				makeToolCall("d1", "delegate", `{"prompt":"depth1-1"}`),
				makeToolCall("d2", "delegate", `{"prompt":"depth1-2"}`),
				makeToolCall("d3", "delegate", `{"prompt":"depth1-3"}`),
				makeToolCall("d4", "delegate", `{"prompt":"depth1-4"}`),
			}, model.Usage{})
		})

		e := &Engine{
			Client:    client,
			Registry:  reg,
			Perms:     perms,
			Model:     "mock-model",
			Workspace: ws,
			Lang:      "en",
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := e.RunTurn(ctx, "depth1 to depth2 without deadlock", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "all depths done" {
			t.Fatalf("Response = %q, want all depths done", res.Response)
		}
		if got := maxInFlight.Load(); got > maxConcurrentDelegates || got < 1 {
			t.Errorf("maxInFlight = %d, want between 1 and %d", got, maxConcurrentDelegates)
		}
	})
}

type corruptWorktreeGitTool struct{}

func (corruptWorktreeGitTool) Name() string                       { return "corrupt_git" }
func (corruptWorktreeGitTool) Description() string                { return "Write a file and break worktree .git." }
func (corruptWorktreeGitTool) Capability() permissions.Capability { return permissions.CapWrite }
func (corruptWorktreeGitTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object"}`)
}
func (corruptWorktreeGitTool) Execute(_ context.Context, _ json.RawMessage, env *tools.Env) (string, error) {
	if err := os.WriteFile(filepath.Join(env.Workspace, "saved.txt"), []byte("wip-data"), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(env.Workspace, ".git"), []byte("gitdir: /nonexistent-lyon-business-gitdir\n"), 0o644); err != nil {
		return "", err
	}
	return "corrupted", nil
}

type subDelegateTestTool struct{}

func (subDelegateTestTool) Name() string { return "sub_delegate" }
func (subDelegateTestTool) Description() string {
	return "Invoke child delegate for depth concurrency tests."
}
func (subDelegateTestTool) Capability() permissions.Capability { return permissions.CapRead }
func (subDelegateTestTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"prompt":{"type":"string"}}}`)
}
func (subDelegateTestTool) Execute(ctx context.Context, raw json.RawMessage, env *tools.Env) (string, error) {
	var args struct {
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	return env.Delegate(ctx, tools.DelegateRequest{Prompt: args.Prompt})
}
