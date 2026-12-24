package ui

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestPartialAndCollapsedTools(t *testing.T) {
	var out bytes.Buffer
	sp := NewStreamPrinter(NewTestTerminal(nil, &out, 100, 24, true), "zh-CN", false)
	sp.OnToolStart("shell", "du")
	sp.OnToolEnd("shell", "exit code 1\n12G /home", errors.New("tool reported failure"))
	if got := out.String(); !strings.Contains(got, strings.Split(paint("[ ! · ", 8, true), "\x1b[0m")[0]) || !strings.Contains(got, "12G") {
		t.Fatalf("partial: %q", got)
	}
	out.Reset()
	sp.SetCollapseTools(true)
	sp.OnToolEnd("shell", "12G /home\nPermission denied", nil)
	sp.OnToolEnd("grep", "3 matches", nil)
	sp.OnToolEnd("edit_file", "file.go +5 -2", nil)
	if out.Len() != 0 {
		t.Fatalf("not collapsed: %q", out.String())
	}
	sp.OnTextDelta("结论\n")
	got := StripANSI(out.String())
	if !strings.HasPrefix(got, "! 已完成 3 项检查（1 项部分完成） +5 -2 · ") || !strings.HasSuffix(got, "(/verbose 展开)\n  结论\n") {
		t.Fatalf("summary: %q", got)
	}
	out.Reset()
	sp.OnToolEnd("shell", "exit code 1\nPermission denied", errors.New("tool reported failure"))
	if got := StripANSI(out.String()); !strings.Contains(got, "✗ shell: exit code 1 Permission denied") {
		t.Fatalf("missing immediate failure: %q", got)
	}
	sp.OnToolEnd("read_file", "file", nil)
	sp.Finish(0)
	if !strings.Contains(StripANSI(out.String()), "✓ 已完成 1 项检查") {
		t.Fatalf("turn end: %q", out.String())
	}
}

func TestNewOutputHint(t *testing.T) {
	var out bytes.Buffer
	term := NewTestTerminal(nil, &out, 80, 12, false)
	term.screenRows, term.transcript = 12, &transcript{}
	term.contentWrite(strings.Repeat("row\n", 20))
	term.ScrollTranscript(4)
	out.Reset()
	term.contentWrite("buffered\n")
	term.ScrollTranscript(1)
	if !strings.Contains(out.String(), "↓ 新输出") || strings.Contains(out.String(), "buffered") {
		t.Fatalf("scrolled: %q", out.String())
	}
	out.Reset()
	term.ScrollTranscriptToBottom()
	term.ScrollTranscript(4)
	if strings.Contains(out.String(), "↓ 新输出") || !strings.Contains(out.String(), "buffered") {
		t.Fatalf("after End: %q", out.String())
	}
}

func TestToolDiff(t *testing.T) {
	for name, result := range map[string]string{
		"apply_patch": "--- a\n+++ b\n-old\n+one\n+two",
		"write_file":  "2 insertions(+), 1 deletion(-)",
		"edit_file":   "updated +2 -1",
	} {
		var out bytes.Buffer
		sp := NewStreamPrinter(NewTestTerminal(nil, &out, 80, 24, false), "en", false)
		sp.OnToolEnd(name, result, nil)
		if got := out.String(); !strings.Contains(got, "+2 -1") || strings.Contains(got, "old") {
			t.Fatalf("%s: %q", name, got)
		}
	}
}
