package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/rivo/uniseg"
)

type SlashCommand struct {
	Name        string
	Aliases     []string
	Description string
	TakesArg    bool
	RequiresArg bool
}

func canonicalCommandName(name string) string {
	return "/" + strings.TrimPrefix(strings.TrimSpace(name), "/")
}

// FuzzyMatchCommands returns commands matching query ordered by relevance.
func FuzzyMatchCommands(query string, cmds []SlashCommand) []SlashCommand {
	q := strings.TrimSpace(query)
	q = strings.TrimPrefix(q, "/")
	q = strings.ToLower(q)
	if strings.IndexFunc(q, unicode.IsSpace) >= 0 {
		return nil
	}
	if q == "" {
		out := make([]SlashCommand, len(cmds))
		copy(out, cmds)
		return out
	}
	type scored struct {
		cmd   SlashCommand
		score int
		order int
	}
	var matches []scored
	for i, cmd := range cmds {
		best := scoreCandidate(strings.TrimPrefix(cmd.Name, "/"), q)
		for _, alias := range cmd.Aliases {
			if s := scoreCandidate(strings.TrimPrefix(alias, "/"), q); s > best {
				best = s
			}
		}
		if best > 0 {
			matches = append(matches, scored{cmd: cmd, score: best, order: i})
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].order < matches[j].order
	})
	out := make([]SlashCommand, len(matches))
	for i, m := range matches {
		out[i] = m.cmd
	}
	return out
}

func scoreCandidate(cand, q string) int {
	cr := []rune(strings.ToLower(cand))
	qr := []rune(strings.ToLower(q))
	if len(qr) == 0 {
		return 1
	}
	if len(cr) == 0 {
		return 0
	}
	if string(cr) == string(qr) {
		return 1200
	}
	if strings.HasPrefix(string(cr), string(qr)) {
		return 1000 - (len(cr) - len(qr))
	}
	qi := 0
	prev := -2
	first := -1
	last := -1
	score := 0
	for i, r := range cr {
		if qi < len(qr) && r == qr[qi] {
			if first < 0 {
				first = i
			}
			if prev == i-1 {
				score += 25
			} else {
				score += 5
			}
			if i == 0 || cr[i-1] == '-' || cr[i-1] == '_' {
				score += 10
			}
			prev = i
			last = i
			qi++
		}
	}
	if qi < len(qr) {
		return 0
	}
	score += 200 + len(qr)*10 - (last - first) - (len(cr) - len(qr))
	score = max(score, 1)
	return score
}

func cloneRunes(r []rune) []rune {
	out := make([]rune, len(r))
	copy(out, r)
	return out
}

func pasteToSingleLineRunes(text string) []rune {
	return []rune(strings.ReplaceAll(NormalizePastedText(text), "\n", " "))
}

func applyLineEdit(buf []rune, cursor int, ke KeyEvent) (newBuf []rune, newCursor int, handled bool, edited bool) {
	switch ke.Kind {
	case KeyPaste:
		ins := pasteToSingleLineRunes(ke.Text)
		if len(ins) == 0 {
			return buf, cursor, true, false
		}
		next := slices.Insert(buf, cursor, ins...)
		return next, cursor + len(ins), true, true
	case KeyLeft:
		if cursor > 0 {
			cursor = graphemeEdge(buf, cursor, false)
		}
		return buf, cursor, true, false
	case KeyRight:
		if cursor < len(buf) {
			cursor = graphemeEdge(buf, cursor, true)
		}
		return buf, cursor, true, false
	case KeyHome, KeyCtrlA:
		return buf, 0, true, false
	case KeyEnd, KeyCtrlE:
		return buf, len(buf), true, false
	case KeyBackspace:
		if cursor > 0 {
			prev := graphemeEdge(buf, cursor, false)
			buf = append(buf[:prev], buf[cursor:]...)
			cursor = prev
			return buf, cursor, true, true
		}
		return buf, cursor, true, false
	case KeyDelete:
		if cursor < len(buf) {
			next := graphemeEdge(buf, cursor, true)
			buf = append(buf[:cursor], buf[next:]...)
			return buf, cursor, true, true
		}
		return buf, cursor, true, false
	case KeyCtrlU:
		if cursor > 0 {
			buf = append([]rune{}, buf[cursor:]...)
			return buf, 0, true, true
		}
		return buf, cursor, true, false
	case KeyCtrlW:
		if cursor > 0 {
			start := cursor
			for start > 0 && unicode.IsSpace(buf[start-1]) {
				start--
			}
			for start > 0 && !unicode.IsSpace(buf[start-1]) {
				start--
			}
			buf = append(buf[:start], buf[cursor:]...)
			return buf, start, true, true
		}
		return buf, cursor, true, false
	case KeyRune, KeySpace:
		r := ke.Rune
		if ke.Kind == KeySpace {
			r = ' '
		}
		if r != 0 {
			next := make([]rune, 0, len(buf)+1)
			next = append(next, buf[:cursor]...)
			next = append(next, r)
			next = append(next, buf[cursor:]...)
			return next, cursor + 1, true, true
		}
		return buf, cursor, true, false
	}
	return buf, cursor, false, false
}

