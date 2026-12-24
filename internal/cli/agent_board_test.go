package cli

import (
	"bytes"
	"context"
	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/ui"
	"strings"
	"testing"
)

func TestBoardInspector(t *testing.T) {
	var out bytes.Buffer
	term := ui.NewTestTerminal(nil, &out, 80, 24, false)
	var b agentBoard
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.update(agent.AgentState{ID: 1, Role: "audit", Status: "done"})
	b.update(agent.AgentState{ID: 2, Role: "core", Status: "running", Cancel: cancel, Tail: "finding", Phase: "tool", Model: "model", CurrentTool: "read_file"})
	for _, k := range []ui.KeyKind{ui.KeyCtrlA, ui.KeyDown, ui.KeyEnter} {
		if !b.key(ui.KeyEvent{Kind: k}) {
			t.Fatal(k)
		}
	}
	b.draw(term, false)
	b.key(ui.KeyEvent{Kind: ui.KeyRune, Rune: 'x'})
	b.key(ui.KeyEvent{Kind: ui.KeyEsc})
	b.key(ui.KeyEvent{Kind: ui.KeyEsc})
	b.draw(term, true)
	if ctx.Err() == nil || b.inspect || !strings.Contains(out.String(), "finding") || !strings.Contains(out.String(), "Agents · 1 running · 1 done") || !strings.Contains(out.String(), "\r\x1b[?7l") || strings.Count(out.String(), "\x1b[?7l") != strings.Count(out.String(), "\x1b[?7h") {
		t.Fatalf("%q", out.String())
	}
}
