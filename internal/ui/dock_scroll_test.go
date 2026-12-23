package ui

import (
	"bytes"
	"strings"
	"testing"
)

// altTerminal builds a Terminal whose alternate screen is active with the
// given grid, the way EnterScreen leaves a real fullscreen TTY.
func altTerminal(cols, rows int) (*Terminal, *bytes.Buffer) {
	var out bytes.Buffer
	t := NewTerminal(nil, &out, ^uintptr(0), ^uintptr(0))
	t.SetSize(cols, rows)
	t.stateMu.Lock()
	t.screenRows = rows
	t.transcript = &transcript{}
	t.stateMu.Unlock()
	return t, &out
}

func TestTranscriptRetainsBeyondOneThousandLines(t *testing.T) {
	tr := &transcript{}
	for i := 0; i < 3000; i++ {
		tr.write([]byte("line " + itoa(i) + "\n"))
	}
	tr.mu.Lock()
	n := len(tr.lines)
	first := tr.lines[0]
	tr.mu.Unlock()
	if n != 3000 {
		t.Fatalf("kept %d lines, want 3000 (no 512-line eviction)", n)
	}
	if first != "line 0" {
		t.Fatalf("first line %q, want line 0: history was truncated", first)
	}
}

func TestTranscriptEvictsByLineAndByteBudget(t *testing.T) {
	tr := &transcript{}
	for i := 0; i < TranscriptMaxLines+500; i++ {
		tr.write([]byte("x\n"))
	}
	tr.mu.Lock()
	n := len(tr.lines)
	tr.mu.Unlock()
	if n != TranscriptMaxLines {
		t.Fatalf("lines %d, want %d", n, TranscriptMaxLines)
	}
	tr = &transcript{}
	chunk := strings.Repeat("a", 1<<20)
	for i := 0; i < 20; i++ {
		tr.write([]byte(chunk + "\n"))
	}
	tr.mu.Lock()
	b := tr.bytes
	tr.mu.Unlock()
	if b > TranscriptMaxBytes {
		t.Fatalf("bytes %d exceed budget %d", b, TranscriptMaxBytes)
	}
	var out bytes.Buffer
	term := NewTestTerminal(nil, &out, 80, 16, false)
	term.screenRows = 16
	term.transcript = tr
	term.ScrollTranscript(1)
	{
		tr.mu.Lock()
		s := tr.scroll
		tr.mu.Unlock()
		if s != 1 {
			t.Fatalf("scroll %d, want 1", s)
		}
	}
}

func TestTranscriptPartialLineAndCRStripping(t *testing.T) {
	tr := &transcript{}
	tr.write([]byte("hel"))
	tr.write([]byte("lo\r\n"))
	tr.mu.Lock()
	line := tr.lines[0]
	tr.mu.Unlock()
	if line != "hello" {
		t.Fatalf("line %q, want hello", line)
	}
}

func TestSGRWheelDecodesToScrollKeys(t *testing.T) {
	if got := csiKeyEvent("<64;10;5", 'M').Kind; got != KeyScrollUp {
		t.Fatalf("wheel up: got %v", got)
	}
	if got := csiKeyEvent("<65;10;5", 'M').Kind; got != KeyScrollDown {
		t.Fatalf("wheel down: got %v", got)
	}
	if got := csiKeyEvent("<0;10;5", 'M'); got.Kind != KeyMouseDown || got.Col != 9 || got.Row != 4 {
		t.Fatalf("left click must decode to KeyMouseDown(9,4), got %+v", got)
	}
	if got := csiKeyEvent("<32;12;6", 'M'); got.Kind != KeyMouseDrag || got.Col != 11 || got.Row != 5 {
		t.Fatalf("left drag must decode to KeyMouseDrag(11,5), got %+v", got)
	}
	if got := csiKeyEvent("<0;12;6", 'm'); got.Kind != KeyMouseUp || got.Col != 11 || got.Row != 5 {
		t.Fatalf("left release must decode to KeyMouseUp(11,5), got %+v", got)
	}
	if got := csiKeyEvent("<64;10;5", 'm').Kind; got != KeyUnknown {
		t.Fatalf("wheel release must not be a key, got %v", got)
	}
}

