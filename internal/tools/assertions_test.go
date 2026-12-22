package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyAssertions(t *testing.T) {
	ws := t.TempDir()
	tm := NewTaskManager()
	tm.tasks["task-1"] = &BackgroundTask{ID: "task-1", Status: TaskDone}
	env := &Env{Workspace: ws, Tasks: tm}
	tool := &ManageTaskTool{}
	call := func(fields string) (string, error) {
		return tool.Execute(context.Background(), json.RawMessage(`{"action":"verify","task_id":"task-1",`+fields+`}`), env)
	}
	if err := os.WriteFile(filepath.Join(ws, "blank"), []byte(" \t\n\u3000"), 0600); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"a/b":[{"~":null}],"key":"CANARY"}`)
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	if err := os.WriteFile(filepath.Join(ws, "a"), data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args             string
		business, passed bool
	}{
		{`"checks":[{"kind":"non_empty","path":"blank"}]`, false, false},
		{`"checks":[{"kind":"exit_code","expected":0}]`, false, false},
		{`"checks":[{"kind":"exit_code","expected":1},{"kind":"non_empty","path":"a"}]`, true, false},
		{`"path":"a","sha256":"` + digest + `"`, true, true},
		{`"checks":[{"kind":"file_exists","path":"absent","expected":false},{"kind":"file_size","path":"a","min_bytes":1,"max_bytes":100},{"kind":"sha256","path":"a","expected":"` + digest + `"},{"kind":"regex","path":"a","pattern":"CANARY"},{"kind":"json_field","path":"a","pointer":"/a~1b/0/~0","equals":null}]`, true, true},
		{`"checks":[{"kind":"json_field","path":"a","pointer":"/missing","equals":null}]`, false, false},
	} {
		out, err := call(tc.args)
		var r map[string]any
		if err != nil || json.Unmarshal([]byte(out), &r) != nil || r["business_verified"] != tc.business || r["passed"] != tc.passed || r["provenance_verified"] != false || strings.Contains(out, "CANARY") || r["process"].(map[string]any)["exited_ok"] != true {
			t.Fatal(out, err)
		}
	}
	for _, checks := range []string{`[]`, `[{"kind":"regex","path":"a","pattern":"["}]`, `[{"kind":"json_field","path":"a","pointer":"/~2","exists":true}]`, `[` + strings.Repeat(`{"kind":"exit_code","expected":0},`, 16) + `{"kind":"exit_code","expected":0}]`} {
		if _, err := call(`"checks":` + checks); err == nil {
			t.Fatal(checks)
		}
	}
	for _, size := range []int64{(4 << 20) + 1, (64 << 20) + 1} {
		if err := os.Truncate(filepath.Join(ws, "a"), size); err != nil {
			t.Fatal(err)
		}
		check := `{"kind":"regex","path":"a","pattern":"CANARY"}`
		if size > 64<<20 {
			check = `{"kind":"sha256","path":"a","expected":"` + digest + `"}`
		}
		if out, err := call(`"checks":[` + check + `]`); err != nil || !strings.Contains(out, `"business_verified":false`) {
			t.Fatal(out, err)
		}
	}
}

func TestVerifyRejectWholeBatch(t *testing.T) {
	ws := t.TempDir()
	tm := NewTaskManager()
	tm.tasks["t"] = &BackgroundTask{ID: "t", Status: TaskDone}
	for _, name := range []string{"safe", "target"} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte("CANARY"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	bad := []string{"../outside", "dir/../safe", filepath.Join(t.TempDir(), "missing"), "."}
	if err := os.Symlink("safe", filepath.Join(ws, "sym")); err == nil {
		bad = append(bad, "sym")
	}
	if err := os.Link(filepath.Join(ws, "target"), filepath.Join(ws, "hard")); err == nil {
		bad = append(bad, "hard", "target")
	}
	for _, name := range bad {
		raw := fmt.Sprintf(`{"action":"verify","task_id":"t","checks":[{"kind":"regex","path":"safe","pattern":"CANARY"},{"kind":"file_exists","path":%q}]}`, name)
		out, err := (&ManageTaskTool{}).Execute(context.Background(), json.RawMessage(raw), &Env{Workspace: ws, Tasks: tm})
		if err != deniedPath || out != "" {
			t.Fatalf("%s: %s %v", name, out, err)
		}
	}
}
