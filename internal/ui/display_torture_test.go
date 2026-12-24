package ui

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os/exec"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

var tortureWidths = []int{1, 20, 40, 58, 59, 60, 75, 76, 80, 89, 90, 119, 120, 160, 240}

func fitsGrid(t *testing.T, s string, w int) {
	t.Helper()
	if !utf8.ValidString(s) || DisplayWidth(s) > w {
		t.Fatalf("%d columns: %q", w, s)
	}
}

// Check physical soft wraps, not logical lines: hard-wrapping a command breaks copy and resize.
func checkRows(t *testing.T, s string, w int) {
	t.Helper()
	for _, line := range strings.Split(s, "\n") {
		text := StripANSI(line)
		if strings.TrimRight(text, " \t") != text || strings.ContainsAny(text, "│┃▎�\x1b") {
			t.Fatalf("impure: %q", line)
		}
		var styled, link bool
		for _, seq := range terminalSeq.FindAllString(line, -1) {
			if strings.HasSuffix(seq, "m") {
				styled = seq != "\x1b[0m" && seq != "\x1b[m"
			}
			if strings.HasPrefix(seq, "\x1b]8;") {
				link = seq != "\x1b]8;;\x1b\\" && seq != "\x1b]8;;\a"
			}
		}
		if styled || link {
			t.Fatalf("leaked style: %q", line)
		}
		run, starts := visualRuns(line, w)
		want := text
		if w == 1 {
			var b strings.Builder
			g := uniseg.NewGraphemes(text)
			for g.Next() {
				if g.Width() > 1 {
					b.WriteString("…")
				} else {
					b.WriteString(g.Str())
				}
			}
			want = b.String()
		}
		if StripANSI(run) != want {
			t.Fatalf("lost content: %q", run)
		}
		for i, r := range starts {
			end := len(run)
			if i+1 < len(starts) {
				end = starts[i+1].at
			}
			segment := run[r.at:end]
			fitsGrid(t, segment, w)
		}
	}
}

func TestDisplayTortureGrid(t *testing.T) {
	for _, w := range tortureWidths {
		for _, color := range []bool{false, true} {
			t.Run(fmt.Sprint(w, "/", color), func(t *testing.T) {
				long := strings.Repeat("项目🚀é", 38)
				for _, theme := range []string{"edge", "sigil"} {
					banner := RenderBanner(BannerInfo{Width: w, Theme: theme, Workspace: long, Model: long, Provider: long, Configured: true}, color)
					if !strings.Contains(StripANSI(banner), "L") {
						t.Fatal("missing brand")
					}
					for _, line := range strings.Split(banner, "\n") {
						fitsGrid(t, line, w)
					}
				}
				task := TaskProgress(3, 9, long)
				fitsGrid(t, dockStatus(task, "就绪 ready", w, color), w)
				var out bytes.Buffer
				term := NewTestTerminal(nil, &out, w, 24, color)
				term.screenRows = 24
				term.SetTaskProgress(task)
				d := promptDock{t: term, lang: "en"}
				if err := d.renderWithHint([]rune("abc"), 3, nil, 0, w, 24, ""); err != nil {
					t.Fatal(err)
				}
				if w == 1 {
					fitsGrid(t, StripANSI(out.String()), w)
				} else {
					if len(d.lines) < 3 || !strings.Contains(StripANSI(d.lines[len(d.lines)-1]), "3") {
						t.Fatalf("task lost %q", d.lines)
					}
					for _, line := range d.lines {
						fitsGrid(t, line, w-1)
					}
				}
				term.screenRows = 0
				out.Reset()
				sp := NewStreamPrinter(term, "en", true)
				for _, r := range "**A****B**\n170G\t.  " {
					sp.OnThinkingDelta(string(r))
				}
				sp.OnThinkingDone(0, time.Second)
				sp.OnTextDelta("---\n> 引用 `code`  \n>\n```sh\nprintf ok  \n```\n")
				tags := []string{"NOTE", "TIP", "IMPORTANT", "WARNING", "CAUTION"}
				for _, tag := range tags {
					sp.OnTextDelta("> [!" + tag + "] **内容**\n")
				}
				sp.Flush()
				got := out.String()
				checkRows(t, got, w)
				for _, want := range append(tags, "A\nB\n170G  .\n"+strings.Repeat(" ", min(2, max(0, w-2)))+strings.Repeat("─", min(6, max(1, w-2))), "引用 code", "printf ok\n") {
					if strings.Count(StripANSI(got), want) != 1 {
						t.Fatalf("missing %s: %q", want, got)
					}
				}
			})
		}
	}
}

