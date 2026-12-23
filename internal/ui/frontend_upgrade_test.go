package ui

import (
	"bytes"
	"strings"
	"testing"
)

func TestParallelToolPairingAndActiveCount(t *testing.T) {
	var out bytes.Buffer
	term := NewTestTerminal(nil, &out, 100, 24, false)
	term.SetDisplay("rich", "")
	sp := NewStreamPrinter(term, "zh-CN", false)

	sp.OnToolStart("read_file", `{"path":"a.go"}`)
	sp.OnToolStart("grep", `{"pattern":"foo"}`)
	if got := sp.ActiveTools(); got != 2 {
		t.Fatalf("ActiveTools = %d, want 2", got)
	}
	if out.Len() != 0 {
		t.Fatalf("parallel tool headers should wait to pair with ToolEnd, got %q", out.String())
	}

	// Second tool ends first -> paired head+tail for grep, read_file still active.
	sp.OnToolEnd("grep", "3 matches", nil)
	if got := sp.ActiveTools(); got != 1 {
		t.Fatalf("ActiveTools after first end = %d, want 1", got)
	}
	sp.OnToolEnd("read_file", "10 lines", nil)
	if got := sp.ActiveTools(); got != 0 {
		t.Fatalf("ActiveTools after all end = %d, want 0", got)
	}

	s := out.String()
	hGrep := strings.Index(s, "┌─ grep")
	tGrep := strings.Index(s, "╰─ grep")
	hRead := strings.Index(s, "┌─ read_file")
	tRead := strings.Index(s, "╰─ read_file")
	if !(hGrep >= 0 && hGrep < tGrep && tGrep < hRead && hRead < tRead) {
		t.Fatalf("parallel tool blocks interleaved:\n%s", s)
	}
}

func TestMultilineWrappedInputLayout(t *testing.T) {
	long := []rune(strings.Repeat("a", 30))
	lines, curRow, curCol := layoutWrappedInput("› ", long, len(long), false, 13, 6)
	if len(lines) != 3 {
		t.Fatalf("len(lines) = %d, want 3 (%q)", len(lines), lines)
	}
	if !strings.HasPrefix(lines[0], "› ") || !strings.HasPrefix(lines[1], "  ") {
		t.Fatalf("unexpected wrapped prefixes: %q", lines)
	}
	if curRow != 2 || curCol != 12 {
		t.Fatalf("cursor = (%d,%d), want (2,12)", curRow, curCol)
	}
}

func TestClaudeCodeDoubleEscRecallHistory(t *testing.T) {
	var out bytes.Buffer
	term := NewTestTerminal(strings.NewReader("\x1b\x1b"), &out, 80, 24, false)
	line, canceled, eof, err := term.ReadPrompt("› ", nil, []string{"old prompt"}, "zh-CN")
	if err != nil || canceled || eof || line != "/timeline" {
		t.Fatalf("double Esc on empty prompt = (%q, %v, %v, %v), want /timeline", line, canceled, eof, err)
	}
}

func TestAlternateSelectionUnwrapsSoftWrapsAndPrependHistoryKeepsAnchor(t *testing.T) {
	term, out := altTerminal(20, 12)
	w := NewTranscriptWriter(term, out)
	_, _ = w.Write([]byte("first_long_logical_line_that_wraps_across_rows\nsecond_line\n"))

	if !term.SelectStart(0, 0) {
		t.Fatal("SelectStart failed")
	}
	if !term.SelectDrag(6, 3) {
		t.Fatal("SelectDrag failed")
	}
	got, ok := term.SelectEnd()
	if !ok || got != "first_long_logical_line_that_wraps_across_rows\nsecond" {
		t.Fatalf("SelectEnd = (%q, %v), want soft-wrap restored text", got, ok)
	}

	term.PrependHistoryLines([]string{"older_1", "older_2"})
	term.stateMu.Lock()
	firstLine := term.transcript.lines[0]
	selStartAbs := term.transcript.sel.Start.LineAbs
	term.stateMu.Unlock()
	if firstLine != "older_1" || selStartAbs != 2 {
		t.Fatalf("PrependHistoryLines: first=%q selStartAbs=%d", firstLine, selStartAbs)
	}
}
