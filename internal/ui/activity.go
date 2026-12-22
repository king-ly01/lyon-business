package ui

// ShowActivity updates the last dock row without moving the output cursor.
func (t *Terminal) ShowActivity(status string) {
	t.stateMu.Lock()
	active, left, progress := t.screenRows != 0, t.statusLeft, t.taskProgress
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
	_ = t.writeString(savePos + "\x1b[" + itoa(rows) + ";1H\x1b[2K" + line + restorePos)
}
