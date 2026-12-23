package ui

import (
	"fmt"
	"github.com/rivo/uniseg"
	"io"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	// TranscriptMaxLines bounds the alternate-screen scrollback by logical
	// lines so a long session never grows without limit.
	TranscriptMaxLines = 20000
	// TranscriptMaxBytes bounds the same buffer by bytes (16 MiB).
	TranscriptMaxBytes = 16 << 20
)

// transcript is a bounded ring of plain-text lines captured from the
// alternate screen. It is cleared by /clear and on LeaveScreen.
type transcript struct {
	mu                       sync.Mutex
	lines                    []string
	bytes                    int
	base, anchor, anchorByte int
	partial                  string // current line without its terminator
	scroll                   int    // lines above the bottom the view is offset by; 0 = live
}

func (tr *transcript) reset() {
	tr.mu.Lock()
	tr.base, tr.anchor, tr.anchorByte = 0, 0, 0
	tr.lines, tr.bytes, tr.partial, tr.scroll = nil, 0, "", 0
	tr.mu.Unlock()
}

func (tr *transcript) write(p []byte) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for len(p) > 0 {
		i := indexByte(p, '\n')
		if i < 0 {
			tr.appendPartial(string(p))
			return
		}
		tr.appendPartial(string(p[:i]))
		tr.flushLine()
		p = p[i+1:]
	}
}

func (tr *transcript) appendPartial(s string) {
	if len(tr.partial)+len(s) > TranscriptMaxBytes {
		s = s[:max(0, TranscriptMaxBytes-len(tr.partial))]
	}
	tr.partial += s
}

