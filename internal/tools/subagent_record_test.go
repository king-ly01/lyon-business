//go:build linux

package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/store"
)

func TestSubagentRecordLimits(t *testing.T) {
	dir := t.TempDir()
	s, err := store.OpenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	path, err := s.SubagentPath("session")
	if err != nil {
		t.Fatal(err)
	}
	p, err := permissions.NewManager(dir, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	tm := NewTaskManager()
	defer tm.KillAll()
	large := NewSubagentRecord("task", "example", 10, p)
	large.WorktreePath = strings.Repeat("x", 128<<10)
	if tm.SaveSubagent(s, "session", &large) == nil {
		t.Error("saved unreadable oversized record")
	}
	tm.KillAll()
	rows := make([]SubagentRecord, 65)
	for i := range rows {
		rows[i] = NewSubagentRecord("task", "example", 10, p)
		rows[i].ID = fmt.Sprintf("sub-%d", i+1)
		rows[i].Status = "completed"
	}
	for _, tc := range []struct {
		count, size int
		valid       bool
	}{{64, 128 << 10, true}, {65, 0, false}, {1, (128 << 10) + 1, false}} {
		data, err := json.Marshal(rows[:tc.count])
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, strings.Repeat(" ", max(0, tc.size-len(data)))...)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		err = tm.RecoverSubagents(s, "session")
		if (err == nil) != tc.valid {
			t.Errorf("%d rows, %d bytes: %v", tc.count, len(data), err)
		}
		if tc.valid {
			r := NewSubagentRecord("extra", "example", 10, p)
			if tm.SaveSubagent(s, "session", &r) == nil {
				t.Error("saved 65th record")
			}
		}
		tm.KillAll()
	}
}

func TestSubagentRecovery(t *testing.T) {
	dir := t.TempDir()
	s, err := store.OpenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SubagentPath("../x"); err == nil {
		t.Fatal("traversal")
	}
	path, err := s.SubagentPath("session")
	if err != nil {
		t.Fatal(err)
	}
	p, err := permissions.NewManager(dir, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	tm := NewTaskManager()
	r := NewSubagentRecord("sensitive-prompt", "example", 10, p)
	if err = tm.SaveSubagent(s, "session", &r); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]os.FileMode{path: 0600, path + ".lock": 0600, filepath.Dir(path): 0700} {
		if st, err := os.Stat(name); err != nil || st.Mode().Perm() != mode {
			t.Fatal(name, err)
		}
	}
	other := NewTaskManager()
	if other.RecoverSubagents(s, "session") == nil {
		t.Fatal("live owner stolen")
	}
	tm.KillAll()
	for _, name := range []string{path, path + ".lock", filepath.Dir(path)} {
		bad, good := os.FileMode(0644), os.FileMode(0600)
		if name == filepath.Dir(path) {
			bad, good = 0755, 0700
		}
		if err = os.Chmod(name, bad); err != nil {
			t.Fatal(err)
		}
		if other.RecoverSubagents(s, "session") == nil {
			t.Fatal("unsafe mode", name)
		}
		if st, _ := os.Stat(name); st.Mode().Perm() != bad {
			t.Fatal("chmod")
		}
		if err = os.Chmod(name, good); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err = other.RecoverSubagents(s, "session"); err != nil {
			t.Fatal(err)
		}
		out, err := (&ManageTaskTool{}).Execute(t.Context(), []byte(`{"action":"subagents"}`), &Env{Tasks: other, SessionID: "session"})
		if err != nil || !strings.Contains(out, `"status":"interrupted"`) || !strings.Contains(out, `"finished_at":null`) || strings.Contains(out, "sensitive-prompt") {
			t.Fatal(out, err)
		}
		other.KillAll()
	}
	files, _ := filepath.Glob(filepath.Join(dir, "execution-audit", "*.jsonl"))
	if len(files) != 1 {
		t.Fatal(files)
	}
	data, _ := os.ReadFile(files[0])
	if !strings.Contains(string(data), `"origin":"recovery"`) || !strings.Contains(string(data), `"stage":"subagent_final"`) {
		t.Fatal(string(data))
	}
}
