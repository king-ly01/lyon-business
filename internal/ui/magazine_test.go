package ui

import (
	"strings"
	"testing"
)

func TestTranscriptReflowsLogicalProse(t *testing.T) {
	term := NewTestTerminal(nil, &strings.Builder{}, 24, 15, false)
	term.screenRows, term.transcript = 15, &transcript{}
	sp := NewStreamPrinter(term, "en", false)
	line := strings.Repeat("方案", 20)
	sp.OnTextDelta(line + "\n")
	sp.Flush()
	tr := term.transcript
	if len(tr.lines) != 1 || tr.lines[0] != "  "+line {
		t.Fatal(tr.lines)
	}
	for width, want := range map[int]int{24: 4, 100: 1, 20: 5} {
		if ends, _, _ := tr.layoutLocked(width); ends[0] != want {
			t.Errorf("%d cols: %d vs %d", width, ends[0], want)
		}
	}
}

func TestReadingMargins(t *testing.T) {
	var m markdown
	src := "# Title\n1. 标题：\n    - abcdefghijkl\n      - x\n***\n> quote\n```\nx\n```"
	want := "  Title\n  1. 标题：\n      • abcdefgh\n        ijkl\n        ◦ x\n  ──────\n  quote\n──────────────\nx\n──────────────"
	for _, color := range []bool{false, true} {
		if got := StripANSI(m.cleanPush(src, true, 16, color)); got != want {
			t.Fatalf("%q", got)
		}
	}
	var out string
	for _, part := range []string{"start **bo", "ld** `co", "de` [label](ht", "tps://example.com)"} {
		out += m.cleanPush(part, false, 50, true)
		if !strings.Contains(out, "start") || strings.ContainsAny(StripANSI(out), "*`[") {
			t.Fatal(out)
		}
	}
	out += m.cleanPush("", true, 50, true)
	if StripANSI(out) != "  start bold code label" {
		t.Fatal(out)
	}
}
