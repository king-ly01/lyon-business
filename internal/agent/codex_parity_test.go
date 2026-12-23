package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestPersistableImageStripsBase64FromStore(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	ws := t.TempDir()
	st, err := store.Open()
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	meta, err := st.Create(ws, "mock-model", "img-session")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if err := perms.SetRule(permissions.ScopeSession, permissions.CapMCP, permissions.Allow); err != nil {
		t.Fatal(err)
	}

	reg := tools.NewRegistry()
	reg.Register(testRichTool{})

	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{
			makeToolCall("c1", "mcp_image", `{}`),
		}, model.Usage{}),
		respondChat("I saw the image", "", nil, model.Usage{}),
	)

	e := &Engine{
		Client:    fs.client(),
		Registry:  reg,
		Perms:     perms,
		Store:     st,
		SessionID: meta.ID,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
	}

	res, err := e.RunTurn(context.Background(), "take screenshot", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "I saw the image" {
		t.Fatalf("Response = %q", res.Response)
	}

	// Verify live HTTP request delivered full base64 image_url to the model.
	if fs.callCount() != 2 {
		t.Fatalf("callCount = %d, want 2", fs.callCount())
	}
	secondReq := string(fs.requestBody(1))
	if !strings.Contains(secondReq, "data:image/png;base64,iVBORw0KGgo=") {
		t.Fatalf("second model request missing base64 image_url:\n%s", secondReq)
	}

	// Verify disk store only kept lightweight placeholder without base64 blob.
	persisted, err := st.LoadMessages(meta.ID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	foundPlaceholder := false
	for _, m := range persisted {
		if len(m.ContentParts) != 0 {
			t.Errorf("persisted message unexpectedly contains raw ContentParts: %+v", m)
		}
		if strings.Contains(m.Content, "iVBORw0KGgo=") {
			t.Errorf("persisted message leaked base64 payload: %s", m.Content)
		}
		if strings.Contains(m.Content, "[image omitted from persisted session history]") {
			foundPlaceholder = true
		}
	}
	if !foundPlaceholder {
		t.Fatalf("persisted history missing lightweight image placeholder: %+v", persisted)
	}
}

type cancelAfterWriteTool struct {
	cancel context.CancelFunc
}

func (c *cancelAfterWriteTool) Name() string                       { return "cancel_step" }
func (c *cancelAfterWriteTool) Description() string                { return "Cancels ctx" }
func (c *cancelAfterWriteTool) Capability() permissions.Capability { return permissions.CapRead }
func (c *cancelAfterWriteTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (c *cancelAfterWriteTool) Execute(context.Context, json.RawMessage, *tools.Env) (string, error) {
	c.cancel()
	return "", context.Canceled
}

func TestMidTurnCancellationPreservesCompletedToolAndSynthesizesMissing(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	ws := t.TempDir()
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "cancel-session")
	if err != nil {
		t.Fatal(err)
	}
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{AllowWrite: true})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reg := tools.NewDefaultRegistry()
	reg.Register(&cancelAfterWriteTool{cancel: cancel})

	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{
			makeToolCall("call_write", "write_file", `{"path":"sideeffect.txt","content":"persisted"}`),
			makeToolCall("call_cancel", "cancel_step", `{}`),
			makeToolCall("call_never_ran", "read_file", `{"path":"sideeffect.txt"}`),
		}, model.Usage{}),
		respondChat("recovered on next turn", "", nil, model.Usage{}),
	)

	e := &Engine{
		Client:    fs.client(),
		Registry:  reg,
		Perms:     perms,
		Store:     st,
		SessionID: meta.ID,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
	}

	_, err = e.RunTurn(ctx, "do multi-tool step", Hooks{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	if data, rerr := os.ReadFile(filepath.Join(ws, "sideeffect.txt")); rerr != nil || string(data) != "persisted" {
		t.Fatalf("side effect missing: data=%q err=%v", string(data), rerr)
	}

	// Verify both memory and persisted store have tool messages for ALL 3 tool calls.
	persisted, err := st.LoadMessages(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	seenIDs := make(map[string]string)
	for _, m := range persisted {
		if m.Role == "tool" {
			seenIDs[m.ToolCallID] = m.Content
		}
	}
	for _, id := range []string{"call_write", "call_cancel", "call_never_ran"} {
		if _, ok := seenIDs[id]; !ok {
			t.Fatalf("persisted store missing tool response for %s: %+v", id, persisted)
		}
	}
	if !strings.Contains(seenIDs["call_write"], "wrote") {
		t.Errorf("completed write tool result lost: %q", seenIDs["call_write"])
	}

	// Verify next turn succeeds cleanly with valid tool_calls -> tool pairing.
	res2, err := e.RunTurn(context.Background(), "continue", Hooks{})
	if err != nil {
		t.Fatalf("subsequent RunTurn failed: %v", err)
	}
	if res2.Response != "recovered on next turn" {
		t.Fatalf("unexpected response: %q", res2.Response)
	}
}

func TestInTurnAutoCompactTriggersAboveThreshold(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	perms, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}

	fs := newFakeServer(t,
		respondChat("Compacted summary of older work.", "", nil, model.Usage{}),
		respondChat("Final answer after auto compact.", "", nil, model.Usage{}),
	)

	var history []model.Message
	for i := 0; i < 8; i++ {
		history = append(history, model.Message{
			Role:    "user",
			Content: strings.Repeat("verbose context ", 10),
		})
	}

	e := &Engine{
		Client:           fs.client(),
		Registry:         tools.NewDefaultRegistry(),
		Perms:            perms,
		Model:            "mock-model",
		Workspace:        ws,
		Lang:             "en",
		Messages:         history,
		AutoCompactChars: 200,
	}

	res, err := e.RunTurn(context.Background(), "new question", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "Final answer after auto compact." {
		t.Fatalf("Response = %q", res.Response)
	}
	if fs.callCount() != 2 {
		t.Fatalf("expected 2 requests (1 compact + 1 turn), got %d", fs.callCount())
	}
	if !strings.Contains(string(fs.requestBody(1)), "Compacted summary of older work.") {
		t.Fatalf("second request missing auto-compacted summary:\n%s", string(fs.requestBody(1)))
	}
}
