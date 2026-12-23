package ui

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestThinkingAndErrorPalette(t *testing.T) {
	for _, tc := range []struct {
		mode, term, ct, header, rail, body, badge, text string
	}{
		{"truecolor", "xterm-256color", "truecolor", "38;2;96;165;250", "38;2;100;116;139", "3;38;2;148;163;184", "1;38;2;220;38;38", "38;2;239;68;68"},
		{"256", "xterm-256color", "", "38;5;68", "38;5;67", "3;38;5;103", "1;38;5;203", "38;5;203"},
		{"ansi", "xterm", "", "36", "36", "2;3;36", "1;31", "31"},
		{"plain", "xterm-256color", "24bit", "", "", "", "", ""},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Setenv("WT_SESSION", "")
			t.Setenv("COLORTERM", tc.ct)
			t.Setenv("TERM", tc.term)
			color := tc.mode != "plain"
			style := func(code, s string) string {
				if !color {
					return s
				}
				return "\x1b[" + code + "m" + s + "\x1b[0m"
			}
			var out bytes.Buffer
			term := NewTestTerminal(nil, &out, 40, 24, color)
			term.SetCopyMode(false) // Classic palette includes the thinking rail.
			sp := NewStreamPrinter(term, "en", true)
			first := strings.Repeat("a", 35)
			sp.OnThinkingDelta(first + "界\nnext")
			sp.OnThinkingDone(40, time.Second)
			want := style(tc.header, "▾ Thinking · 1.0s") + "\n"
			for _, s := range []string{first, "界", "next"} {
				want += style(tc.rail, "  │ ") + style(tc.body, s) + "\n"
			}
			if got := out.String(); got != want {
				t.Fatalf("expanded: got %q want %q", got, want)
			}
			out.Reset()
			sp = NewStreamPrinter(term, "en", false)
			sp.OnThinkingDone(6, time.Second)
			if got := out.String(); got != style(tc.header, "▸ Thinking · 1.0s")+"\n" {
				t.Fatalf("collapsed: %q", got)
			}
			out.Reset()
			want = style(tc.badge, "✗") + " " + style(tc.text, "shell: denied")
			if got := RenderError("shell: denied", 40, color); got != want {
				t.Fatalf("single-line: %q", got)
			}
			sp.OnToolEnd("shell", "", errors.New("denied\r\nmore"))
			got := out.String()
			if !strings.HasPrefix(got, want) || !strings.HasSuffix(got, style(tc.text, "more")+"\n") || StripANSI(got) != "✗ shell: denied\n  │ more\n" || (!color && strings.Contains(got, "\x1b")) {
				t.Fatalf("tool error: %q", got)
			}
		})
	}
}
