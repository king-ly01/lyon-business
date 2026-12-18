package workflow

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/king-ly01/lyonex/internal/sandbox"
)

func TestDAGCycleAndResumableExecution(t *testing.T) {
	cyclic := Spec{
		Name: "cycle",
		Nodes: []Node{
			{ID: "a", DependsOn: []string{"b"}, Command: "echo a"},
			{ID: "b", DependsOn: []string{"a"}, Command: "echo b"},
		},
	}
	if _, err := TopologicalWaves(cyclic); err == nil {
		t.Fatal("expected cycle error")
	}

	dir := filepath.Join(t.TempDir(), "runs")
	work := t.TempDir()
	marker := filepath.Join(work, "step1.count")
	spec := Spec{
		Name: "build-and-test",
		Nodes: []Node{
			{ID: "step1", Command: "printf x >> " + marker},
			{ID: "step2", DependsOn: []string{"step1"}, Command: "test -f ready.flag"},
		},
	}
	r1, err := ExecuteOrResume(dir, "run-1", spec, work, sandbox.ModeOff)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if r1.Nodes["step1"].Status != StatusCompleted || r1.Nodes["step2"].Status != StatusFailed {
		t.Fatalf("unexpected r1: %+v", r1.Nodes)
	}

	// Satisfy step2 and resume: step1 must NOT re-execute!
	if err := os.WriteFile(filepath.Join(work, "ready.flag"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2, err := ExecuteOrResume(dir, "run-1", spec, work, sandbox.ModeOff)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if r2.Nodes["step1"].Status != StatusCompleted || r2.Nodes["step2"].Status != StatusCompleted {
		t.Fatalf("unexpected r2: %+v", r2.Nodes)
	}
	got, err := os.ReadFile(marker)
	if err != nil || string(got) != "x" {
		t.Fatalf("step1 re-executed on resume: %q %v", string(got), err)
	}
}

func TestWorkflowRespectsReadOnlySandbox(t *testing.T) {
	if !sandbox.Supported() {
		t.Skip("sandbox not supported on this host")
	}
	dir := filepath.Join(t.TempDir(), "runs")
	work := t.TempDir()
	spec := Spec{
		Name: "ro-check",
		Nodes: []Node{
			{ID: "write_attempt", Command: "touch blocked.txt"},
		},
	}
	r, err := ExecuteOrResume(dir, "ro-1", spec, work, sandbox.ModeReadOnly)
	if err != nil {
		t.Fatalf("ExecuteOrResume error: %v", err)
	}
	if r.Nodes["write_attempt"].Status != StatusFailed {
		t.Fatalf("workflow bypassed read-only sandbox: %+v", r.Nodes["write_attempt"])
	}
	if _, err := os.Stat(filepath.Join(work, "blocked.txt")); !os.IsNotExist(err) {
		t.Fatal("blocked.txt should not exist under read-only sandbox")
	}
}
