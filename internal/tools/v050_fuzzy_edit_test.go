package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEditFileFuzzyIndentFallback(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sample.py")
	orig := "def f():\n    if True:\n        x = 1\n        return x\n"
	_ = os.WriteFile(p, []byte(orig), 0o644)

	tool := &EditFileTool{}
	args, _ := json.Marshal(map[string]any{
		"path":        "sample.py",
		"target":      "  x = 1\n  return x",
		"replacement": "  x = 2\n  return x",
	})
	_, err := tool.Execute(context.Background(), args, &Env{Workspace: dir})
	if err != nil {
		t.Fatalf("expected fuzzy indent match to succeed, got: %v", err)
	}
	got, _ := os.ReadFile(p)
	if !strings.Contains(string(got), "        x = 2\n        return x") {
		t.Fatalf("expected original 8-space indent preserved, got:\n%s", string(got))
	}
}
