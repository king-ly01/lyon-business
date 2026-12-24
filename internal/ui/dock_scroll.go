package ui

import (
	"fmt"
	"github.com/rivo/uniseg"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	// TranscriptMaxLines bounds the alternate-screen scrollback by logical
	// lines so a long session never grows without limit.
	TranscriptMaxLines = 4000
	newOutputHint      = "↓ 新输出 · End"
	// TranscriptMaxBytes bounds the same buffer by bytes (2 MiB).
	TranscriptMaxBytes = 2 << 20
)

// TextAnchor identifies a stable content position independent of viewport scroll.
type TextAnchor struct {
	LineAbs int
	Byte    int
}

// Selection tracks an autonomous alternate-screen text selection anchored by content.
type Selection struct {
	Start    TextAnchor
	End      TextAnchor
	Dragging bool
}

// transcript is a bounded ring of plain-text lines captured from the
// alternate screen. It is cleared by /clear and on LeaveScreen.
type transcript struct {
	mu                       sync.Mutex
	lines                    []string
	ends                     []int // scratch for visual row offsets under mu
	bytes                    int
	base, anchor, anchorByte int
	partial                  strings.Builder // current line without its terminator
	scroll                   int             // lines above the bottom the view is offset by; 0 = live
	sel                      *Selection
	unread                   bool
}

func (tr *transcript) reset() {
	tr.mu.Lock()
	tr.base, tr.anchor, tr.anchorByte = 0, 0, 0
	tr.unread = false
	tr.lines, tr.bytes, tr.scroll, tr.sel, tr.ends = nil, 0, 0, nil, nil
	tr.partial.Reset()
	tr.mu.Unlock()
}

func (tr *transcript) write(p []byte) { tr.writeString(string(p)) }

func (tr *transcript) writeString(s string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for len(s) > 0 {
		line, rest, lf := strings.Cut(s, "\n")
		tr.partial.WriteString(line[:min(len(line), TranscriptMaxBytes-tr.partial.Len())])
		if !lf {
			return
		}
		tr.flushLine()
		s = rest
	}
}

func (tr *transcript) flushLine() {
	line := strings.TrimRight(tr.partial.String(), "\r")
	tr.partial.Reset()
	tr.lines = append(tr.lines, line)
	tr.bytes += len(line) + 1
	for len(tr.lines) > TranscriptMaxLines || tr.bytes > TranscriptMaxBytes {
		tr.bytes -= len(tr.lines[0]) + 1
		tr.lines[0] = ""
		tr.lines = tr.lines[1:]
		tr.base++
	}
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
	tw.t.eraseInlineBoard()
	if tw.t.record(string(p)) {
		return len(p), nil
	}
	return tw.w.Write(p)
}

