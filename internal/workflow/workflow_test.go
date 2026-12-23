package workflow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/sandbox"
)

func TestReviewBindsGateToRunAndCommand(t *testing.T) {
	dir, work := t.TempDir(), t.TempDir()
	spec := Spec{Nodes: []Node{
		{ID: "gate", Kind: KindApproval},
		{ID: "write", DependsOn: []string{"gate"}, Command: "echo reviewed > marker"},
	}}
	st, err := ExecuteOrResume(dir, "run", spec, work, sandbox.ModeOff)
	if err != nil {
		t.Fatal(err)
	}
	if pending, err := RunnableShellNodes(st, ""); err != nil || len(pending) != 0 {
		t.Fatalf("before gate: %v %v", pending, err)
	}
	if pending, err := RunnableShellNodes(st, "gate"); err != nil || len(pending) != 1 || pending[0].ID != "write" {
		t.Fatalf("after gate: %v %v", pending, err)
	}
	for _, id := range []string{"../run", "other"} {
		if _, err := ExecuteReviewed(dir, id, st, work, sandbox.ModeOff, "gate", nil); err == nil {
			t.Fatalf("accepted %q", id)
		}
	}
	disk, err := LoadRun(dir, "run")
	if err != nil || disk.Nodes["gate"].Status != StatusAwaitingApproval {
		t.Fatalf("gate changed: %v %v", disk, err)
	}
	disk.Spec.Nodes[1].Command = "echo substituted > marker"
	if err := SaveRun(dir, disk); err != nil {
		t.Fatal(err)
	}
	if _, err := ExecuteReviewed(dir, "run", st, work, sandbox.ModeOff, "gate", nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(work, "marker")); err != nil || strings.TrimSpace(string(got)) != "reviewed" {
		t.Fatalf("marker: %q %v", got, err)
	}
}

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

func TestWorkflowUTF8DepTruncationAndSaveError(t *testing.T) {
	chinese := strings.Repeat("中", 2000)
	pref := utf8Prefix(chinese, 4096)
	if len(pref) > 4096 || !utf8.ValidString(pref) {
		t.Fatalf("invalid utf8Prefix: len=%d valid=%v", len(pref), utf8.ValidString(pref))
	}

	dir := filepath.Join(t.TempDir(), "runs")
	work := t.TempDir()
	spec := Spec{
		Name: "utf8-dep",
		Nodes: []Node{
			{ID: "up", Command: `python3 -c 'print("中"*2000)'`},
			{ID: "down", DependsOn: []string{"up"}, Command: `test -n "$LYON_BUSINESS_WF_DEP_UP"`},
		},
	}
	r, err := ExecuteOrResume(dir, "utf8-1", spec, work, sandbox.ModeOff)
	if err != nil {
		t.Fatalf("utf8 workflow failed: %v", err)
	}
	if r.Nodes["up"].Status != StatusCompleted || r.Nodes["down"].Status != StatusCompleted {
		t.Fatalf("unexpected statuses: %+v", r.Nodes)
	}

	// Non-directory state path must return save error instead of succeeding silently.
	badDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badDir, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	spec2 := Spec{Name: "save-err", Nodes: []Node{{ID: "n1", Command: "echo ok"}}}
	if _, err := ExecuteOrResume(badDir, "err-1", spec2, work, sandbox.ModeOff); err == nil {
		t.Fatal("expected save error for unwritable state path")
	}
}

func TestHybridDAGAgentApprovalAndTimeout(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runs")
	work := t.TempDir()
	spec := Spec{
		Name:           "hybrid-pipeline",
		MaxConcurrency: 2,
		Nodes: []Node{
			{ID: "gather", Kind: KindShell, Command: "echo hello-dag"},
			{ID: "review", Kind: KindAgent, DependsOn: []string{"gather"}, Agent: "reviewer", Prompt: "Review output: {{dep.gather}}"},
			{ID: "gate", Kind: KindApproval, DependsOn: []string{"review"}, Description: "approve deploy"},
			{ID: "deploy", Kind: KindShell, DependsOn: []string{"gate"}, Command: "echo deployed"},
		},
	}
	runner := func(n Node, prompt string) (string, error) {
		if n.Agent != "reviewer" || prompt != "Review output: hello-dag" {
			return "", os.ErrInvalid
		}
		return "LGTM", nil
	}
	r1, err := ExecuteOrResumeWithRunner(dir, "hyb-1", spec, work, sandbox.ModeOff, runner)
	if err != nil {
		t.Fatalf("r1: %v", err)
	}
	if r1.Nodes["gather"].Status != StatusCompleted || r1.Nodes["review"].Output != "LGTM" || r1.Nodes["gate"].Status != StatusAwaitingApproval || r1.Nodes["deploy"].Status != StatusPending {
		t.Fatalf("unexpected r1: %+v", r1.Nodes)
	}

	if _, err := ApproveNode(dir, "hyb-1", "gate", work); err != nil {
		t.Fatalf("ApproveNode: %v", err)
	}
	r2, err := ExecuteOrResumeWithRunner(dir, "hyb-1", spec, work, sandbox.ModeOff, runner)
	if err != nil {
		t.Fatalf("r2: %v", err)
	}
	if r2.Nodes["deploy"].Status != StatusCompleted || r2.Nodes["deploy"].Output != "deployed" {
		t.Fatalf("unexpected r2: %+v", r2.Nodes)
	}

	tSpec := Spec{
		Name: "timeout-check",
		Nodes: []Node{
			{ID: "slow", Kind: KindShell, Command: "sleep 5", TimeoutSecs: 1},
		},
	}
	rt, err := ExecuteOrResume(dir, "to-1", tSpec, work, sandbox.ModeOff)
	if err != nil {
		t.Fatalf("timeout run err: %v", err)
	}
	if rt.Nodes["slow"].Status != StatusFailed || !strings.Contains(rt.Nodes["slow"].Output, "timed out") {
		t.Fatalf("expected timeout failure, got %+v", rt.Nodes["slow"])
	}
}

func TestWorkflowRefusesCrossWorkspaceAndDrainsLargeOutput(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runs")
	wsA := t.TempDir()
	wsB := t.TempDir()
	spec := Spec{
		Name: "ws-bound",
		Nodes: []Node{
			{ID: "gate", Kind: KindApproval, Description: "gate"},
		},
	}
	if _, err := ExecuteOrResume(dir, "ws-1", spec, wsA, sandbox.ModeOff); err != nil {
		t.Fatalf("r1: %v", err)
	}
	if _, err := ApproveNode(dir, "ws-1", "gate", wsB); err == nil {
		t.Fatal("expected cross-workspace approve error")
	}
	if _, err := ExecuteOrResume(dir, "ws-1", spec, wsB, sandbox.ModeOff); err == nil {
		t.Fatal("expected cross-workspace resume error")
	}

	bigSpec := Spec{
		Name: "big-out",
		Nodes: []Node{
			{ID: "flood", Kind: KindShell, Command: `python3 -c 'print("A"*160000)'`, TimeoutSecs: 5},
		},
	}
	r2, err := ExecuteOrResume(dir, "big-1", bigSpec, wsA, sandbox.ModeOff)
	if err != nil {
		t.Fatalf("big output run failed: %v", err)
	}
	if r2.Nodes["flood"].Status != StatusCompleted || !strings.HasSuffix(r2.Nodes["flood"].Output, "...[truncated]") {
		t.Fatalf("unexpected big output node: %+v", r2.Nodes["flood"])
	}
}
