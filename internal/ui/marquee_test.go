package ui

import (
	"strings"
	"testing"
	"time"
)

func TestStripShellBoilerplateAndFormatToolMarquee(t *testing.T) {
	got := StripShellBoilerplate("set -euo pipefail\ncd /repo && git push origin v0.22.0")
	if got != "git push origin v0.22.0" {
		t.Fatalf("StripShellBoilerplate = %q", got)
	}
	if m := FormatToolMarquee("shell", `{"command":"set -o pipefail; export X=1; go test ./..."}`, 60); m != "Bash(go test ./...)" {
		t.Fatalf("FormatToolMarquee shell = %q", m)
	}
	if m := FormatToolMarquee("read_file", `{"path":"internal/ui/dock.go"}`, 60); m != "Read(internal/ui/dock.go)" {
		t.Fatalf("FormatToolMarquee read = %q", m)
	}
	if m := FormatToolMarquee("edit_file", `{"path":"internal/cli/cli.go"}`, 60); m != "Edit(internal/cli/cli.go)" {
		t.Fatalf("FormatToolMarquee edit = %q", m)
	}
}

func TestActivityMarqueeLinesBoundsAndOrdering(t *testing.T) {
	now := time.Now()
	items := []ActivityItem{
		{Key: "t1", Kind: ActivityTool, StartedClock: "13:35:15", Started: now.Add(-3 * time.Second), Label: "Bash(go test ./...)", Status: "running"},
		{Key: "a1", Kind: ActivitySubagent, StartedClock: "13:34:48", Started: now.Add(-15 * time.Second), Label: "Agent:QA (6.3-astra)", Detail: "Read(voice.go)", ToolsDone: 3, Status: "running"},
		{Key: "b1", Kind: ActivityBackground, StartedClock: "13:34:50", Started: now.Add(-10 * time.Second), Label: "BgTask(release)", Status: "running"},
	}
	lines := activityMarqueeLines(items, 100, 4, 2, true)
	if len(lines) != 3 {
		t.Fatalf("len(lines) = %d, want 3", len(lines))
	}
	p0 := StripANSI(lines[0])
	if !strings.Contains(p0, "Agent:QA (6.3-astra)") || !strings.Contains(p0, "3 tools") || !strings.Contains(p0, "running") {
		t.Fatalf("unexpected subagent row: %q", p0)
	}
	for _, l := range activityMarqueeLines(items, 42, 2, 1, false) {
		if DisplayWidth(l) > 42 {
			t.Fatalf("narrow row overflowed 42 cells: %q (%d)", l, DisplayWidth(l))
		}
	}
}