// Retain SGR and balanced Markdown links, never cursor or clipboard controls.
var terminalSeq = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|.)`)

const closeLink = "\x1b]8;;\x1b\\"

func displayRuns(s string) string {
	if !strings.ContainsAny(s, "\x1b\r") && cleanText(s) == s {
		return s
	}
	link := false
	s = terminalSeq.ReplaceAllStringFunc(s, func(v string) string {
		if v == closeLink && link {
			link = false
			return v
		}
		if strings.HasPrefix(v, "\x1b]8;;") && strings.HasSuffix(v, "\x1b\\") {
			url := v[5 : len(v)-2]
			if (strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "file://")) && cleanText(url) == url && !strings.ContainsAny(url, " \n\t") {
				link = true
				return v
			}
		}
		if len(v) >= 3 && v[1] == '[' && v[len(v)-1] == 'm' && strings.Trim(v[2:len(v)-1], "0123456789;:") == "" {
			return v
		}
		return ""
	})
	if link {
		s += closeLink
	}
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
	runs := displayRuns(s)
	tr.writeString(runs)
	tr.mu.Lock()
	scrolled := tr.scroll > 0
	notify := scrolled && !tr.unread && runs != ""
	if notify {
		tr.unread = true
	}
	tr.mu.Unlock()
	// On a live terminal update only the reserved hint row, never the history.
	if notify && t.realFD {
		cols, rows := t.Size()
		if h := rows - t.reservedRows(); h > 1 {
			fmt.Fprintf(t.out, savePos+"\x1b[%d;1H\x1b[2K"+rowStartSeq+"%s"+rowEndSeq+restorePos, h, fit(newOutputHint, cols))
		}
	}
	return scrolled
}
func (t *Terminal) contentWrite(s string) {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	t.eraseInlineBoard()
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
		return t.dockHeight + t.boardAlt
	}
	return dockRows + t.boardAlt
}

type rowStart struct {
	at    int
	style string
}

// Continuation offsets are transient. Emit an intersecting logical line as
// one run so DECAWM, rather than cursor positioning, creates its soft wraps.
func visualRuns(line string, w int) (string, []rowStart) { return visualFrom(line, w, 0) }
func visualFrom(line string, w, col int) (string, []rowStart) {
	w = max(1, w)
	rows := []rowStart{{}}
	style, link := "", ""
	var b strings.Builder
	line = expandTabs(line)
	for len(line) > 0 {
		if line[0] == 27 {
			// Inline table links use zero-width OSC 8 sequences around the label.
			if strings.HasPrefix(line, "\x1b]8;") {
				if seq := terminalSeq.FindString(line); seq != "" {
					link = seq
					if seq == closeLink || seq == "\x1b]8;;\a" {
						link = ""
					}
					b.WriteString(seq)
					line = line[len(seq):]
					continue
				}
			}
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
			// The transcript retains the original cluster for wider repaints.
			if size > w {
				text, size = "…", 1
			}
			if col > 0 && size > 0 && col+size > w {
				rows = append(rows, rowStart{b.Len(), link + style})
				col = 0
			}
			b.WriteString(text)
			col += min(w, size)
		}
	}
	return b.String(), rows
}

// PrependHistoryLines prepends older paginated history lines while preserving
// the reader's content anchor and any active selection.
func (t *Terminal) PrependHistoryLines(older []string) {
	if t == nil || len(older) == 0 {
		return
	}
	t.stateMu.Lock()
	tr := t.transcript
	t.stateMu.Unlock()
	if tr == nil {
		return
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	// Only the suffix adjacent to the current window can fit. Do not retain
	// substrings of an entire paginated response.
	room := TranscriptMaxLines - len(tr.lines)
	page := make([]string, 0, min(len(older), room))
	for i := len(older) - 1; i >= 0 && len(page) < room; i-- {
		clean := strings.TrimRight(displayRuns(older[i]), "\r\n")
		if len(clean)+1 > TranscriptMaxBytes-tr.bytes {
			break
		}
		tr.bytes += len(clean) + 1
		page = append(page, strings.Clone(clean))
	}
	added := len(page)
	if added == 0 {
		return
	}
	slices.Reverse(page)
	tr.lines = append(page, tr.lines...)
	tr.anchor += added
	if tr.sel != nil {
		tr.sel.Start.LineAbs += added
		tr.sel.End.LineAbs += added
	}
}

func anchorLess(a, b TextAnchor) bool {
	if a.LineAbs != b.LineAbs {
		return a.LineAbs < b.LineAbs
	}
	return a.Byte < b.Byte
}

func (tr *transcript) lineLocked(i int) string {
	if i == len(tr.lines) {
		return tr.partial.String()
	}
	return tr.lines[i]
}

// The partial line participates in layout but never in scrollback eviction.
func (tr *transcript) layoutLocked(cols int) (ends []int, total, anchorRow int) {
	tr.ends = tr.ends[:0]
	for i := 0; i <= len(tr.lines); i++ {
		line := tr.lineLocked(i)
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
		tr.ends = append(tr.ends, total)
	}
	return tr.ends, total, anchorRow
}

func (tr *transcript) anchorAtLocked(cols, h, col, row int) (TextAnchor, bool) {
	ends, total, anchorRow := tr.layoutLocked(cols)
	top := max(0, total-h)
	if tr.scroll > 0 {
		top = min(anchorRow, max(0, total-h))
	}
	target := top + max(0, row)
	start := 0
	for i, end := range ends {
		if target < end {
			plain := StripANSI(tr.lineLocked(i))
			subrow := target - start
			bytePos := plainByteAtVisualCol(plain, max(1, cols), subrow, max(0, col))
			return TextAnchor{LineAbs: tr.base + i, Byte: bytePos}, true
		}
		start = end
	}
	lastPlain := StripANSI(tr.partial.String())
	return TextAnchor{LineAbs: tr.base + len(tr.lines), Byte: len(lastPlain)}, true
}

func plainByteAtVisualCol(plain string, width, targetSubrow, targetCol int) int {
	w := max(1, width)
	subrow := 0
	col := 0
	offset := 0
	g := uniseg.NewGraphemes(plain)
	for g.Next() {
		text := g.Str()
		sz := g.Width()
		if text == "\t" {
			sz = min(w, 8-col%8)
		}
		if col > 0 && sz > 0 && col+sz > w {
			subrow++
			col = 0
		}
		if subrow == targetSubrow && col >= targetCol {
			return offset
		}
		if subrow > targetSubrow {
			return offset
		}
		col += min(w, sz)
		offset += len(text)
	}
	return len(plain)
}

func (tr *transcript) extractSelectionLocked(sel Selection) string {
	start, end := sel.Start, sel.End
	if anchorLess(end, start) {
		start, end = end, start
	}
	if start == end {
		return ""
	}
	firstAbs := max(start.LineAbs, tr.base)
	lastAbs := min(end.LineAbs, tr.base+len(tr.lines))
	if firstAbs > lastAbs {
		return ""
	}
	parts := make([]string, 0, lastAbs-firstAbs+1)
	for abs := firstAbs; abs <= lastAbs; abs++ {
		plain := StripANSI(tr.lineLocked(abs - tr.base))
		lo := 0
		if abs == start.LineAbs {
			lo = min(max(0, start.Byte), len(plain))
		}
		hi := len(plain)
		if abs == end.LineAbs {
			hi = min(max(0, end.Byte), len(plain))
		}
		if lo <= hi {
			parts = append(parts, plain[lo:hi])
		}
	}
	return strings.Join(parts, "\n")
}

// SelectStart begins an autonomous alternate-screen text selection at (col, row).
func (t *Terminal) SelectStart(col, row int) bool {
	if t == nil || !t.InAltScreen() {
		return false
	}
	cols, rows := t.Size()
	h := rows - t.reservedRows()
	if h <= 0 || row < 0 || row >= h {
		return false
	}
	t.stateMu.Lock()
	tr := t.transcript
	t.stateMu.Unlock()
	if tr == nil {
		return false
	}
	tr.mu.Lock()
	a, ok := tr.anchorAtLocked(cols, h, col, row)
	if ok {
		tr.sel = &Selection{Start: a, End: a, Dragging: true}
	}
	tr.mu.Unlock()
	if ok {
		t.paintViewport(0, false)
	}
	return ok
}

// SelectDrag extends an active selection, auto-scrolling across viewport edges.
func (t *Terminal) SelectDrag(col, row int) bool {
	if t == nil || !t.InAltScreen() {
		return false
	}
	cols, rows := t.Size()
	h := rows - t.reservedRows()
	if h <= 0 {
		return false
	}
	t.stateMu.Lock()
	tr := t.transcript
	t.stateMu.Unlock()
	if tr == nil {
		return false
	}
	delta := 0
	if row <= 0 {
		delta = 2
	} else if row >= h-1 {
		delta = -2
	}
	if delta != 0 {
		t.paintViewport(delta, false)
	}
	tr.mu.Lock()
	if tr.sel == nil || !tr.sel.Dragging {
		tr.mu.Unlock()
		return false
	}
	clampedRow := min(max(0, row), h-1)
	if a, ok := tr.anchorAtLocked(cols, h, col, clampedRow); ok {
		tr.sel.End = a
	}
	tr.mu.Unlock()
	t.paintViewport(0, false)
	return true
}

// SelectEnd finishes an active selection, extracts soft-wrap-restored plain text,
// auto-copies it to the clipboard (native + OSC 52), and returns the selected text.
func (t *Terminal) SelectEnd() (string, bool) {
	if t == nil || !t.InAltScreen() {
		return "", false
	}
	t.stateMu.Lock()
	tr := t.transcript
	t.stateMu.Unlock()
	if tr == nil {
		return "", false
	}
	tr.mu.Lock()
	if tr.sel == nil || !tr.sel.Dragging {
		tr.mu.Unlock()
		return "", false
	}
	tr.sel.Dragging = false
	sel := *tr.sel
	if sel.Start == sel.End {
		tr.sel = nil
		tr.mu.Unlock()
		t.paintViewport(0, false)
		return "", false
	}
	text := tr.extractSelectionLocked(sel)
	tr.mu.Unlock()
	if text != "" {
		_ = t.CopyClipboard(text)
	}
	t.paintViewport(0, false)
	return text, text != ""
}

// ClearSelection drops any active alternate-screen selection highlight.
func (t *Terminal) ClearSelection() {
	if t == nil {
		return
	}
	t.stateMu.Lock()
	tr := t.transcript
	t.stateMu.Unlock()
	if tr == nil {
		return
	}
	tr.mu.Lock()
	had := tr.sel != nil
	tr.sel = nil
	tr.mu.Unlock()
	if had && t.InAltScreen() {
		t.paintViewport(0, false)
	}
}

func highlightPlainSelection(plain string, lo, hi int) string {
	lo = min(max(0, lo), len(plain))
	hi = min(max(0, hi), len(plain))
	if lo >= hi {
		return plain
	}
	return plain[:lo] + "\x1b[7m" + plain[lo:hi] + "\x1b[27m" + plain[hi:]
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
	if toBottom && tr.scroll == 0 && tr.sel == nil {
		return
	}
	if toBottom {
		tr.sel = nil
	}
	ends, total, anchorRow := tr.layoutLocked(cols)
	top := max(0, total-h)
	if tr.scroll > 0 && !toBottom {
		top = anchorRow
	}
	top = min(max(0, top-delta), max(0, total-h))
	tr.scroll = max(0, total-h-top)
	if tr.scroll == 0 {
		tr.unread = false
	}
	visible := h
	if tr.scroll > 0 && h > 1 {
		visible--
	}
	var selStart, selEnd TextAnchor
	hasSel := tr.sel != nil && tr.sel.Start != tr.sel.End
	if hasSel {
		selStart, selEnd = tr.sel.Start, tr.sel.End
		if anchorLess(selEnd, selStart) {
			selStart, selEnd = selEnd, selStart
		}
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
			abs := tr.base + i
			lineSelected := hasSel && abs >= selStart.LineAbs && abs <= selEnd.LineAbs
			if lineSelected {
				plain := StripANSI(tr.lineLocked(i))
				visPlain, starts := visualRuns(plain, cols)
				a := max(0, top-start)
				z := min(end-start, top+visible-start)
				stop := len(visPlain)
				if z < len(starts) {
					stop = starts[z].at
				}
				if start+a == top {
					tr.anchor = abs
					tr.anchorByte = starts[a].at
				}
				lo := 0
				if abs == selStart.LineAbs {
					lo = selStart.Byte
				}
				hi := len(visPlain)
				if abs == selEnd.LineAbs {
					hi = selEnd.Byte
				}
				slice := visPlain[starts[a].at:stop]
				fmt.Fprintf(&b, "\x1b[%d;1H", 1+start+a-top)
				b.WriteString(highlightPlainSelection(slice, lo-starts[a].at, hi-starts[a].at))
				b.WriteString("\x1b[0m")
			} else {
				line, starts := visualRuns(tr.lineLocked(i), cols)
				a := max(0, top-start)
				z := min(end-start, top+visible-start)
				stop := len(line)
				if z < len(starts) {
					stop = starts[z].at
				}
				if start+a == top {
					tr.anchor = abs
					tr.anchorByte = starts[a].at
				}
				fmt.Fprintf(&b, "\x1b[%d;1H", 1+start+a-top)
				b.WriteString(starts[a].style)
				b.WriteString(line[starts[a].at:stop])
				if z < len(starts) && strings.HasPrefix(starts[z].style, "\x1b]8;") {
					b.WriteString(closeLink)
				}
				b.WriteString("\x1b[0m")
			}
		}
		start = end
	}
	if visible < h {
		hint := "↑ history · End"
		if tr.unread {
			hint = newOutputHint
		}
		fmt.Fprintf(&b, "\x1b[%d;1H"+rowStartSeq+"%s"+rowEndSeq, h, fit(hint, cols))
	}
	b.WriteString(savePos)
	_, _ = io.WriteString(t.out, b.String())
}
