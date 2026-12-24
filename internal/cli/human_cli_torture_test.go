//go:build linux

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/ui"
	"github.com/rivo/uniseg"
	"golang.org/x/sys/unix"
)

// A primary-screen VT with scrollback. Keep hard rows (CRLF) distinct from
// soft wraps; only the latter form a logical line when the viewport changes.
type humanRow struct {
	cells []string
	soft  bool
}
type humanVT struct {
	t          *testing.T
	master     *os.File
	rows       []humanRow
	x, y, cols int
	nowrap     bool
}

func (v *humanVT) down(soft bool) {
	v.rows[v.y].soft = soft
	v.y++
	if v.y == len(v.rows) {
		v.rows = append(v.rows, humanRow{})
	}
}
func (v *humanVT) put(text string) {
	g := uniseg.NewGraphemes(text)
	for g.Next() {
		w := g.Width()
		if strings.Contains("●·✓›─", g.Str()) {
			w = 2
		} // wide ambiguous glyphs
		if w == 0 {
			continue
		}
		if v.x+w > v.cols {
			if v.nowrap {
				v.x = v.cols - w
			} else {
				v.down(true)
				v.x = 0
			}
		}
		r := &v.rows[v.y]
		for len(r.cells) < v.x+w {
			r.cells = append(r.cells, " ")
		}
		r.cells[v.x] = g.Str()
		clear(r.cells[v.x+1 : v.x+w])
		v.x += w
	}
}
func (v *humanVT) paint(s string) {
	for len(s) > 0 {
		switch s[0] {
		case '\r':
			v.x = 0
		case '\n':
			v.down(false)
		case '\x1b':
			if strings.HasPrefix(s, "\x1b]") {
				i := strings.IndexAny(s[2:], "\a\x1b") + 2
				if i < 2 {
					v.t.Fatal("unfinished OSC")
				}
				if s[i] == 27 {
					i++
				}
				s = s[i+1:]
				continue
			}
			if !strings.HasPrefix(s, "\x1b[") {
				v.t.Fatalf("unexpected escape %q", s[:min(12, len(s))])
			}
			i := 2
			for i < len(s) && s[i] < 0x40 {
				i++
			}
			if i == len(s) {
				v.t.Fatal("unfinished CSI")
			}
			arg := s[2:i]
			n, _ := strconv.Atoi(arg)
			n = max(1, n)
			switch s[i] {
			case 'A':
				v.y = max(max(0, len(v.rows)-32), v.y-n)
			case 'B':
				v.y = min(len(v.rows)-1, v.y+n)
			case 'C':
				v.x = min(v.cols-1, v.x+n)
			case 'D':
				v.x = max(0, v.x-n)
			case 'K', 'J':
				if arg == "2" {
					v.rows[v.y] = humanRow{}
				} else {
					r := &v.rows[v.y]
					r.cells = r.cells[:min(len(r.cells), v.x)]
					r.soft = false
				}
				if s[i] == 'J' {
					clear(v.rows[v.y+1:])
				}
			case 'h', 'l':
				if arg == "?7" {
					v.nowrap = s[i] == 'l'
				}
				if arg == "?1049" {
					v.t.Fatal("inline entered alternate screen")
				}
			case 'm':
			default:
				v.t.Fatalf("unsupported CSI %q", s[:i+1])
			}
			s = s[i:]
		default:
			n := strings.IndexAny(s, "\r\n\x1b")
			if n < 0 {
				n = len(s)
			}
			v.put(s[:n])
			s = s[n:]
			continue
		}
		s = s[1:]
	}
	if v.nowrap {
		v.t.Fatal("DECAWM left off")
	}
}
func (v *humanVT) resize(cols int) {
	// Reflow soft lines, not clipped hard rows. Preserve the editing cursor.
	old, cy, cx := v.rows, v.y, v.x
	v.cols = cols
	v.rows = []humanRow{{}}
	v.y, v.x = 0, 0
	for i, row := range old {
		if i > 0 && !old[i-1].soft {
			v.down(false)
			v.x = 0
		}
		v.nowrap = !row.soft && (i == 0 || !old[i-1].soft)
		v.put(strings.Join(row.cells, ""))
	}
	v.nowrap = false
	v.y = len(v.rows) - (len(old) - cy)
	v.x = min(cx, cols-1)
	if err := unix.IoctlSetWinsize(int(v.master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(cols), Row: 32}); err != nil {
		v.t.Fatal(err)
	}
}
func (v *humanVT) copyText() string { return copyRows(v.rows) }

// In inline mode the host, not the CLI, handles scrollback and selection.
func (v *humanVT) pageUp(offset int) string {
	end := max(0, len(v.rows)-offset)
	return copyRows(v.rows[max(0, end-32):end])
}

