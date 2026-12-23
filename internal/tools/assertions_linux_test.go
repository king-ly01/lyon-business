//go:build linux

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestVerifyHostInspectionsLinux: process_running finds this test's own process by its
// comm name and honours expected; window_title cannot look at anything here and fails
// closed. Neither establishes business verification alone, and a failing one spoils
// it for the artifact checks beside it.
func TestVerifyHostInspectionsLinux(t *testing.T) {
	comm := strings.TrimSuffix(func() string {
		data, err := os.ReadFile("/proc/self/comm")
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}(), "\n")
	if comm == "" || strings.Contains(comm, " ") {
		t.Fatal("unexpected comm name", comm)
	}
	if running, ok := processRunning(comm); !ok || !running {
		t.Fatalf("processRunning(%q) = %v, %v; want the test's own process found", comm, running, ok)
	}
	if running, ok := processRunning("lyon-business-no-such-process-9f3a"); !ok || running {
		t.Fatalf("processRunning(missing) = %v, %v", running, ok)
	}
	if running, ok := processRunning("/bin/sh"); ok && running {
		t.Fatal("processRunning matched a path against a comm name")
	}

	ws := t.TempDir()
	tm := NewTaskManager()
	tm.tasks["task-1"] = &BackgroundTask{ID: "task-1", Status: TaskDone}
	env := &Env{Workspace: ws, Tasks: tm}
	tool := &ManageTaskTool{}
	if err := os.WriteFile(filepath.Join(ws, "a"), []byte("CANARY"), 0600); err != nil {
		t.Fatal(err)
	}
	name := func(extra string) string { return `{"kind":"process_running","name":"` + comm + `"` + extra + `}` }
	for _, tc := range []struct {
		checks   []string
		business bool
		passed   bool
		results  []bool
	}{
		{[]string{name("")}, false, false, []bool{true}},
		{[]string{name(`,"expected":false`)}, false, false, []bool{false}},
		{[]string{`{"kind":"process_running","name":"lyon-business-no-such-process-9f3a","expected":false}`}, false, false, []bool{true}},
		{[]string{`{"kind":"window_title","pattern":"."}`}, false, false, []bool{false}},
		{[]string{`{"kind":"window_title","pattern":".","expected":false}`}, false, false, []bool{false}},
		{[]string{`{"kind":"exit_code","expected":0}`, name("")}, false, false, []bool{true, true}},
		{[]string{`{"kind":"exit_code","expected":0}`, `{"kind":"window_title","pattern":"x"}`, `{"kind":"process_running","name":"x","expected":false}`}, false, false, []bool{true, false, true}},
		{[]string{name(""), `{"kind":"non_empty","path":"a"}`}, true, true, []bool{true, true}},
		// A signal that fails spoils the artifact checks beside it, as in the reference.
		{[]string{name(`,"expected":false`), `{"kind":"non_empty","path":"a"}`}, false, false, []bool{false, true}},
		{[]string{`{"kind":"window_title","pattern":"CANARY"}`, `{"kind":"file_exists","path":"a"}`}, false, false, []bool{false, true}},
	} {
		raw, _ := json.Marshal(map[string]any{"action": "verify", "task_id": "task-1", "checks": json.RawMessage("[" + strings.Join(tc.checks, ",") + "]")})
		out, err := tool.Execute(context.Background(), raw, env)
		var r map[string]any
		if err != nil || json.Unmarshal([]byte(out), &r) != nil {
			t.Fatalf("%s: %v %s", tc.checks, err, out)
		}
		var results []bool
		for _, item := range r["results"].([]any) {
			m := item.(map[string]any)
			results = append(results, m["passed"].(bool))
			if _, ok := m["detail"]; ok != (m["kind"] == "window_title") {
				t.Fatalf("%s: result %v carries detail only for an unavailable inspection", tc.checks, m)
			}
		}
		if r["business_verified"] != tc.business || r["passed"] != tc.passed || !slices.Equal(results, tc.results) || strings.Contains(out, "CANARY") {
			t.Fatalf("%s: business_verified=%v passed=%v results=%v, want %v %v %v", tc.checks, r["business_verified"], r["passed"], results, tc.business, tc.passed, tc.results)
		}
	}

	// Delegate verification judges the host inspections the same way; exit_code stays
	// unsupported there and a window_title check can never be satisfied on Linux. It
	// is still a verdict on what the delegate produced: signals alone never verify.
	signals := []string{name(""), `{"kind":"window_title","pattern":"."}`, `{"kind":"process_running","name":"lyon-business-no-such-process-9f3a","expected":false}`}
	parse := func(raw []string) []Assertion {
		var checks []Assertion
		for _, c := range raw {
			var a Assertion
			if err := json.Unmarshal([]byte(c), &a); err != nil {
				t.Fatal(c, err)
			}
			checks = append(checks, a)
		}
		return checks
	}
	want := []string{"#2 window_title", "delegate verification requires at least one artifact assertion"}
	if failures, err := VerifyDelegate(ws, parse(signals)); err != nil || !slices.Equal(failures, want) {
		t.Fatalf("VerifyDelegate = %v, %v", failures, err)
	}
	if failures, err := VerifyDelegate(ws, parse(append([]string{`{"kind":"file_exists","path":"a"}`}, signals...))); err != nil || !slices.Equal(failures, []string{"#3 window_title"}) {
		t.Fatalf("VerifyDelegate with an artifact check = %v, %v", failures, err)
	}
}
