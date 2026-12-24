package ui

import (
	"fmt"
	"os"
	"strings"
	"sync"
)

const (
	dockLabel   = "› "
	dockRows    = 3
	savePos     = "\x1b7"
	restorePos  = "\x1b8"
	rowStartSeq = "\r\x1b[?7l"
	rowEndSeq   = "\x1b[?7h"
)

// EnterScreen reserves the dock before the banner or any replay is printed.
// DECSTBM homes the cursor, so set it here and not after writing the banner.
func (t *Terminal) EnterScreen() func() {
	if !t.FullScreen() {
		return func() {}
	}
	_, rows := t.Size()
	t.stateMu.Lock()
	if t.screenRows != 0 {
		t.stateMu.Unlock()
		return func() {}
	}
	t.screenRows = rows
	t.transcript = &transcript{}
	t.stateMu.Unlock()
	seq := "\x1b[?1049h"
	seq += mouseSequence()
	_ = t.writeString(seq + "\x1b[H\x1b[2J" + contentRegion(rows-dockRows))
	return sync.OnceFunc(func() {
		t.stateMu.Lock()
		t.screenRows = 0
		if t.transcript != nil {
			t.transcript.reset()
		}
		t.stateMu.Unlock()
		leave := "\x1b[r"
		leave += "\x1b[?1006l\x1b[?1002l\x1b[?1000l"
		_ = t.writeString(leave + "\x1b[?1049l")
	})
}

// mouseReporting enables SGR mouse reporting (wheel + drag selection in alternate
// screen); LYON_MOUSE=0 turns it off for terminals that mishandle it.
func mouseReporting() bool {
	return os.Getenv("LYON_MOUSE") != "0"
}

func mouseSequence() string {
	if mouseReporting() {
		return "\x1b[?1000h\x1b[?1002h\x1b[?1006h"
	}
	return "\x1b[?1006l\x1b[?1002l\x1b[?1000l"
}

func contentRegion(bottom int) string {
	if bottom < 2 {
		return "\x1b[r"
	}
	return "\x1b[1;" + itoa(bottom) + "r"
}

type promptDock struct {
	t      *Terminal
	lang   string
	inline *RenderState
	cols   int
	rows   int
	lines  []string
}

// Repaint clears the alternate screen, runs draw with the cursor at the top of
// the content region and marks where draw ended as the output position the
// dock resumes from. An inline terminal owns its scrollback and reports false:
// it must never receive a clear or a scroll region, which would wipe the
// primary screen (the inline resize bug).
func (t *Terminal) Repaint(draw func()) bool {
	t.stateMu.Lock()
	active := t.screenRows != 0
	t.stateMu.Unlock()
	if !active {
		return false
	}
	_, rows := t.Size()
	t.stateMu.Lock()
	t.screenRows = rows
	t.stateMu.Unlock()
	if tr := t.transcript; tr != nil {
		tr.reset()
	}
	_ = t.writeString("\x1b[r\x1b[H\x1b[2J" + contentRegion(rows-dockRows))
	if draw != nil {
		draw()
	}
	_ = t.writeString(savePos)
	return true
}

func dockText(s string) string {
	return strings.Join(strings.Fields(NormalizePastedText(s)), " ")
}

func TaskProgress(done, total int, active string) string {
	if total == 0 {
		return ""
	}
	label := fmt.Sprintf("[%d/%d]", done, total)
	if done == total {
		return label + " ✓"
	}
	if active == "" {
		return label
	}
	return label + " ▸ " + dockText(active)
}

func (t *Terminal) SetTaskProgress(progress string) {
	t.stateMu.Lock()
	t.taskProgress = progress
	t.stateMu.Unlock()
}

func dockStatus(left, ready string, width int, color bool) string {
	if width < 3 {
		return paint(fit("●", width), 7, color)
	}
	ready = fit(dockText(ready), width-3)
	room := width - 2 - cells(ready)
	left = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(NormalizePastedText(left))
	left = fit(strings.TrimSpace(left), room-1)
	return paint("●", 7, color) + " " + left + strings.Repeat(" ", max(0, room-cells(left))) + paint(ready, 1, color)
}