func copyRows(rows []humanRow) string {
	var b strings.Builder
	for _, r := range rows {
		b.WriteString(strings.Join(r.cells, ""))
		if !r.soft {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// Read through a complete burst, not just the first PTY packet containing a
// marker: a packet can end inside a grapheme or a cursor movement.
func (v *humanVT) read(wait time.Duration, marker string) string {
	v.t.Helper()
	deadline := time.Now().Add(wait)
	var out strings.Builder
	buf := make([]byte, 32768)
	for {
		ms := int(time.Until(deadline).Milliseconds())
		if ms <= 0 {
			break
		}
		if marker != "" && strings.Contains(ui.StripANSI(out.String()), marker) {
			ms = min(ms, 25)
		}
		n, err := unix.Poll([]unix.PollFd{{Fd: int32(v.master.Fd()), Events: unix.POLLIN}}, ms)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			v.t.Fatal(err)
		}
		if n == 0 {
			break
		}
		count, err := v.master.Read(buf)
		if err != nil {
			v.t.Fatalf("%v: %s", err, out.String())
		}
		out.Write(buf[:count])
	}
	raw := out.String()
	v.paint(raw)
	if marker != "" && !strings.Contains(ui.StripANSI(raw), marker) {
		v.t.Fatalf("waiting for %q: %q", marker, raw[max(0, len(raw)-500):])
	}
	return raw
}
func (v *humanVT) send(keys, marker string) string {
	v.t.Helper()
	if _, err := v.master.WriteString(keys); err != nil {
		v.t.Fatal(err)
	}
	return v.read(4*time.Second, marker)
}

const taskDone = "[2/2] ✓"

func (v *humanVT) dock() {
	v.t.Helper()
	text := v.copyText()
	if strings.Count(text, taskDone) != 0 || strings.Count(text, "\n› ")-strings.Count(text, "\n› /") != 1 || strings.Count(text, "──") < 1 {
		v.t.Fatalf("dirty dock: %q", text[max(0, len(text)-700):])
	}

	status := strings.Join(v.rows[v.y+1].cells, "")
	if strings.Contains(status, "  ") || strings.HasSuffix(status, " ") || ui.DisplayWidth(status) > v.cols-2 {
		v.t.Fatalf("padded status: %q", status)
	}
}

func TestHumanCLITorture(t *testing.T) {
	if os.Getenv("LYON_TEST_DISPLAY_CHILD") == "yes" {
		os.Exit(Main([]string{"inline"}))
	}
	// This torture suite exercises the legacy unpinned inline VT fallback;
	// primary-screen DECSTBM pinned dock is verified by TestDisplayPTY and the external VT100 suite.
	t.Setenv("LYON_PINNED_DOCK", "0")
	ws, _, _ := setupEnv(t, "en")
	if err := os.WriteFile(ws+"/note.txt", []byte("permission denied: incomplete check"), 0600); err != nil {
		t.Fatal(err)
	}
	tools := []model.ToolCall{toolCall("a", "read_file", `{"path":"note.txt"}`), toolCall("b", "list_dir", `{"path":"."}`)}
	tasks := []model.ToolCall{toolCall("c", "update_tasks", `{"todos":[{"content":"one","status":"completed"},{"content":"two","status":"completed"}]}`)}
	resume := make(chan struct{}, 1)
	t.Cleanup(func() { close(resume) })
	stream := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, delta := range []any{sseDelta("", "plan", nil), sseDelta("STREAM-START\n\n| key | value |\n|---|---|\n| `a|b` | 中文 👩‍💻 |\n\n```go\nprintln(42)\n```\n\n", "", nil)} {
			b, _ := json.Marshal(delta)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		w.(http.Flusher).Flush()
		select {
		case <-resume:
		case <-r.Context().Done():
			return
		}
		var parts []string
		for i := range 80 {
			parts = append(parts, fmt.Sprintf("BODY%03d 中文🙂\n\n", i))
		}
		writeSSEStream(w, nil, append(parts, "STREAM-END"), nil, nil)
	}
	models := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":"model-alpha"},{"id":"model-beta"}]}`)
	}
	srv := newCLIChatServer(t, sseHandler("", "", tools), sseHandler("", "", tasks), stream, models, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		b, _ := json.Marshal(sseDelta("INTERRUPT-ME\n\n", "", nil))
		fmt.Fprintf(w, "data: %s\n\n", b)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	configureProfile(t, srv.URL(), "gpt-4o")
	v := &humanVT{t: t, master: startDisplayPTY(t, ws, "TestHumanCLITorture", 120), cols: 120, rows: []humanRow{{}}}
	v.send("", "› ")
	raw := v.send("inspect\r", "STREAM-START")
	v.resize(72)
	resume <- struct{}{}
	raw += v.send("", "STREAM-END")
	if idx := strings.LastIndex(raw, "STREAM-END"); idx >= 0 && !strings.Contains(ui.StripANSI(raw[idx:]), "ready") {
		raw += v.send("", "ready")
	}
	if idx := strings.LastIndex(raw, "STREAM-END"); idx >= 0 && strings.Contains(ui.StripANSI(raw[idx:]), taskDone) {
		t.Errorf("completed checklist %q lingered after turn finished", taskDone)
	}
	for _, part := range []string{"Checks completed: 3", "1 partial", "\x1b[38;5;222m!", "a|b", "中文", "👩‍💻", "println(42)", "STREAM-END"} {
		if !strings.Contains(raw, part) && !strings.Contains(ui.StripANSI(raw), part) {
			t.Errorf("missing %q", part)
		}
	}
	// Let any queued foreground completion notification settle before zooming.
	v.read(160*time.Millisecond, "")
	v.dock()
	text := v.copyText()
	start := strings.Index(text, "STREAM-START")
	end := strings.Index(text, "STREAM-END")
	if start < 0 || end <= start {
		t.Fatal("missing scrollback bounds")
	}
	body := text[start : end+len("STREAM-END")]
	for i := range 80 {
		if strings.Count(body, fmt.Sprintf("BODY%03d", i)) != 1 {
			t.Fatalf("lost/duplicate reply row %d", i)
		}
	}
	if strings.Contains(v.pageUp(0), "BODY000") || !strings.Contains(v.pageUp(0), "BODY079") {
		t.Fatal("unexpected live viewport")
	}
	var pages string
	for offset := 32; offset < len(v.rows); offset += 32 {
		pages = v.pageUp(offset) + pages
	}
	if !strings.Contains(pages, "BODY000") || !strings.Contains(pages, "BODY040") {
		t.Fatal("missing scrollback pages")
	}
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimRight(line, " \t") != line {
			t.Fatalf("dirty copy %q", line)
		}
	}
	for _, group := range []struct {
		name   string
		widths []int
		delay  time.Duration
	}{
		{"rapid", []int{71, 69, 66, 62, 56, 50}, 12 * time.Millisecond},
		{"slow", []int{51, 52, 53, 54}, 220 * time.Millisecond},
		{"zigzag", []int{240, 60, 240, 48, 180, 95}, 65 * time.Millisecond},
	} {
		var frames string
		for _, width := range group.widths {
			v.resize(width)
			frames += v.read(group.delay, "")
			if strings.Contains(frames, "gpt-4o") {
				t.Fatalf("%s: painted during zoom %q", group.name, frames)
			}
		}
		if group.delay < 100*time.Millisecond {
			frames += v.read(120*time.Millisecond, "")
		}
		if strings.Count(frames, "\x1b[?2026h") != 1 || strings.Count(frames, "\x1b[?2026l") != 1 || strings.Contains(v.copyText(), "›") || strings.Contains(v.copyText(), taskDone) {
			t.Fatalf("%s erase %q", group.name, frames)
		}
		frames += v.send("", "gpt-4o")
		if strings.Count(ui.StripANSI(frames), "gpt-4o") < 1 || !strings.Contains(v.copyText(), body) {
			t.Fatalf("%s: redraw or body", group.name)
		}
		v.dock()
	}
	v.resize(100)
	if erase := v.read(100*time.Millisecond, ""); !strings.Contains(erase, "\x1b[?2026l") {
		t.Fatalf("no immediate flush %q", erase)
	}
	v.send("/", "/help")
	v.resize(88)
	v.send("", "/help")
	v.send("\x1b", "gpt-4o")
	v.send("\x15", "gpt-4o")
	for _, panel := range []struct {
		command, marker string
		width           int
	}{{"/model", "model-alpha", 82}, {"/permissions", "Project", 98}} {
		v.send(panel.command+"\r", panel.marker)
		v.resize(panel.width)
		v.send("", panel.marker)
		v.send("\x1b", "gpt-4o")
		v.dock()
	}
	v.send("\x1b[200~中文👩‍💻!\nsecond\x1b[201~", "second")
	if !strings.Contains(v.copyText(), "中文👩‍💻!") {
		t.Fatal("lost multiline paste")
	}
	v.send("\x05\x15", "gpt-4o")
	v.send("中文👩‍💻!", "中文👩‍💻!")
	v.send("\x1b[D\x7f", "中文!")
	v.send("\x1b[D\x1b[C\x1b[3~", "gpt-4o")
	if !strings.HasSuffix(strings.Join(v.rows[v.y].cells, ""), "中文") {
		t.Fatal("delete or cursor motion")
	}
	v.send("\x03", "saved to history")
	v.send("\x1b[A", "中文")
	v.send("\x1b[B", "gpt-4o")
	if strings.Contains(strings.Join(v.rows[v.y].cells, ""), "中文") {
		t.Fatal("history down")
	}
	v.send("/verbose\r", "Tool details expanded")
	v.send("/verbose\r", "Tool details collapsed")
	v.send("pause\r", "INTERRUPT-ME")
	v.send("keep我\x03", "› keep我")
	v.dock()
	if !strings.Contains(v.copyText(), body) {
		t.Fatal("lost scrollback")
	}
}
