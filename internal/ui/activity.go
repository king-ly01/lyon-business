package ui

import "strings"

// ShowActivity updates the last dock row without moving the output cursor.
func (t *Terminal) ShowActivity(status string) {
	t.stateMu.Lock()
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
		prefix += "\x1b[r" + contentRegion(rows-dockRows)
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
		prefix += "\x1b[r" + contentRegion(rows-dockRows)
		t.stateMu.Lock()
		if t.screenRows != 0 {
			t.screenRows = rows
		}
		t.stateMu.Unlock()
	}
	_ = t.writeString(prefix + "\x1b[" + itoa(rows-1) + ";1H\x1b[2K" + rowStartSeq + line + rowEndSeq + restorePos)
	return true
}
