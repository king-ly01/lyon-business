package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestRichFailureWALRecovery(t *testing.T) {
	const output = "partial result"
	e := walEngine(t, makeToolCall("rich-1", "probe", `{}`))
	e.Registry.Register(waveProbe{name: "probe", capability: permissions.CapRead, run: func(json.RawMessage) tools.RichOutput {
		return tools.RichOutput{Text: output, IsError: true}
	}})
	var got ToolOutcome
	crashTurn(t, e, Hooks{
		OnToolResult: func(out ToolOutcome) { got = out },
		OnToolEnd:    func(string, string, error) { panic("interrupt") },
	})
	entry := walEntries(t, e, 1)[0]
	if got.Status != ToolFailed || got.CallID != "rich-1" || got.Output != output || entry.Status != store.WALStatusError || entry.Output != output || entry.Error == "" {
		t.Fatalf("outcome=%+v WAL=%+v", got, entry)
	}
	msgs, _, err := e.Store.RecoverWAL(e.SessionID)
	if err != nil || len(msgs) != 4 || !strings.Contains(msgs[2].Content, "failed before session ended") || !strings.Contains(msgs[2].Content, output) {
		t.Fatalf("recovery: %+v, %v", msgs, err)
	}
}

func TestToolOutcomeParallelIDs(t *testing.T) {
	a := makeToolCall("raw:a", "shell", `{"text":"ok"}`)
	b := makeToolCall("raw:b", "shell", `{}`)
	e := walEngine(t, a, b)
	var runs atomic.Int32
	e.Registry.Register(waveProbe{name: "shell", capability: permissions.CapRead, run: func(args json.RawMessage) tools.RichOutput {
		runs.Add(1)
		return tools.RichOutput{Text: "exit code 2", IsError: string(args) == `{}`}
	}})
	var events []string
	_, err := e.RunTurn(t.Context(), "run", Hooks{
		OnToolCall:   func(call ToolCallEvent) { events = append(events, "+"+call.CallID) },
		OnToolResult: func(out ToolOutcome) { events = append(events, out.CallID+":"+string(out.Status)) },
	})
	want := []string{"+raw:a", "+raw:b", "raw:a:succeeded", "raw:b:failed"}
	if err != nil || runs.Load() != 2 || !slices.Equal(events, want) || len(e.Messages[1].ToolCalls) != 2 {
		t.Fatalf("events=%v runs=%d err=%v", events, runs.Load(), err)
	}
	assertToolCallsPaired(t, e.Messages)
}

func TestToolOutcomeRejectsInvalidBatch(t *testing.T) {
	a := makeToolCall("raw:a", "shell", `{"text":"first"}`)
	b := makeToolCall("raw:b", "shell", `{}`)
	blank := makeToolCall(" \t", "shell", `{}`)
	for _, tc := range []struct {
		name  string
		calls []model.ToolCall
	}{
		{"duplicate", []model.ToolCall{a, b, makeToolCall(a.ID, "shell", `{}`)}},
		{"blank", []model.ToolCall{a, blank}},
		{"single blank", []model.ToolCall{blank}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := walEngine(t, tc.calls...)
			var runs atomic.Int32
			e.Registry.Register(waveProbe{name: "shell", capability: permissions.CapRead, run: func(json.RawMessage) tools.RichOutput {
				runs.Add(1)
				return tools.RichOutput{}
			}})
			res, err := e.RunTurn(t.Context(), "run", Hooks{})
			if res != nil || err == nil || runs.Load() != 0 {
				t.Fatalf("result=%+v err=%v runs=%d", res, err, runs.Load())
			}
			if len(e.Messages) != 1 || e.Messages[0].Role != "user" {
				t.Fatalf("invalid batch saved: %+v", e.Messages)
			}
		})
	}
}

