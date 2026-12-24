package ui

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func TestInlineResizeFlushBeforeKey(t *testing.T) {
	keys, send := io.Pipe()
	defer send.Close()
	var out bytes.Buffer
	term := NewTestTerminal(keys, bufio.NewWriter(&out), 80, 24, false)
	rs := NewRenderState(term)
	lines := []string{strings.Repeat("─", 78), "› ", "● [2/2] ✓ ready"}
	if err := rs.RenderWithCursor(lines, 1, 2); err != nil {
		t.Fatal(err)
	}
	for _, line := range lines {
		if !strings.Contains(out.String(), "\r\x1b[?7l"+line+"\x1b[?7h") {
			t.Fatalf("unguarded row: %q", out.String())
		}
	}
	out.Reset()
	term.SetSize(48, 24)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	timer := time.AfterFunc(150*time.Millisecond, func() { _, _ = send.Write([]byte("x")) })
	defer timer.Stop()
	key, err, redraw := rs.waitKey(ctx, 80, 24)
	if err != nil || redraw || key.Rune != 'x' {
		t.Fatalf("key during resize: %+v err=%v redraw=%v", key, err, redraw)
	}
	if got := out.String(); got != "\x1b[?2026h\x1b[1A\r\x1b[J\x1b[?2026l" {
		t.Fatalf("buffered resize erase: %q", got)
	}
}

// A resize in inline mode must not emit a clear or a scroll region: the
// primary screen and its native scrollback belong to the terminal.
func TestRepaintIsNoOpInInlineMode(t *testing.T) {
	var out bytes.Buffer
	term := NewTerminal(nil, &out, ^uintptr(0), ^uintptr(0))
	term.SetSize(80, 24)
	drawn := false
	if term.Repaint(func() { drawn = true }) {
		t.Fatal("Repaint reported true for an inline terminal")
	}
	if drawn {
		t.Fatal("Repaint ran draw for an inline terminal")
	}
	if s := out.String(); s != "" {
		t.Fatalf("Repaint wrote %q to an inline terminal", s)
	}
	for _, seq := range []string{"\x1b[2J", "\x1b[r", "\x1b[1;"} {
		if strings.Contains(out.String(), seq) {
			t.Fatalf("inline Repaint emitted %q", seq)
		}
	}
}

func TestRepaintTracksAltScreenResize(t *testing.T) {
	var out bytes.Buffer
	term := NewTerminal(nil, &out, ^uintptr(0), ^uintptr(0))
	term.SetSize(80, 24)
	term.stateMu.Lock()
	term.screenRows = 24
	term.stateMu.Unlock()
	term.SetSize(100, 40)
	if !term.Repaint(func() {}) {
		t.Fatal("Repaint reported false for an alt-screen terminal")
	}
	term.stateMu.Lock()
	rows := term.screenRows
	term.stateMu.Unlock()
	if rows != 40 {
		t.Fatalf("screenRows %d, want 40 after resize", rows)
	}
	if !strings.Contains(out.String(), "\x1b[1;"+itoa(40-dockRows)+"r") {
		t.Fatalf("scroll region not updated to the new height: %q", out.String())
	}
}

func TestRepaintAcceptsNilDraw(t *testing.T) {
	var out bytes.Buffer
	term := NewTerminal(nil, &out, ^uintptr(0), ^uintptr(0))
	term.stateMu.Lock()
	term.screenRows = 24
	term.stateMu.Unlock()
	if !term.Repaint(nil) {
		t.Fatal("Repaint(nil) reported false on alt screen")
	}
}