// layoutWrappedInput soft-wraps buf across multiple display rows instead of
// scrolling horizontally on a single line. Row 0 begins with label; continuation
// rows indent by the same display width.
func layoutWrappedInput(label string, buf []rune, cursor int, secret bool, cols, maxRows int) ([]string, int, int) {
	maxLine := max(1, cols-1)
	label = truncateWidth(label, maxLine-4)
	labelW := DisplayWidth(label)
	avail := max(1, maxLine-labelW)
	maxRows = max(maxRows, 1)

	cursor = max(0, min(cursor, len(buf)))
	type rowBuf struct {
		text strings.Builder
		w    int
	}
	rows := []*rowBuf{{}}
	curRow := 0
	curCol := labelW
	placed := false

	g := uniseg.NewGraphemes(string(buf))
	offset := 0
	for g.Next() {
		chunk := g.Str()
		start := offset
		offset += len(g.Runes())
		if secret {
			chunk = strings.Repeat("*", offset-start)
		} else if chunk == "\t" {
			chunk = "  "
		}
		width := cells(chunk)
		last := rows[len(rows)-1]
		if last.w > 0 && last.w+width > avail {
			last = &rowBuf{}
			rows = append(rows, last)
		}
		if start <= cursor && cursor < offset {
			curRow = len(rows) - 1
			curCol = labelW + last.w
			placed = true
		}
		if chunk == "\n" {
			rows = append(rows, &rowBuf{})
			continue
		}
		if width > avail {
			chunk = "…"
			width = 1
		}
		last.text.WriteString(chunk)
		last.w += width
	}
	if !placed {
		curRow = len(rows) - 1
		curCol = min(maxLine, labelW+rows[curRow].w)
	}

	total := len(rows)
	winStart, winEnd := 0, total
	if total > maxRows {
		winStart = min(total-maxRows, max(0, curRow+1-maxRows))
		winEnd = winStart + maxRows
	}
	curRow -= winStart

	indent := strings.Repeat(" ", labelW)
	out := make([]string, 0, winEnd-winStart)
	for idx := winStart; idx < winEnd; idx++ {
		if idx == 0 {
			out = append(out, label+rows[idx].text.String())
		} else {
			out = append(out, indent+rows[idx].text.String())
		}
	}
	return out, curRow, curCol
}

func (t *Terminal) buildWrappedInputLines(label string, buf []rune, cursor int, secret bool, maxRows int) ([]string, int, int) {
	cols, _ := t.Size()
	lines, curRow, curCol := layoutWrappedInput(label, buf, cursor, secret, cols, maxRows)
	if len(lines) > 0 && t.Color() && strings.HasPrefix(lines[0], label) {
		lines[0] = "\x1b[1;36m" + label + "\x1b[0m" + strings.TrimPrefix(lines[0], label)
	}
	return lines, curRow, curCol
}

// buildInputLine lays out a prompt label plus an editable buffer, scrolling the
// buffer horizontally when needed. It returns the rendered line and the display
// column for the cursor. All widths are display-width aware.
func (t *Terminal) buildInputLine(label string, buf []rune, cursor int, secret bool) (string, int) {
	cols, _ := t.Size()
	label, visible, col := layoutInputLine(label, buf, cursor, secret, cols)
	if t.Color() {
		label = "\x1b[1;36m" + label + "\x1b[0m"
	}
	return label + visible, col
}

