package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestFileToolsCannotAlterApprovalPolicy(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(ws, "cfg"))
	env := &Env{Workspace: ws}
	for _, path := range []string{"./.lyon-business//permission-rules.json", ".lyon-business/permissions.json", "cfg/lyon-business/auto-approve", "cfg/lyon-business/trusted.json"} {
		data, _ := json.Marshal(map[string]string{"path": path, "content": "on\n"})
		if _, err := new(WriteFileTool).Execute(t.Context(), data, env); err == nil {
			t.Fatal(path)
		}
		if _, err := os.Stat(filepath.Join(ws, path)); !os.IsNotExist(err) {
			t.Fatal(path, err)
		}
	}
	if _, err := new(WriteFileTool).Execute(t.Context(), json.RawMessage(`{"path":"fixtures/permissions.json","content":"{}"}`), env); err != nil {
		t.Fatal(err)
	}
}
