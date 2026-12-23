package ui

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestCleanTableResponsive(t *testing.T) {
	var md markdown
	input := "| **目录** | 占用 |\n| --- | ---: |\n| `缓存` | [12G](https://example.com) |\n| 空 | |"
	want := "目录: 缓存\n占用: 12G\n\n目录: 空\n占用:"
	if got := md.cleanPush(input, true, 40, true); StripANSI(got) != want || !strings.Contains(got, "\x1b]8;;https://example.com") {
		t.Fatalf("stacked table: %q", got)
	}
	if got := md.cleanPush(input, true, 80, false); !strings.Contains(got, "缓存   12G") || strings.Contains(got, "目录:") {
		t.Fatalf("aligned table: %q", got)
	}
	long := strings.Repeat("界", 50)
	got := md.cleanPush(strings.Replace(input, "缓存", long, 1), true, 60, false)
	if !strings.Contains(strings.ReplaceAll(got, "\n", ""), "目录: "+long) {
		t.Fatalf("lost content: %q", got)
	}
	for _, line := range strings.Split(got, "\n") {
		if DisplayWidth(line) > 60 || strings.HasSuffix(line, " ") {
			t.Fatalf("bad wrap: %q", line)
		}
	}
}

func TestCleanCopyArt(t *testing.T) {
	for _, width := range []int{40, 80, 139, 140, 141} {
		for _, color := range []bool{true, false} {
			for _, lang := range []string{"sh", "powershell"} {
				prefix := "curl https://example.org/"
				if lang == "powershell" {
					prefix = "powershell -NoProfile -Command Write-Output "
				}
				command := prefix + strings.Repeat("x", 140-len(prefix))
				var out bytes.Buffer
				term := NewTestTerminal(nil, &out, width, 24, color)
				sp := NewStreamPrinter(term, "en", true)
				for _, r := range "```" + lang + "\n" + command + "\n```\n" {
					sp.OnTextDelta(string(r))
				}
				sp.Flush()
				if got := StripANSI(out.String()); got != "─── "+lang+" ───\n"+command+"\n──────────────\n" {
					t.Fatalf("width %d: %q", width, got)
				}
				out.Reset()
				body := "Checking: " + strings.Repeat("a", 130)
				sp.OnThinkingDelta(body[:40])
				sp.OnThinkingDelta(body[40:])
				sp.OnThinkingDone(140, 3200*time.Millisecond)
				if got := StripANSI(out.String()); got != "▾ Thinking · 3.2s\n"+body+"\n" {
					t.Fatalf("thinking: %q", got)
				}
			}
		}
	}
}
func TestViewportEmitsContiguousSlice(t *testing.T) {
	var out bytes.Buffer
	term := NewTestTerminal(nil, &out, 40, 12, false)
	term.screenRows = 12
	term.dockHeight = 9
	term.transcript = &transcript{}
	s := strings.Repeat("A", 40) + strings.Repeat("B", 40) + strings.Repeat("C", 40) + strings.Repeat("D", 20)
	term.transcript.write([]byte(s + "\nx"))
	term.ScrollTranscript(1)
	if !strings.Contains(out.String(), s[40:120]) || strings.ContainsAny(StripANSI(out.String()), "AD") {
		t.Fatal(out.String())
	}
	out.Reset()
	term.contentWrite("deferred\n")
	if out.Len() != 0 {
		t.Fatal("history overwritten")
	}
	term.ScrollTranscriptToBottom()
	if !strings.Contains(out.String(), "deferred") {
		t.Fatal("End lost new content")
	}
}
func TestClipboardWire(t *testing.T) {
	var b bytes.Buffer
	s := "汉\t\r\n "
	if !safeClipboard(s) || !sendOSC(&b, s) || b.String() != "\x1b]52;c;"+base64.StdEncoding.EncodeToString([]byte(s))+"\a" {
		t.Fatal(b.String())
	}
	if safeClipboard("x\x1b[31m") || sendOSC(&b, strings.Repeat("a", 74001)) {
		t.Fatal("unsafe or oversized copy")
	}
}
