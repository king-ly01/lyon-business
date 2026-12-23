package hooks_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/hooks"
)

func TestLifecycleAllSixEventsLoadAndFire(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	ws := t.TempDir()
	logFile := filepath.Join(ws, "events.log")

	globalDir := filepath.Join(cfgDir, "lyon-business")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".lyon-business"), 0o755); err != nil {
		t.Fatal(err)
	}

	globalJSON := `{
		"session_start": [{"matcher": "", "command": "echo global:$LYON_BUSINESS_HOOK_EVENT >> ` + logFile + `"}]
	}`
	if err := os.WriteFile(filepath.Join(globalDir, "hooks.json"), []byte(globalJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	projectJSON := `{
		"pre_tool": [{"matcher": "*", "command": "echo $LYON_BUSINESS_HOOK_EVENT >> ` + logFile + `"}],
		"post_tool": [{"matcher": "*", "command": "echo $LYON_BUSINESS_HOOK_EVENT >> ` + logFile + `"}],
		"session_start": [{"matcher": "*", "command": "echo project:$LYON_BUSINESS_HOOK_EVENT >> ` + logFile + `"}],
		"user_prompt_submit": [{"matcher": "", "command": "cat >> ` + filepath.Join(ws, "prompt_payload.json") + `; echo $LYON_BUSINESS_HOOK_EVENT >> ` + logFile + `"}],
		"pre_compact": [{"matcher": "*", "command": "echo $LYON_BUSINESS_HOOK_EVENT >> ` + logFile + `"}],
		"stop": [{"matcher": "", "command": "echo $LYON_BUSINESS_HOOK_EVENT >> ` + logFile + `"}]
	}`
	if err := os.WriteFile(filepath.Join(ws, ".lyon-business", "hooks.json"), []byte(projectJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Untrusted load only gets global rules.
	untrusted, err := hooks.LoadWithTrust(ws, false)
	if err != nil {
		t.Fatalf("LoadWithTrust(false): %v", err)
	}
	if all := untrusted.AllRules(); len(all[hooks.EventSessionStart]) != 1 || len(all[hooks.EventStop]) != 0 {
		t.Fatalf("unexpected untrusted rules: %+v", all)
	}

	// ReloadWithTrust(true) brings in all 6 event types.
	if err := untrusted.ReloadWithTrust(ws, true); err != nil {
		t.Fatalf("ReloadWithTrust(true): %v", err)
	}
	all := untrusted.AllRules()
	for _, ev := range []string{
		hooks.EventPreTool,
		hooks.EventPostTool,
		hooks.EventSessionStart,
		hooks.EventUserPromptSubmit,
		hooks.EventPreCompact,
		hooks.EventStop,
	} {
		if len(all[ev]) == 0 {
			t.Fatalf("expected rules for event %q after ReloadWithTrust(true)", ev)
		}
	}
	if len(all[hooks.EventSessionStart]) != 2 {
		t.Fatalf("expected 2 session_start rules (global+project), got %d", len(all[hooks.EventSessionStart]))
	}

	ctx := context.Background()
	if err := untrusted.RunPreTool(ctx, "read_file", json.RawMessage(`{}`), ws); err != nil {
		t.Fatalf("RunPreTool: %v", err)
	}
	_ = untrusted.RunPostTool(ctx, "read_file", json.RawMessage(`{}`), "ok", nil, ws)
	if _, err := untrusted.RunLifecycle(ctx, hooks.EventSessionStart, map[string]any{"session_id": "s1"}, ws, false); err != nil {
		t.Fatalf("session_start: %v", err)
	}
	if _, err := untrusted.RunLifecycle(ctx, hooks.EventUserPromptSubmit, map[string]any{"prompt": "hi"}, ws, true); err != nil {
		t.Fatalf("user_prompt_submit: %v", err)
	}
	if _, err := untrusted.RunLifecycle(ctx, hooks.EventPreCompact, map[string]any{"message_count": 10}, ws, false); err != nil {
		t.Fatalf("pre_compact: %v", err)
	}
	if _, err := untrusted.RunLifecycle(ctx, hooks.EventStop, map[string]any{"steps": 1}, ws, false); err != nil {
		t.Fatalf("stop: %v", err)
	}

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	got := string(data)
	for _, want := range []string{
		"pre_tool",
		"post_tool",
		"global:session_start",
		"project:session_start",
		"user_prompt_submit",
		"pre_compact",
		"stop",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("expected %q in event log, got:\n%s", want, got)
		}
	}

	payloadData, err := os.ReadFile(filepath.Join(ws, "prompt_payload.json"))
	if err != nil {
		t.Fatalf("read prompt_payload.json: %v", err)
	}
	if !strings.Contains(string(payloadData), `"prompt":"hi"`) {
		t.Fatalf("expected payload JSON to contain prompt, got: %s", string(payloadData))
	}
}

func TestLifecycleBlockingAndNonBlocking(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".lyon-business"), 0o755); err != nil {
		t.Fatal(err)
	}
	hooksJSON := `{
		"user_prompt_submit": [
			{"matcher": "*", "command": "echo 'prompt rejected'; exit 3"},
			{"matcher": "*", "command": "echo 'should_not_run'"}
		],
		"stop": [
			{"matcher": "*", "command": "echo 'first failed'; exit 1"},
			{"matcher": "*", "command": "echo 'second ran'"}
		]
	}`
	if err := os.WriteFile(filepath.Join(ws, ".lyon-business", "hooks.json"), []byte(hooksJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := hooks.Load(ws)
	if err != nil {
		t.Fatalf("hooks.Load: %v", err)
	}

	// Blocking mode stops on first failure and returns error.
	res, err := m.RunLifecycle(context.Background(), hooks.EventUserPromptSubmit, map[string]any{"prompt": "bad"}, ws, true)
	if err == nil {
		t.Fatal("expected blocking user_prompt_submit hook to return error")
	}
	if !strings.Contains(err.Error(), "prompt rejected") {
		t.Fatalf("expected error to include hook output, got: %v", err)
	}
	if len(res) != 0 {
		t.Fatalf("expected no subsequent hook outputs after block, got: %v", res)
	}

	// Non-blocking mode collects warning and still runs subsequent hooks.
	res, err = m.RunLifecycle(context.Background(), hooks.EventStop, nil, ws, false)
	if err != nil {
		t.Fatalf("non-blocking stop should not return error, got: %v", err)
	}
	joined := strings.Join(res, "\n")
	if !strings.Contains(joined, "first failed") || !strings.Contains(joined, "second ran") {
		t.Fatalf("expected both warning and second hook output, got: %q", joined)
	}
}
