package cli

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/king-ly01/lyonex/internal/agent"
	"github.com/king-ly01/lyonex/internal/config"
	"github.com/king-ly01/lyonex/internal/i18n"
	"github.com/king-ly01/lyonex/internal/model"
	"github.com/king-ly01/lyonex/internal/permissions"
	"github.com/king-ly01/lyonex/internal/sandbox"
	"github.com/king-ly01/lyonex/internal/store"
	"github.com/king-ly01/lyonex/internal/tools"
	"github.com/king-ly01/lyonex/internal/ui"
)

func TestV030WorkspaceTrustE2E(t *testing.T) {
	ws, cfgDir, _ := e2eSetupEnv(t, "en")
	if _, err := os.Stat(filepath.Join(cfgDir, "lyonex", "trusted.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("trusted.json exists before any trust action: %v", err)
	}
	canonical, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	untrusted := "  Workspace: " + ws + "\n  Trust: untrusted\n"
	trusted := "  Workspace: " + ws + "\n  Trust: trusted\n"
	notTrustedNotice := i18n.T("en", "trust_status_untrusted", ws)
	allowed := i18n.T("en", "trust_allowed", ws)
	revoked := i18n.T("en", "trust_revoked", ws)
	usage := "Usage: /trust [allow|revoke]"

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws},
		"/status\r/help\r/trust\r\x1b[A\r/status\r/trust revoke\r/trust bogus\r/trust allow\r/exit\r")
	if code != 0 {
		t.Fatalf("run 1 exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	assertNoForbiddenCLI(t, out)
	for want, count := range map[string]int{
		untrusted:        1,
		trusted:          1,
		notTrustedNotice: 1,
		allowed:          2,
		revoked:          1,
		usage:            1,
		fmt.Sprintf("  %-30s %s\n", "/trust", i18n.T("en", "cmd_trust")): 1,
	} {
		if got := strings.Count(out, want); got != count {
			t.Errorf("run 1: %q appears %d times, want %d:\n%s", want, got, count, out)
		}
	}
	if !v030InOrder(out, untrusted, notTrustedNotice, allowed, trusted, revoked, usage, allowed) {
		t.Errorf("run 1: trust transitions out of order:\n%s", out)
	}
	if got := v030TrustedWorkspaces(t, cfgDir); !slices.Contains(got, canonical) {
		t.Errorf("trusted.json after /trust allow = %q, want it to list %s", got, canonical)
	}

	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/status\r/trust revoke\r/exit\r")
	if code != 0 {
		t.Fatalf("run 2 exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	assertNoForbiddenCLI(t, out)
	if !strings.Contains(out, trusted) || strings.Contains(out, untrusted) || !strings.Contains(out, revoked) {
		t.Errorf("run 2: trust did not persist across processes:\n%s", out)
	}
	if got := v030TrustedWorkspaces(t, cfgDir); slices.Contains(got, canonical) {
		t.Errorf("trusted.json still lists %s after /trust revoke: %q", canonical, got)
	}

	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/status\r/permissions\r\r\x1b[B\r\x1b[A\r/status\r/exit\r")
	if code != 0 {
		t.Fatalf("run 3 exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	assertNoForbiddenCLI(t, out)
	if !v030InOrder(out, untrusted, i18n.T("en", "perm_saved", "project", "write", "allow"), trusted) {
		t.Errorf("run 3: saving a project rule did not trust the revoked workspace:\n%s", out)
	}
	if !strings.Contains(out, "  Permissions: read=allow write=allow shell=ask web=ask mcp=ask\n") {
		t.Errorf("run 3: project rule not applied in full after auto-trust:\n%s", out)
	}
	if got := v030TrustedWorkspaces(t, cfgDir); !slices.Contains(got, canonical) {
		t.Errorf("trusted.json after project-scope save = %q, want it to list %s", got, canonical)
	}
}

func TestV030WorkspacePolicyE2E(t *testing.T) {
	ws, cfg, _ := setupEnv(t, "en")
	project := filepath.Join(ws, ".lyonex", "permissions.json")
	writeConfigFile(t, project, `{"mode":"auto","sandbox":"off","rules":{"read":"ask","write":"allow","shell":"allow"}}`)
	status := func(script string, want ...string) {
		t.Helper()
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script+"/exit\r")
		assertNoForbiddenCLI(t, out)
		if code != 0 || !v030InOrder(out, want...) {
			t.Fatalf("status sequence %q missing, code=%d:\n%s%s", want, code, out, stderr)
		}
	}
	status("/status\r", "Trust: untrusted", "Mode: auto", "Sandbox: workspace-write", "Permissions: read=ask write=ask shell=ask")
	writeConfigFile(t, filepath.Join(cfg, "lyonex", "permissions.json"), `{"sandbox":"read-only","rules":{"shell":"deny"}}`)
	status("/status\r/trust allow\r/status\r/trust revoke\r/status\r",
		"Trust: untrusted", "Sandbox: read-only", "Permissions: read=ask write=ask shell=deny",
		"Trust: trusted", "Sandbox: read-only", "Permissions: read=ask write=allow shell=deny",
		"Trust: untrusted", "Sandbox: read-only", "Permissions: read=ask write=ask shell=deny")
	writeConfigFile(t, project, `{"mode":"plan"}`)
	status("/status\r", "Trust: untrusted", "Mode: plan", "Permissions: read=allow write=deny shell=deny")
}

func TestV030CLISandboxRefusesWithoutLandlock(t *testing.T) {
	restore := sandbox.SetDetectABIFuncForTest(func() (int, error) { return 0, errors.New("ENOSYS") })
	defer restore()
	for _, mode := range []string{"workspace-write", "read-only", "off"} {
		t.Run(mode, func(t *testing.T) {
			ws, _, _ := e2eSetupEnv(t, "en")
			srv := newCLIChatServer(t,
				sseHandler("", "", []model.ToolCall{
					toolCall("fg", "shell", `{"command":"echo ran > fg && echo ran"}`),
					toolCall("bg", "background_run", `{"command":"echo ran > bg"}`),
				}),
				func(w http.ResponseWriter, r *http.Request) {
					if mode == "off" {
						deadline := time.Now().Add(3 * time.Second)
						for time.Now().Before(deadline) {
							if data, _ := os.ReadFile(filepath.Join(ws, "bg")); string(data) == "ran\n" {
								break
							}
							time.Sleep(time.Millisecond)
						}
					}
					sseHandler("done", "", nil)(w, r)
				})
			configureProfile(t, srv.URL(), "mock-model")
			code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "--auto", "--sandbox", mode, "-p", "run both"})
			if code != 0 || out != "done\n" {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
			}
			body := v030RequestBody(t, srv, 1)
			for id, success := range map[string]string{"fg": "ran", "bg": "started task-1 (pid="} {
				result, _ := findToolMessage(body, id)
				marker := filepath.Join(ws, id)
				if mode == "off" {
					if v030ReadFile(t, marker) != "ran\n" || !strings.HasPrefix(result, success) {
						t.Errorf("%s failed with sandbox off: %q", id, result)
					}
					continue
				}
				if !v030InOrder(result, "Error:", "landlock sandbox unavailable", "ENOSYS", "--sandbox off", "sandbox=off") {
					t.Errorf("%s missing refusal or guidance: %q", id, result)
				}
				if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s marker should not exist: %v", id, err)
				}
			}
		})
	}
}

func TestV030CLIBackgroundTaskLimitAndCleanup(t *testing.T) {
	ws, _, _ := e2eSetupEnv(t, "en")
	background := func(id string) model.ToolCall {
		return toolCall(id, "background_run", `{"command":"exec sleep 60"}`)
	}
	var fleet []model.ToolCall
	for i := 1; i <= 16; i++ {
		fleet = append(fleet, background(fmt.Sprintf("bg-%d", i)))
	}
	fleet = append(fleet, toolCall("running", "manage_task", `{"action":"list"}`))
	srv := newCLIChatServer(t,
		sseHandler("", "", fleet),
		sseHandler("", "", []model.ToolCall{background("overflow")}),
		sseHandler("", "", []model.ToolCall{
			toolCall("kill", "manage_task", `{"action":"kill","task_id":"task-1"}`),
			background("bg-17"),
		}),
		sseHandler("fleet at capacity", "", nil))
	configureProfile(t, srv.URL(), "mock-model")
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--auto", "--sandbox", "off"},
		"start the fleet\r/tasks\r\r/exit\r")
	assertNoForbiddenCLI(t, out)
	if code != 0 || !v030InOrder(out, "background task limit reached", "fleet at capacity", "Background Tasks\n") {
		t.Fatalf("code=%d stdout=%s stderr=%s", code, out, stderr)
	}
	if got, _ := findToolMessage(v030RequestBody(t, srv, 2), "overflow"); !strings.Contains(got, "Error: background task limit reached") {
		t.Errorf("17th start: model saw %q", got)
	}
	first, last := v030RequestBody(t, srv, 1), v030RequestBody(t, srv, 3)
	running, _ := findToolMessage(first, "running")
	if got, _ := findToolMessage(last, "kill"); got != "killed task-1" {
		t.Errorf("manage_task kill: model saw %q", got)
	}
	pids := make(map[int]bool)
	for i := 1; i <= 17; i++ {
		body := first
		if i == 17 {
			body = last
		}
		result, _ := findToolMessage(body, fmt.Sprintf("bg-%d", i))
		var id, pid int
		if _, err := fmt.Sscanf(result, "started task-%d (pid=%d)", &id, &pid); err != nil || id != i || pid <= 0 || pids[pid] {
			t.Fatalf("start %d: %q", i, result)
		}
		pids[pid] = true
		if i <= 16 && !strings.Contains(running, fmt.Sprintf("task-%d [running] pid=%d ", i, pid)) {
			t.Errorf("task-%d was not running at capacity: %s", i, running)
		}
		status := "running"
		if i == 1 {
			status = "killed"
		}
		if row := fmt.Sprintf("  task-%d [%s] pid=%d exit=", i, status, pid); !strings.Contains(out, row) {
			t.Errorf("/tasks missing %q", row)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for pid := range pids {
		for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("pid %d not reaped after Run: %v", pid, err)
		}
	}
}

func TestV030LiveWALE2E(t *testing.T) {
	ws, cfg, data := setupEnv(t, "en")
	dir := filepath.Join(data, "lyonex", "sessions")
	id := v030CleanSession(t, dir, ws)
	wal := filepath.Join(dir, id+".wal.jsonl")
	snapshot := filepath.Join(ws, "snapshot")
	t.Setenv("TEST_WAL", wal)
	writeConfigFile(t, filepath.Join(cfg, "lyonex", "hooks.json"),
		`{"pre_tool":[{"matcher":"list_dir","command":"cat \"$TEST_WAL\" > snapshot"}]}`)
	srv := newCLIChatServer(t,
		sseHandler("", "", []model.ToolCall{toolCall("live", "list_dir", `{"path":"."}`)}),
		sseHandler("finished", "", nil))
	configureProfile(t, srv.URL(), "mock-model")
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "--resume", id, "-p", "list"})
	result, ok := findToolMessage(v030RequestBody(t, srv, 1), "live")
	if code != 0 || out != "finished\n" || !ok || !strings.Contains(result, "snapshot") {
		t.Fatalf("code=%d out=%q stderr=%q result=%q", code, out, stderr, result)
	}
	var entry store.WALEntry
	if err := json.Unmarshal([]byte(v030ReadFile(t, snapshot)), &entry); err != nil {
		t.Fatal(err)
	}
	if entry.Status != "running" || entry.ToolCallID != "live" || entry.ToolName != "list_dir" {
		t.Fatalf("pre-tool WAL = %+v", entry)
	}
	if _, err := os.Stat(wal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WAL after clean turn: %v", err)
	}
}

func TestV030WALCrashRecoveryE2E(t *testing.T) {
	crashed := func(fx v030Fixture) string { return fx.crashedID }
	control := func(fx v030Fixture) string { return fx.controlID }
	headless := func(which func(v030Fixture) string) v030Resume {
		return func(t *testing.T, fx v030Fixture, prompt string) (int, string, string) {
			return runHeadlessCLI(t, []string{"-C", fx.ws, "--resume", which(fx), "-p", prompt})
		}
	}
	mostRecent := func(t *testing.T, fx v030Fixture, prompt string) (int, string, string) {
		return runHeadlessCLI(t, []string{"-C", fx.ws, "--continue", "-p", prompt})
	}
	pick := func(keys func(v030Fixture) string) v030Resume {
		return func(t *testing.T, fx v030Fixture, prompt string) (int, string, string) {
			code, out, stderr := runInteractiveCLI(t, []string{"-C", fx.ws}, "/resume"+keys(fx)+prompt+"\r/exit\r")
			assertNoForbiddenCLI(t, out)
			return code, out, stderr
		}
	}
	typed := func(which func(v030Fixture) string) func(v030Fixture) string {
		return func(fx v030Fixture) string { return " " + which(fx) + "\r" }
	}
	fixed := func(keys string) func(v030Fixture) string {
		return func(v030Fixture) string { return keys }
	}

	t.Run("--resume flag", func(t *testing.T) {
		v030CheckRecovery(t, v030RecoveryScenario{verb: "into", onStderr: true,
			first: headless(crashed), again: headless(crashed), control: headless(control)})
	})
	t.Run("--continue flag", func(t *testing.T) {
		v030CheckRecovery(t, v030RecoveryScenario{verb: "into", onStderr: true,
			first: mostRecent, again: mostRecent,
			control: func(t *testing.T, fx v030Fixture, prompt string) (int, string, string) {
				v030TouchSession(t, fx.sessionsDir, fx.controlID)
				return mostRecent(t, fx, prompt)
			}})
	})
	t.Run("/resume by id", func(t *testing.T) {
		v030CheckRecovery(t, v030RecoveryScenario{verb: "for",
			first: pick(typed(crashed)), again: pick(typed(crashed)), control: pick(typed(control))})
	})
	t.Run("/resume picker", func(t *testing.T) {
		v030CheckRecovery(t, v030RecoveryScenario{verb: "for",
			first: pick(fixed("\r\x1b[B\r")), again: pick(fixed("\r\x1b[B\r")), control: pick(fixed("\r\x1b[A\r"))})
	})
}

func TestV030CDHooksWorkspaceSyncE2E(t *testing.T) {
	ws1, cfgDir, _ := e2eSetupEnv(t, "en")
	ws2, ws3 := t.TempDir(), t.TempDir()
	for _, dir := range []string{ws1, ws2} {
		if err := permissions.TrustWorkspace(dir); err != nil {
			t.Fatal(err)
		}
	}
	logPath := filepath.Join(t.TempDir(), "hooks.log")
	globalScript := v030WriteHookScript(t, "global", logPath)
	projectScript := v030WriteHookScript(t, "project", logPath)
	writeConfigFile(t, filepath.Join(cfgDir, "lyonex", "hooks.json"),
		fmt.Sprintf(`{"pre_tool":[{"matcher":"list_dir","command":%q}]}`, globalScript))
	writeConfigFile(t, filepath.Join(ws1, ".lyonex", "hooks.json"),
		fmt.Sprintf(`{"pre_tool":[{"matcher":"write_file","command":%q}]}`, projectScript))
	writeConfigFile(t, filepath.Join(ws2, ".lyonex", "hooks.json"), `{not json`)

	handlers := make([]http.HandlerFunc, 0, 11)
	for i := 1; i <= 3; i++ {
		handlers = append(handlers,
			sseHandler("", "", []model.ToolCall{toolCall(fmt.Sprintf("l%d", i), "list_dir", `{"path":"."}`)}),
			sseHandler("", "", []model.ToolCall{toolCall(fmt.Sprintf("w%d", i), "write_file", `{"path":"note.txt","content":"x"}`)}),
			sseHandler(fmt.Sprintf("turn %d done", i), "", nil),
		)
	}
	handlers = append(handlers,
		sseHandler("", "", []model.ToolCall{toolCall("l4", "list_dir", `{"path":"."}`)}),
		sseHandler("started", "", nil))
	srv := newCLIChatServer(t, handlers...)
	configureProfile(t, srv.URL(), "mock-model")

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws1, "--auto"},
		"list\r/cd "+ws2+"\r/hooks\r\r/status\rlist\r/cd "+ws3+"\rlist\r/exit\r")
	if code != 0 {
		t.Fatalf("interactive exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	assertNoForbiddenCLI(t, out)
	for _, want := range []string{
		"turn 1 done",
		"Workspace switched to: " + ws2,
		"pre_tool (1)\n",
		fmt.Sprintf("  [global] matcher=%q command=%q timeout_ms=0 disabled=false\n", "list_dir", globalScript),
		"post_tool (0)\n",
		"  Workspace: " + ws2 + "\n",
		"  Hooks: 1 pre_tool, 0 post_tool\n",
		"turn 2 done",
		"Workspace switched to: " + ws3,
		"turn 3 done",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("interactive output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "[project]") {
		t.Errorf("stale project hook still listed after /cd:\n%s", out)
	}
	if !strings.Contains(stderr, "warning: parse "+filepath.Join(ws2, ".lyonex", "hooks.json")) {
		t.Errorf("stderr missing /cd hooks warning:\n%s", stderr)
	}
	if strings.Count(stderr, "warning: parse ") != 1 || strings.Contains(stderr, "warning: load hooks") {
		t.Errorf("stderr = %q, want exactly one hooks warning, raised by /cd only", stderr)
	}
	wantLog := "global pwd=" + ws1 + " ws=" + ws1 + "\n" +
		"project pwd=" + ws1 + " ws=" + ws1 + "\n" +
		"global pwd=" + ws2 + " ws=" + ws2 + "\n" +
		"global pwd=" + ws3 + " ws=" + ws3 + "\n"
	if got := v030ReadFile(t, logPath); got != wantLog {
		t.Errorf("hook log =\n%s\nwant\n%s", got, wantLog)
	}

	code, out, stderr = runHeadlessCLI(t, []string{"-C", ws2, "--auto", "-p", "start in ws2"})
	if code != 0 {
		t.Fatalf("headless exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	if out != "started\n" {
		t.Errorf("headless stdout = %q, want %q", out, "started\n")
	}
	if !strings.Contains(stderr, "warning: load hooks: parse "+filepath.Join(ws2, ".lyonex", "hooks.json")) || strings.Count(stderr, "warning: load hooks") != 1 {
		t.Errorf("stderr = %q, want exactly one startup hooks warning", stderr)
	}
	wantLog += "global pwd=" + ws2 + " ws=" + ws2 + "\n"
	if got := v030ReadFile(t, logPath); got != wantLog {
		t.Errorf("hook log after startup fallback =\n%s\nwant\n%s", got, wantLog)
	}
}

func TestV030AutoCompactTokenBudgetAndFallbackE2E(t *testing.T) {
	ws, _, data := setupEnv(t, "en")
	dir := filepath.Join(data, "lyonex", "sessions")
	id := v030CleanSession(t, dir, ws)
	read := func(name string, size int) http.HandlerFunc {
		text := name + "-head" + strings.Repeat("界", size) + name + "-tail"
		writeConfigFile(t, filepath.Join(ws, name), text)
		call := toolCall(name, "read_file", fmt.Sprintf(`{"path":%q}`, name))
		return sseHandler("", "", []model.ToolCall{call})
	}
	st, err := store.OpenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendMessage(id, model.Message{Role: "user", Content: strings.Repeat("界", 148_000)}); err != nil {
		t.Fatal(err)
	}
	recent := read("recent", 13_000)
	stored := make(chan model.Message, 1)
	srv := newCLIChatServer(t,
		read("old", 18_000), read("large", 26_000),
		func(w http.ResponseWriter, r *http.Request) {
			msgs, err := st.LoadMessages(id)
			if err != nil || len(msgs) == 0 {
				t.Errorf("load in-turn transcript: %v", err)
			} else {
				stored <- msgs[len(msgs)-1]
			}
			recent(w, r)
		},
		func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "summary unavailable", http.StatusInternalServerError)
		},
		sseHandler("completed after fallback", "", nil))
	configureProfile(t, srv.URL(), "mock-model")
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "--resume", id, "-p", "read three files"})
	if code != 0 || out != "completed after fallback\n" || len(srv.requestModels()) != 5 {
		t.Fatalf("code=%d out=%q stderr=%q calls=%v", code, out, stderr, srv.requestModels())
	}
	before := v030RequestBody(t, srv, 2)
	large, ok := findToolMessage(before, "large")
	if !ok || utf8.RuneCountInString(large) != 24_000 || !v030InOrder(large, "large-head", "...[trimmed ", " chars]...", "large-tail") {
		t.Fatalf("oversized result missing head/tail or trim marker, runes=%d", utf8.RuneCountInString(large))
	}
	select {
	case msg := <-stored:
		if msg.ToolCallID != "large" || msg.Content != large {
			t.Error("in-turn transcript differs from the trimmed model input")
		}
	default:
		t.Fatal("missing in-turn transcript")
	}
	if old, ok := findToolMessage(before, "old"); !ok || strings.Count(old, "界") != 18_000 {
		t.Fatal("old output lost before crossing the token budget")
	}
	if _, ok := v030FindMessage(v030RequestBody(t, srv, 3), "user", "Summarize", "old-head", "old-tail"); !ok {
		t.Fatal("HTTP 500 did not target the summarizer request")
	}
	after := v030RequestBody(t, srv, 4)
	old, ok := findToolMessage(after, "old")
	if !ok || !strings.HasPrefix(old, "[pruned earlier tool output ") ||
		!v030InOrder(old, "old-head", "...[trimmed ", "old-tail") || utf8.RuneCountInString(old) > 300 {
		t.Fatal("fallback did not prune the oldest result to a head/tail excerpt")
	}
	want := map[string]string{"old": old, "large": large, "recent": "1: recent-head" + strings.Repeat("界", 13_000) + "recent-tail\n"}
	msgs, err := st.LoadMessages(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range msgs {
		if msg.Role != "tool" {
			continue
		}
		body, ok := findToolMessage(after, msg.ToolCallID)
		if !ok || body != want[msg.ToolCallID] || body != msg.Content {
			t.Errorf("unexpected model or stored result for %s", msg.ToolCallID)
		}
		delete(want, msg.ToolCallID)
	}
	for name := range want {
		t.Errorf("missing stored result for %s", name)
	}
}

