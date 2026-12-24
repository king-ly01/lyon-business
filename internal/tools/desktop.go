package tools

import (
	"context"
	"encoding/json"

	"github.com/king-ly01/lyon-business/internal/desktop"
	"github.com/king-ly01/lyon-business/internal/permissions"
)

type DesktopWindowsTool struct{}

func (t *DesktopWindowsTool) Name() string { return "desktop_windows" }
func (t *DesktopWindowsTool) Description() string {
	return "List visible desktop windows (index, process, title, active state) across Windows/macOS/Linux."
}
func (t *DesktopWindowsTool) Capability() permissions.Capability { return permissions.CapShell }
func (t *DesktopWindowsTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
}
func (t *DesktopWindowsTool) Execute(_ context.Context, _ json.RawMessage, _ *Env) (string, error) {
	wins := desktop.ListWindows()
	raw, err := json.MarshalIndent(wins, "", "  ")
	return string(raw), err
}

type DesktopObserveTool struct{}

func (t *DesktopObserveTool) Name() string { return "desktop_observe" }
func (t *DesktopObserveTool) Description() string {
	return "Observe current desktop state with change-gated SHA-256 frame hashing (active window, visible windows, UI summary, optional screenshot path)."
}
func (t *DesktopObserveTool) Capability() permissions.Capability { return permissions.CapShell }
func (t *DesktopObserveTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"include_image":{"type":"boolean","default":false}},"additionalProperties":false}`)
}
func (t *DesktopObserveTool) Execute(_ context.Context, args json.RawMessage, _ *Env) (string, error) {
	var in struct {
		IncludeImage bool `json:"include_image"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return "", err
	}
	obs := desktop.ObserveScreen(in.IncludeImage)
	raw, err := json.MarshalIndent(obs, "", "  ")
	return string(raw), err
}

type DesktopActTool struct{}

func (t *DesktopActTool) Name() string { return "desktop_act" }
func (t *DesktopActTool) Description() string {
	return "Execute a desktop reflex/control action through Lyon AutoSafe risk gate. Safe actions (page_down, page_up, zoom_in, zoom_out, reload, next_tab, prev_tab, back, find, focus, open_app, save_note) run immediately; sensitive actions require confirmed=true."
}
func (t *DesktopActTool) Capability() permissions.Capability { return permissions.CapShell }
func (t *DesktopActTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"},"target":{"type":"string"},"confirmed":{"type":"boolean","default":false}},"required":["action"],"additionalProperties":false}`)
}
func (t *DesktopActTool) Execute(_ context.Context, args json.RawMessage, _ *Env) (string, error) {
	var in struct {
		Action    string `json:"action"`
		Target    string `json:"target"`
		Confirmed bool   `json:"confirmed"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return "", err
	}
	res, err := desktop.RunToolAction(in.Action, in.Target, in.Confirmed)
	if err != nil {
		return "", err
	}
	raw, err := json.MarshalIndent(res, "", "  ")
	return string(raw), err
}