func (tr *transcript) flushLine() {
	line := strings.TrimRight(tr.partial, "\r")
	tr.partial = ""
	tr.lines = append(tr.lines, line)
	tr.bytes += len(line) + 1
	for len(tr.lines) > TranscriptMaxLines || tr.bytes > TranscriptMaxBytes {
		if len(tr.lines) == 0 {
			break
		}
		tr.bytes -= len(tr.lines[0]) + 1
		tr.lines[0] = ""
		tr.lines = tr.lines[1:]
		tr.base++

	}
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

// view returns the lines visible when scrolled up by tr.scroll lines from
// the bottom: the last (rows) lines ending scroll lines above the end.
func (tr *transcript) view(rows int) (lines []string, scroll, maxScroll int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	maxScroll = max(0, len(tr.lines)-rows)
	tr.scroll = min(max(tr.scroll, 0), maxScroll)
	end := len(tr.lines) - tr.scroll
	start := max(0, end-rows)
	return append([]string(nil), tr.lines[start:end]...), tr.scroll, maxScroll
}

// TranscriptWriter captures plain-text lines written to the alternate screen
// into t's transcript buffer while passing every byte through unchanged.
type TranscriptWriter struct {
	t *Terminal
	w io.Writer
}

func NewTranscriptWriter(t *Terminal, w io.Writer) *TranscriptWriter {
	return &TranscriptWriter{t: t, w: w}
}

func (tw *TranscriptWriter) Write(p []byte) (int, error) {
	if tw.t == nil {
		return tw.w.Write(p)
	}
	tw.t.writeMu.Lock()
	defer tw.t.writeMu.Unlock()
	if tw.t.record(string(p)) {
		return len(p), nil
	}
	return tw.w.Write(p)
}

// Only trusted SGR survives in retained display runs; cursor and OSC sequences
// are never replayed. Terminal controls and spinner writes use the raw sink.
var terminalSeq = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|.)`)

func displayRuns(s string) string {
	s = terminalSeq.ReplaceAllStringFunc(s, func(v string) string {
		if len(v) >= 3 && v[1] == '[' && v[len(v)-1] == 'm' && strings.Trim(v[2:len(v)-1], "0123456789;:") == "" {
			return v
		}
		return ""
	})
	return strings.Map(func(r rune) rune {
		if (r < 32 || r >= 127 && r < 160) && r != 27 && r != '\t' && r != '\n' {
			return -1
		}
		return r
	}, s)
}
func (t *Terminal) record(s string) bool {
	t.stateMu.Lock()
	tr := t.transcript
	active := t.screenRows != 0
	t.stateMu.Unlock()
	if !active || tr == nil {
		return false
	}
	tr.write([]byte(displayRuns(s)))
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.scroll != 0
}
func (t *Terminal) contentWrite(s string) {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if !t.record(s) {
		_, _ = io.WriteString(t.out, s)
	}
}

// InAltScreen reports whether the alternate screen is currently active.
func (t *Terminal) InAltScreen() bool {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	return t.screenRows != 0
}

// ScrollTranscript moves the alternate-screen view by delta lines (positive
// scrolls up into history) and repaints. It is a no-op in inline mode.
func (t *Terminal) ScrollTranscript(delta int) {
	t.paintViewport(delta, false)
}
func (t *Terminal) ScrollTranscriptToBottom() { t.paintViewport(0, true) }
func (t *Terminal) ReflowTranscript()         { t.paintViewport(0, false) }
func (t *Terminal) reservedRows() int {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	if t.dockHeight > 0 {
		return t.dockHeight
	}
	return dockRows
}

type rowStart struct {
	at    int
	style string
}

// Continuation offsets are transient. Emit an intersecting logical line as
// one run so DECAWM, rather than cursor positioning, creates its soft wraps.
func visualRuns(line string, w int) (string, []rowStart) {
	w = max(1, w)
	rows := []rowStart{{}}
	col := 0
	style := ""
	var b strings.Builder
	for len(line) > 0 {
		if line[0] == 27 {
			n := strings.IndexByte(line, 'm')
			if n < 0 {
				line = line[1:]
				continue
			}
			seq := line[:n+1]
			b.WriteString(seq)
			if seq == "\x1b[0m" || seq == "\x1b[m" {
				style = ""
			} else {
				style += seq
			}
			line = line[n+1:]
			continue
		}
		n := strings.IndexByte(line, 27)
		if n < 0 {
			n = len(line)
		}
		part := line[:n]
		line = line[n:]
		g := uniseg.NewGraphemes(part)
		for g.Next() {
			text := g.Str()
			size := g.Width()
			if text == "\t" {
				size = min(w, 8-col%8)
				text = strings.Repeat(" ", size)
			}
			if col > 0 && size > 0 && col+size > w {
				rows = append(rows, rowStart{b.Len(), style})
				col = 0
			}
			b.WriteString(text)
			col += min(w, size)
		}
	}
	return b.String(), rows
}
func (t *Terminal) paintViewport(delta int, toBottom bool) {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	cols, rows := t.Size()
	h := rows - t.reservedRows()
	t.stateMu.Lock()
	tr := t.transcript
	active := t.screenRows != 0
	if active {
		t.screenRows = rows
	}
	t.stateMu.Unlock()
	if tr == nil || !active || h <= 0 {
		return
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if toBottom && tr.scroll == 0 {
		return
	}
	lines := make([]string, len(tr.lines)+1)
	copy(lines, tr.lines)
	lines[len(lines)-1] = tr.partial
	ends := make([]int, len(lines))
	total := 0
	anchorRow := 0
	for i, line := range lines {
		var starts []rowStart
		if len(line) >= cols || strings.ContainsAny(line, "\t\x1b") || !utf8.ValidString(line) {
			_, starts = visualRuns(line, cols)
		}
		if tr.anchor == tr.base+i {
			anchorRow = total
			for k, st := range starts {
				if st.at <= tr.anchorByte {
					anchorRow = total + k
				}
			}
		}
		total += max(1, len(starts))
		ends[i] = total
	}
	top := max(0, total-h)
	if tr.scroll > 0 && !toBottom {
		top = anchorRow
	}
	top = min(max(0, top-delta), max(0, total-h))
	tr.scroll = max(0, total-h-top)
	visible := h
	if tr.scroll > 0 && h > 1 {
		visible--
	}
	var b strings.Builder
	b.WriteString(contentRegion(h))
	for i := 1; i <= h; i++ {
		fmt.Fprintf(&b, "\x1b[%d;1H\x1b[2K", i)
	}
	start := 0
	for i, end := range ends {
		if start >= top+visible {
			break
		}
		if end > top {
			line, starts := visualRuns(lines[i], cols)
			a := max(0, top-start)
			z := min(end-start, top+visible-start)
			stop := len(line)
			if z < len(starts) {
				stop = starts[z].at
			}
			if start+a == top {
				tr.anchor = tr.base + i
				tr.anchorByte = starts[a].at
			}
			fmt.Fprintf(&b, "\x1b[%d;1H", 1+start+a-top)
			b.WriteString(starts[a].style)
			b.WriteString(line[starts[a].at:stop])
			b.WriteString("\x1b[0m")
		}
		start = end
	}
	if visible < h {
		fmt.Fprintf(&b, "\x1b[%d;1H%s", h, fit("↑ history · End", cols))
	}
	b.WriteString(savePos)
	_, _ = io.WriteString(t.out, b.String())
}
