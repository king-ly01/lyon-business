package cli

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
)

func TestWorkspaceSwitchReloadsTurnHooks(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	nextDir := filepath.Join(ws, "next")
	if err := os.MkdirAll(nextDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := permissions.TrustWorkspace(nextDir); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(ws, "next", ".lyon-business")
	if err := os.MkdirAll(filepath.Join(dir, "agents"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agents", "reader.md"), []byte("Read project files."), 0600); err != nil {
		t.Fatal(err)
	}
	rules := `{"pre_tool":[{"matcher":"write_file","command":"echo blocked-by-project; exit 1"}]}`
	if err := os.WriteFile(filepath.Join(dir, "hooks.json"), []byte(rules), 0600); err != nil {
		t.Fatal(err)
	}
	srv := newCLIChatServer(t, sseHandler("", "", []model.ToolCall{
		toolCall("write", "write_file", `{"path":"out","content":"unexpected"}`),
	}), sseHandler("finished", "", nil))
	configureProfile(t, srv.URL(), "mock-model")
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--auto"}, "/cd next\r/status\rwrite file\r/exit\r")
	if code != 0 || !strings.Contains(out, "Agents: 1") || len(srv.bodies) != 2 {
		t.Fatalf("code=%d %s %s", code, out, stderr)
	}
	if result, ok := findToolMessage(srv.bodies[1], "write"); !ok || !strings.Contains(result, "blocked-by-project") {
		t.Fatalf("expected hook rejection, got %q", result)
	}
	if _, err := os.Stat(filepath.Join(ws, "next", "out")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected blocked write, got %v", err)
	}
}

func TestHistoryAfterPartialTurn(t *testing.T) {
	for _, action := range []string{"undo", "redo"} {
		t.Run(action, func(t *testing.T) {
			ws, _, _ := setupEnv(t, "en")
			for _, name := range []string{"script", "obsolete"} {
				if err := os.WriteFile(filepath.Join(ws, name), []byte("original\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			srv := newCLIChatServer(t, sseHandler("", "", []model.ToolCall{
				toolCall("a", "edit_file", `{"path":"script","target":"original","replacement":"intermediate"}`),
				toolCall("b", "apply_patch", `{"patch":"--- a/script\n+++ b/script\n@@ -1 +1 @@\n-intermediate\n+final\n"}`),
				toolCall("c", "apply_patch", `{"patch":"*** Begin Patch\n*** Add File: added\n+created\n*** Delete File: obsolete\n*** End Patch"}`),
				toolCall("d", "remember", `{"key":"choice","content":"selected"}`),
			}), func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "turn interrupted", http.StatusBadRequest) })
			configureProfile(t, srv.URL(), "mock-model")
			script := "change files\r/undo\r"
			present := map[string]string{"script": "original\n", "obsolete": "original\n"}
			absent := []string{"added", memoryPath}
			if action == "redo" {
				script += "/redo\r"
				present = map[string]string{"script": "final\n", "added": "created\n", memoryPath: "selected"}
				absent = []string{"obsolete"}
			}
			code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--allow-write"}, script+"/exit\r")
			if code != 0 || !strings.Contains(out, "turn interrupted") {
				t.Fatalf("code=%d %s %s", code, out, stderr)
			}
			for name, want := range present {
				data, err := os.ReadFile(filepath.Join(ws, name))
				if err != nil || !strings.Contains(string(data), want) {
					t.Fatalf("%s: %q %v\n%s", name, data, err, out)
				}
			}
			for _, name := range absent {
				if _, err := os.Stat(filepath.Join(ws, name)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("expected %s absent, got %v", name, err)
				}
			}
			info, err := os.Stat(filepath.Join(ws, "script"))
			if err != nil || info.Mode().Perm() != 0700 {
				t.Errorf("script mode not preserved: %v %v", info, err)
			}
		})
	}
}

func TestHistoryBoundaries(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t, sseHandler("first", "", nil), sseHandler("replacement", "", nil), sseHandler("last", "", nil))
	configureProfile(t, srv.URL(), "mock-model")
	script := "one\r/undo\rtwo\r/redo\r/new\r/undo\rthree\r/undo\r/resume\r\r/redo\r/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 || strings.Count(out, "Nothing to redo") != 2 || strings.Count(out, "Nothing to undo") != 1 {
		t.Fatalf("stale turn history across new turn, new session or resume: code=%d %s %s", code, out, stderr)
	}
}

func TestUndoKeepsLaterManualEdits(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t, sseHandler("", "", []model.ToolCall{
		toolCall("note", "remember", `{"key":"choice","content":"initial"}`),
		toolCall("file", "write_file", `{"path":"other","content":"keep"}`),
	}), sseHandler("saved", "", nil))
	configureProfile(t, srv.URL(), "mock-model")
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--allow-write"}, "save\r/remember choice manual\r/undo\r/memory choice\r/exit\r")
	if code != 0 || !strings.Contains(out, "file changed since turn") || !strings.Contains(out, "[choice]: manual") {
		t.Fatalf("code=%d %s %s", code, out, stderr)
	}
	if data, err := os.ReadFile(filepath.Join(ws, "other")); err != nil || string(data) != "keep" {
		t.Fatalf("partial undo: %q %v", data, err)
	}
}
