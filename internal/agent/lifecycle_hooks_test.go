package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/hooks"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestEngineUserPromptSubmitBlocksTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".lyon-business"), 0o755); err != nil {
		t.Fatal(err)
	}
	hooksJSON := `{
		"user_prompt_submit": [
			{"matcher": "*", "command": "echo 'blocked by policy'; exit 2"}
		]
	}`
	if err := os.WriteFile(filepath.Join(ws, ".lyon-business", "hooks.json"), []byte(hooksJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	hm, err := hooks.Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	fs := newFakeServer(t, respondChat("should never be called", "", nil, model.Usage{}))
	e := &Engine{
		Client:       fs.client(),
		Registry:     tools.NewDefaultRegistry(),
		HooksManager: hm,
		Model:        "mock-model",
		Workspace:    ws,
		Lang:         "en",
	}

	_, err = e.RunTurn(context.Background(), "forbidden prompt", Hooks{})
	if err == nil {
		t.Fatal("expected RunTurn to be blocked by user_prompt_submit hook")
	}
	if !strings.Contains(err.Error(), "blocked by policy") {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(e.Messages) != 0 {
		t.Fatalf("expected user message not to be appended on blocked turn, got %d messages", len(e.Messages))
	}
	if fs.callCount() != 0 {
		t.Fatalf("expected 0 model calls when turn is blocked, got %d", fs.callCount())
	}
}

func TestEngineLifecycleStopAndPreCompactFire(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	logFile := filepath.Join(ws, "lifecycle.log")
	if err := os.MkdirAll(filepath.Join(ws, ".lyon-business"), 0o755); err != nil {
		t.Fatal(err)
	}
	hooksJSON := `{
		"user_prompt_submit": [{"matcher": "*", "command": "echo $LYON_BUSINESS_HOOK_EVENT >> ` + logFile + `"}],
		"pre_compact": [{"matcher": "*", "command": "echo $LYON_BUSINESS_HOOK_EVENT >> ` + logFile + `"}],
		"stop": [{"matcher": "*", "command": "echo $LYON_BUSINESS_HOOK_EVENT >> ` + logFile + `"}]
	}`
	if err := os.WriteFile(filepath.Join(ws, ".lyon-business", "hooks.json"), []byte(hooksJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	hm, err := hooks.Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	fs := newFakeServer(t, respondChat("all done", "", nil, model.Usage{}))
	e := &Engine{
		Client:       fs.client(),
		Registry:     tools.NewDefaultRegistry(),
		HooksManager: hm,
		Model:        "mock-model",
		Workspace:    ws,
		Lang:         "en",
	}

	if _, err := e.RunTurn(context.Background(), "hello", Hooks{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	// Add enough messages for manual Compact to run pre_compact hook.
	e.Messages = append(e.Messages,
		model.Message{Role: "user", Content: "m1"},
		model.Message{Role: "assistant", Content: "m2"},
		model.Message{Role: "user", Content: "m3"},
		model.Message{Role: "assistant", Content: "m4"},
	)
	e.SetClient(nil)
	if _, _, err := e.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read lifecycle.log: %v", err)
	}
	got := string(data)
	for _, ev := range []string{"user_prompt_submit", "stop", "pre_compact"} {
		if !strings.Contains(got, ev) {
			t.Errorf("expected %q in lifecycle.log, got:\n%s", ev, got)
		}
	}
}
