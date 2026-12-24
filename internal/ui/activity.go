package ui

import (
	"io"
	"strings"
)

// ShowActivity updates the last dock row without moving the output cursor.
func (t *Terminal) ShowActivity(status string) {
	t.stateMu.Lock()
	board := t.boardAlt
	active, left, progress, screenRows := t.screenRows != 0, t.statusLeft, t.taskProgress, t.screenRows
	t.stateMu.Unlock()
	if !active {
		return
	}
	cols, rows := t.Size()
	if rows < 5 || cols < 24 {
		return
	}
	line := ""
	if status != "" {
		if progress != "" {
			left = progress
			status = fit(dockText(status), (cols-1)/2)
		}
		line = dockStatus(left, status, cols-1, t.Color())
	}
	prefix := savePos
	if rows != screenRows {
		// The grid changed while a task was running: re-home the content region
		// so output keeps scrolling above the dock's new rows.
		prefix += "\x1b[r" + contentRegion(max(1, rows-dockRows-board))
		t.stateMu.Lock()
		if t.screenRows != 0 {
			t.screenRows = rows
		}
		t.stateMu.Unlock()
	}
	_ = t.writeString(prefix + "\x1b[" + itoa(rows) + ";1H\x1b[2K" + rowStartSeq + line + rowEndSeq + restorePos)
}

// ShowBusyInput shows text typed while a task runs in the dock's input row,
// without moving the output cursor; empty text clears the row. An inline
// terminal has no spare row and reports false, so the caller echoes itself.
func (t *Terminal) ShowBusyInput(text string) bool {
	t.stateMu.Lock()
	board := t.boardAlt
	active, screenRows := t.screenRows != 0, t.screenRows
	t.stateMu.Unlock()
	if !active {
		return false
	}
	cols, rows := t.Size()
	if rows < 5 || cols < 8 {
		return true
	}
	line := ""
	if text != "" {
		line = paint(dockLabel, 4, t.Color()) + fit(cleanText(strings.ReplaceAll(text, "\n", "")), cols-2)
	}
	prefix := savePos
	if rows != screenRows {
		prefix += "\x1b[r" + contentRegion(max(1, rows-dockRows-board))
		t.stateMu.Lock()
		if t.screenRows != 0 {
			t.screenRows = rows
		}
		t.stateMu.Unlock()
	}
	_ = t.writeString(prefix + "\x1b[" + itoa(rows-1) + ";1H\x1b[2K" + rowStartSeq + line + rowEndSeq + restorePos)
	return true
}

// Inline frames keep the cursor at their origin. Content writers erase the
// overlay under the same lock before committing permanent scrollback.
func (t *Terminal) eraseInlineBoard() {
	if t.boardRows != 0 {
		_, _ = io.WriteString(t.out, "\r\x1b[J")
		t.boardRows = 0
	}
}
func (t *Terminal) ShowAgentBoard(lines []string) {
	if t == nil {
		return
	}
	if !t.TTY() {
		return
	}
	cols, rows := t.Size()
	n := min(len(lines), max(0, rows-dockRows-2))
	if cols < 12 {
		n = 0
	}
	t.writeMu.Lock()
	t.stateMu.Lock()
	alt := t.screenRows != 0
	old := t.boardAlt
	if alt {
		t.boardAlt = n
	}
	t.stateMu.Unlock()
	if n == 0 && old == 0 && t.boardRows == 0 {
		t.writeMu.Unlock()
		return
	}
	var b strings.Builder
	b.WriteString("\x1b[?2026h")
	if alt {
		b.WriteString(savePos + contentRegion(max(1, rows-dockRows-n)))
		for i := n; i < old && i < rows-dockRows; i++ {
			b.WriteString("\x1b[" + itoa(rows-dockRows-i) + ";1H\x1b[2K")
		}
	} else if t.boardRows != 0 {
		b.WriteString("\r\x1b[J")
	}
	for i, line := range lines[:n] {
		if alt {
			b.WriteString("\x1b[" + itoa(rows-dockRows-n+1+i) + ";1H\x1b[2K")
		} else if i != 0 {
			b.WriteString("\r\n")
		}
		b.WriteString(rowStartSeq + fit(dockText(line), cols-1) + rowEndSeq)
	}
	if alt {
		b.WriteString(restorePos)
	} else {
		t.boardRows = n
		if n > 1 {
			b.WriteString("\x1b[" + itoa(n-1) + "A")
		}
		b.WriteString("\r")
	}
	b.WriteString("\x1b[?2026l")
	_, _ = io.WriteString(t.out, b.String())
	t.writeMu.Unlock()
	if alt && n != old {
		t.ReflowTranscript()
	}
}