func TestToolOutcomeRejectsReusedIDBeforeSavingBatch(t *testing.T) {
	first := makeToolCall("a", "echo", `{"text":"first"}`)
	fresh := makeToolCall("b", "echo", `{"text":"fresh"}`)
	reused := makeToolCall(first.ID, "echo", `{"text":"reused"}`)
	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{first}, model.Usage{}),
		respondChat("", "", []model.ToolCall{fresh, reused}, model.Usage{}),
		respondChat("", "", []model.ToolCall{reused}, model.Usage{}),
		respondChat("done", "", nil, model.Usage{}),
	)
	e, st := newBudgetEngine(t, 10, fs, echoTool{})
	var calls []string
	hooks := Hooks{OnToolCall: func(call ToolCallEvent) { calls = append(calls, call.CallID) }}
	res, err := e.RunTurn(t.Context(), "run", hooks)
	if res != nil || err == nil || !strings.Contains(err.Error(), `duplicate tool call ID "a"`) || !slices.Equal(calls, []string{"a"}) {
		t.Fatalf("result=%+v err=%v calls=%v", res, err, calls)
	}
	saved, err := st.LoadMessages(e.SessionID)
	if err != nil || len(saved) != 3 || len(e.Messages) != 3 || saved[2].ToolCallID != first.ID {
		t.Fatalf("saved=%+v messages=%+v err=%v", saved, e.Messages, err)
	}
	assertToolCallsPaired(t, saved)
	walEntries(t, e, 0)

	if _, err := e.RunTurn(t.Context(), "next turn", hooks); err != nil || !slices.Equal(calls, []string{"a", "a"}) {
		t.Fatalf("new turn: err=%v calls=%v", err, calls)
	}
}

type retryShellProbe struct {
	echoTool
	runs atomic.Int32
}

func (*retryShellProbe) Name() string { return "shell" }

func (p *retryShellProbe) Execute(context.Context, json.RawMessage, *tools.Env) (string, error) {
	switch p.runs.Add(1) {
	case 1:
		return "partial", fmt.Errorf("interrupted: %w", context.DeadlineExceeded)
	case 2:
		return "", fmt.Errorf("ordinary failure")
	default:
		return "ok", nil
	}
}

func TestUnknownShellBlocksRepeatsOnlyInCurrentTurn(t *testing.T) {
	first := makeToolCall("first", "shell", `{"command":"apply secret","timeout_seconds":1}`)
	retry := makeToolCall("retry", "shell", `{"timeout_seconds":30,"command":"apply\u0020secret"}`)
	other := makeToolCall("other", "shell", `{"command":"inspect"}`)
	later := makeToolCall("later", "shell", first.Function.Arguments)
	again := makeToolCall("again", "shell", other.Function.Arguments)
	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{first, retry, other}, model.Usage{}),
		respondChat("", "", []model.ToolCall{again, later}, model.Usage{}),
		respondChat("done", "", nil, model.Usage{}),
		respondChat("", "", []model.ToolCall{first}, model.Usage{}),
		respondChat("done", "", nil, model.Usage{}),
	)
	probe := &retryShellProbe{}
	e, _ := newBudgetEngine(t, 10, fs, probe)
	var events []string
	hooks := Hooks{OnToolResult: func(out ToolOutcome) {
		events = append(events, out.CallID+":"+string(out.Status))
	}}
	if _, err := e.RunTurn(t.Context(), "run", hooks); err != nil {
		t.Fatal(err)
	}
	want := []string{"first:unknown", "retry:blocked", "other:failed", "again:succeeded", "later:blocked"}
	if !slices.Equal(events, want) || probe.runs.Load() != 3 {
		t.Fatalf("events=%v runs=%d", events, probe.runs.Load())
	}
	assertToolCallsPaired(t, e.Messages)
	msgs := toolMessages(e)
	for _, i := range []int{0, 1, 4} {
		text := msgs[i].Content
		if !strings.Contains(text, "side effects") || strings.Contains(text, "secret") {
			t.Fatalf("unexpected feedback for %s: %q", msgs[i].ToolCallID, text)
		}
	}
	if _, err := e.RunTurn(t.Context(), "next turn", hooks); err != nil || probe.runs.Load() != 4 || events[len(events)-1] != "first:succeeded" {
		t.Fatalf("next turn: events=%v runs=%d err=%v", events, probe.runs.Load(), err)
	}
}

type interruptedProbe struct {
	echoTool
	err error
}

func (p interruptedProbe) Execute(context.Context, json.RawMessage, *tools.Env) (string, error) {
	return "partial", fmt.Errorf("interrupted: %w", p.err)
}

func TestToolOutcomeInterrupted(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		e := walEngine(t, makeToolCall("wait", "echo", `{}`))
		e.Registry = tools.NewRegistry()
		e.Registry.Register(interruptedProbe{err: cause})
		var got ToolOutcome
		_, err := e.RunTurn(t.Context(), "run", Hooks{OnToolResult: func(out ToolOutcome) { got = out }})
		if err != nil || got.Status != ToolUnknown || got.CallID != "wait" {
			t.Fatalf("cause=%v outcome=%+v err=%v", cause, got, err)
		}
	}
}
