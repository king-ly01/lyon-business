package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/store"
)

func TestV020SandboxCLIFlagPermissionsAndGlobalStrictness(t *testing.T) {
	ws, cfgDir, _ := setupEnv(t, "en")

	// Invalid --sandbox flag must exit with code 2.
	code, _, stderr := runHeadlessCLI(t, []string{"--sandbox", "invalid-mode", "-C", ws, "-p", "hi"})
	if code != 2 || !strings.Contains(stderr, "unknown sandbox mode") {
		t.Fatalf("invalid --sandbox exit=%d stderr=%q", code, stderr)
	}

	// Valid --sandbox read-only shows in banner and /status.
	code, out, stderr := runInteractiveCLI(t, []string{"--sandbox", "read-only", "-C", ws}, "/status\r/exit\r")
	if code != 0 {
		t.Fatalf("--sandbox read-only interactive exit=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(out, "Mode: auto · Sandbox: read-only") {
		t.Fatalf("banner missing read-only sandbox:\n%s", out)
	}
	if !strings.Contains(out, "  Sandbox: read-only") {
		t.Fatalf("/status missing read-only sandbox:\n%s", out)
	}

	// Edit Global=read-only, Project=off -> EffectiveSandbox stays read-only due to global strictness.
	// Then set Session=off -> EffectiveSandbox becomes off for the active session.
	script := "" +
		"/permissions\r\x1b[B\r\x1b[A\x1b[A\r\x1b[B\r" + // Global -> sandbox via Up twice -> read-only
		"/permissions\r\r\x1b[A\x1b[A\r\x1b[B\r" + // Project -> sandbox -> off
		"/status\r" +
		"/permissions\r\x1b[B\x1b[B\r\x1b[A\x1b[A\r\x1b[B\r" + // Session -> sandbox -> off
		"/status\r/exit\r"

	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("/permissions sandbox exit=%d stderr=%q\n%s", code, stderr, out)
	}
	assertNoForbiddenCLI(t, out)

	for _, want := range []string{
		"Saved permission (global): sandbox = read-only",
		"Saved permission (project): sandbox = off",
		"Saved permission (session): sandbox = off",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}

	// First /status must reflect global strictness (read-only beats project off).
	// Second /status must reflect session override (off).
	firstStatusIdx := strings.Index(out, "  Sandbox: read-only")
	secondStatusIdx := strings.Index(out, "  Sandbox: off")
	if firstStatusIdx < 0 || secondStatusIdx <= firstStatusIdx {
		t.Fatalf("expected global read-only before session off in /status:\n%s", out)
	}

	// Verify persisted files.
	projRaw, err := os.ReadFile(filepath.Join(ws, ".lyon-business", "permissions.json"))
	if err != nil || !strings.Contains(string(projRaw), `"sandbox": "off"`) {
		t.Fatalf("project permissions.json = (%q, %v)", string(projRaw), err)
	}
	globRaw, err := os.ReadFile(filepath.Join(cfgDir, "lyon-business", "permissions.json"))
	if err != nil || !strings.Contains(string(globRaw), `"sandbox": "read-only"`) {
		t.Fatalf("global permissions.json = (%q, %v)", string(globRaw), err)
	}

	// Reload without session override: global strictness enforces read-only over project off.
	pm, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if got := pm.EffectiveSandbox(); got != sandbox.ModeReadOnly {
		t.Fatalf("EffectiveSandbox = %q, want read-only", got)
	}
}

