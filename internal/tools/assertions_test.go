package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

// TestVerifyKindsSchemaAndValidation: manage_task and delegate accept nine check kinds,
// the two host inspections included, and refuse the shapes the kinds do not allow.
func TestVerifyKindsSchemaAndValidation(t *testing.T) {
	want := []string{"exit_code", "non_empty", "file_size", "file_exists", "sha256", "regex", "json_field", "process_running", "window_title"}
	// checkLists collects the kind enum of every checks/verify list in a schema, as
	// schema paths; each must carry the two new kinds and the fields they read.
	checkLists := func(t *testing.T, raw json.RawMessage) [][]string {
		t.Helper()
		var doc any
		if json.Unmarshal(raw, &doc) != nil {
			t.Fatalf("tool schema is not JSON: %s", raw)
		}
		var enums [][]string
		var walk func(node any)
		walk = func(node any) {
			switch n := node.(type) {
			case map[string]any:
				for _, key := range []string{"checks", "verify"} {
					if list, ok := n[key].(map[string]any); ok {
						props, _ := list["items"].(map[string]any)["properties"].(map[string]any)
						var enum []string
						if json.Unmarshal([]byte(mustJSON(t, props["kind"].(map[string]any)["enum"])), &enum) != nil {
							t.Fatalf("%s kind enum is not a list: %v", key, props["kind"])
						}
						if _, ok := props["name"]; !ok {
							t.Fatalf("%s items lack the name field: %v", key, props)
						}
						enums = append(enums, enum)
					}
				}
				for _, v := range n {
					walk(v)
				}
			case []any:
				for _, v := range n {
					walk(v)
				}
			}
		}
		walk(doc)
		if len(enums) == 0 {
			t.Fatalf("no check list in schema: %s", raw)
		}
		return enums
	}
	for _, tool := range []Tool{&ManageTaskTool{}, &DelegateTool{}} {
		for _, enum := range checkLists(t, tool.Parameters()) {
			if !slices.Equal(enum, want) {
				t.Fatalf("%s kinds = %v, want %v", tool.Name(), enum, want)
			}
		}
	}
	if len(checkLists(t, (&DelegateTool{}).Parameters())) < 2 {
		t.Fatal("delegate lost its batch verify list")
	}

	tm := NewTaskManager()
	tm.tasks["task-1"] = &BackgroundTask{ID: "task-1", Status: TaskDone}
	tool := &ManageTaskTool{}
	for _, check := range []string{
		`{"kind":"process_running"}`,
		`{"kind":"process_running","name":""}`,
		`{"kind":"process_running","name":"a/b"}`,
		`{"kind":"process_running","name":"a\\b"}`,
		`{"kind":"process_running","name":"a\nb"}`,
		`{"kind":"process_running","name":"` + strings.Repeat("n", 129) + `"}`,
		`{"kind":"process_running","name":"x","path":"a"}`,
		`{"kind":"process_running","name":"x","expected":"yes"}`,
		`{"kind":"window_title"}`,
		`{"kind":"window_title","pattern":"["}`,
		`{"kind":"window_title","pattern":"x","path":"a"}`,
		`{"kind":"window_title","pattern":"x","expected":1}`,
		`{"kind":"window_title","pattern":"x","name":"y"}`,
	} {
		if _, err := tool.Execute(context.Background(), json.RawMessage(`{"action":"verify","task_id":"task-1","checks":[`+check+`]}`), &Env{Workspace: t.TempDir(), Tasks: tm}); !errors.Is(err, invalidCheck) {
			t.Fatalf("%s accepted: %v", check, err)
		}
	}
	for _, check := range []string{`{"kind":"process_running","name":"x","expected":false}`, `{"kind":"window_title","pattern":"x","expected":false}`, `{"kind":"window_title","pattern":"x"}`} {
		if _, err := tool.Execute(context.Background(), json.RawMessage(`{"action":"verify","task_id":"task-1","checks":[`+check+`]}`), &Env{Workspace: t.TempDir(), Tasks: tm}); err != nil {
			t.Fatalf("%s rejected: %v", check, err)
		}
	}
}
