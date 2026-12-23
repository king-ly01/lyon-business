//go:build unix

package cli

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/model"
)

// TestV030CLIBackgroundTaskLimitAndCleanup launches background tasks with the
// POSIX shell builtin exec and confirms reaping through kill(pid, 0), so it is
// kept out of v030_test.go rather than skipped on Windows.
func TestV030CLIBackgroundTaskLimitAndCleanup(t *testing.T) {
	ws, _, _ := e2eSetupEnv(t, "en")
	background := func(id string) model.ToolCall {
		return toolCall(id, "background_run", `{"command":"exec sleep 60"}`)
	}
	var fleet []model.ToolCall
	for i := 1; i <= 16; i++ {
		fleet = append(fleet, background(fmt.Sprintf("bg-%d", i)))
	}
	fleet = append(fleet, toolCall("running", "manage_task", `{"action":"list"}`))
	srv := newCLIChatServer(t,
		sseHandler("", "", fleet),
		sseHandler("", "", []model.ToolCall{background("overflow")}),
		sseHandler("", "", []model.ToolCall{
			toolCall("kill", "manage_task", `{"action":"kill","task_id":"task-1"}`),
			background("bg-17"),
		}),
		sseHandler("fleet at capacity", "", nil))
	configureProfile(t, srv.URL(), "mock-model")
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--auto", "--sandbox", "off"},
		"start the fleet\r/tasks\r\r/exit\r")
	assertNoForbiddenCLI(t, out)
	if code != 0 || !v030InOrder(out, "background task limit reached", "fleet at capacity", "Background Tasks\n") {
		t.Fatalf("code=%d stdout=%s stderr=%s", code, out, stderr)
	}
	if got, _ := findToolMessage(v030RequestBody(t, srv, 2), "overflow"); !strings.Contains(got, "Error: background task limit reached") {
		t.Errorf("17th start: model saw %q", got)
	}
	first, last := v030RequestBody(t, srv, 1), v030RequestBody(t, srv, 3)
	running, _ := findToolMessage(first, "running")
	if got, _ := findToolMessage(last, "kill"); got != "killed task-1" {
		t.Errorf("manage_task kill: model saw %q", got)
	}
	pids := make(map[int]bool)
	for i := 1; i <= 17; i++ {
		body := first
		if i == 17 {
			body = last
		}
		result, _ := findToolMessage(body, fmt.Sprintf("bg-%d", i))
		var id, pid int
		if _, err := fmt.Sscanf(result, "started task-%d (pid=%d)", &id, &pid); err != nil || id != i || pid <= 0 || pids[pid] {
			t.Fatalf("start %d: %q", i, result)
		}
		pids[pid] = true
		if i <= 16 && !strings.Contains(running, fmt.Sprintf("task-%d [running] pid=%d ", i, pid)) {
			t.Errorf("task-%d was not running at capacity: %s", i, running)
		}
		status := "running"
		if i == 1 {
			status = "killed"
		}
		if row := fmt.Sprintf("  task-%d [%s] pid=%d exit=", i, status, pid); !strings.Contains(out, row) {
			t.Errorf("/tasks missing %q", row)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for pid := range pids {
		for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("pid %d not reaped after Run: %v", pid, err)
		}
	}
}