func TestScrollTranscriptShowsHistoryAndReturnsToBottom(t *testing.T) {
	term, out := altTerminal(40, 24)
	w := NewTranscriptWriter(term, out)
	for i := 0; i < 150; i++ {
		_, _ = w.Write([]byte("msg " + itoa(i) + "\n"))
	}
	term.stateMu.Lock()
	n := len(term.transcript.lines)
	term.stateMu.Unlock()
	if n != 150 {
		t.Fatalf("captured %d lines, want 150", n)
	}
	term.ScrollTranscript(120)
	lines, scroll, maxScroll := term.transcript.view(24 - dockRows)
	if scroll != 120 || maxScroll != 150-(24-dockRows) {
		t.Fatalf("scroll=%d max=%d, want 120 / %d", scroll, maxScroll, 150-(24-dockRows))
	}
	term.ScrollTranscript(10_000)
	term.ScrollTranscript(-10_000)
	term.stateMu.Lock()
	clamped := term.transcript.scroll
	term.stateMu.Unlock()
	if clamped != 0 {
		t.Fatalf("scroll clamped to %d, want 0 at bottom", clamped)
	}
	term.ScrollTranscript(120)
	// The view ends `scroll` lines above the bottom: [150-120-21, 150-120).
	if lines[len(lines)-1] != "msg 29" || len(lines) != 24-dockRows {
		t.Fatalf("view is %d lines ending at %q, want %d lines ending at msg 29", len(lines), lines[len(lines)-1], 24-dockRows)
	}
	term.ScrollTranscript(10_000)
	lines, scroll, _ = term.transcript.view(24 - dockRows)
	if lines[0] != "msg 0" || scroll != 129 {
		t.Fatalf("top of history starts at %q (scroll %d), want msg 0 / 129", lines[0], scroll)
	}
	if !strings.Contains(out.String(), "history") {
		t.Fatalf("scrolled view lacks the indicator: %q", out.String())
	}
	term.ScrollTranscriptToBottom()
	term.stateMu.Lock()
	s := term.transcript.scroll
	term.stateMu.Unlock()
	if s != 0 {
		t.Fatalf("scroll after toBottom %d, want 0", s)
	}
}

func TestTranscriptWriterPassthroughWhenInline(t *testing.T) {
	var out bytes.Buffer
	term := NewTerminal(nil, &out, ^uintptr(0), ^uintptr(0))
	w := NewTranscriptWriter(term, &out)
	_, _ = w.Write([]byte("plain text\n"))
	if out.String() != "plain text\n" {
		t.Fatalf("inline write altered: %q", out.String())
	}
	if term.InAltScreen() {
		t.Fatal("inline terminal reported alt screen")
	}
}

func TestScrollWindowBoundsAppendAndPrepend(t *testing.T) {
	tr := &transcript{}
	term := &Terminal{transcript: tr}
	tr.writeString("tail\n")
	term.PrependHistoryLines([]string{strings.Repeat("x", TranscriptMaxBytes), "prev"})
	if len(tr.lines) != 2 || tr.lines[0] != "prev" || tr.bytes != 10 {
		t.Fatalf("wrong page window: %d lines, %d bytes", len(tr.lines), tr.bytes)
	}
	tr.writeString(strings.Repeat("new\n", TranscriptMaxLines))
	term.PrependHistoryLines([]string{"old"})
	if len(tr.lines) != TranscriptMaxLines || tr.bytes != 4*TranscriptMaxLines || tr.base != 2 || tr.lines[0] != "new" {
		t.Fatalf("unbounded window: %d lines, %d bytes, base %d", len(tr.lines), tr.bytes, tr.base)
	}
}
