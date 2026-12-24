package agent

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

type agentStateKey struct{}

var childSequence atomic.Uint64

type AgentState struct {
	ID          uint64             `json:"id"`
	Role        string             `json:"role"`
	Model       string             `json:"model"`
	Phase       string             `json:"phase"`
	CurrentTool string             `json:"current_tool"`
	ToolsDone   int                `json:"tools_done"`
	Elapsed     time.Duration      `json:"elapsed"`
	Status      string             `json:"status"`
	Tail        string             `json:"-"`
	Cancel      context.CancelFunc `json:"-"`
}

func observeChild(parent context.Context, h Hooks, role, model string, report func(AgentState)) (context.Context, Hooks, func(bool)) {
	ctx, cancel := context.WithCancel(parent)
	start := time.Now()
	s := AgentState{ID: childSequence.Add(1), Role: role, Model: model, Phase: "thinking", Status: "running", Cancel: cancel}
	report(s)
	var mu sync.Mutex
	active := make(map[string]string)
	emit := func() { s.Elapsed = time.Since(start); report(s) }
	hooks := h
	hooks.OnToolCall = func(c ToolCallEvent) {
		if h.OnToolCall != nil {
			h.OnToolCall(c)
		}
		mu.Lock()
		defer mu.Unlock()
		active[c.CallID] = c.Name
		s.CurrentTool = c.Name
		s.Phase = "tool"
		emit()
	}
	hooks.OnToolResult = func(r ToolOutcome) {
		if h.OnToolResult != nil {
			h.OnToolResult(r)
		}
		mu.Lock()
		defer mu.Unlock()
		delete(active, r.CallID)
		s.ToolsDone++
		s.CurrentTool = ""
		s.Phase = "thinking"
		for _, name := range active {
			s.CurrentTool = name
			s.Phase = "tool"
			break
		}
		emit()
	}
	hooks.OnTextDelta = func(d string) {
		if h.OnTextDelta != nil {
			h.OnTextDelta(d)
		}
		mu.Lock()
		defer mu.Unlock()
		s.Phase = "responding"
		tail := []rune(s.Tail + d)
		s.Tail = string(tail[max(0, len(tail)-512):])
		emit()
	}
	return ctx, hooks, func(ok bool) {
		mu.Lock()
		defer mu.Unlock()
		s.Status = "done"
		if !ok {
			s.Status = "failed"
		}
		if ctx.Err() != nil {
			s.Status = "cancelled"
		}
		cancel()
		s.Cancel = nil
		s.Phase = s.Status
		s.CurrentTool = ""
		emit()
	}
}