func TestDisplayTortureTables(t *testing.T) {
	src := "| **数据** | 数量 |\n|---|---:|\n| `a|b|c` | 2 |\n|中🚀A|12345|\n"
	wide := "|列1|列2|列3|列4|列5|列6|列7|列8|\n" + strings.Repeat("|---", 8) + "|\n" + strings.Repeat("|中🚀abcdef", 8) + "|\n"
	for _, w := range tortureWidths {
		var md markdown
		got := md.cleanPush(src, true, w, true)
		checkRows(t, got, w)
		want := "数据: a|b|c\n数量: 2\n\n数据: 中🚀A\n数量: 12345\n"
		if w >= 60 {
			want = "数据    数量\n──────────────\na|b|c      2\n中🚀A  12345\n"
		}
		if StripANSI(got) != want {
			t.Fatalf("width=%d: %q", w, StripANSI(got))
		}
		got = md.cleanPush(wide, true, w, true)
		checkRows(t, got, w)
		text := StripANSI(got)
		if strings.Count(text, "中🚀abcdef") != 8 || strings.Contains(text, "|") || strings.Contains(text, "列8: ") != (w < 96) {
			t.Fatalf("width=%d: %q", w, text)
		}
	}
}

func TestDisplayTortureStream(t *testing.T) {
	src := strings.Repeat("## 标题🚀\n**粗体含 `code`**   \n> 引用\n- 列表\n|中文|数字|\n|---|---:|\n|`a|b|c`|123|\n```sh\nprintf '%s' 完整\n```\n", 20) + "结尾🧪"
	for _, w := range []int{40, 80, 160} {
		for _, density := range []string{"rich", "plain"} {
			var want string
			for mode := range 4 {
				rng := rand.New(rand.NewSource(17))
				var out bytes.Buffer
				sp := NewStreamPrinter(NewTestTerminal(nil, &out, w, 24, true), "en", false)
				sp.density = density
				for s := src; s != ""; {
					n := len(s)
					switch mode {
					case 1:
						n = 1
					case 2:
						_, n = utf8.DecodeRuneInString(s)
					case 3:
						n = min(n, 1+rng.Intn(11))
					}
					sp.OnTextDelta(s[:n])
					s = s[n:]
				}
				sp.Flush()
				sp.Flush()
				got := out.String()
				if mode == 0 {
					want = got
				}
				if got != want || !utf8.ValidString(got) {
					t.Fatalf("%s mode %d, width %d: stream differs", density, mode, w)
				}
				if density == "plain" {
					if got != src {
						t.Fatal("plain mutated")
					}
					continue
				}
				checkRows(t, got, w)
				text := StripANSI(got)
				for _, fragment := range []string{"标题🚀", "粗体含 code", "引用", "列表", "a|b|c", "printf '%s' 完整"} {
					if strings.Count(text, fragment) != 20 {
						t.Fatal(fragment)
					}
				}
				if strings.ContainsAny(text, "`*#") || !strings.HasSuffix(text, "结尾🧪") {
					t.Fatal("residual markup or truncated tail")
				}
			}
		}
	}
}

