package ui

// ShowActivity updates the last dock row without moving the output cursor.
func (t *Terminal) ShowActivity(status string) {
	t.stateMu.Lock()
	active, left := t.screenRows != 0, t.statusLeft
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
		line = dockStatus(left, status, cols-1, t.Color())
	}
	_ = t.writeString(savePos + "\x1b[" + itoa(rows) + ";1H\x1b[2K" + line + restorePos)
}
