package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/agents"
	"github.com/king-ly01/lyon-business/internal/hooks"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestEngineHooksPreBlockAndPostNote(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".lyon-business"), 0o755); err != nil {
		t.Fatal(err)
	}
	hooksJSON := `{
		"pre_tool": [
			{"matcher": "write_file", "command": "echo 'write blocked by policy hook' >&2; exit 2"}
		],
		"post_tool": [
			{"matcher": "read_file", "command": "echo 'post_hook_seen'"}
		]
	}`
	if err := os.WriteFile(filepath.Join(ws, ".lyon-business", "hooks.json"), []byte(hooksJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "note.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	hm, err := hooks.Load(ws)
	if err != nil {
		t.Fatalf("hooks.Load: %v", err)
	}
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
	if err != nil {
		t.Fatal(err)
	}

	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{
			makeToolCall("c1", "write_file", `{"path":"blocked.txt","content":"nope"}`),
		}, model.Usage{}),
		respondChat("", "", []model.ToolCall{
			makeToolCall("c2", "read_file", `{"path":"note.txt"}`),
		}, model.Usage{}),
		respondChat("Adapted after hook block.", "", nil, model.Usage{}),
	)

	e := &Engine{
		Client:       fs.client(),
		Registry:     tools.NewDefaultRegistry(),
		Perms:        perms,
		HooksManager: hm,
		Model:        "mock-model",
		Workspace:    ws,
		Lang:         "en",
	}

	res, err := e.RunTurn(context.Background(), "write then read", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "Adapted after hook block." {
		t.Fatalf("Response = %q", res.Response)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "blocked.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("blocked.txt should not have been created by blocked write_file")
	}
	if fs.callCount() != 3 {
		t.Fatalf("expected 3 requests, got %d", fs.callCount())
	}
	if !strings.Contains(string(fs.requestBody(1)), "write blocked by policy hook") {
		t.Fatalf("pre_tool block message not fed to model:\n%s", string(fs.requestBody(1)))
	}
	if !strings.Contains(string(fs.requestBody(2)), "post_hook_seen") {
		t.Fatalf("post_tool output missing from model context:\n%s", string(fs.requestBody(2)))
	}
}

func TestEngineDelegateNamedCustomAgentAndSandbox(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	ws := t.TempDir()

	// Initialize git repo for worktree custom agent test.
	eGit := &Engine{}
	if _, err := eGit.runGit(context.Background(), ws, "init"); err != nil {
		t.Fatal(err)
	}
	if _, err := eGit.runGit(context.Background(), ws, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if _, err := eGit.runGit(context.Background(), ws, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eGit.runGit(context.Background(), ws, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := eGit.runGit(context.Background(), ws, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}

	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{
		AllowWrite: true,
		AllowShell: true,
		Sandbox:    sandbox.ModeReadOnly,
	})
	if err != nil {
		t.Fatal(err)
	}

	customAgents := []agents.AgentDef{
		{
			Name:         "coder",
			Description:  "Isolated coder",
			Model:        "custom-child-model",
			Mode:         "readonly",
			Effort:       "high",
			Tools:        []string{"write_file", "read_file"},
			MaxSteps:     6,
			SystemPrompt: "CUSTOM_SYSTEM_PROMPT_MARKER",
			Scope:        agents.ScopeProject,
		},
	}

	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{
			makeToolCall("p1", "shell", `{"command":"echo x > ro.txt"}`),
		}, model.Usage{}),
		respondChat("", "", []model.ToolCall{
			makeToolCall("d1", "delegate", `{"agent":"coder","prompt":"inspect README"}`),
		}, model.Usage{}),
		respondChat("", "", []model.ToolCall{
			makeToolCall("cw1", "read_file", `{"path":"README.md"}`),
		}, model.Usage{}),
		respondChat("child done", "", nil, model.Usage{}),
		respondChat("parent finished", "", nil, model.Usage{}),
	)

	e := &Engine{
		Client:    fs.client(),
		Registry:  tools.NewDefaultRegistry(),
		Perms:     perms,
		Agents:    customAgents,
		Model:     "parent-model",
		Workspace: ws,
		Lang:      "en",
	}

	res, err := e.RunTurn(context.Background(), "test sandbox and custom agent", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "parent finished" {
		t.Fatalf("Response = %q", res.Response)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "ro.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("ro.txt should be blocked by read-only Landlock sandbox")
	}
	if _, statErr := os.Stat(filepath.Join(ws, "work.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("work.txt should only have existed inside temp worktree")
	}
	if fs.callCount() != 5 {
		t.Fatalf("expected 5 requests, got %d", fs.callCount())
	}
	if !strings.Contains(string(fs.requestBody(0)), "effort=high") {
		t.Errorf("parent system prompt missing custom agent effort=high:\n%s", string(fs.requestBody(0)))
	}
	var childReq struct {
		Model           string `json:"model"`
		ReasoningEffort string `json:"reasoning_effort"`
		Messages        []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(fs.requestBody(2), &childReq); err != nil {
		t.Fatal(err)
	}
	if childReq.Model != "custom-child-model" {
		t.Errorf("child model = %q, want custom-child-model", childReq.Model)
	}
	if childReq.ReasoningEffort != "high" {
		t.Errorf("child reasoning_effort = %q, want high", childReq.ReasoningEffort)
	}
	if len(childReq.Messages) == 0 || !strings.Contains(childReq.Messages[0].Content, "CUSTOM_SYSTEM_PROMPT_MARKER") {
		t.Errorf("child missing custom agent prompt: %+v", childReq.Messages)
	}
	if len(childReq.Tools) != 2 {
		t.Errorf("child tools count = %d, want 2 (filtered allowlist)", len(childReq.Tools))
	}
}
