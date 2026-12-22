package ui

import (
	"fmt"
	"strings"
	"sync"
)

const (
	dockLabel  = "› "
	dockRows   = 3
	savePos    = "\x1b7"
	restorePos = "\x1b8"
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
	t.stateMu.Unlock()
	_ = t.writeString("\x1b[?1049h\x1b[H\x1b[2J" + contentRegion(rows-dockRows))
	return sync.OnceFunc(func() {
		t.stateMu.Lock()
		t.screenRows = 0
		t.stateMu.Unlock()
		_ = t.writeString("\x1b[r\x1b[?1049l")
	})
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
// dock resumes from. An inline terminal owns its scrollback and reports false.
func (t *Terminal) Repaint(draw func()) bool {
	if !t.FullScreen() {
		return false
	}
	_, rows := t.Size()
	t.stateMu.Lock()
	if t.screenRows != 0 {
		t.screenRows = rows
	}
	t.stateMu.Unlock()
	_ = t.writeString("\x1b[r\x1b[H\x1b[2J" + contentRegion(rows-dockRows))
	draw()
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
	ready = fit(dockText(ready), width-3)
	room := width - 2 - cells(ready)
	left = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(NormalizePastedText(left))
	left = fit(strings.TrimSpace(left), room-1)
	return paint("●", 7, color) + " " + left + strings.Repeat(" ", max(0, room-cells(left))) + paint(ready, 1, color)
}

func dockMenu(matches []SlashCommand, sel, width, rows int, lang string, color bool) ([]string, string) {
	// The key hint replaces the status, leaving two rows for output.
	perPage := min(6, rows-dockRows-2)
	if len(matches) == 0 || perPage < 1 {
		return nil, ""
	}
	start := sel / perPage * perPage
	end := min(start+perPage, len(matches))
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
		desc := fit(dockText(cmd.Description), width-nameWidth-4)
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

func (d *promptDock) erase(b *strings.Builder, rows int) {
	for row := d.rows - len(d.lines) + 1; row <= min(rows, d.rows); row++ {
		fmt.Fprintf(b, "\x1b[%d;1H\x1b[2K", row)
	}
}

func (d *promptDock) render(buf []rune, cursor int, matches []SlashCommand, sel, cols, rows int) error {
	t := d.t
	width := cols - 1
	t.stateMu.Lock()
	left, ready, screenRows := t.statusLeft, t.statusReady, t.screenRows
	if t.taskProgress != "" {
		left = t.taskProgress
	}
	if screenRows != 0 {
		t.screenRows = rows
	}
	t.stateMu.Unlock()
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
	label, input, col := layoutInputLine(dockLabel, buf, cursor, false, cols)
	line := paint(label, 4, color) + cleanText(strings.ReplaceAll(input, "\n", ""))
	if compact {
		return d.inline.RenderWithCursor([]string{line}, 0, col)
	}
	menu, status := dockMenu(matches, sel, width, rows, d.lang, color)
	if len(menu) == 0 {
		status = dockStatus(left, ready, width, color)
	}
	lines := append(menu, paint(strings.Repeat("─", width), 0, color), line, status)
	if screenRows == 0 {
		return d.inline.RenderWithCursor(lines, len(lines)-2, col)
	}

	var b strings.Builder
	// Either dimension redraws every row: the rows moved, or the lines were
	// padded for a width that is no longer there.
	changed := d.cols != cols || d.rows != rows || len(d.lines) != len(lines)
	if changed {
		// Recover the output position *before* growing the dock. Saving it
		// on every keystroke would instead save the editing cursor.
		if d.rows != 0 {
			d.erase(&b, rows)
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
			fmt.Fprintf(&b, "\x1b[%d;1H\x1b[2K%s", rows-len(lines)+1+i, line)
		}
	}
	fmt.Fprintf(&b, "\x1b[%d;%dH", rows-1, col+1)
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
	_, rows := d.t.Size()
	d.t.stateMu.Lock()
	active := d.t.screenRows != 0
	d.t.stateMu.Unlock()
	if !active {
		d.cols, d.rows, d.lines = 0, 0, nil
		return nil
	}
	var b strings.Builder
	d.erase(&b, rows)
	b.WriteString(contentRegion(rows - dockRows))
	b.WriteString(restorePos)
	d.cols, d.rows, d.lines = 0, 0, nil
	return d.t.writeString(b.String())
}