func layoutInputLine(label string, buf []rune, cursor int, secret bool, cols int) (string, string, int) {
	maxLine := max(1, cols-1)
	label = truncateWidth(label, maxLine-4)
	labelW := DisplayWidth(label)
	avail := maxLine - labelW
	cursor = max(0, min(cursor, len(buf)))
	text, prefix := string(buf), string(buf[:cursor])
	if secret {
		text = strings.Repeat("*", len(buf))
		prefix = text[:cursor]
	} else {
		text = strings.ReplaceAll(text, "\t", "    ")
		prefix = strings.ReplaceAll(prefix, "\t", "    ")
	}
	// Keep one cell for the caret, scrolling by whole graphemes.
	col := cells(prefix)
	if cells(text) > avail {
		g := uniseg.NewGraphemes(text)
		for col >= avail && g.Next() {
			col -= g.Width()
			text = text[len(g.Str()):]
		}
	}
	return label, fit(text, avail), labelW + max(0, col)
}

func (t *Terminal) renderPromptMenu(matches []SlashCommand, sel int) []string {
	if len(matches) == 0 {
		return nil
	}
	cols, _ := t.Size()
	maxCols := cols - 1
	maxCols = max(maxCols, 1)
	const maxItems = 8
	start := 0
	if sel >= maxItems {
		start = sel - maxItems + 1
	}
	end := start + maxItems
	if end > len(matches) {
		end = len(matches)
	}
	lines := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		cmd := matches[i]
		marker := "  "
		if i == sel {
			marker = "› "
		}
		text := canonicalCommandName(cmd.Name)
		if cmd.Description != "" {
			text += "  " + cmd.Description
		}
		plain := truncateWidth(marker+text, maxCols)
		if i == sel && t.Color() {
			plain = "\x1b[7m" + plain + "\x1b[0m"
		}
		lines = append(lines, plain)
	}
	return lines
}

// promptSizePoll is how long a prompt waits for a key before it looks at the
// grid again.
const promptSizePoll = 32 * time.Millisecond
const inlineResizeQuiet = 320 * time.Millisecond

// Keep a single key reader even during resize storms. Only the first change
// erases; subsequent samples extend the quiet period without touching the TTY.
func (rs *RenderState) waitKey(ctx context.Context, cols, rows int) (KeyEvent, error, bool) {
	t := rs.t
	var until time.Time
	for {
		wait := promptSizePoll
		if !until.IsZero() {
			wait = min(wait, max(time.Nanosecond, time.Until(until)))
		}
		key, err, idle := t.ReadKeyContextWait(ctx, wait)
		if !idle {
			return key, err, false
		}
		c, r := t.Size()
		if c != cols || r != rows {
			if t.InAltScreen() {
				return KeyEvent{}, nil, true
			}
			if until.IsZero() {
				rs.mu.Lock()
				err = rs.eraseLocked(true)
				rs.mu.Unlock()
				if err != nil {
					return KeyEvent{}, err, false
				}
			}
			cols, rows = c, r
			until = time.Now().Add(inlineResizeQuiet)
		} else if !until.IsZero() && !time.Now().Before(until) {
			return KeyEvent{}, nil, true
		}
	}
}

// Movement and deletion must use the same graphemes as layoutWrappedInput.
func graphemeEdge(buf []rune, cursor int, forward bool) int {
	g := uniseg.NewGraphemes(string(buf))
	for start := 0; g.Next(); {
		end := start + len(g.Runes())
		if forward && end > cursor {
			return end
		}
		if !forward && end >= cursor {
			return start
		}
		start = end
	}
	return cursor
}

// ReadPrompt reads one line of input with interactive editing and an inline
// fuzzy slash-command menu.
func (t *Terminal) ReadPrompt(promptLabel string, cmds []SlashCommand, history []string, lang string) (line string, canceled bool, eof bool, err error) {
	return t.readPromptContext(context.Background(), promptLabel, "", cmds, history, lang, false)
}

