package ui

import (
	"strings"
	"testing"
)

func TestDockTaskWidth(t *testing.T) {
	line := dockStatus(TaskProgress(1, 3, strings.Repeat("检查", 30)), "ready", 32, false)
	if !strings.Contains(line, "[1/3] ▸ 检查") || cells(line) > 32 || TaskProgress(3, 3, "") != "[3/3] ✓" || TaskProgress(0, 0, "") != "" {
		t.Fatal(line)
	}
}