func TestV030MCPHTTPImagesE2E(t *testing.T) {
	ws, _, dataDir := e2eSetupEnv(t, "en")
	mcpPNG := v030EncodePNG(t, color.RGBA{R: 0xe4, G: 0x2a, B: 0x6d, A: 0xff})
	localPNG := v030EncodePNG(t, color.RGBA{R: 0x1d, G: 0x4e, B: 0xd8, A: 0xff})
	if err := os.WriteFile(filepath.Join(ws, "local.png"), localPNG, 0o644); err != nil {
		t.Fatal(err)
	}

	bearer, header, password, session := rand.Text(), rand.Text(), rand.Text(), rand.Text()
	remoteData := base64.StdEncoding.EncodeToString(mcpPNG)
	localData := base64.StdEncoding.EncodeToString(localPNG)
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+bearer || r.Header.Get("X-Test") != header {
			t.Error("missing or incorrect MCP credentials")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     json.RawMessage
			Method string
		}
		if r.Method != http.MethodDelete {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				http.Error(w, "invalid RPC", 400)
				return
			}
		}
		if req.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != session {
			t.Error("MCP request did not resume session")
			http.Error(w, "missing session", 400)
			return
		}
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var result string
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", session)
			result = `{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"vision","version":"1"}}`
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = `{"tools":[{"name":"snapshot","description":"Capture a test PNG image","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			result = fmt.Sprintf(`{"content":[{"type":"text","text":"snapshot: screen"},{"type":"image","mimeType":"image/png","data":%q}]}`, remoteData)
		default:
			t.Errorf("unexpected MCP method %q", req.Method)
			http.Error(w, "unexpected method", 400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":%s}\n\n", req.ID, result)
	}))
	t.Cleanup(mcpSrv.Close)
	const bearerEnv = "LYONEX_V030_MCP_BEARER"
	t.Setenv(bearerEnv, bearer)
	endpoint, err := url.Parse(mcpSrv.URL + "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	endpoint.User = url.UserPassword("svc", password)
	if err := permissions.TrustWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	writeConfigFile(t, filepath.Join(ws, ".lyonex", "mcp.json"), fmt.Sprintf(
		`{"mcpServers":{"vision":{"url":%q,"bearer_env":%q,"headers":{%q:%q}}}}`,
		endpoint.String(), bearerEnv, "X-Test", header))

	srv := newCLIChatServer(t,
		sseHandler("", "", []model.ToolCall{
			toolCall("mcp_img", "mcp__vision__snapshot", `{}`),
			toolCall("read_img", "read_file", `{"path":"local.png"}`),
		}),
		sseHandler("both images received", "", nil))
	configureProfile(t, srv.URL(), "mock-model")

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws},
		"take snapshot\r\r/mcps\r\r/status\r/exit\r")
	assertNoForbiddenCLI(t, out)
	files, err := filepath.Glob(filepath.Join(dataDir, "lyonex", "sessions", "*.jsonl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("session files: %v, %v", files, err)
	}
	var persisted strings.Builder
	for _, file := range files {
		persisted.WriteString(v030ReadFile(t, file))
	}
	for _, secret := range []string{bearer, header, password} {
		if strings.Contains(out, secret) || strings.Contains(stderr, secret) || strings.Contains(persisted.String(), secret) {
			t.Fatal("MCP credentials leaked into CLI output or session history")
		}
	}
	if code != 0 || !v030InOrder(out, "both images received",
		"vision: connected=true disabled=false tools=1 transport=http url="+mcpSrv.URL+"/mcp ",
		"mcp__vision__snapshot: Capture a test PNG image", "vision: connected (1 tools) [http]") {
		t.Fatalf("code=%d stdout=%s stderr=%s", code, out, stderr)
	}
	first := v030RequestBody(t, srv, 0)
	if defs, err := json.Marshal(first["tools"]); err != nil || !strings.Contains(string(defs), `"mcp__vision__snapshot"`) {
		t.Errorf("first request does not advertise mcp__vision__snapshot: %v %s", err, defs)
	}
	second := v030RequestBody(t, srv, 1)
	for id, want := range map[string]string{
		"mcp_img":  fmt.Sprintf("snapshot: screen\n[image: image/png, %d bytes]", len(mcpPNG)),
		"read_img": fmt.Sprintf("[image: local.png (image/png, %d bytes)]", len(localPNG)),
	} {
		if got, ok := findToolMessage(second, id); !ok || got != want {
			t.Errorf("second request: %s result = (ok=%t, %q), want %q", id, ok, got, want)
		}
	}
	wantImages := []string{
		"mcp__vision__snapshot=data:image/png;base64," + remoteData,
		"read_file=data:image/png;base64," + localData,
	}
	if got := v030ImageMessages(second); !slices.Equal(got, wantImages) {
		t.Errorf("second request image parts = %q, want %q", got, wantImages)
	}

	for _, id := range []string{"mcp_img", "read_img"} {
		if !strings.Contains(persisted.String(), `"tool_call_id":"`+id+`"`) {
			t.Errorf("persisted session lacks the %s result:\n%s", id, persisted.String())
		}
	}
	if got := strings.Count(persisted.String(), "[image omitted from persisted session history]"); got != 2 {
		t.Errorf("persisted session records %d omitted images, want 2:\n%s", got, persisted.String())
	}
	for _, data := range []string{remoteData, localData} {
		if strings.Contains(persisted.String(), data) {
			t.Errorf("image data persisted into the session:\n%s", persisted.String())
		}
	}
}

func v030ImageMessages(body map[string]any) []string {
	var out []string
	msgs, _ := body["messages"].([]any)
	for _, raw := range msgs {
		m, _ := raw.(map[string]any)
		if m["role"] != "user" {
			continue
		}
		parts, _ := m["content"].([]any)
		tool := ""
		for _, rawPart := range parts {
			part, _ := rawPart.(map[string]any)
			switch part["type"] {
			case "text":
				if text, ok := part["text"].(string); ok {
					if name, ok := strings.CutPrefix(text, "Image output from tool "); ok {
						tool = strings.TrimSuffix(name, ":")
					}
				}
			case "image_url":
				imageURL, _ := part["image_url"].(map[string]any)
				dataURL, _ := imageURL["url"].(string)
				out = append(out, tool+"="+dataURL)
			}
		}
	}
	return out
}

func v030EncodePNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.SetRGBA(0, 0, c)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode PNG: %v", err)
	}
	return buf.Bytes()
}

func TestV030RetryBudgetRecoversOnSeventhAttempt(t *testing.T) {
	setupEnv(t, "en")
	handlers := make([]http.HandlerFunc, 0, model.DefaultMaxRetries+1)
	for i := 0; i < model.DefaultMaxRetries; i++ {
		status := http.StatusTooManyRequests
		if i%2 == 1 {
			status = http.StatusServiceUnavailable
		}
		handlers = append(handlers, v030StatusHandler(status, fmt.Sprintf(`{"error":{"code":"busy_%d","message":"try again"}}`, i)))
	}
	const answer = "recovered on the seventh attempt"
	handlers = append(handlers, sseHandler(answer, "", nil))
	srv := newCLIChatServer(t, handlers...)

	client := model.NewClient(srv.URL(), "", "chat", "en")
	if model.DefaultMaxRetries != 6 || client.MaxRetries != model.DefaultMaxRetries {
		t.Fatalf("retry budget: default = %d, client = %d, want 6", model.DefaultMaxRetries, client.MaxRetries)
	}
	client.RetryBaseDelay = time.Millisecond
	res, err := client.StreamChat(t.Context(), model.ChatRequest{
		Model: "mock-model", Messages: []model.Message{{Role: "user", Content: "survive the outage"}},
	}, nil)
	if err != nil || res == nil || res.Content != answer {
		t.Fatalf("seventh attempt: %+v, %v", res, err)
	}
	if calls := len(srv.requestModels()); calls != 7 {
		t.Fatalf("attempts=%d, want 7", calls)
	}
	for i := range 7 {
		body := v030RequestBody(t, srv, i)
		if body["model"] != "mock-model" {
			t.Errorf("attempt %d sent model %v, want mock-model", i, body["model"])
		}
		if _, ok := v030FindMessage(body, "user", "survive the outage"); !ok {
			t.Errorf("attempt %d lost the prompt: %v", i, body["messages"])
		}
	}
}

func TestV030LocalizedQuotaAdviceE2E(t *testing.T) {
	ws, _, _ := setupEnv(t, "ja")
	srv := newCLIChatServer(t, v030StatusHandler(http.StatusTooManyRequests, `{"error":{"code":"quota_exhausted"}}`))
	configureProfile(t, srv.URL(), "mock-model")
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "hello\r/exit\r")
	assertNoForbiddenCLI(t, out)
	advice := i18n.T("ja", "quota_error_advice", "quota_exhausted")
	if code != 0 || len(srv.requestModels()) != 1 || !strings.Contains(advice, "/models") ||
		!v030InOrder(out, advice, i18n.T("ja", "goodbye")) {
		t.Fatalf("quota response: calls=%v code=%d stdout=%s stderr=%s", srv.requestModels(), code, out, stderr)
	}
}

func TestV030LiveModelSwitchKeepsSessionE2E(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t,
		sseHandler("", "", []model.ToolCall{toolCall("bg_1", "background_run", `{"command":"exec sleep 30"}`)}),
		sseHandler("task started", "", nil),
		v030StatusHandler(http.StatusTooManyRequests, `{"error":{"code":"quota_exhausted","message":"monthly allowance used up"}}`),
		v030StatusHandler(http.StatusOK, `{"data":[{"id":"alpha"},{"id":"beta"}]}`),
		sseHandler("hello from beta", "", nil))
	configureProfile(t, srv.URL(), "mock-model")

	script := "start task\rhello again\r/status\r/models\r\x1b[B\r/status\r/tasks status task-1\rhello once more\r/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--auto", "--sandbox", "off"}, script)
	assertNoForbiddenCLI(t, out)
	advice := i18n.T("en", "quota_error_advice", "quota_exhausted")
	if code != 0 || !strings.Contains(advice, "/models") || !v030InOrder(out,
		"task started", advice, "Model: mock-model", "Switched model to: beta",
		"Model: beta", "task-1 [running]", "hello from beta") {
		t.Fatalf("code=%d stdout=%s stderr=%s", code, out, stderr)
	}
	const chat = "/chat/completions"
	if paths, want := srv.requestPaths(), []string{chat, chat, chat, "/models", chat}; !slices.Equal(paths, want) {
		t.Errorf("request paths = %v, want %v", paths, want)
	}
	if models, want := srv.requestModels(), []string{"mock-model", "mock-model", "mock-model", "beta"}; !slices.Equal(models, want) {
		t.Errorf("request models = %v, want %v", models, want)
	}
	body := v030RequestBody(t, srv, 4)
	if _, ok := v030FindMessage(body, "user", "hello once more"); !ok {
		t.Error("new model did not receive the next prompt")
	}
	for role, text := range map[string]string{"user": "start task", "assistant": "task started"} {
		if _, ok := v030FindMessage(body, role, text); !ok {
			t.Errorf("request after the switch lost the %s message %q: %v", role, text, body["messages"])
		}
	}

	tool, ok := findToolMessage(v030RequestBody(t, srv, 1), "bg_1")
	var pid int
	if _, err := fmt.Sscanf(tool, "started task-1 (pid=%d)", &pid); !ok || err != nil || pid <= 0 {
		t.Fatalf("initial background task: %q", tool)
	}
	if got, ok := findToolMessage(body, "bg_1"); !ok || got != tool ||
		!strings.Contains(out, fmt.Sprintf("task-1 [running] exit=0 pid=%d ", pid)) {
		t.Errorf("task-1 or its history changed after switching models: %q\n%s", got, out)
	}
	sessions := liveSessionLine.FindAllStringSubmatch(out, -1)
	if len(sessions) != 2 || sessions[0][0] != sessions[1][0] || sessions[0][2] == "0" {
		t.Fatalf("session changed on switch: %v", sessions)
	}
	id := sessions[0][1]
	pf, err := config.LoadProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if active, ok := pf.ActiveProfile(); !ok || active.Model != "mock-model" {
		t.Errorf("profiles.json changed after window-only switch: %+v", active)
	}
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	list, err := st.List()
	if err != nil || len(list) != 1 || list[0].ID != id || list[0].Model != "beta" {
		t.Fatalf("session metadata: %+v, %v", list, err)
	}
	msgs, err := st.LoadMessages(id)
	if err != nil || len(msgs) < 2 || msgs[0].Content != "start task" || msgs[len(msgs)-1].Content != "hello from beta" {
		t.Fatalf("stored transcript after switch: %d messages, %v", len(msgs), err)
	}
}

func v030StatusHandler(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

type v030Fixture struct {
	ws, sessionsDir, crashedID, controlID, walPath string
}

type v030Resume func(t *testing.T, fx v030Fixture, prompt string) (code int, out, stderr string)

type v030RecoveryScenario struct {
	verb     string
	onStderr bool
	first    v030Resume
	again    v030Resume
	control  v030Resume
}

func v030CheckRecovery(t *testing.T, sc v030RecoveryScenario) {
	t.Helper()
	ws, _, dataDir := e2eSetupEnv(t, "en")
	fx := v030Fixture{ws: ws, sessionsDir: filepath.Join(dataDir, "lyonex", "sessions")}
	fx.controlID = v030CleanSession(t, fx.sessionsDir, fx.ws)
	fx.crashedID, fx.walPath = v030CrashedSession(t, fx.sessionsDir, fx.ws)
	stat := make(chan error, 1)
	srv := newCLIChatServer(t,
		v030StatWAL(stat, fx.walPath, "answer one"),
		sseHandler("answer two", "", nil),
		sseHandler("answer three", "", nil))
	configureProfile(t, srv.URL(), "mock-model")

	code, out, stderr := sc.first(t, fx, "hello")
	if code != 0 {
		t.Fatalf("first resume exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	noticeStream, noticeName, other := out, "stdout", stderr
	if sc.onStderr {
		noticeStream, noticeName, other = stderr, "stderr", out
	}
	wantNotice := fmt.Sprintf("Recovered 2 interrupted tool WAL record(s) %s session %s.\n", sc.verb, fx.crashedID)
	if !strings.Contains(noticeStream, wantNotice) {
		t.Errorf("%s missing %q:\n%s", noticeName, wantNotice, noticeStream)
	}
	if strings.Contains(other, "Recovered ") {
		t.Errorf("recovery notice on the wrong stream:\n%s", other)
	}
	if sc.onStderr {
		if out != "answer one\n" {
			t.Errorf("headless stdout = %q, want %q", out, "answer one\n")
		}
	} else if !strings.Contains(out, wantNotice+i18n.T("en", "session_resumed", fx.crashedID, 5)) {
		t.Errorf("recovery notice must precede the resume notice:\n%s", out)
	}
	select {
	case err := <-stat:
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("WAL still present when the model was first contacted: %v", err)
		}
	default:
		t.Errorf("WAL was never checked: the mock server was not contacted")
	}
	if _, err := os.Stat(fx.walPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("WAL not removed after recovery: %v", err)
	}
	body := v030RequestBody(t, srv, 0)
	for id, tool := range map[string]string{"call_crash_1": "read_file", "call_crash_2": "write_file"} {
		content, ok := findToolMessage(body, id)
		if !ok || !strings.HasPrefix(content, "Recovered from interrupted session: tool "+tool) {
			t.Errorf("first request: %s result = (ok=%v, %q), want a recovered %s result", id, ok, content, tool)
		}
	}
	if summary, ok := v030FindMessage(body, "system", "Recovered from an interrupted session.", "call_crash_1", "call_crash_2"); !ok {
		t.Errorf("first request: missing recovery summary, got %q", summary)
	}

	code, out, stderr = sc.again(t, fx, "again")
	if code != 0 || strings.Contains(out+stderr, "interrupted tool WAL record") || !strings.Contains(out, "answer two") {
		t.Errorf("second resume of the repaired session: code=%d\n%s%s", code, out, stderr)
	}

	code, out, stderr = sc.control(t, fx, "hi")
	if code != 0 || strings.Contains(out+stderr, "Recovered") || !strings.Contains(out, "answer three") {
		t.Errorf("control session resume: code=%d\n%s%s", code, out, stderr)
	}
	if !sc.onStderr && !strings.Contains(out, i18n.T("en", "session_resumed", fx.controlID, 2)) {
		t.Errorf("control resume did not resume the control session:\n%s", out)
	}
	body = v030RequestBody(t, srv, 2)
	if _, ok := v030FindMessage(body, "user", "clean session"); !ok {
		t.Errorf("third request is not the control session's transcript: %v", body["messages"])
	}
	if _, ok := findToolMessage(body, "call_crash_1"); ok {
		t.Errorf("control request carries the crashed session's tool results: %v", body["messages"])
	}
}

func v030InOrder(out string, wants ...string) bool {
	pos := 0
	for _, w := range wants {
		i := strings.Index(out[pos:], w)
		if i < 0 {
			return false
		}
		pos += i + len(w)
	}
	return true
}

func v030TrustedWorkspaces(t *testing.T, cfgDir string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cfgDir, "lyonex", "trusted.json"))
	if err != nil {
		t.Fatalf("read trusted.json: %v", err)
	}
	var tf struct {
		Workspaces []string `json:"workspaces"`
	}
	if err := json.Unmarshal(data, &tf); err != nil {
		t.Fatalf("parse trusted.json %q: %v", data, err)
	}
	return tf.Workspaces
}

func v030CleanSession(t *testing.T, sessionsDir, ws string) string {
	t.Helper()
	st, err := store.OpenDir(sessionsDir)
	if err != nil {
		t.Fatalf("store.OpenDir: %v", err)
	}
	meta, err := st.Create(ws, "mock-model", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	for _, msg := range []model.Message{{Role: "user", Content: "clean session"}, {Role: "assistant", Content: "all good"}} {
		if err := st.AppendMessage(meta.ID, msg); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
	return meta.ID
}

func v030CrashedSession(t *testing.T, sessionsDir, ws string) (id, walPath string) {
	t.Helper()
	st, err := store.OpenDir(sessionsDir)
	if err != nil {
		t.Fatalf("store.OpenDir: %v", err)
	}
	meta, err := st.Create(ws, "mock-model", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	for _, msg := range []model.Message{
		{Role: "user", Content: "crash mid-tool"},
		{Role: "assistant", ToolCalls: []model.ToolCall{
			toolCall("call_crash_1", "read_file", `{"path":"a.txt"}`),
			toolCall("call_crash_2", "write_file", `{"path":"b.txt","content":"x"}`),
		}},
	} {
		if err := st.AppendMessage(meta.ID, msg); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
	for _, entry := range []store.WALEntry{
		{ToolCallID: "call_crash_1", ToolName: "read_file", Args: `{"path":"a.txt"}`, Status: store.WALStatusRunning},
		{ToolCallID: "call_crash_2", ToolName: "write_file", Args: `{"path":"b.txt","content":"x"}`, Status: store.WALStatusOK, Output: "wrote b.txt"},
	} {
		if err := st.RecordWAL(meta.ID, entry); err != nil {
			t.Fatalf("RecordWAL: %v", err)
		}
	}
	return meta.ID, filepath.Join(sessionsDir, meta.ID+".wal.jsonl")
}

func v030TouchSession(t *testing.T, sessionsDir, id string) {
	t.Helper()
	st, err := store.OpenDir(sessionsDir)
	if err != nil {
		t.Fatalf("store.OpenDir: %v", err)
	}
	if err := st.AppendMessage(id, model.Message{Role: "user", Content: "bumped"}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
}

func v030StatWAL(stat chan<- error, walPath, answer string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, err := os.Stat(walPath)
		stat <- err
		sseHandler(answer, "", nil)(w, r)
	}
}

func v030RequestBody(t *testing.T, srv *cliChatServer, i int) map[string]any {
	t.Helper()
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if i >= len(srv.bodies) {
		t.Fatalf("model call %d never reached the mock server (%d calls)", i, len(srv.bodies))
	}
	return srv.bodies[i]
}

func v030FindMessage(body map[string]any, role string, contains ...string) (string, bool) {
	msgs, _ := body["messages"].([]any)
	for _, raw := range msgs {
		m, _ := raw.(map[string]any)
		if m["role"] != role {
			continue
		}
		content, _ := m["content"].(string)
		if slices.ContainsFunc(contains, func(s string) bool { return !strings.Contains(content, s) }) {
			continue
		}
		return content, true
	}
	return "", false
}

func v030WriteHookScript(t *testing.T, label, logPath string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), label+".sh")
	script := fmt.Sprintf("#!/bin/sh\necho \"%s pwd=$PWD ws=$LYONEX_WORKSPACE\" >> '%s'\n", label, logPath)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write hook script: %v", err)
	}
	return path
}

func v030ReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func TestV030LandlockFailClosedE2E(t *testing.T) {
	ws, _, _ := e2eSetupEnv(t, "en")
	cause := errors.New("landlock_create_ruleset (version): operation not permitted")
	restore := sandbox.SetDetectABIFuncForTest(func() (int, error) { return 0, cause })
	defer restore()
	unavailable := "landlock sandbox unavailable: " + cause.Error() + "; re-run with --sandbox off or set sandbox=off to run without a sandbox"
	blocked := "echo unsandboxed > leak.txt"
	leak := filepath.Join(ws, "leak.txt")
	absent := func(leg string) {
		t.Helper()
		if _, err := os.Stat(leak); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the command ran without a sandbox (leak.txt: %v)", leg, err)
		}
	}
	srv := newCLIChatServer(t,
		sseHandler("", "", []model.ToolCall{
			toolCall("fg", "shell", fmt.Sprintf(`{"command":%q}`, blocked)),
			toolCall("bg", "background_run", fmt.Sprintf(`{"command":%q}`, blocked)),
		}),
		sseHandler("refused to run unsandboxed", "", nil),
		sseHandler("", "", []model.ToolCall{toolCall("ro", "shell", fmt.Sprintf(`{"command":%q}`, blocked))}),
		sseHandler("refused again", "", nil),
		sseHandler("", "", []model.ToolCall{toolCall("off", "shell", `{"command":"echo unsandboxed > leak.txt && cat leak.txt"}`)}),
		sseHandler("ran without sandbox", "", nil))
	configureProfile(t, srv.URL(), "mock-model")

	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "--sandbox", "bogus", "--auto", "-p", "write"})
	if code != 2 || out != "" || stderr != "unknown sandbox mode \"bogus\"\n" || len(srv.requestPaths()) != 0 {
		t.Fatalf("invalid --sandbox: code=%d out=%q stderr=%q calls=%v", code, out, stderr, srv.requestPaths())
	}

	code, out, stderr = runHeadlessCLI(t, []string{"-C", ws, "--auto", "-p", "write"})
	if code != 0 || out != "refused to run unsandboxed\n" {
		t.Fatalf("default sandbox: code=%d out=%q stderr=%q", code, out, stderr)
	}
	if !v030InOrder(stderr, i18n.T("en", "tool_running", "shell"), i18n.T("en", "tool_running", "background_run")) {
		t.Errorf("default sandbox: tool notices missing from stderr:\n%s", stderr)
	}
	body := v030RequestBody(t, srv, 1)
	for id, want := range map[string]string{"fg": "Error: build sandbox shell: " + unavailable, "bg": "Error: " + unavailable} {
		if got, ok := findToolMessage(body, id); !ok || got != want {
			t.Errorf("default sandbox: %s result = (ok=%t, %q), want %q", id, ok, got, want)
		}
	}
	absent("default sandbox")

	code, out, stderr = runHeadlessCLI(t, []string{"-C", ws, "--auto", "--sandbox", "read-only", "-p", "write"})
	if code != 0 || out != "refused again\n" {
		t.Fatalf("read-only sandbox: code=%d out=%q stderr=%q", code, out, stderr)
	}
	if got, ok := findToolMessage(v030RequestBody(t, srv, 3), "ro"); !ok || got != "Error: build sandbox shell: "+unavailable {
		t.Errorf("read-only sandbox: ro result = (ok=%t, %q)", ok, got)
	}
	absent("read-only sandbox")

	code, out, stderr = runHeadlessCLI(t, []string{"-C", ws, "--auto", "--sandbox", "off", "-p", "write"})
	if code != 0 || out != "ran without sandbox\n" {
		t.Fatalf("--sandbox off: code=%d out=%q stderr=%q", code, out, stderr)
	}
	if got, ok := findToolMessage(v030RequestBody(t, srv, 5), "off"); !ok || got != "unsandboxed" {
		t.Errorf("--sandbox off: off result = (ok=%t, %q)", ok, got)
	}
	if got := v030ReadFile(t, leak); got != "unsandboxed\n" {
		t.Errorf("--sandbox off: leak.txt = %q, want the command to have run", got)
	}
	if calls := len(srv.requestPaths()); calls != 6 {
		t.Errorf("model calls = %d, want 6", calls)
	}

	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/status\r/exit\r")
	if code != 0 || !strings.Contains(out, "  Sandbox: workspace-write\n") || strings.Contains(out, "Sandbox: off") {
		t.Errorf("/status must report the configured mode, never a silent downgrade: code=%d\n%s%s", code, out, stderr)
	}
}

func TestV030BackgroundTaskCapE2E(t *testing.T) {
	ws, _, _ := e2eSetupEnv(t, "en")
	const marker = "lyonex-v030-cap"
	command := "sleep 300.1234 # " + marker
	args := fmt.Sprintf(`{"command":%q}`, command)
	limit := tools.MaxBackgroundTasks
	if limit != 16 {
		t.Fatalf("MaxBackgroundTasks = %d, want 16", limit)
	}
	start := func(n int) model.ToolCall {
		return toolCall(fmt.Sprintf("start_%d", n), "background_run", args)
	}
	started := regexp.MustCompile(`^started task-(\d+) \(pid=(\d+)\): ` + regexp.QuoteMeta(command) + `$`)
	pids := make([]int, limit+2)
	record := func(body map[string]any, id string, task int) {
		t.Helper()
		got, ok := findToolMessage(body, id)
		m := started.FindStringSubmatch(got)
		if !ok || m == nil {
			t.Fatalf("%s result = (ok=%t, %q)", id, ok, got)
		}
		if m[1] != strconv.Itoa(task) {
			t.Errorf("%s started task-%s, want task-%d", id, m[1], task)
		}
		pids[task], _ = strconv.Atoi(m[2])
	}
	listing := func(count int, killed bool) string {
		var b strings.Builder
		for i := 1; i <= count; i++ {
			status := tools.TaskRunning
			if killed && i == 3 {
				status = tools.TaskKilled
			}
			fmt.Fprintf(&b, "task-%d [%s] pid=%d cmd=%q\n", i, status, pids[i], command)
		}
		return b.String()
	}
	fleet := make([]model.ToolCall, 0, limit+1)
	for i := 1; i <= limit; i++ {
		fleet = append(fleet, start(i))
	}
	fleet = append(fleet, toolCall("list_full", "manage_task", `{"action":"list"}`))
	srv := newCLIChatServer(t,
		sseHandler("", "", fleet),
		sseHandler("", "", []model.ToolCall{start(limit + 1), toolCall("list_capped", "manage_task", `{"action":"list"}`)}),
		sseHandler("", "", []model.ToolCall{
			toolCall("kill_3", "manage_task", `{"action":"kill","task_id":"task-3"}`),
			toolCall("status_3", "manage_task", `{"action":"status","task_id":"task-3"}`),
		}),
		sseHandler("", "", []model.ToolCall{start(limit + 2), toolCall("list_freed", "manage_task", `{"action":"list"}`)}),
		sseHandler("cap enforced", "", nil))
	configureProfile(t, srv.URL(), "mock-model")

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--auto", "--sandbox", "off"},
		"fill every task slot\r/tasks\r\r\r/exit\r")
	if code != 0 || !strings.Contains(out, "cap enforced") {
		t.Fatalf("code=%d stderr=%q\n%s", code, stderr, out)
	}
	assertNoForbiddenCLI(t, out)

	body := v030RequestBody(t, srv, 1)
	for i := 1; i <= limit; i++ {
		record(body, fmt.Sprintf("start_%d", i), i)
	}
	if got, ok := findToolMessage(body, "list_full"); !ok || got != listing(limit, false) {
		t.Errorf("manage_task list with a full fleet = (ok=%t, %q)", ok, got)
	}
	body = v030RequestBody(t, srv, 2)
	if got, ok := findToolMessage(body, "start_17"); !ok || got != fmt.Sprintf("Error: background task limit reached (%d/%d running); kill one with manage_task and retry", limit, limit) {
		t.Errorf("task %d over the cap = (ok=%t, %q)", limit+1, ok, got)
	}
	if got, ok := findToolMessage(body, "list_capped"); !ok || got != listing(limit, false) {
		t.Errorf("the refused start must not occupy a slot (ok=%t, %q)", ok, got)
	}
	body = v030RequestBody(t, srv, 3)
	if got, ok := findToolMessage(body, "kill_3"); !ok || got != "killed task-3" {
		t.Errorf("manage_task kill = (ok=%t, %q)", ok, got)
	}
	if got, ok := findToolMessage(body, "status_3"); !ok || got != fmt.Sprintf("task-3 [killed] exit=0 pid=%d\n(no output yet)", pids[3]) {
		t.Errorf("manage_task status of the killed task = (ok=%t, %q)", ok, got)
	}
	body = v030RequestBody(t, srv, 4)
	record(body, "start_18", limit+1)
	if got, ok := findToolMessage(body, "list_freed"); !ok || got != listing(limit+1, true) {
		t.Errorf("manage_task list after the kill (ok=%t, %q)", ok, got)
	}

	var shown strings.Builder
	shown.WriteString(i18n.T("en", "tasks_title") + "\n")
	for i := 1; i <= limit+1; i++ {
		status := tools.TaskRunning
		if i == 3 {
			status = tools.TaskKilled
		}
		fmt.Fprintf(&shown, "  task-%d [%s] pid=%d exit=0 cmd=%q\n", i, status, pids[i], command)
	}
	inspect := fmt.Sprintf("task-1 [running] exit=0 pid=%d cmd=%q\n", pids[1], command)
	if !v030InOrder(out, "cap enforced", shown.String(), inspect, "killed task-1\n") {
		t.Errorf("/tasks must list the fleet, then inspect and kill task-1:\n%s", out)
	}
	if got := strings.Count(out, "killed task-1\n"); got != 1 {
		t.Errorf("/tasks kill printed %d times, want 1", got)
	}
	v030WaitNoTasks(t, []string{marker, "sleep 300.1234"}, pids[1:])
}

func TestV030AutoCompactionE2E(t *testing.T) {
	ws, _, _ := e2eSetupEnv(t, "en")
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}
	n := len(names)
	output := map[string]string{}
	for _, name := range names {
		text := name + strings.Repeat("界", 23_000)
		writeConfigFile(t, filepath.Join(ws, name+".txt"), text)
		output[name] = "1: " + text + "\n"
	}
	steps := func() []http.HandlerFunc {
		handlers := make([]http.HandlerFunc, 0, len(names))
		for _, name := range names {
			handlers = append(handlers, sseHandler("", "", []model.ToolCall{toolCall(name, "read_file", fmt.Sprintf(`{"path":%q}`, name+".txt"))}))
		}
		return handlers
	}
	const summary = "SUMMARY: the user asked to read all files; earlier ones were read."
	handlers := append(steps(), sseHandler(summary, "", nil), sseHandler("done with summary", "", nil), sseHandler("resumed after compaction", "", nil))
	handlers = append(handlers, steps()...)
	handlers = append(handlers, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "summarizer unavailable", http.StatusInternalServerError)
	}, sseHandler("done with pruning", "", nil))
	srv := newCLIChatServer(t, handlers...)
	configureProfile(t, srv.URL(), "mock-model")

	for i, leg := range []struct {
		flag, prompt, answer string
	}{{"", "read all four files", "done with summary\n"}, {"-c", "what did I ask?", "resumed after compaction\n"}, {"", "read all four files again", "done with pruning\n"}} {
		args := []string{"-C", ws}
		if leg.flag != "" {
			args = append(args, leg.flag)
		}
		code, out, stderr := runHeadlessCLI(t, append(args, "-p", leg.prompt))
		if code != 0 || out != leg.answer {
			t.Fatalf("run %d (%s): code=%d out=%q stderr=%q", i+1, leg.prompt, code, out, stderr)
		}
	}
	if calls := len(srv.requestPaths()); calls != 2*n+5 {
		t.Fatalf("model calls = %d, want %d: %v", calls, 2*n+5, srv.requestPaths())
	}

	before := v030RequestBody(t, srv, n-1)
	msgs := v030Messages(t, before)
	if len(msgs) != 2+2*(n-1) || msgs[0].Role != "system" || agent.EstimateTokens(msgs[1:]) > agent.DefaultAutoCompactTokens {
		t.Errorf("pre-threshold request: %d messages, %d estimated tokens; want the %d-message history within the %d token budget", len(msgs), agent.EstimateTokens(msgs[1:]), 1+2*(n-1), agent.DefaultAutoCompactTokens)
	}
	for _, name := range names[:n-1] {
		if got, ok := findToolMessage(before, name); !ok || got != output[name] {
			t.Errorf("pre-threshold request must carry %s uncompacted (ok=%t)", name, ok)
		}
	}
	if _, ok := findToolMessage(before, names[n-1]); ok {
		t.Errorf("pre-threshold request must not carry %s before the model produces it", names[n-1])
	}

	summarizer := v030RequestBody(t, srv, n)
	if _, hasTools := summarizer["tools"]; hasTools || summarizer["model"] != "mock-model" {
		t.Errorf("summarizer request must be a plain completion: tools=%v model=%v", summarizer["tools"], summarizer["model"])
	}
	smsgs := v030Messages(t, summarizer)
	if len(smsgs) != 2 || smsgs[0].Role != "system" || smsgs[0].Content != "Summarize the earlier conversation concisely using bullet points (<= 400 words). Preserve decisions, constraints, file paths, and open tasks." || smsgs[1].Role != "user" {
		t.Fatalf("summarizer request shape: %+v", smsgs)
	}
	transcript := smsgs[1].Content
	if !strings.HasPrefix(transcript, "Summarize this conversation history:\n\nuser: read all four files\nassistant: tool_calls: read_file\ntool: 1: a") ||
		!strings.Contains(transcript, "\ntool: 1: b") || strings.Contains(transcript, "tool: 1: "+names[n-2]) || strings.Contains(transcript, "tool: 1: "+names[n-1]) {
		t.Errorf("summarizer transcript = %q", transcript)
	}

	after := v030RequestBody(t, srv, n+1)
	msgs = v030Messages(t, after)
	if len(msgs) != 5 || !strings.HasSuffix(msgs[0].Content, "\n\n"+summary) || msgs[1].Role != "assistant" || len(msgs[1].ToolCalls) != 1 || msgs[1].ToolCalls[0].ID != names[n-2] {
		t.Errorf("post-summary request: %+v", msgs)
	}
	for _, id := range names[:n-2] {
		if _, ok := findToolMessage(after, id); ok {
			t.Errorf("post-summary request still carries the summarized result %s", id)
		}
	}
	for _, name := range names[n-2:] {
		if got, ok := findToolMessage(after, name); !ok || got != output[name] {
			t.Errorf("post-summary request must keep %s intact (ok=%t)", name, ok)
		}
	}

	resumed := v030RequestBody(t, srv, n+2)
	msgs = v030Messages(t, resumed)
	if len(msgs) != 7 || !strings.HasSuffix(msgs[0].Content, "\n\n"+summary) || msgs[len(msgs)-1].Role != "user" || msgs[len(msgs)-1].Content != "what did I ask?" {
		t.Errorf("resumed request must start from the compacted history: %+v", msgs)
	}
	if _, ok := findToolMessage(resumed, "a"); ok {
		t.Error("resumed request carries a result that was summarized away")
	}
	if got, ok := findToolMessage(resumed, names[n-1]); !ok || got != output[names[n-1]] {
		t.Errorf("resumed request lost the recent result %s (ok=%t)", names[n-1], ok)
	}

	if smsgs := v030Messages(t, v030RequestBody(t, srv, 2*n+3)); len(smsgs) != 2 || !strings.HasPrefix(smsgs[1].Content, "Summarize this conversation history:") {
		t.Errorf("request %d must be the summarizer request that received HTTP 500: %+v", 2*n+4, smsgs)
	}
	pruned := v030RequestBody(t, srv, 2*n+4)
	msgs = v030Messages(t, pruned)
	if len(msgs) != 2+2*n {
		t.Errorf("pruning changed the message count: %d messages including the system prompt", len(msgs))
	}
	want := fmt.Sprintf("[pruned earlier tool output (%d chars) after summarizer failure]\n%s", utf8.RuneCountInString(output["a"]), agent.TrimHeadTail(output["a"], 200))
	if got, ok := findToolMessage(pruned, "a"); !ok || got != want || !v030InOrder(got, "1: a", "\n...[trimmed ", " chars]...\n") {
		t.Errorf("oldest result after the fallback = (ok=%t, %q), want %q", ok, got, want)
	}
	for _, name := range names[1:] {
		if got, ok := findToolMessage(pruned, name); !ok || got != output[name] {
			t.Errorf("fallback must keep %s intact (ok=%t)", name, ok)
		}
	}
	uncompacted := slices.Clone(msgs[1:])
	for i := range uncompacted {
		if uncompacted[i].ToolCallID == "a" {
			uncompacted[i].Content = output["a"]
		}
	}
	if kept, full := agent.EstimateTokens(msgs[1:]), agent.EstimateTokens(uncompacted); kept > agent.DefaultAutoCompactTokens || full <= agent.DefaultAutoCompactTokens {
		t.Errorf("fallback kept %d tokens of %d; want at most %d from a history above %d", kept, full, agent.DefaultAutoCompactTokens, agent.DefaultAutoCompactTokens)
	}
}

func TestV030RemoteHTTPMCPAndImageE2E(t *testing.T) {
	ws, cfgDir, _ := e2eSetupEnv(t, "en")
	png, err := base64.StdEncoding.DecodeString(e2eTestPNGBase64)
	if err != nil {
		t.Fatal(err)
	}
	const bearerEnv = "LYONEX_V030_REMOTE_BEARER"
	token, session := "v030-bearer-"+rand.Text(), rand.Text()
	t.Setenv(bearerEnv, token)
	var mu sync.Mutex
	var calls []v030MCPCall
	var rejected []string
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := v030MCPCall{
			HTTPMethod: r.Method, Session: r.Header.Get("Mcp-Session-Id"), Auth: r.Header.Get("Authorization"),
			Accept: r.Header.Get("Accept"), ContentType: r.Header.Get("Content-Type"), Client: r.Header.Get("X-Client"),
		}
		reject := func(problem string) {
			mu.Lock()
			rejected = append(rejected, problem)
			mu.Unlock()
			http.Error(w, problem, http.StatusBadRequest)
		}
		if call.Auth != "Bearer "+token {
			reject("authorization " + call.Auth)
			return
		}
		if r.Method == http.MethodDelete {
			mu.Lock()
			calls = append(calls, call)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			reject("decode rpc: " + err.Error())
			return
		}
		call.ID, call.Method, call.Params = string(req.ID), req.Method, req.Params
		mu.Lock()
		calls = append(calls, call)
		mu.Unlock()
		reply := func(contentType, payload string) {
			w.Header().Set("Content-Type", contentType)
			fmt.Fprint(w, payload)
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", session)
			reply("application/json", `{"jsonrpc":"2.0","id":`+call.ID+`,"result":{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"mock-remote","version":"0"}}}`)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			reply("text/event-stream", "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":"+call.ID+",\"result\":{\"tools\":[{\"name\":\"snapshot\",\"description\":\"Capture a PNG\",\"inputSchema\":{\"type\":\"object\",\"properties\":{\"label\":{\"type\":\"string\"}}}},{\"name\":\"failing\",\"description\":\"Always fails\",\"inputSchema\":{\"type\":\"object\"}}]}}\n\n")
		case "tools/call":
			toolArgs, _ := req.Params["arguments"].(map[string]any)
			switch req.Params["name"] {
			case "snapshot":
				label, _ := toolArgs["label"].(string)
				reply("application/json", fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":%q},{"type":"image","mimeType":"image/png","data":%q}]}}`, call.ID, "captured "+label, e2eTestPNGBase64))
			case "failing":
				reply("application/json", `{"jsonrpc":"2.0","id":`+call.ID+`,"result":{"content":[{"type":"text","text":"sensor offline"}],"isError":true}}`)
			default:
				reject("unexpected tool " + fmt.Sprint(req.Params["name"]))
			}
		default:
			reject("unexpected method " + req.Method)
		}
	}))
	t.Cleanup(mcpSrv.Close)
	writeConfigFile(t, filepath.Join(cfgDir, "lyonex", "permissions.json"), `{"rules":{"mcp":"allow"}}`)
	if err := permissions.TrustWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	writeConfigFile(t, filepath.Join(ws, ".lyonex", "mcp.json"), fmt.Sprintf(
		`{"mcpServers":{"remote":{"url":%q,"bearer_env":%q,"headers":{"X-Client":"v030"}}}}`, mcpSrv.URL+"/mcp", bearerEnv))

	srv := newCLIChatServer(t,
		sseHandler("", "", []model.ToolCall{
			toolCall("snap", "mcp__remote__snapshot", `{"label":"one"}`),
			toolCall("fail", "mcp__remote__failing", `{}`),
		}),
		sseHandler("remote image received", "", nil))
	configureProfile(t, srv.URL(), "mock-model")
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "-p", "call the remote tools"})
	if code != 0 || out != "remote image received\n" || strings.Contains(stderr, "warning") {
		t.Fatalf("code=%d out=%q stderr=%q", code, out, stderr)
	}

	mu.Lock()
	got, problems := slices.Clone(calls), slices.Clone(rejected)
	mu.Unlock()
	if len(problems) > 0 {
		t.Fatalf("mock MCP server rejected requests: %v", problems)
	}
	const accept = "application/json, text/event-stream"
	with := func(method, id string, params map[string]any) v030MCPCall {
		return v030MCPCall{HTTPMethod: "POST", Method: method, ID: id, Session: session, Auth: "Bearer " + token,
			Accept: accept, ContentType: "application/json", Client: "v030", Params: params}
	}
	init := with("initialize", "1", map[string]any{
		"protocolVersion": "2024-11-05", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "lyonex", "version": "0.4.5"},
	})
	init.Session = ""
	want := []v030MCPCall{
		init,
		with("notifications/initialized", "", nil),
		with("tools/list", "2", map[string]any{}),
		with("tools/call", "3", map[string]any{"name": "snapshot", "arguments": map[string]any{"label": "one"}}),
		with("tools/call", "4", map[string]any{"name": "failing", "arguments": map[string]any{}}),
		{HTTPMethod: "DELETE", Session: session, Auth: "Bearer " + token, Client: "v030"},
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("MCP wire exchange =\n%s\nwant\n%s", gotJSON, wantJSON)
	}

	first := v030RequestBody(t, srv, 0)
	defs, err := json.Marshal(first["tools"])
	for _, want := range []string{`"name":"mcp__remote__snapshot"`, `"name":"mcp__remote__failing"`, `"label"`} {
		if err != nil || !strings.Contains(string(defs), want) {
			t.Errorf("first request tool definitions lack %s: %v %s", want, err, defs)
		}
	}
	second := v030RequestBody(t, srv, 1)
	msgs, _ := second["messages"].([]any)
	if len(msgs) != 6 {
		t.Fatalf("second request must hold the prompt, the tool step and the image message: %v", second["messages"])
	}
	if got, ok := findToolMessage(second, "snap"); !ok || got != fmt.Sprintf("captured one\n[image: image/png, %d bytes]", len(png)) {
		t.Errorf("snapshot result = (ok=%t, %q)", ok, got)
	}
	if got, ok := findToolMessage(second, "fail"); !ok || got != "sensor offline\nError: sensor offline" {
		t.Errorf("isError result = (ok=%t, %q)", ok, got)
	}
	last, _ := msgs[len(msgs)-1].(map[string]any)
	parts, _ := last["content"].([]any)
	if last["role"] != "user" || len(parts) != 2 {
		t.Fatalf("image message = %v", last)
	}
	text, _ := parts[0].(map[string]any)["text"].(string)
	part, _ := parts[1].(map[string]any)
	imageURL, _ := part["image_url"].(map[string]any)
	if text != "Image output from tool mcp__remote__snapshot:" || part["type"] != "image_url" || imageURL["url"] != "data:image/png;base64,"+e2eTestPNGBase64 {
		t.Errorf("image parts = %v", parts)
	}
	if strings.Contains(out+stderr, token) {
		t.Error("MCP bearer token leaked into CLI output")
	}

	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/status\r/exit\r")
	if code != 0 || !strings.Contains(out, "    remote: connected (2 tools) [http]\n") {
		t.Errorf("/status must report the remote server: code=%d\n%s%s", code, out, stderr)
	}
	mu.Lock()
	problems = slices.Clone(rejected)
	mu.Unlock()
	if len(problems) > 0 {
		t.Errorf("mock MCP server rejected requests during /status: %v", problems)
	}
}