func TestV020HooksAgentsPluginsAndMCPs(t *testing.T) {
	ws, _, _ := e2eSetupEnv(t, "en")
	if err := permissions.TrustWorkspace(ws); err != nil {
		t.Fatal(err)
	}

	LyonBusinessDir := filepath.Join(ws, ".lyon-business")
	if err := os.MkdirAll(filepath.Join(LyonBusinessDir, "agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	hooksJSON := `{
		"pre_tool": [
			{"matcher": "write_file", "command": "echo pre-check", "timeout_ms": 1500, "disabled": false}
		],
		"post_tool": [
			{"matcher": "read_file", "command": "echo post-check", "timeout_ms": 2000, "disabled": true}
		]
	}`
	if err := os.WriteFile(filepath.Join(LyonBusinessDir, "hooks.json"), []byte(hooksJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	agentMD := "---\nname: reviewer\ndescription: Careful reviewer\nmodel: review-model\nmode: readonly\ntools: [read_file, grep_search]\n---\nINSPECT_PROMPT_MARKER\n"
	if err := os.WriteFile(filepath.Join(LyonBusinessDir, "agents", "reviewer.md"), []byte(agentMD), 0o600); err != nil {
		t.Fatal(err)
	}

	configureVisionMCP(t, ws)
	// Add a disabled server alongside vision so Disabled state is covered.
	mcpRaw, err := os.ReadFile(filepath.Join(LyonBusinessDir, "mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var mcpCfg config.MCPConfig
	if err := json.Unmarshal(mcpRaw, &mcpCfg); err != nil {
		t.Fatal(err)
	}
	mcpCfg.MCPServers["disabled_srv"] = config.MCPServerConfig{Command: "/nonexistent", Disabled: true}
	updatedMCP, _ := json.MarshalIndent(mcpCfg, "", "  ")
	if err := os.WriteFile(filepath.Join(LyonBusinessDir, "mcp.json"), updatedMCP, 0o600); err != nil {
		t.Fatal(err)
	}

	// /hooks (Done=\r), /hooks reload, /agents (Enter views SystemPrompt), /plugins (Done=\r), /plugins reload, /mcps (Down selects vision, Enter inspects tools), /mcps (Down x2 selects Reload MCP servers).
	script := "/hooks\r\r" +
		"/hooks reload\r" +
		"/agents\r\r" +
		"/plugins\r\r" +
		"/plugins reload\r" +
		"/mcps\r\x1b[B\r" +
		"/mcps\r\x1b[B\x1b[B\r" +
		"/status\r/exit\r"

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q\n%s", code, stderr, out)
	}
	assertNoForbiddenCLI(t, out)

	for _, want := range []string{
		`[project] matcher="write_file" command="echo pre-check" timeout_ms=1500 disabled=false`,
		`[project] matcher="read_file" command="echo post-check" timeout_ms=2000 disabled=true`,
		"Hooks reloaded",
		"Custom Agents (1)",
		"reviewer [project] mode=readonly model=review-model tools=read_file, grep_search",
		"Careful reviewer",
		"INSPECT_PROMPT_MARKER",
		"Lyon Business native extensions",
		"Lyon Business extensions reloaded",
		"disabled_srv: connected=false disabled=true tools=0",
		"vision: connected=true disabled=false tools=1",
		"connected (1 tools) [stdio]",
		"mcp__vision__snapshot: Capture a test PNG image",
		"MCP servers reloaded",
		"Hooks: 1 pre_tool, 1 post_tool",
		"Agents: 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestV020MemoryRememberForget(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	script := "/remember style Use gofmt always\r" +
		"/memory gofmt\r" +
		"/remember\r\rarch\rPure Go stdlib\rgo, core\r" +
		"/memory\r" +
		"/forget style\r" +
		"/forget\r\r\r" +
		"/memory\r/exit\r"

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q\n%s", code, stderr, out)
	}
	for _, want := range []string{
		`remembered "style"`,
		"- [style]: Use gofmt always",
		`remembered "arch"`,
		"- [arch] (tags: go, core): Pure Go stdlib",
		`deleted memory "style"`,
		`deleted memory "arch"`,
		"(no matching memories)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestV020UndoRedoAndFork(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	notePath := filepath.Join(ws, "note.txt")
	if err := os.WriteFile(notePath, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := newCLIChatServer(t,
		sseHandler("", "", []model.ToolCall{
			toolCall("w1", "write_file", `{"path":"note.txt","content":"v2\n"}`),
			toolCall("w2", "write_file", `{"path":"extra.txt","content":"added\n"}`),
		}),
		sseHandler("updated files", "", nil),
	)
	configureProfile(t, srv.URL(), "mock-model")

	script := "update files\r/fork branch-work\r/undo\r/redo\r/new\r/undo\r/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--auto"}, script)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q\n%s", code, stderr, out)
	}
	for _, want := range []string{
		"updated files",
		"Forked session:",
		"Undo complete (2 files, 0 messages)",
		"Redo complete (2 files, 5 messages)",
		"Started new session:",
		"Nothing to undo",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}

	// After /redo, note.txt and extra.txt exist with v2/added.
	if got, err := os.ReadFile(notePath); err != nil || string(got) != "v2\n" {
		t.Errorf("note.txt after redo = (%q, %v), want v2", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(ws, "extra.txt")); err != nil || string(got) != "added\n" {
		t.Errorf("extra.txt after redo = (%q, %v), want added", string(got), err)
	}

	// Verify forked session exists in store with the 5 turn messages, and a fresh /undo works on files too.
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	foundFork := false
	for _, sm := range sessions {
		if sm.Title == "branch-work" && sm.MessageCount == 5 {
			foundFork = true
		}
	}
	if !foundFork {
		t.Errorf("forked session branch-work with 4 messages not found in store: %+v", sessions)
	}

	// Dedicated check that /undo restores workspace files to pre-turn state.
	ws2, _, _ := setupEnv(t, "en")
	note2 := filepath.Join(ws2, "note.txt")
	if err := os.WriteFile(note2, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv2 := newCLIChatServer(t,
		sseHandler("", "", []model.ToolCall{
			toolCall("w1", "write_file", `{"path":"note.txt","content":"after\n"}`),
			toolCall("w2", "write_file", `{"path":"created.txt","content":"tmp\n"}`),
		}),
		sseHandler("done", "", nil),
	)
	configureProfile(t, srv2.URL(), "mock-model")
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws2, "--auto"}, "edit\r/undo\r/exit\r")
	if code != 0 {
		t.Fatalf("undo check exit=%d stderr=%q\n%s", code, stderr, out)
	}
	if got, err := os.ReadFile(note2); err != nil || string(got) != "before\n" {
		t.Errorf("note.txt after /undo = (%q, %v), want before", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(ws2, "created.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("created.txt should be deleted after /undo, stat err=%v", err)
	}
}

func TestV020PinUnpinExportAndWorktrees(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return string(out)
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Tester")
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")

	wtDir := filepath.Join(t.TempDir(), "stale-wt")
	runGit("worktree", "add", "-b", "wt-branch", wtDir)
	// Remove worktree directory without `git worktree remove` so `git worktree prune` cleans it.
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatal(err)
	}

	srv := newCLIChatServer(t, sseHandler("hi back", "", nil))
	configureProfile(t, srv.URL(), "pin-model")

	script := "hello\r" +
		"/pin\r\r" +
		"/pin notes:keep\r" +
		"/unpin notes:keep\r" +
		"/export docs/chat.md\r" +
		"/export ../escape.md\r" +
		"/worktrees\r\x1b[B\r" +
		"/worktree prune\r" +
		"/exit\r"

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q\n%s", code, stderr, out)
	}
	for _, want := range []string{
		"Pinned: model:pin-model",
		"Pinned: notes:keep",
		"Unpinned: notes:keep",
		"Exported session to",
		"escapes workspace root",
		"stale-wt",
		"Pruned stale worktrees",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}

	pins, err := config.LoadPinned()
	if err != nil || len(pins) != 1 || pins[0] != "model:pin-model" {
		t.Errorf("pins = (%v, %v), want [model:pin-model]", pins, err)
	}
	exported, err := os.ReadFile(filepath.Join(ws, "docs", "chat.md"))
	if err != nil {
		t.Fatalf("read exported md: %v", err)
	}
	if !strings.Contains(string(exported), "Model: pin-model") || !strings.Contains(string(exported), "## user\n\nhello") || !strings.Contains(string(exported), "## assistant\n\nhi back") {
		t.Errorf("exported markdown unexpected:\n%s", string(exported))
	}
	wtList := runGit("worktree", "list")
	if strings.Contains(wtList, "stale-wt") {
		t.Errorf("stale-wt should have been pruned:\n%s", wtList)
	}
}

func TestV020SwarmCoordinator(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	if err := os.WriteFile(filepath.Join(ws, "target.txt"), []byte("swarm-data\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := newCLIChatServer(t,
		sseHandler("", "", []model.ToolCall{
			toolCall("t1", "update_tasks", `{"todos":[{"id":"s1","content":"Inspect target.txt","status":"in_progress","priority":"high"}]}`),
			toolCall("d1", "delegate", `{"prompt":"Read target.txt and report its content","mode":"readonly"}`),
		}),
		// Child delegate call reads target.txt then returns summary.
		sseHandler("", "", []model.ToolCall{
			toolCall("cr1", "read_file", `{"path":"target.txt"}`),
		}),
		sseHandler("child found swarm-data", "", nil),
		// Parent coordinator finishes tasks and returns final summary.
		sseHandler("", "", []model.ToolCall{
			toolCall("t2", "update_tasks", `{"todos":[{"id":"s1","content":"Inspect target.txt","status":"completed","priority":"high"}]}`),
		}),
		sseHandler("Swarm summary: target.txt contains swarm-data.", "", nil),
	)
	configureProfile(t, srv.URL(), "swarm-model")

	// Empty /swarm prompts via ReadLine for goal.
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--auto"}, "/swarm\rinspect target.txt\r/exit\r")
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q\n%s", code, stderr, out)
	}
	for _, want := range []string{
		"Swarm goal:",
		"update_tasks",
		"delegate",
		"Swarm summary: target.txt contains swarm-data.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if srv.calls != 5 {
		t.Fatalf("model calls = %d, want 5", srv.calls)
	}
	// Verify child delegate message reached parent.
	if msg, ok := findToolMessage(srv.bodies[3], "d1"); !ok || !strings.Contains(msg, "child found swarm-data") {
		t.Errorf("parent did not receive child delegate result: ok=%v msg=%q", ok, msg)
	}
}

func TestV020UpdateCheckAndApply(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	oldURL, oldPath := releaseAPIURL, executablePath
	t.Cleanup(func() { releaseAPIURL, executablePath = oldURL, oldPath })

	fakeBin := filepath.Join(t.TempDir(), "lyon-business-bin")
	if err := os.WriteFile(fakeBin, []byte("old-binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	executablePath = func() (string, error) { return fakeBin, nil }

	assetName := "lyon-business-" + runtime.GOOS + "-" + runtime.GOARCH
	newBinary := []byte("#!/bin/sh\necho new-lyon-business-0.16.3\n")
	goodSum := sha256.Sum256(newBinary)
	goodHex := hex.EncodeToString(goodSum[:])

	var currentSums string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{
				"tag_name": "v0.16.3",
				"assets": [
					{"name": %q, "size": %d, "browser_download_url": %q},
					{"name": "SHA256SUMS", "size": %d, "browser_download_url": %q}
				]
			}`, assetName, len(newBinary), srv.URL+"/bin", len(currentSums), srv.URL+"/sums")
		case "/sums":
			fmt.Fprint(w, currentSums)
		case "/bin":
			// Flush chunks before EOF to exercise exact-size Read boundary handling.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(newBinary[:10])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = w.Write(newBinary[10:])
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	releaseAPIURL = srv.URL + "/latest"

	// 1) Mismatched SHA256SUMS must abort without replacing fakeBin.
	currentSums = strings.Repeat("0", 64) + "  " + assetName + "\n"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/update apply\r/exit\r")
	if code != 0 {
		t.Fatalf("mismatch exit=%d stderr=%q\n%s", code, stderr, out)
	}
	if !strings.Contains(out, "SHA256 mismatch") {
		t.Fatalf("expected SHA256 mismatch error:\n%s", out)
	}
	if data, err := os.ReadFile(fakeBin); err != nil || string(data) != "old-binary" {
		t.Fatalf("fakeBin modified on checksum mismatch: (%q, %v)", string(data), err)
	}

	// 2) Interactive check-only (Done=\r) prints update status without modifying fakeBin, then interactive confirm (\x1b[B\r) applies it.
	currentSums = goodHex + "  " + assetName + "\n"
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/update check\r/update\r\r/update\r\x1b[B\r/exit\r")
	if code != 0 {
		t.Fatalf("apply exit=%d stderr=%q\n%s", code, stderr, out)
	}
	for _, want := range []string{
		"Update available: 0.16.2 -> 0.16.3",
		"Verified SHA256 " + goodHex,
		"Updated Lyon Business 0.16.2 -> 0.16.3",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	gotBin, err := os.ReadFile(fakeBin)
	if err != nil || string(gotBin) != string(newBinary) {
		t.Fatalf("fakeBin = (%q, %v), want %q", string(gotBin), err, string(newBinary))
	}
	info, err := os.Stat(fakeBin)
	if err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("updated binary should be executable, mode=%v err=%v", info, err)
	}
}