func inlineStatus(left, ready string, width int, color bool) string {
	status := paint(fit("●", width), 7, color)
	left = strings.TrimSpace(fit(dockText(left), max(0, width-2)))
	if left != "" {
		status += " " + left
	}
	if ready = dockText(ready); ready != "" && cells(StripANSI(status))+1+cells(ready) <= width {
		status += " " + paint(ready, 1, color)
	}
	return status
}

func dockMenu(matches []SlashCommand, sel, width, rows int, lang string, color bool) ([]string, string) {
	// The key hint replaces the status, leaving two rows for output.
	perPage := min(6, rows-dockRows-2)
	if len(matches) == 0 || perPage < 1 {
		return nil, ""
	}
	start := sel / perPage * perPage
	end := min(start+perPage, len(matches))
	if width < 4 {
		return nil, ""
	}
	nameWidth := 0
	for _, cmd := range matches {
		nameWidth = max(nameWidth, cells(dockText(canonicalCommandName(cmd.Name))))
	}
	nameWidth = min(nameWidth, width-2)
	lines := make([]string, 0, end-start+dockRows)
	for i := start; i < end; i++ {
		cmd := matches[i]
		name := fit(dockText(canonicalCommandName(cmd.Name)), nameWidth)
		pad := strings.Repeat(" ", nameWidth-cells(name))
		if i == sel {
			name = paint("["+name+"]", 4, color)
		} else {
			name = " " + name + " "
		}
		full := dockText(cmd.Description)
		avail := width - nameWidth - 4
		desc := strings.TrimSpace(full)
		if cells(desc) > avail && avail > 0 {
			desc = strings.TrimSpace(fit(desc, avail-1)) + "…"
		} else if avail <= 0 {
			desc = ""
		}
		if desc != "" {
			name += pad + "  " + paint(desc, 1, color)
		}
		lines = append(lines, name)
	}
	hint := "↑↓ select  PgUp/PgDn page  Tab complete  Enter confirm"
	if lang != "en" {
		hint = "↑↓ 选择  PgUp/PgDn 翻页  Tab 补全  Enter 确认"
	}
	footer := fmt.Sprintf("[%d-%d/%d] %s", start+1, end, len(matches), hint)
	return lines, paint(fit(footer, width), 1, color)
}

// Make room below the output cursor without querying the terminal (a CPR
// response would share stdin with the key decoder). IND only scrolls when
// it reaches the bottom margin. CUU then backs up by the same number of rows.
func reserveRows(b *strings.Builder, n int) {
	if n > 0 {
		b.WriteString(strings.Repeat("\x1bD", n))
		fmt.Fprintf(b, "\x1b[%dA", n)
	}
}

func (d *promptDock) erase(b *strings.Builder, cols, rows int) {
	// Every dock row is written with autowrap disabled.
	height := len(d.lines)
	top := max(1, min(d.rows-len(d.lines), rows-height)+1)
	fmt.Fprintf(b, "\x1b[%d;1H\x1b[J", top)
}

func (d *promptDock) render(buf []rune, cursor int, matches []SlashCommand, sel, cols, rows int) error {
	return d.renderWithHint(buf, cursor, matches, sel, cols, rows, "")
}