func TestV030TrustWithoutTTY(t *testing.T) {
	ws, cfgDir, _ := e2eSetupEnv(t, "en")
	canonical, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	untrusted := i18n.T("en", "trust_status_untrusted", ws)
	trusted := i18n.T("en", "trust_status_trusted", ws)
	allowed := i18n.T("en", "trust_allowed", ws)
	revoked := i18n.T("en", "trust_revoked", ws)
	usage := "Usage: /trust [allow|revoke]\n"
	status := func(state string) string { return "  Workspace: " + ws + "\n  Trust: " + state + "\n" }

	code, out, stderr := v030RunPlainCLI(t, []string{"-C", ws},
		"/trust\n/status\n/trust allow\n/trust\n/status\n/trust revoke\n/trust\n/status\n/trust bogus\n/exit\n")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	assertNoForbiddenCLI(t, out)
	for _, menu := range []string{i18n.T("en", "cmd_trust"), i18n.T("en", "trust_action_allow"), i18n.T("en", "trust_action_revoke")} {
		if strings.Contains(out, menu) {
			t.Errorf("plain /trust opened the interactive picker (%q found):\n%s", menu, out)
		}
	}
	for want, count := range map[string]int{
		untrusted: 2, trusted: 1, allowed: 1, revoked: 1, usage: 1,
		status("untrusted"): 2, status("trusted"): 1,
	} {
		if got := strings.Count(out, want); got != count {
			t.Errorf("%q appears %d times, want %d:\n%s", want, got, count, out)
		}
	}
	if !v030InOrder(out, untrusted, status("untrusted"), allowed, trusted, status("trusted"),
		revoked, untrusted, status("untrusted"), usage, i18n.T("en", "goodbye")) {
		t.Errorf("plain /trust sequence out of order:\n%s", out)
	}
	if got := v030TrustedWorkspaces(t, cfgDir); slices.Contains(got, canonical) {
		t.Errorf("trusted.json still lists %s after /trust revoke: %q", canonical, got)
	}

	code, out, stderr = v030RunPlainCLI(t, []string{"-C", ws}, "/trust\n/trust allow\n/trust\n/exit\n")
	if code != 0 || !v030InOrder(out, untrusted, allowed, trusted, i18n.T("en", "goodbye")) {
		t.Fatalf("second run: code=%d stderr=%q\n%s", code, stderr, out)
	}
	if got := v030TrustedWorkspaces(t, cfgDir); !slices.Contains(got, canonical) {
		t.Errorf("trusted.json after plain /trust allow = %q, want it to list %s", got, canonical)
	}
}

