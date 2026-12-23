package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
)

func TestInlineBareWorkspaceFiles(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "SPEC.md"), []byte("spec content\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "src", "app.py"), []byte("print(1)\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "third.txt"), []byte("third\n"), 0o644)

	out := inlineBareWorkspaceFiles(dir, "Read `SPEC.md`, src/app.py, third.txt, and missing.py.")
	if !strings.Contains(out, "=== @SPEC.md ===\nspec content\n") {
		t.Fatalf("expected SPEC.md inlined, got: %s", out)
	}
	if !strings.Contains(out, "=== @src/app.py ===\nprint(1)\n") {
		t.Fatalf("expected src/app.py inlined, got: %s", out)
	}
	if strings.Contains(out, "third.txt ===") {
		t.Fatalf("expected at most 2 bare files inlined, got: %s", out)
	}
	if got := inlineBareWorkspaceFiles(dir, "missing.py only"); got != "missing.py only" {
		t.Fatalf("missing file should leave prompt unchanged, got: %s", got)
	}
}

func TestPruneStaleToolOutputs(t *testing.T) {
	big := strings.Repeat("A", 3000)
	msgs := []model.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "hi"},
		{Role: "tool", Content: big},
	}
	// The window holds eight tool results, not sixteen messages of any role:
	// the assistant messages in between keep none of the results out of it.
	for i := 0; i < 2*staleToolKeepRecent; i++ {
		msgs = append(msgs, model.Message{Role: "assistant", Content: "step"})
	}
	for i := 0; i < staleToolKeepRecent; i++ {
		msgs = append(msgs, model.Message{Role: "tool", Content: big})
	}
	pruneStaleToolOutputs(msgs)
	if !strings.Contains(msgs[2].Content, "pruned") || len(msgs[2].Content) >= len(big) {
		t.Fatalf("expected earlier tool output to be pruned, got len=%d", len(msgs[2].Content))
	}
	for i, m := range msgs[3:] {
		if m.Role == "tool" && m.Content != big {
			t.Fatalf("tool message %d: the eight newest results must stay intact", i+3)
		}
	}
}