// ReadPromptContext reads one line with interactive editing and an inline slash menu,
// aborting cleanly with (draft, true, false, ctx.Err()) when ctx cancels.
func (t *Terminal) ReadPromptContext(ctx context.Context, promptLabel string, cmds []SlashCommand, history []string, lang string) (line string, canceled bool, eof bool, err error) {
	return t.readPromptContext(ctx, promptLabel, "", cmds, history, lang, false)
}

// ReadPromptDraft works like ReadPromptContext but pre-populates the buffer with initial text.
func (t *Terminal) ReadPromptDraft(ctx context.Context, promptLabel, initial string, cmds []SlashCommand, history []string, lang string) (line string, canceled bool, eof bool, err error) {
	docked := promptLabel == dockLabel && t.FullScreen()
	return t.readPromptContext(ctx, promptLabel, initial, cmds, history, lang, docked)
}

func (t *Terminal) readPromptContext(ctx context.Context, promptLabel, initial string, cmds []SlashCommand, history []string, lang string, docked bool) (line string, canceled bool, eof bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !t.isInteractive() {
		l, _, rerr := t.readPlainLine()
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return "", false, true, nil
			}
			return "", false, false, rerr
		}
		if l == "\x03" {
			return "", true, false, nil
		}
		return l, false, false, nil
	}

	restore := t.beginInteractive()
	defer restore()

	rs := NewRenderState(t)
	dock := promptDock{t: t, lang: lang}
	clear := func() error {
		_ = rs.Clear()
		return dock.clear()
	}
	defer clear()

	buf := []rune(initial)
	cursor := len(buf)
	histIdx := len(history)
	histSaved := []rune{}
	menuSel := 0
	menuDismissed := false
	var lastEscAt time.Time
	var lastCtrlCAt time.Time
	var transientHint string
	var hintUntil time.Time