type v030MCPCall struct {
	HTTPMethod, Method, ID, Session, Auth, Accept, ContentType, Client string
	Params                                                             map[string]any
}

func v030Messages(t *testing.T, body map[string]any) []model.Message {
	t.Helper()
	raw, err := json.Marshal(body["messages"])
	if err != nil {
		t.Fatal(err)
	}
	var msgs []model.Message
	if err := json.Unmarshal(raw, &msgs); err != nil {
		t.Fatalf("decode request messages: %v", err)
	}
	return msgs
}

func v030RunPlainCLI(t *testing.T, args []string, script string) (int, string, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	term := ui.NewTestTerminal(strings.NewReader(script), &out, 100, 30, false)
	term.SetTTY(false)
	code := Run(args, term, &out, &stderr)
	return code, out.String(), stderr.String()
}

func v030LiveTaskProcesses(markers []string, pids []int) []string {
	entries, _ := os.ReadDir("/proc")
	var live []string
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil {
			continue
		}
		text := strings.TrimSpace(strings.ReplaceAll(string(cmdline), "\x00", " "))
		if text == "" {
			continue
		}
		if slices.ContainsFunc(markers, func(m string) bool { return strings.Contains(text, m) }) || slices.Contains(pids, pid) {
			live = append(live, fmt.Sprintf("%d %s", pid, text))
		}
	}
	return live
}

func v030WaitNoTasks(t *testing.T, markers []string, pids []int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for live := v030LiveTaskProcesses(markers, pids); len(live) > 0; live = v030LiveTaskProcesses(markers, pids) {
		if time.Now().After(deadline) {
			t.Fatalf("background tasks outlived the CLI: %v", live)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