func (d *promptDock) renderWithHint(buf []rune, cursor int, matches []SlashCommand, sel, cols, rows int, transientHint string) error {
	t := d.t
	width := max(0, cols-1) // Keep ConPTY out of right-margin autowrap.
	t.stateMu.Lock()
	left, ready, screenRows := t.statusLeft, t.statusReady, t.screenRows
	if t.taskProgress != "" {
		left = t.taskProgress
	}
	if screenRows != 0 {
		t.screenRows = rows
	}
	t.stateMu.Unlock()
	if screenRows == 0 {
		width = max(0, cols-2)
	}
	compact := rows < dockRows+2 || width < 3
	relative := screenRows == 0 || compact
	if (relative && d.rows != 0) || (!relative && d.inline != nil) {
		if err := d.clear(); err != nil {
			return err
		}
	}
	if relative && d.inline == nil {
		d.inline = NewRenderState(t)
	}
	color := t.Color()
	maxPromptRows := min(6, max(1, rows-dockRows-2))
	if compact {
		maxPromptRows = 1
	}
	rawLines, cursorRow, col := layoutWrappedInput(dockLabel, buf, cursor, false, cols, maxPromptRows)
	inputLines := make([]string, len(rawLines))
	for i, rl := range rawLines {
		if i == 0 && strings.HasPrefix(rl, dockLabel) {
			inputLines[i] = paint(dockLabel, 4, color) + cleanText(strings.TrimPrefix(rl, dockLabel))
		} else {
			inputLines[i] = cleanText(rl)
		}
	}
	if compact {
		return d.inline.RenderWithCursor(inputLines, cursorRow, col)
	}
	menu, status := dockMenu(matches, sel, width, rows, d.lang, color)
	if len(menu) == 0 {
		if transientHint != "" {
			left, ready = transientHint, ""
		}
		if screenRows == 0 {
			status = inlineStatus(left, ready, width, color)
		} else {
			status = dockStatus(left, ready, width, color)
		}
	}
	lines := make([]string, 0, len(menu)+len(inputLines)+2)
	lines = append(lines, menu...)
	lines = append(lines, paint(strings.Repeat("─", width), 0, color))
	promptStartIdx := len(lines)
	lines = append(lines, inputLines...)
	lines = append(lines, status)
	if screenRows == 0 {
		return d.inline.RenderWithCursor(lines, promptStartIdx+cursorRow, col)
	}

	t.stateMu.Lock()
	t.dockHeight = len(lines)
	t.stateMu.Unlock()
	var b strings.Builder
	// Either dimension redraws every row: the rows moved, or the lines were
	// padded for a width that is no longer there.
	changed := d.cols != cols || d.rows != rows || len(d.lines) != len(lines)
	if changed {
		// Recover the output position *before* growing the dock. Saving it
		// on every keystroke would instead save the editing cursor.
		if d.rows != 0 {
			d.erase(&b, cols, rows)
			b.WriteString(restorePos)
		}
		reserved := len(d.lines)
		if d.rows == 0 && screenRows == rows {
			reserved = dockRows
		} else if d.rows != rows {
			b.WriteString(savePos + "\x1b[r" + restorePos)
			reserved = 0
		}
		reserveRows(&b, len(lines)-reserved)
		b.WriteString(savePos)
		b.WriteString(contentRegion(rows - len(lines)))
	}
	for i, line := range lines {
		if changed || line != d.lines[i] {
			fmt.Fprintf(&b, "\x1b[%d;1H\x1b[2K"+rowStartSeq+"%s"+rowEndSeq, rows-len(lines)+1+i, line)
		}
	}
	cursorScreenRow := rows - len(lines) + 1 + promptStartIdx + cursorRow
	fmt.Fprintf(&b, "\x1b[%d;%dH", cursorScreenRow, col+1)
	d.cols, d.rows, d.lines = cols, rows, lines
	return t.writeString(b.String())
}

func (d *promptDock) clear() error {
	if d.inline != nil {
		rs := d.inline
		d.inline = nil
		return rs.Clear()
	}
	if d.rows == 0 {
		return nil
	}
	cols, rows := d.t.Size()
	d.t.stateMu.Lock()
	active := d.t.screenRows != 0
	d.t.stateMu.Unlock()
	if !active {
		d.cols, d.rows, d.lines = 0, 0, nil
		return nil
	}
	var b strings.Builder
	d.erase(&b, cols, rows)
	b.WriteString(contentRegion(rows - dockRows))
	b.WriteString(restorePos)
	d.t.stateMu.Lock()
	d.t.dockHeight = dockRows
	d.t.stateMu.Unlock()
	d.cols, d.rows, d.lines = 0, 0, nil
	return d.t.writeString(b.String())
}
