//go:build unix

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/store"
)

func TestBackgroundRecoveryAndPermissions(t *testing.T) {
	isolateToolDirs(t)
	dir := t.TempDir()
	s, err := store.OpenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	tm := NewTaskManager()
	defer tm.KillAll()
	folder := filepath.Join(dir, "background")
	path := filepath.Join(folder, "session.json")
	if err = os.Mkdir(folder, 0755); err != nil {
		t.Fatal(err)
	}
	if tm.BindBackground(s, "session", nil) == nil {
		t.Fatal("accepted public directory")
	}
	info, _ := os.Stat(folder)
	if info.Mode().Perm() != 0755 {
		t.Fatal(info.Mode())
	}
	if err = os.Chmod(folder, 0700); err != nil {
		t.Fatal(err)
	}
	record := `{"version":1,"next":9,"tasks":[{"id":"task-6","status":"running","exit_code":null,"started_at":1234,"finished_at":null}]}`
	if err = os.WriteFile(path, []byte(record), 0644); err != nil {
		t.Fatal(err)
	}
	if tm.BindBackground(s, "session", nil) == nil {
		t.Fatal("accepted public file")
	}
	info, _ = os.Stat(path)
	if info.Mode().Perm() != 0644 {
		t.Fatal(info.Mode())
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	var calls int
	audit := func(id string, status TaskStatus, code *int, origin string) error {
		if code != nil {
			t.Errorf("interrupted exit code: %d", *code)
		}
		calls++
		b, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(b), "interrupted") || id != "task-6" || status != TaskInterrupted || origin != "recovery" {
			t.Errorf("before callback: %s %v %s %s", b, err, status, origin)
		}
		return errors.New("audit failed")
	}
	if err = tm.BindBackground(s, "session", audit); err != nil {
		t.Fatal(err)
	}
	other := NewTaskManager()
	defer other.KillAll()
	if other.BindBackground(s, "session", audit) == nil {
		t.Fatal("two owners")
	}
	got, err := tm.Status("task-6")
	if err != nil || got.PID != 0 || got.Status != TaskInterrupted || got.AuditWritten == nil || *got.AuditWritten {
		t.Fatal(got, err)
	}
	tm.KillAll()
	if err = other.BindBackground(s, "session", audit); err != nil || calls != 1 {
		t.Fatal(calls, err)
	}
	out, err := (&ManageTaskTool{}).Execute(t.Context(), json.RawMessage(`{"action":"status","task_id":"task-6"}`), &Env{Tasks: other})
	var reply map[string]json.RawMessage
	if err != nil || json.Unmarshal([]byte(out), &reply) != nil || string(reply["status"]) != `"interrupted"` || string(reply["exit_code"]) != "null" || string(reply["finished_at"]) != "null" {
		t.Error(out, err)
	}
	snap, err := other.StartWithSandbox(t.TempDir(), "echo CANARY", sandbox.ModeOff)
	if err != nil || snap.ID != "task-9" {
		t.Fatal(snap, err)
	}
	got, err = other.Wait(context.Background(), snap.ID, 5*time.Second)
	if err != nil || got.Status != TaskDone {
		t.Fatal(got, err)
	}
	b, err := os.ReadFile(path)
	if err != nil || strings.ContainsAny(string(b), "CY") || !strings.Contains(string(b), `"next":10`) {
		t.Fatal(string(b), err)
	}
	var r backgroundRecord
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.DisallowUnknownFields()
	if d.Decode(&r) != nil || len(r.Tasks) != 2 {
		t.Fatal(string(b))
	}
	if r.Tasks[0].FinishedAt != nil || r.Tasks[0].ExitCode != nil {
		t.Fatal(string(b))
	}
}

func TestBackgroundWaitAndFinal(t *testing.T) {
	isolateToolDirs(t)
	ws := t.TempDir()
	tm := NewTaskManager()
	defer tm.KillAll()
	s, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = tm.BindBackground(s, "s", nil); err != nil {
		t.Fatal(err)
	}
	env := &Env{Workspace: ws, Tasks: tm}
	tool := &ManageTaskTool{}
	for _, origin := range []string{"monitor", "failed", "kill", "clear", "race"} {
		var count atomic.Int32
		command := "sleep 30"
		if origin == "monitor" || origin == "race" {
			command = "true"
		}
		if origin == "failed" {
			command = "exit 7"
		}
		snap, err := tm.start(ws, "s", command, sandbox.ModeOff, func(id string, status TaskStatus, code *int, source string) error {
			if status == TaskKilled && code != nil || status == TaskDone && (code == nil || *code != 0) {
				t.Errorf("unexpected exit code for %s: %v", status, code)
			}
			count.Add(1)
			if origin == "failed" {
				if source != "monitor" || status != TaskFailed || code == nil || *code != 7 {
					t.Errorf("failed task: %s %s %v", source, status, code)
				}
			} else if origin != "race" && source != origin {
				t.Errorf("%s: %s", origin, source)
			}
			return errors.New("unavailable")
		})
		if err != nil {
			t.Fatal(err)
		}
		call := func(action string) (string, error) {
			return tool.Execute(context.Background(), json.RawMessage(fmt.Sprintf(`{"action":%q,"task_id":%q,"timeout_secs":1}`, action, snap.ID)), env)
		}
		switch origin {
		case "kill":
			if _, err := call("verify"); err == nil || !strings.Contains(err.Error(), "running") {
				t.Fatal(err)
			}
			out, err := call("wait")
			if err != nil || !strings.Contains(out, `"timed_out":true`) || !strings.Contains(out, "running") {
				t.Fatal(out, err)
			}
		case "race":
			var wg sync.WaitGroup
			for _, a := range []string{"kill", "clear", "wait"} {
				wg.Add(1)
				go func() { defer wg.Done(); _, _ = call(a) }()
			}
			wg.Wait()
		}
		if origin != "race" {
			action := origin
			if action == "monitor" || action == "failed" {
				action = "wait"
			}
			out, err := call(action)
			if err != nil || !strings.Contains(out, `"audit_written":false`) {
				t.Fatal(out, err)
			}
		}
		_ = tm.Kill(snap.ID)
		if count.Load() != 1 {
			t.Fatalf("%s: %d", origin, count.Load())
		}
	}
}
