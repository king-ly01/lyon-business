package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApplyPatchDeleteRefusesModifiedFile(t *testing.T) {
	ws := t.TempDir()
	target := filepath.Join(ws, "note.txt")
	if err := os.WriteFile(target, []byte("line1\nlocal-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch := `--- a/note.txt
+++ /dev/null
@@ -1,2 +0,0 @@
-line1
-old-line2
`
	raw, _ := json.Marshal(map[string]string{"patch": patch})
	tool := &ApplyPatchTool{}
	if _, err := tool.Execute(context.Background(), raw, &Env{Workspace: ws}); err == nil || !strings.Contains(err.Error(), "content mismatch") {
		t.Fatalf("expected content mismatch error, got %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("modified file was wrongly deleted: %v", err)
	}
}