func TestDisplayTortureTools(t *testing.T) {
	var out bytes.Buffer
	sp := NewStreamPrinter(NewTestTerminal(nil, &out, 120, 24, true), "en", false)
	sp.SetCollapseTools(true)
	sp.OnToolStart("shell", "hidden")
	sp.OnToolEnd("shell", "170G\t.\nPermission denied", nil)
	sp.OnToolEnd("edit_file", "file.go +2 -1", nil)
	sp.Flush()
	if got := StripANSI(out.String()); !strings.HasPrefix(got, "! ") || strings.Contains(got, "hidden") || !strings.Contains(got, "+2 -1") || !strings.Contains(got, "/verbose") {
		t.Fatal(got)
	}
	out.Reset()
	sp.SetCollapseTools(false)
	path := "/路径/" + strings.Repeat("abc", 800)
	sp.OnToolStart("shell", "cmd-a")
	sp.OnToolStart("read_file", path)
	sp.OnToolStart("shell", "cmd-b")
	sp.OnToolEnd("read_file", "ok-a", nil)
	sp.OnToolEnd("shell", "170G\t.\nPermission denied", nil)
	sp.OnToolEnd("shell", "", errors.New("denied"))
	sp.OnToolStart("apply_patch", path)
	sp.OnToolEnd("apply_patch", "--- a\n+++ b\n-old\n+new\n+next", nil)
	raw := out.String()
	checkRows(t, raw, 20)
	text := StripANSI(raw)
	for _, want := range []string{path, "ok-a", "✓", "cmd-a", "170G  .", "!", "cmd-b", "✗", "denied", path, "+2 -1"} {
		var ok bool
		_, text, ok = strings.Cut(text, want)
		if !ok {
			t.Fatalf("missing or mispaired %s", want)
		}
	}
	for mark, idx := range map[string]int{"!": 8, "✓": 7} {
		if !strings.Contains(raw, strings.TrimSuffix(paint("[ "+mark, idx, true), "\x1b[0m")) {
			t.Fatal(mark)
		}
	}
	if !strings.Contains(raw, styledTint("✗", errorBadge, true, "1;", "1;")) {
		t.Fatal("error color")
	}
}

func TestDisplayTortureCopyAndLinks(t *testing.T) {
	for _, url := range []string{"file:///目录/", "https://example.org/"} {
		url += strings.Repeat("a", 240)
		got := renderCleanInline("[中文👩‍💻]("+url+")", true)
		if !strings.Contains(got, "\x1b]8;;"+url) || DisplayWidth(got) != 6 || DisplayWidth("170G\t.") != 7 {
			t.Fatal(got)
		}
		if retained := displayRuns(got); retained != got {
			t.Fatalf("link lost on repaint: %q", retained)
		}
		checkRows(t, got, 2)
		_, rows := visualRuns(got, 2)
		if len(rows) != 3 || !strings.Contains(rows[1].style, url) {
			t.Fatal("lost link on scroll")
		}
	}
	cmd := "printf '%s' \\\n  '" + strings.Repeat("x", 220) + "'"
	var md markdown
	got := md.cleanPush("```sh\n"+cmd+"\n```\n", true, 20, true)
	checkRows(t, got, 20)
	lines := strings.Split(StripANSI(got), "\n")
	copy := strings.Join(lines[1:len(lines)-2], "\n")
	if copy != cmd {
		t.Fatalf("broken command: %q", copy)
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		b, err := exec.Command(sh, "-c", copy).Output()
		if err != nil || string(b) != strings.Repeat("x", 220) {
			t.Fatalf("copy failed: %s %v", b, err)
		}
	}
}

func TestDisplayTorturePicker(t *testing.T) {
	items := []SelectItem{{Label: "模型👩‍💻", Description: "当前", Search: "host.example"}, {Label: "ASCII", Description: "备选", Search: "host.example"}}
	for _, w := range tortureWidths {
		term := NewTestTerminal(nil, nil, w, 24, true)
		col := selectLabelColumn(items, w)
		position := -1
		for i, it := range items {
			row := StripANSI(term.formatSelectRow(it, i == 0, col, w))
			fitsGrid(t, row, w)
			if w == 1 {
				continue
			}
			prefix, _, ok := strings.Cut(row, it.Description)
			if !ok || strings.Contains(row, it.Search) || !strings.HasPrefix(row, []string{"› ", "  "}[i]) {
				t.Fatal(row)
			}
			if i == 0 {
				position = DisplayWidth(prefix)
			} else if position != DisplayWidth(prefix) {
				t.Fatal(row)
			}
		}
	}
}