read:
	for {
		if transientHint != "" && time.Now().After(hintUntil) {
			transientHint = ""
		}
		menuOpen := !menuDismissed && strings.HasPrefix(string(buf), "/") && strings.IndexFunc(string(buf), unicode.IsSpace) < 0
		var matches []SlashCommand
		if menuOpen {
			matches = FuzzyMatchCommands(string(buf), cmds)
			if len(matches) == 0 {
				menuSel = 0
			} else if menuSel >= len(matches) {
				menuSel = 0
			}
		} else {
			menuSel = 0
		}
		cols, rows := t.Size()
		var rerr error
		if docked && rows >= dockRows+2 && cols >= 4 {
			_ = rs.Clear()
			rerr = dock.renderWithHint(buf, cursor, matches, menuSel, cols, rows, transientHint)
		} else {
			if err := dock.clear(); err != nil {
				return "", false, false, err
			}
			maxPromptRows := min(6, max(1, rows-2))
			inputLines, curRow, cursorCol := t.buildWrappedInputLines(promptLabel, buf, cursor, false, maxPromptRows)
			lines := append(inputLines, t.renderPromptMenu(matches, menuSel)...)
			if transientHint != "" && len(matches) == 0 {
				lines = append(lines, paint(fit(transientHint, max(1, cols-1)), 1, t.Color()))
			}
			rerr = rs.RenderWithCursor(lines, curRow, cursorCol)
		}
		if rerr != nil {
			return "", false, false, rerr
		}

		active := rs
		if dock.inline != nil {
			active = dock.inline
		}
		ke, kerr, redraw := active.waitKey(ctx, cols, rows)
		if redraw {
			// Clear before the fullscreen hook repaints the transcript.
			if err := clear(); err != nil {
				return "", false, false, err
			}
			t.resized()
			continue read
		}
		if kerr == nil && len(matches) > 0 && !menuDismissed {
			switch ke.Kind {
			case KeyEsc:
				menuDismissed = true
				lastEscAt = time.Now()
				continue
			case KeyPageUp, KeyPageDown:
				_, rows := t.Size()
				pageSize := max(1, min(6, rows-6))
				if ke.Kind == KeyPageUp {
					menuSel = max(0, menuSel-pageSize)
				} else {
					menuSel = min(len(matches)-1, menuSel+pageSize)
				}
				continue
			}
		}
		// Alternate-screen transcript review & autonomous mouse drag selection.
		if kerr == nil && docked && t.InAltScreen() && (len(matches) == 0 || menuDismissed) {
			switch ke.Kind {
			case KeyMouseDown:
				if t.SelectStart(ke.Col, ke.Row) {
					continue
				}
			case KeyMouseDrag:
				if t.SelectDrag(ke.Col, ke.Row) {
					continue
				}
			case KeyMouseUp:
				if copied, ok := t.SelectEnd(); ok {
					transientHint = fmt.Sprintf("已自动复制选区（%d 字符）", len([]rune(copied)))
					if lang == "en" {
						transientHint = fmt.Sprintf("Copied selection (%d chars)", len([]rune(copied)))
					}
					hintUntil = time.Now().Add(2 * time.Second)
				}
				continue
			case KeyScrollUp, KeyScrollDown:
				_, rows := t.Size()
				step := max(1, min(3, rows-dockRows))
				if ke.Kind == KeyScrollDown {
					step = -step
				}
				t.ScrollTranscript(step)
				continue
			case KeyPageUp, KeyPageDown:
				_, rows := t.Size()
				page := max(1, rows-t.reservedRows()-1)
				if ke.Kind == KeyPageDown {
					page = -page
				}
				t.ScrollTranscript(page)
				continue
			case KeyEnd:
				t.ScrollTranscriptToBottom()
				continue
			}
		}
		t.ScrollTranscriptToBottom()
		if kerr != nil || (ke.Kind == KeyCtrlD && len(buf) == 0) {
			draft := string(buf)
			if ctx.Err() != nil && errors.Is(kerr, ctx.Err()) {
				return draft, true, false, kerr
			}
			if kerr != nil && !errors.Is(kerr, io.EOF) {
				return "", false, false, kerr
			}
			eof = kerr != nil || ke.Kind == KeyCtrlD
			return "", !eof, eof, nil
		}
		// Claude Code Esc / Ctrl+C ergonomics:
		// - Ctrl+C: clears non-empty draft (saves to history); double Ctrl+C exits when empty.
		// - Esc: menu closes first; double Esc clears non-empty draft (saves to history) or recalls history when empty.
		if ke.Kind == KeyVoice {
			return "/voice", false, false, nil
		}
		if ke.Kind == KeyCtrlC {
			lastEscAt = time.Time{}
			if len(buf) > 0 {
				saved := string(buf)
				if strings.TrimSpace(saved) != "" && (len(history) == 0 || history[len(history)-1] != saved) {
					history = append(history, saved)
				}
				buf = buf[:0]
				cursor = 0
				histIdx = len(history)
				histSaved = nil
				menuDismissed = false
				lastCtrlCAt = time.Time{}
				transientHint = "已清空输入框（已存入输入历史）"
				if lang == "en" {
					transientHint = "Input cleared (saved to history)"
				}
				hintUntil = time.Now().Add(1800 * time.Millisecond)
				continue
			}
			now := time.Now()
			if !lastCtrlCAt.IsZero() && now.Sub(lastCtrlCAt) <= 1500*time.Millisecond {
				return "", true, true, nil
			}
			lastCtrlCAt = now
			transientHint = "再按一次 Ctrl+C 退出"
			if lang == "en" {
				transientHint = "Press Ctrl+C again to exit"
			}
			hintUntil = now.Add(1500 * time.Millisecond)
			continue
		}
		if ke.Kind == KeyEsc {
			lastCtrlCAt = time.Time{}
			now := time.Now()
			doubled := !lastEscAt.IsZero() && now.Sub(lastEscAt) <= 1200*time.Millisecond
			if len(buf) > 0 {
				if doubled {
					saved := string(buf)
					if strings.TrimSpace(saved) != "" && (len(history) == 0 || history[len(history)-1] != saved) {
						history = append(history, saved)
					}
					buf = buf[:0]
					cursor = 0
					histIdx = len(history)
					histSaved = nil
					menuDismissed = false
					lastEscAt = time.Time{}
					transientHint = ""
				} else {
					lastEscAt = now
					transientHint = "再按一次 Esc 清空输入（并存入历史）"
					if lang == "en" {
						transientHint = "Press Esc again to clear input"
					}
					hintUntil = now.Add(1200 * time.Millisecond)
				}
				continue
			}
			if doubled {
				lastEscAt = time.Time{}
				transientHint = ""
				return "/timeline", false, false, nil
			}
			lastEscAt = now
			transientHint = "再按一次 Esc 回溯历史"
			if lang == "en" {
				transientHint = "Press Esc again to recall history"
			}
			hintUntil = now.Add(1200 * time.Millisecond)
			continue
		}
		lastEscAt = time.Time{}
		lastCtrlCAt = time.Time{}
		transientHint = ""

		edited := false
		navigatedMenu := false
		switch ke.Kind {
		case KeyCtrlD:
			if cursor < len(buf) {
				next := graphemeEdge(buf, cursor, true)
				buf = append(buf[:cursor], buf[next:]...)
				edited = true
			}
		case KeyEnter:
			menuPick := menuOpen && len(matches) > 0 && menuSel >= 0 && menuSel < len(matches)
			// A command that needs an argument is completed in place so the
			// user can type it; a bare Enter must not submit it empty.
			if menuPick && matches[menuSel].RequiresArg {
				buf = []rune(canonicalCommandName(matches[menuSel].Name) + " ")
				cursor = len(buf)
				menuSel = 0
				edited = true
				break
			}
			submit := string(buf)
			if menuPick {
				submit = canonicalCommandName(matches[menuSel].Name)
			}
			if err := clear(); err != nil {
				return submit, false, false, err
			}
			outLabel, echoText := promptLabel, submit
			if docked {
				outLabel = paint(outLabel, 4, t.Color())
				echoText = NormalizePastedText(submit)
			} else if t.Color() {
				outLabel = "\x1b[1;36m" + outLabel + "\x1b[0m"
			}
			echo := outLabel + echoText + "\n"
			d, _ := t.Display()
			if d == "plain" {
				echo = echoText + "\n"
			} else if d == "rich" && !strings.HasPrefix(submit, "/") && submit != "" {
				w, _ := t.Size()
				label := "你    "
				if lang == "en" {
					label = "You   "
				}
				var b strings.Builder
				for _, line := range strings.Split(cleanText(echoText), "\n") {
					for {
						v := fit(line, max(2, w-9))
						body := label + v
						if t.Color() {
							body = "\033[1;97;40m" + body + "\033[0m"
						}
						b.WriteString(paint("▎ ", 4, t.Color()) + body + "\n")
						label = "      "
						line = line[len(v):]
						if line == "" {
							break
						}
					}
				}
				echo = b.String()
			}
			if werr := t.writeString(echo); werr != nil {
				return submit, false, false, werr
			}
			t.record(echo)
			return submit, false, false, nil
		case KeyTab:
			if menuOpen && len(matches) > 0 && menuSel >= 0 && menuSel < len(matches) {
				completed := canonicalCommandName(matches[menuSel].Name)
				if matches[menuSel].TakesArg {
					completed += " "
				}
				buf = []rune(completed)
				cursor = len(buf)
				menuSel = 0
				edited = true
			}
		case KeyUp:
			if menuOpen && len(matches) > 0 {
				menuSel--
				if menuSel < 0 {
					menuSel = len(matches) - 1
				}
				navigatedMenu = true
			} else if !menuOpen {
				if histIdx > 0 {
					if histIdx == len(history) {
						histSaved = cloneRunes(buf)
					}
					histIdx--
					buf = []rune(history[histIdx])
					cursor = len(buf)
					menuSel = 0
				}
			}
		case KeyDown:
			if menuOpen && len(matches) > 0 {
				menuSel++
				if menuSel >= len(matches) {
					menuSel = 0
				}
				navigatedMenu = true
			} else if !menuOpen {
				if histIdx < len(history)-1 {
					histIdx++
					buf = []rune(history[histIdx])
					cursor = len(buf)
					menuSel = 0
				} else if histIdx == len(history)-1 {
					histIdx = len(history)
					buf = cloneRunes(histSaved)
					cursor = len(buf)
					menuSel = 0
				}
			}
		default:
			var handled, didEdit bool
			buf, cursor, handled, didEdit = applyLineEdit(buf, cursor, ke)
			if handled && didEdit {
				edited = true
			}
		}
		if edited {
			menuDismissed = false
			menuSel = 0
			histIdx = len(history)
			histSaved = cloneRunes(buf)
		}
		_ = navigatedMenu
	}
}
