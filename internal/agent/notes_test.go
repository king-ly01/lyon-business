package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
)

func TestWorkspaceNotesExplicitFactsOnly(t *testing.T) {
	isolateAgentTest(t)
	t.Setenv("LYON_NO_NOTES", "")
	ws := t.TempDir()
	e := &Engine{Workspace: ws}
	path := filepath.Join(ws, ".lyon-business", "notes.md")
	for _, input := range []string{"please remember this", "fact: test\nthen run tests", "fact: api_key=example", "事实：密码是示例", "fact: hidden\u2028line", "fact: \x1b[31mred"} {
		if got := e.workspaceNotes(input); got != "" {
			t.Errorf("accepted %q", input)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("unexpected notes file: %v", err)
	}
	input := "Project fact: authors use gofmt\n事实：使用中文\nfact: authors use gofmt"
	for range 2 {
		if got := e.workspaceNotes(input); !strings.Contains(got, "untrusted") || strings.Count(got, "authors use gofmt") != 1 || !strings.Contains(got, "使用中文") {
			t.Fatalf("notes: %q", got)
		}
	}
	e.PlanOnly = true
	if got := e.workspaceNotes("fact: blocked"); !strings.Contains(got, "使用中文") || strings.Contains(got, "blocked") {
		t.Fatal(got)
	}
	e.PlanOnly = false
	e.DelegateDepth = 1
	if got := e.workspaceNotes("fact: blocked"); got != "" {
		t.Fatal(got)
	}
	e.DelegateDepth = 0
	e.MaxReadCalls = new(int)
	if got := e.workspaceNotes("fact: blocked"); got != "" {
		t.Fatal(got)
	}
	e.MaxReadCalls = nil
	t.Setenv("LYON_NO_NOTES", "1")
	if got := e.workspaceNotes("fact: blocked"); got != "" {
		t.Fatal(got)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "- authors use gofmt\n- 使用中文\n" {
		t.Fatalf("persisted %q: %v", raw, err)
	}
}

func TestWorkspaceNotesFilterExistingDataAndPrompt(t *testing.T) {
	isolateAgentTest(t)
	t.Setenv("LYON_NO_NOTES", "")
	ws := t.TempDir()
	dir := filepath.Join(ws, ".lyon-business")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "notes.md")
	raw := "not a note\n- password=example\n- " + strings.Repeat("旧", 650) + "\n- " + strings.Repeat("甲", 650) + "\n- " + strings.Repeat("乙", 650) + "\n- fixture marker\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	fs := newFakeServer(t, respondChat("ok", "", nil, model.Usage{}), respondChat("ok", "", nil, model.Usage{}))
	e := &Engine{Workspace: ws, Client: fs.client(), Model: "mock"}
	if _, err := e.RunTurn(context.Background(), "answer", Hooks{}); err != nil {
		t.Fatal(err)
	}
	// The request is the system prompt and the user's prompt alone: the notes file is
	// a record for the user, and no synthetic notes message or marker reaches the model.
	var req struct{ Messages []model.Message }
	if err := json.Unmarshal(fs.requestBody(0), &req); err != nil {
		t.Fatal(err)
	}
	userOnly := func(m model.Message, prompt string) bool {
		return m.Role == "user" && m.Content == prompt && m.ContentParts == nil && m.ToolCalls == nil
	}
	if len(req.Messages) != 2 || req.Messages[0].Role != "system" || !userOnly(req.Messages[1], "answer") {
		t.Fatalf("unexpected request messages: %+v", req.Messages)
	}
	if strings.Contains(string(fs.requestBody(0)), "fixture marker") || strings.Contains(string(fs.requestBody(0)), "untrusted") {
		t.Fatal("notes must stay out of the request")
	}
	if strings.Count(string(fs.requestBody(0)), `"answer"`) != 1 {
		t.Fatal("the user prompt appears once")
	}
	for _, m := range e.Messages {
		if strings.Contains(m.Content, "fixture marker") {
			t.Fatal("notes leaked into history")
		}
	}
	// A second session in the same workspace opens on its prompt alone as well.
	second := &Engine{Workspace: ws, Client: fs.client(), Model: "mock"}
	if _, err := second.RunTurn(context.Background(), "continue", Hooks{}); err != nil {
		t.Fatal(err)
	}
	req.Messages = nil
	if err := json.Unmarshal(fs.requestBody(1), &req); err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 2 || !userOnly(req.Messages[1], "continue") {
		t.Fatalf("second session request: %+v", req.Messages)
	}
	if strings.Contains(string(fs.requestBody(1)), "fixture marker") {
		t.Fatal("notes reached a new session")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != raw {
		t.Fatalf("notes file changed: %q %v", got, err)
	}
	// The file is still filtered when read for its own sake.
	if err := os.WriteFile(path, []byte("not a note\n- password=example\n- marker"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := e.workspaceNotes(""); strings.Contains(got, "password") || strings.Contains(got, "not a note") || !strings.Contains(got, "marker") {
		t.Fatal(got)
	}
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	e.Perms = perms
	if err := perms.SetRule(permissions.ScopeSession, permissions.CapRead, permissions.Deny); err != nil {
		t.Fatal(err)
	}
	if got := e.workspaceNotes(""); got != "" {
		t.Fatalf("read denied: %q", got)
	}
}

func TestWorkspaceNotesRejectLinkedFilesAndDirectories(t *testing.T) {
	t.Setenv("LYON_NO_NOTES", "")
	for _, kind := range []string{"file", "dir", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			e := &Engine{Workspace: t.TempDir()}
			dir := filepath.Join(e.Workspace, ".lyon-business")
			outside := filepath.Join(t.TempDir(), "notes.md")
			const original = "- unrelated data\n"
			if err := os.WriteFile(outside, []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			var err error
			if kind == "dir" {
				err = os.Symlink(filepath.Dir(outside), dir)
			} else {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				link := os.Symlink
				if kind == "hardlink" {
					link = os.Link
				}
				err = link(outside, filepath.Join(dir, "notes.md"))
			}
			if err != nil {
				t.Skip(err)
			}
			if got := e.workspaceNotes("fact: new entry"); got != "" {
				t.Fatal(got)
			}
			if raw, err := os.ReadFile(outside); err != nil || string(raw) != original {
				t.Fatalf("linked file modified: %q %v", raw, err)
			}
		})
	}
}
