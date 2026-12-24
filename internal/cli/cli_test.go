package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/ui"
)

var (
	cliDECSTBM = regexp.MustCompile(`\x1b\[[0-9;]*r`)
	cliAltSeq  = []string{"\x1b[?1049h", "\x1b[?1049l", "\x1b[?47h", "\x1b[?47l"}
)

func assertNoForbiddenCLI(t *testing.T, out string) {
	t.Helper()
	if loc := cliDECSTBM.FindString(out); loc != "" {
		t.Fatalf("output contains DECSTBM sequence %q", loc)
	}
	for _, seq := range cliAltSeq {
		if strings.Contains(out, seq) {
			t.Fatalf("output contains alternate-screen sequence %q", seq)
		}
	}
}

func setupEnv(t *testing.T, lang string) (workspace, cfgDir, dataDir string) {
	t.Helper()
	for _, key := range []string{
		"LYON_BUSINESS_BASE_URL", "LYON_BUSINESS_MODEL", "LYON_BUSINESS_API", "LYON_BUSINESS_API_KEY", "LYON_BUSINESS_LANG",
		"OPENAI_BASE_URL", "OPENAI_API_KEY", "DEEPSEEK_API_KEY", "OPENROUTER_API_KEY",
		"LYON_BUSINESS_API_VERSION", "LYON_BUSINESS_AWS_REGION", "AWS_REGION", "AWS_DEFAULT_REGION",
	} {
		t.Setenv(key, "")
	}
	cfgDir = filepath.Join(t.TempDir(), "config")
	dataDir = filepath.Join(t.TempDir(), "data")
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_DATA_HOME", dataDir)
	LyonBusinessCfg := filepath.Join(cfgDir, "lyon-business")
	if err := os.MkdirAll(LyonBusinessCfg, 0o700); err != nil {
		t.Fatalf("mkdir config: %v", err)
	}
	if lang != "" {
		if err := os.WriteFile(filepath.Join(LyonBusinessCfg, "language"), []byte(lang+"\n"), 0o600); err != nil {
			t.Fatalf("write language: %v", err)
		}
	}
	workspace = t.TempDir()
	return workspace, cfgDir, dataDir
}

func configureProfile(t *testing.T, baseURL, modelName string) {
	t.Helper()
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "test-key")
	pf := &config.ProfilesFile{
		Active: "test",
		Profiles: []config.Profile{
			{
				Name:      "test",
				Provider:  "custom",
				BaseURL:   baseURL,
				Model:     modelName,
				API:       "chat",
				APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY",
			},
		},
	}
	if err := config.SaveProfiles(pf); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}
}

type cliChatServer struct {
	t        *testing.T
	mu       sync.Mutex
	handlers []http.HandlerFunc
	calls    int
	bodies   []map[string]any
	paths    []string
	srv      *httptest.Server
}

func newCLIChatServer(t *testing.T, handlers ...http.HandlerFunc) *cliChatServer {
	t.Helper()
	s := &cliChatServer{t: t, handlers: handlers}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(raw, &parsed)
		s.mu.Lock()
		idx := s.calls
		s.calls++
		s.bodies = append(s.bodies, parsed)
		s.paths = append(s.paths, r.URL.Path)
		var h http.HandlerFunc
		if idx < len(s.handlers) {
			h = s.handlers[idx]
		}
		s.mu.Unlock()
		if h == nil {
			http.Error(w, "unexpected model call", http.StatusInternalServerError)
			return
		}
		h(w, r)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *cliChatServer) URL() string { return s.srv.URL }

func (s *cliChatServer) requestModels() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.bodies))
	for _, body := range s.bodies {
		if m, ok := body["model"].(string); ok {
			out = append(out, m)
		}
	}
	return out
}

func (s *cliChatServer) requestPaths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.paths...)
}

func sseDelta(content, reasoning string, calls []map[string]any) map[string]any {
	delta := map[string]any{}
	if content != "" {
		delta["content"] = content
	}
	if reasoning != "" {
		delta["reasoning_content"] = reasoning
	}
	if len(calls) > 0 {
		delta["tool_calls"] = calls
	}
	return map[string]any{"choices": []any{map[string]any{"delta": delta}}}
}

func sseHandler(content, reasoning string, calls []model.ToolCall) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var chunks []map[string]any
		if reasoning != "" {
			chunks = append(chunks, sseDelta("", reasoning, nil))
		}
		if content != "" {
			chunks = append(chunks, sseDelta(content, "", nil))
		}
		if len(calls) > 0 {
			parts := make([]map[string]any, 0, len(calls))
			for i, tc := range calls {
				parts = append(parts, map[string]any{
					"index": i,
					"id":    tc.ID,
					"type":  "function",
					"function": map[string]any{
						"name":      tc.Function.Name,
						"arguments": tc.Function.Arguments,
					},
				})
			}
			chunks = append(chunks, sseDelta("", "", parts))
		}
		for _, chunk := range chunks {
			b, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
}

func toolCall(id, name, args string) model.ToolCall {
	return model.ToolCall{
		ID:   id,
		Type: "function",
		Function: model.FunctionCall{
			Name:      name,
			Arguments: args,
		},
	}
}

func TestCompactBytesFallback(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	t.Setenv("LYON_MAX_RETRIES", "0")
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "byte budget")
	if err != nil {
		t.Fatal(err)
	}
	msgs := []model.Message{
		{Role: "user", Content: "inspect"},
		{Role: "assistant", ToolCalls: []model.ToolCall{toolCall("read", "read_file", `{"path":"build.log"}`)}},
		{Role: "tool", ToolCallID: "read", Content: strings.Repeat("x", 3000)},
		{Role: "assistant", Content: "read"},
		{Role: "user", Content: "check"},
		{Role: "assistant", Content: "checked"},
	}
	if _, err := st.ReplaceMessages(meta.ID, msgs, meta.Revision); err != nil {
		t.Fatal(err)
	}
	srv := newCLIChatServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "summary unavailable", http.StatusInternalServerError)
	}, sseHandler("resumed", "", nil))
	configureProfile(t, srv.URL(), "mock-model")
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "--resume", meta.ID, "--compact-bytes", "2048", "-p", "continue"})
	if code != 0 || !strings.Contains(out, "resumed") {
		t.Fatalf("exit %d: %s %s", code, out, stderr)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.bodies) != 2 || !strings.Contains(fmt.Sprint(srv.bodies[0]["messages"]), "Summarize this conversation history") {
		t.Fatal("expected a summary request followed by the resumed turn")
	}
	continued := fmt.Sprint(srv.bodies[1]["messages"])
	for _, section := range []string{"[open_tasks]", "[modified_files]", "[last_error]", "[spilled_outputs]"} {
		if !strings.Contains(continued, section) {
			t.Errorf("missing %s after summary HTTP 500", section)
		}
	}
}

func runHeadlessCLI(t *testing.T, args []string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	term := ui.NewTestTerminal(strings.NewReader(""), &stdout, 80, 24, false)
	code := Run(args, term, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func runInteractiveCLI(t *testing.T, args []string, script string) (int, string, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	term := ui.NewTestTerminal(strings.NewReader(script), &out, 100, 30, false)
	code := Run(args, term, &out, &stderr)
	return code, out.String(), stderr.String()
}

func TestVerboseCommand(t *testing.T) {
	var out bytes.Buffer
	a := &app{lang: "zh-CN", stdout: &out}
	term := ui.NewTestTerminal(io.LimitReader(strings.NewReader(""), 1), &out, 80, 24, false)
	for i, verbose := range []bool{false, true, false} {
		if i > 0 {
			a.handleSlashCommand("/verbose")
		}
		out.Reset()
		sp := a.livePrinter(term)
		sp.OnToolStart("grep", "pattern")
		sp.OnToolEnd("grep", "3 matches", nil)
		sp.sp.Flush()
		if strings.Contains(out.String(), "3 matches") != verbose || strings.Contains(out.String(), "● Search(pattern)") == verbose {
			t.Fatalf("verbose=%v: %q", verbose, out.String())
		}
	}
}

func TestGlobalApprovalNarrowMenu(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	var out, stderr bytes.Buffer
	term := ui.NewTestTerminal(strings.NewReader("/permissions\r\r\x03/exit\r"), &out, 24, 8, false)
	code := Run([]string{"-C", ws}, term, &out, &stderr)
	state, read := strings.Index(out.String(), "[OFF] Global"), strings.Index(out.String(), "› read")
	if code != 0 || state < 0 || read <= state {
		t.Fatalf("expected visible state above selected read, exit=%d stderr=%s\n%s", code, stderr.String(), out.String())
	}
}

type menuOutputFunc func([]byte) (int, error)

func (f menuOutputFunc) Write(p []byte) (int, error) { return f(p) }

func TestGlobalApprovalShortcutUsesDisplayedState(t *testing.T) {
	ws, cfg, _ := setupEnv(t, "en")
	var out, stderr bytes.Buffer
	changed := false
	output := menuOutputFunc(func(p []byte) (int, error) {
		n, err := out.Write(p)
		if !changed && strings.Contains(out.String(), "Global auto-approve: off") {
			writeConfigFile(t, filepath.Join(cfg, "lyon-business", "auto-approve"), "on\n")
			changed = true
		}
		return n, err
	})
	term := ui.NewTestTerminal(strings.NewReader("/permissions\r\x1b[A\r/status\r/exit\r"), output, 100, 30, false)
	if code := Run([]string{"-C", ws}, term, output, &stderr); code != 0 || !changed || !strings.Contains(out.String(), "shell=allow") {
		t.Fatalf("shortcut reversed concurrent change, exit=%d stderr=%s\n%s", code, stderr.String(), out.String())
	}
}

func TestGlobalAutoApproveRuleMenus(t *testing.T) {
	const up, down = "\x1b[A", "\x1b[B"
	for i, scope := range []string{"Project", "Global", "Session"} {
		t.Run(scope, func(t *testing.T) {
			ws, cfg, _ := setupEnv(t, "en")
			menu := "/permissions\r" + strings.Repeat(down, i) + "\r" + up + "\r"
			check := func(keys, current, effective string) {
				t.Helper()
				code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, menu+keys+"/status\r/exit\r")
				for _, want := range []string{"[" + current + "] Global auto-approve", "Set for all projects", "deny still applies", "shell=" + effective} {
					if code != 0 || !strings.Contains(out, want) {
						t.Fatalf("want %q, exit=%d stderr=%q\n%s", want, code, stderr, out)
					}
				}
			}
			check("\r", "OFF", "ask")
			check(down+"\x03", "OFF", "ask") // Cancel with ON highlighted.
			if _, err := os.Stat(filepath.Join(cfg, "lyon-business", "auto-approve")); !os.IsNotExist(err) {
				t.Fatalf("default selection wrote the switch: %v", err)
			}
			check(down+"\r", "OFF", "allow")
			ws = t.TempDir()
			check("\r", "ON", "allow")
			check(up+"\r", "ON", "ask")
		})
	}
}

func TestGlobalAutoApproveCLI(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	run := func(script string, want ...string) {
		t.Helper()
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script+"/exit\r")
		for _, s := range want {
			if code != 0 || !strings.Contains(out, s) {
				t.Fatalf("want %q, exit=%d stderr=%q\n%s", s, code, stderr, out)
			}
		}
	}
	run("/permissions\r\x1b[A\r", "Global auto-approve: off", "Global auto-approve: on")
	ws = t.TempDir()
	run("/perm global status\r/status\r", "Global auto-approve: on", "shell=allow")
	run("/permissions global off\r/status\r", "Global auto-approve: off", "shell=ask")
	run("/permissions global on extra\r/permissions global status\r", "Usage: /permissions global", "Global auto-approve: off")
	run("/permissions global on\r", "Global auto-approve: on")
	writeConfigFile(t, filepath.Join(ws, ".lyon-business", "permissions.json"), `{"rules":{"write":"ask"}}`)
	srv := newCLIChatServer(t, sseHandler("", "", []model.ToolCall{
		toolCall("write", "write_file", `{"path":"approved.txt","content":"ok"}`),
	}), sseHandler("done", "", nil))
	configureProfile(t, srv.URL(), "mock-model")
	code, _, stderr := runHeadlessCLI(t, []string{"-C", ws, "-p", "write the file"})
	if data, err := os.ReadFile(filepath.Join(ws, "approved.txt")); code != 0 || err != nil || string(data) != "ok" {
		t.Fatalf("new process did not approve project ask: exit=%d stderr=%q file=%q err=%v", code, stderr, data, err)
	}
}

func TestVersionAndHelp(t *testing.T) {
	var out, stderr bytes.Buffer
	term := ui.NewTestTerminal(strings.NewReader(""), &out, 80, 24, false)
	if code := Run([]string{"--version"}, term, &out, &stderr); code != 0 {
		t.Fatalf("--version exit code = %d, want 0", code)
	}
	wantVersion := fmt.Sprintf("Lyon Business %s (%s/%s)", Version, runtime.GOOS, runtime.GOARCH)
	if !strings.Contains(out.String(), wantVersion) {
		t.Fatalf("version output = %q, want %q", out.String(), wantVersion)
	}

	out.Reset()
	term = ui.NewTestTerminal(strings.NewReader(""), &out, 80, 24, false)
	if code := Run([]string{"-v"}, term, &out, &stderr); code != 0 {
		t.Fatalf("-v exit code = %d, want 0", code)
	}
	if !strings.Contains(out.String(), wantVersion) {
		t.Fatalf("-v output = %q, want %q", out.String(), wantVersion)
	}

	for _, flag := range []string{"--help", "-h"} {
		out.Reset()
		stderr.Reset()
		term = ui.NewTestTerminal(strings.NewReader(""), &out, 80, 24, false)
		if code := Run([]string{flag}, term, &out, &stderr); code != 0 {
			t.Fatalf("%s exit code = %d, want 0", flag, code)
		}
		help := out.String()
		for _, want := range []string{"Usage:", "--plan", "--workdir", "--sandbox", "/language", "/cd", "/plugins", "/exit"} {
			if !strings.Contains(help, want) {
				t.Errorf("%s output missing %q", flag, want)
			}
		}
	}
}

func TestHeadlessNoModel(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	code, stdout, stderr := runHeadlessCLI(t, []string{"-p", "hello", "-C", ws})
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, i18n.T("en", "no_model_hint")) {
		t.Errorf("stderr missing no_model_hint: %q", stderr)
	}
}

func TestHeadlessToolCallAuto(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t,
		sseHandler("", "planning", []model.ToolCall{
			toolCall("c1", "write_file", `{"path":"out.txt","content":"hello"}`),
		}),
		sseHandler("file written", "", nil),
	)
	configureProfile(t, srv.URL(), "mock-model")

	code, stdout, stderr := runHeadlessCLI(t, []string{"-p", "write the file", "--auto", "-C", ws})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	if stdout != "file written\n" {
		t.Errorf("stdout = %q, want %q", stdout, "file written\n")
	}
	if strings.Contains(stdout, "write_file") || strings.Contains(stdout, "Running tool") {
		t.Errorf("stdout should only contain assistant text: %q", stdout)
	}
	if !strings.Contains(stderr, "write_file") {
		t.Errorf("stderr missing tool notice: %q", stderr)
	}
	data, err := os.ReadFile(filepath.Join(ws, "out.txt"))
	if err != nil {
		t.Fatalf("read out.txt: %v", err)
	}
	if string(data) != "hello" {
		t.Errorf("out.txt = %q, want hello", string(data))
	}
	if srv.calls != 2 {
		t.Errorf("model calls = %d, want 2", srv.calls)
	}
}

func TestHeadlessLandlockReadOnly(t *testing.T) {
	if !sandbox.Supported() {
		t.Skip("Landlock unavailable")
	}
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t, sseHandler("", "", []model.ToolCall{
		toolCall("shell-write", "shell", `{"command":"echo hello > blocked.txt"}`),
	}), sseHandler("done", "", nil))
	configureProfile(t, srv.URL(), "mock-model")
	code, _, stderr := runHeadlessCLI(t, []string{"-C", ws, "--allow-shell", "--sandbox", "read-only", "-p", "write via shell"})
	if code != 0 || len(srv.bodies) != 2 {
		t.Fatalf("code=%d stderr=%s", code, stderr)
	}
	if result, ok := findToolMessage(srv.bodies[1], "shell-write"); !ok || !strings.Contains(strings.ToLower(result), "permission denied") {
		t.Fatalf("expected Landlock denial, got %q", result)
	}
	if _, err := os.Stat(filepath.Join(ws, "blocked.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected no file, got %v", err)
	}
}

func TestHeadlessQuotaError(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"insufficient quota","code":"insufficient_quota"}}`)
	})
	configureProfile(t, srv.URL(), "mock-model")

	code, stdout, stderr := runHeadlessCLI(t, []string{"-p", "hello", "-C", ws})
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	want := i18n.T("en", "quota_error_advice", "insufficient_quota")
	if !strings.Contains(stderr, want) {
		t.Errorf("stderr = %q, want quota advice %q", stderr, want)
	}
}

func TestInteractiveHelpAndExit(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/help\r/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	for _, want := range []string{
		"Lyon Business 0.22.0 · Go",
		"Lyon Business Commands",
		"/help",
		"/language",
		"/permissions",
		"/plugins",
		"/status",
		"/exit",
		"Goodbye!",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	assertNoForbiddenCLI(t, out)
}

func TestInteractiveLanguageAndPermissionsAndMode(t *testing.T) {
	ws, _, _ := setupEnv(t, "zh-CN")
	// /language opens picker: zh-CN (selected), down -> zh-TW, enter.
	// Then switch directly to en with an argument.
	script := "/language\r\x1b[B\r/language en\r/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(out, "zh-TW") || !strings.Contains(out, "en (English)") {
		t.Errorf("language output missing expected switches:\n%s", out)
	}
	if got := config.LoadLanguage(); got != "en" {
		t.Errorf("persisted language = %q, want en", got)
	}

	ws2, _, _ := setupEnv(t, "en")
	// scope: Project (index 0); capability: write (down); decision: allow (up from ask).
	script = "/permissions\r\r\x1b[B\r\x1b[A\r/mode\r\x1b[B\r/status\r/exit\r"
	code, out, _ = runInteractiveCLI(t, []string{"-C", ws2}, script)
	if code != 0 {
		t.Fatalf("interactive commands exit code = %d", code)
	}
	for _, want := range []string{
		"Saved permission (project): write = allow",
		"Mode switched to: plan",
		"Lyon Business Status",
		"Mode: plan",
		"Permissions: read=allow write=deny shell=deny web=deny mcp=deny",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	permData, err := os.ReadFile(filepath.Join(ws2, ".lyon-business", "permissions.json"))
	if err != nil {
		t.Fatalf("read project permissions: %v", err)
	}
	if !strings.Contains(string(permData), `"write": "allow"`) {
		t.Errorf("permissions.json = %q, want write allow", string(permData))
	}

	// Verify Global and Session scopes in /permissions as well.
	// Global (down) -> shell (down x2) -> allow (up from ask).
	// Session (down x2) -> web (down x3) -> deny (down from ask).
	scriptScopes := "/permissions\r\x1b[B\r\x1b[B\x1b[B\r\x1b[A\r" +
		"/permissions\r\x1b[B\x1b[B\r\x1b[B\x1b[B\x1b[B\r\x1b[B\r" +
		"/status\r/exit\r"
	code, out, _ = runInteractiveCLI(t, []string{"-C", ws2}, scriptScopes)
	if code != 0 {
		t.Fatalf("all-scopes exit code = %d", code)
	}
	for _, want := range []string{
		"Saved permission (global): shell = allow",
		"Saved permission (session): web = deny",
		"Permissions: read=allow write=allow shell=allow web=deny mcp=ask",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("all-scopes output missing %q:\n%s", want, out)
		}
	}
	assertNoForbiddenCLI(t, out)
}

func TestLyonexLangEnvStartsInJapaneseAndLanguageStillOverrides(t *testing.T) {
	ws, cfgDir, _ := setupEnv(t, "en")
	t.Setenv(config.LangEnvVar, "ja")
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	// The banner speaks the environment's language, not the saved one.
	for _, want := range []string{"Language: ja (日本語)", "/model  モデルを選択", "/resume  セッションを再開", "さようなら！"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	for _, leaked := range []string{"Select model", "Language: en (", "Goodbye!"} {
		if strings.Contains(out, leaked) {
			t.Errorf("output leaked the saved language %q:\n%s", leaked, out)
		}
	}
	assertNoForbiddenCLI(t, out)
	// The override lasts for this run only: the file still says en.
	data, err := os.ReadFile(filepath.Join(cfgDir, "lyon-business", "language"))
	if err != nil || strings.TrimSpace(string(data)) != "en" {
		t.Errorf("persisted language = %q, %v; want en", strings.TrimSpace(string(data)), err)
	}
	// /language still switches in-session and persists as usual.
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/language en\r/exit\r")
	if code != 0 {
		t.Fatalf("override exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	// /language still switches in-session and persists as usual. The notice speaks
	// Japanese, the language the session started in via the environment override.
	for _, want := range []string{"Language: ja (日本語)", "言語を切り替えました: en (English)。Lyon Business を再起動すると全画面に適用されます。", "Goodbye!"} {
		if !strings.Contains(out, want) {
			t.Errorf("override output missing %q:\n%s", want, out)
		}
	}
	if got := config.LoadLanguage(); got != "en" {
		t.Errorf("persisted language after /language = %q, want en", got)
	}
}

func TestInteractiveModelsDiscoveryFallback(t *testing.T) {
	t.Run("models 404 retries v1 models", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		var mu sync.Mutex
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			switch r.URL.Path {
			case "/models":
				http.NotFound(w, r)
			case "/v1/models":
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"data":[{"id":"alpha","owned_by":"demo"},{"id":"beta","owned_by":"demo"}]}`)
			default:
				http.Error(w, "unexpected path", http.StatusInternalServerError)
			}
		}))
		defer srv.Close()
		configureProfile(t, srv.URL, "mock-model")

		// /models -> enter selects the first discovered model.
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/models\r\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		if !strings.Contains(out, "Switched model to: alpha") {
			t.Errorf("output missing model switch:\n%s", out)
		}
		mu.Lock()
		gotPaths := append([]string(nil), paths...)
		mu.Unlock()
		if len(gotPaths) < 2 || gotPaths[0] != "/models" || gotPaths[1] != "/v1/models" {
			t.Errorf("requested paths = %v, want [/models /v1/models]", gotPaths)
		}
		pf, err := config.LoadProfiles()
		if err != nil {
			t.Fatalf("LoadProfiles: %v", err)
		}
		active, ok := pf.ActiveProfile()
		if !ok || active.Model != "alpha" {
			t.Errorf("expected last model alpha, got %+v", active)
		}
	})

	t.Run("both endpoints 404 falls back to preset and manual", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer srv.Close()
		configureProfile(t, srv.URL, "mock-model")

		// fallback picker lists current model first; enter selects it.
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/models\r\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		if !strings.Contains(out, "Model discovery unavailable") {
			t.Errorf("output missing fallback notice:\n%s", out)
		}
		if !strings.Contains(out, "Switched model to: mock-model") {
			t.Errorf("output missing fallback model switch:\n%s", out)
		}
	})

	t.Run("custom input and upsert without prior profiles.json", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer srv.Close()
		// No profiles.json yet; configured via CLI flags (--base-url + --model).
		// Filter "Custom input" -> Enter -> type "manual-model-v2\r" -> verify profiles.json stays untouched until /models default -> /exit.
		script := "/models\rCustom input\rmanual-model-v2\r\r/exit\r"
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--base-url", srv.URL, "--model", "custom-init"}, script)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		if !strings.Contains(out, "Switched model to: manual-model-v2") {
			t.Errorf("output missing custom model switch:\n%s", out)
		}
		pf, err := config.LoadProfiles()
		if err != nil {
			t.Fatalf("LoadProfiles: %v", err)
		}
		if active, ok := pf.ActiveProfile(); ok {
			t.Errorf("window-only custom switch must not write profiles.json, got %+v", active)
		}

		scriptDefault := "/models\rCustom input\rmanual-model-v2\r\r/models default\r/exit\r"
		code, out, stderr = runInteractiveCLI(t, []string{"-C", ws, "--base-url", srv.URL, "--model", "custom-init"}, scriptDefault)
		if code != 0 {
			t.Fatalf("default exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		pf, err = config.LoadProfiles()
		if err != nil {
			t.Fatalf("LoadProfiles: %v", err)
		}
		active, ok := pf.ActiveProfile()
		if !ok || active.Model != "manual-model-v2" {
			t.Errorf("active profile after /models default = %+v, want manual-model-v2", active)
		}
	})
}

func TestInteractiveSessionsNewResumeCompact(t *testing.T) {
	t.Run("new and list sessions", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		st, err := store.Open()
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		old, err := st.Create(ws, "old-model", "old session")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/new\r/sessions\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		for _, want := range []string{"Started new session:", "Saved Sessions", old.ID, "old session"} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
		list, err := st.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(list) < 3 {
			t.Errorf("session count = %d, want at least 3", len(list))
		}
	})

	t.Run("resume via picker", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		st, err := store.Open()
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		old, err := st.Create(ws, "old-model", "resume me")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := st.AppendMessage(old.ID, model.Message{Role: "user", Content: "hi old"}); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
		if err := st.AppendMessage(old.ID, model.Message{Role: "assistant", Content: "hello old"}); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
		// Startup session is newest and selected; down selects the older session.
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/resume\r\x1b[B\r/status\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		if !strings.Contains(out, "Resumed session: "+old.ID+" (2 messages)") {
			t.Errorf("output missing resume notice:\n%s", out)
		}
		if !strings.Contains(out, "Session: "+old.ID+" (2 messages)") {
			t.Errorf("status did not reflect resumed session:\n%s", out)
		}
	})

	t.Run("resume by id argument", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		st, err := store.Open()
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		old, err := st.Create(ws, "old-model", "direct")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := st.AppendMessage(old.ID, model.Message{Role: "user", Content: "hello"}); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
		code, out, _ := runInteractiveCLI(t, []string{"-C", ws}, "/resume "+old.ID+"\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(out, "Resumed session: "+old.ID+" (1 messages)") {
			t.Errorf("output missing direct resume notice:\n%s", out)
		}
	})

	t.Run("compact with model summary", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		st, err := store.Open()
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		old, err := st.Create(ws, "mock-model", "compact me")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		msgs := make([]model.Message, 0, 8)
		for i := 0; i < 8; i++ {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			msgs = append(msgs, model.Message{Role: role, Content: fmt.Sprintf("message %d", i)})
		}
		if _, err := st.ReplaceMessages(old.ID, msgs, old.Revision); err != nil {
			t.Fatalf("ReplaceMessages: %v", err)
		}
		srv := newCLIChatServer(t, sseHandler("summary from model", "", nil))
		configureProfile(t, srv.URL(), "mock-model")

		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--resume", old.ID}, "/compact\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		if !strings.Contains(out, "Compacted session context (8 -> 5 messages).") {
			t.Errorf("output missing compact notice:\n%s", out)
		}
		loaded, err := st.LoadMessages(old.ID)
		if err != nil {
			t.Fatalf("LoadMessages: %v", err)
		}
		if len(loaded) != 5 {
			t.Errorf("stored messages = %d, want 5", len(loaded))
		}
		if len(loaded) > 0 && loaded[0].Role != "system" {
			t.Errorf("first compacted message role = %q, want system", loaded[0].Role)
		}
	})

	t.Run("compact nothing", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		code, out, _ := runInteractiveCLI(t, []string{"-C", ws}, "/compact\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(out, "Session is already compact.") {
			t.Errorf("output missing compact-nothing notice:\n%s", out)
		}
	})
}

func TestInteractiveDiffTasksSkillsStatusClear(t *testing.T) {
	t.Run("diff in git repo", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		runGitCmd := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v (%s)", args, err, out)
			}
		}
		runGitCmd("init")
		runGitCmd("config", "user.email", "test@example.com")
		runGitCmd("config", "user.name", "Test")
		filePath := filepath.Join(ws, "hello.txt")
		if err := os.WriteFile(filePath, []byte("one\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCmd("add", "hello.txt")
		runGitCmd("commit", "-m", "init")
		if err := os.WriteFile(filePath, []byte("two\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, out, _ := runInteractiveCLI(t, []string{"-C", ws}, "/diff\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		for _, want := range []string{"Workspace Git Diff Summary", "hello.txt", "-one", "+two"} {
			if !strings.Contains(out, want) {
				t.Errorf("diff output missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "not a git repository") {
			t.Errorf("diff output unexpectedly reports non-git:\n%s", out)
		}
	})

	t.Run("diff clean git repo", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		runGitCmd := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v (%s)", args, err, out)
			}
		}
		runGitCmd("init")
		runGitCmd("config", "user.email", "test@example.com")
		runGitCmd("config", "user.name", "Test")
		if err := os.WriteFile(filepath.Join(ws, "clean.txt"), []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCmd("add", "clean.txt")
		runGitCmd("commit", "-m", "init")
		code, out, _ := runInteractiveCLI(t, []string{"-C", ws}, "/diff\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(out, i18n.T("en", "diff_empty")) {
			t.Errorf("clean repo output missing diff_empty:\n%s", out)
		}
	})

	t.Run("diff not a git repo", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		code, out, _ := runInteractiveCLI(t, []string{"-C", ws}, "/diff\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(out, "not a git repository") {
			t.Errorf("output missing non-git notice:\n%s", out)
		}
	})

	t.Run("tasks empty and running with interactive inspect and kill", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		srv := newCLIChatServer(t,
			sseHandler("", "", []model.ToolCall{
				toolCall("c1", "background_run", `{"command":"echo task-hello && sleep 30"}`),
			}),
			sseHandler("task started", "", nil),
		)
		configureProfile(t, srv.URL(), "mock-model")
		// /tasks opens SelectOne: Enter selects task-1, Enter selects "Kill task", then /exit.
		script := "start task\r/tasks\r\r\r/exit\r"
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--auto"}, script)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		for _, want := range []string{"task started", "Background Tasks", "task-1", "sleep 30", "killed task-1"} {
			if !strings.Contains(out, want) {
				t.Errorf("tasks output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("tasks empty", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		code, out, _ := runInteractiveCLI(t, []string{"-C", ws}, "/tasks\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(out, "No background tasks.") {
			t.Errorf("output missing empty tasks notice:\n%s", out)
		}
	})

	t.Run("skills status clear", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		skillDir := filepath.Join(ws, ".lyon-business", "skills", "demo")
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			t.Fatal(err)
		}
		skillFile := filepath.Join(skillDir, "SKILL.md")
		if err := os.WriteFile(skillFile, []byte("---\nname: demo-skill\ndescription: Demo helper\n---\nDo demo work.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		configureProfile(t, "https://example.invalid/v1", "mock-model")
		script := "/skills\r/status\r/clear\r/exit\r"
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		for _, want := range []string{
			"Loaded Skills",
			"demo-skill",
			"Demo helper",
			"Lyon Business Status",
			"Model: mock-model",
			"Workspace: " + ws,
			"Mode: auto",
			"Language: en",
			"Session:",
			"Tokens:",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
		if !strings.Contains(out, "\x1b[3J\x1b[2J\x1b[H") {
			t.Errorf("clear did not emit clear sequence: %q", out)
		}
		if count := strings.Count(out, "Lyon Business 0.22.0 · Go"); count < 2 {
			t.Errorf("banner count = %d, want at least 2 after clear", count)
		}
		assertNoForbiddenCLI(t, out)
	})
}

func TestInteractiveConnect(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	t.Setenv("OPENAI_API_KEY", "unrelated-preset-key")
	script := "/connect\r" +
		"\r" +
		"demo\r" +
		"https://example.invalid/v1/chat/completions/\r" +
		"\r" +
		"demo-model\r" +
		"test-key\r" +
		"/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(out, `Saved profile "demo" (https://example.invalid/v1 / demo-model)`) {
		t.Errorf("output missing saved profile notice:\n%s", out)
	}
	if strings.Contains(out, "test-key") {
		t.Errorf("secret key leaked into output:\n%s", out)
	}
	pf, err := config.LoadProfiles()
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	active, ok := pf.ActiveProfile()
	if !ok {
		t.Fatal("no active profile after /connect")
	}
	if active.Name != "demo" || active.Provider != "openai" || active.BaseURL != "https://example.invalid/v1" || active.Model != "demo-model" || active.API != "" {
		t.Errorf("saved profile = %+v", active)
	}
	if got := config.ResolveAPIKey(*active); got != "test-key" {
		t.Errorf("resolved API key = %q, want saved key", got)
	}
	assertNoForbiddenCLI(t, out)
}

func TestInteractiveOnceUnderAuto(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprint(cancel), func(t *testing.T) {
			ws, _, _ := setupEnv(t, "en")
			defer sandbox.SetDetectABIFuncForTest(func() (int, error) { return 0, errors.New("unavailable") })()
			srv := newCLIChatServer(t, sseHandler("", "", []model.ToolCall{
				toolCall("c1", "shell", `{"command":"echo test >> marker"}`),
				toolCall("c2", "shell", `{"command":"echo next >> marker"}`),
			}), sseHandler("done", "", nil))
			configureProfile(t, srv.URL(), "mock-model")

			// The review of a required unsandboxed run opens on Deny and, for a
			// grace window, ignores a key that allows: a digit typed into what a
			// moment ago was the prompt is no consent. The key that runs c1
			// unsandboxed is typed once the review has been on screen past that
			// window; each key that denies answers at once.
			pr, pw := io.Pipe()
			var out lockedBuffer
			var stderr bytes.Buffer
			term := ui.NewTestTerminal(pr, &out, 100, 30, false)
			done := make(chan int, 1)
			go func() { done <- Run([]string{"-C", ws, "--auto"}, term, &out, &stderr) }()
			typeLine := func(line string) {
				t.Helper()
				if _, err := io.WriteString(pw, line+"\r"); err != nil {
					t.Fatal(err)
				}
			}
			typeLine("/permissions once")
			if cancel {
				typeLine("/permissions once cancel")
			}
			typeLine("run")
			reviews := func() int { return strings.Count(out.String(), "Tool approval required") }
			waitFor(t, "the first review", func() bool { return reviews() == 1 })
			if cancel {
				typeLine("3")
			} else {
				time.Sleep(600 * time.Millisecond)
				typeLine("5")
			}
			waitFor(t, "the second review", func() bool { return reviews() == 2 })
			typeLine("3")
			// The turn is over once the prompt follows the deny of c2.
			prompted := func() bool {
				got := out.String()
				i := strings.LastIndex(got, "✗ deny: shell")
				return i >= 0 && strings.Contains(got[i:], "lyon-business>")
			}
			waitFor(t, "the turn to end", prompted)
			typeLine("/exit")
			_ = pw.Close()
			var code int
			select {
			case code = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("REPL did not exit")
			}
			got := out.String()
			if code != 0 || strings.Count(got, "5. Run once unsandboxed") != 2 || (strings.Count(got, "6. Allow unsandboxed this session") == 2) != cancel {
				t.Fatalf("code=%d stderr=%s output=%s", code, stderr.String(), got)
			}
			data, err := os.ReadFile(filepath.Join(ws, "marker"))
			if cancel && !os.IsNotExist(err) || !cancel && (err != nil || strings.TrimSpace(string(data)) != "test") {
				t.Fatalf("marker=%q err=%v output=%s", data, err, got)
			}
		})
	}
}

func TestInteractiveChatToolApproval(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t,
		sseHandler("", "", []model.ToolCall{
			toolCall("c1", "write_file", `{"path":"approved.txt","content":"approved"}`),
		}),
		sseHandler("approved done", "", nil),
	)
	configureProfile(t, srv.URL(), "mock-model")

	// y highlights option 0 and Enter approves the tool once; the next prompt reads /exit.
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "write it\ry\r/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(out, "approved.txt") {
		t.Errorf("approval prompt missing argument preview:\n%s", out)
	}
	if !strings.Contains(out, "allow once: write_file") {
		t.Errorf("approval summary missing:\n%s", out)
	}
	if !strings.Contains(out, "approved done") {
		t.Errorf("assistant response missing:\n%s", out)
	}
	data, err := os.ReadFile(filepath.Join(ws, "approved.txt"))
	if err != nil {
		t.Fatalf("read approved.txt: %v", err)
	}
	if string(data) != "approved" {
		t.Errorf("approved.txt = %q, want approved", string(data))
	}
	assertNoForbiddenCLI(t, out)
}

func TestInteractiveRecoverableToolError(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	if err := os.WriteFile(filepath.Join(ws, "fallback.txt"), []byte("ok-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newCLIChatServer(t,
		sseHandler("", "", []model.ToolCall{
			toolCall("c1", "read_file", `{"path":"missing.txt"}`),
		}),
		sseHandler("", "", []model.ToolCall{
			toolCall("c2", "read_file", `{"path":"fallback.txt"}`),
		}),
		sseHandler("Recovered via fallback.txt", "", nil),
	)
	configureProfile(t, srv.URL(), "mock-model")

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "read missing and fallback\r/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(out, "Recovered via fallback.txt") {
		t.Errorf("output missing recovered response:\n%s", out)
	}
	if !strings.Contains(out, "read_file") {
		t.Errorf("output missing tool notice:\n%s", out)
	}
	if srv.calls != 3 {
		t.Errorf("model calls = %d, want 3", srv.calls)
	}
	assertNoForbiddenCLI(t, out)
}

func TestInteractiveQuotaErrorKeepsREPL(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"insufficient quota","code":"insufficient_quota"}}`)
	})
	configureProfile(t, srv.URL(), "mock-model")

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "hello\r/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	want := i18n.T("en", "quota_error_advice", "insufficient_quota")
	if !strings.Contains(out, want) {
		t.Errorf("output missing quota advice %q:\n%s", want, out)
	}
	if !strings.Contains(out, "Goodbye!") {
		t.Errorf("REPL did not continue to /exit:\n%s", out)
	}
}

func TestInteractiveMemoryAndPinPickers(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	script := "/remember\r\rbuild\ruse make\rgo, ci\r/memory ci\r/forget\r\r\r/memory\r" +
		"/pin first\r/pin second\r/unpin\r\r\x1b[B\r/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 || !strings.Contains(out, "[build] (tags: go, ci): use make") || !strings.Contains(out, "(no matching memories)") {
		t.Fatalf("code=%d %s %s", code, out, stderr)
	}
	if pins, err := config.LoadPinned(); err != nil || len(pins) != 1 || pins[0] != "first" {
		t.Fatalf("unexpected pins: %v %v", pins, err)
	}
}

func TestExportRejectsSymlinkParent(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ws, "link")); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/export link/session.md\r/exit\r")
	if code != 0 || !strings.Contains(out, "symlink") {
		t.Fatalf("code=%d %s %s", code, out, stderr)
	}
	if _, err := os.Stat(filepath.Join(outside, "session.md")); !os.IsNotExist(err) {
		t.Fatalf("expected no export outside the workspace, got %v", err)
	}
}

func TestUpdateRejectsInvalidOrOlderTags(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	oldURL, oldPath := releaseAPIURL, executablePath
	t.Cleanup(func() { releaseAPIURL, executablePath = oldURL, oldPath })
	executablePath = func() (string, error) { return filepath.Join(ws, "missing"), nil }
	for tag, want := range map[string]string{"v0.3.9": "newer than release", "v0.4.4": "newer than release", "v0.14.0": "newer than release", "v0.22.0": "up to date", "v0.4.invalid": "invalid release version", "v0.22.1": "has no lyon-business-"} {
		t.Run(tag, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"tag_name":%q}`, tag)
			}))
			defer srv.Close()
			releaseAPIURL = srv.URL
			code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/update apply\r/exit\r")
			if code != 0 || !strings.Contains(out, want) {
				t.Fatalf("code=%d %s %s", code, out, stderr)
			}
		})
	}
}

func TestInteractiveNoModelHint(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	code, out, _ := runInteractiveCLI(t, []string{"-C", ws}, "hello\r/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.Contains(out, i18n.T("en", "no_model_hint")) {
		t.Errorf("output missing no_model_hint:\n%s", out)
	}
	if !strings.Contains(out, "Goodbye!") {
		t.Errorf("REPL did not continue to /exit:\n%s", out)
	}
}

func TestMCPFailureIsNonFatal(t *testing.T) {
	ws, cfgDir, _ := setupEnv(t, "en")
	LyonBusinessCfg := filepath.Join(cfgDir, "lyon-business")
	if err := os.WriteFile(filepath.Join(LyonBusinessCfg, "mcp.json"), []byte(`{"mcpServers":{"broken":{"command":"/nonexistent/lyon-business-mcp-test"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var code int
	var out, stderr string
	go func() {
		code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/exit\r")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("interactive run did not finish with broken MCP server")
	}
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.Contains(stderr, "MCP server") {
		t.Errorf("stderr missing MCP warning: %q", stderr)
	}
	if !strings.Contains(out, "Goodbye!") {
		t.Errorf("output missing goodbye:\n%s", out)
	}
}

func TestFlagsContinuePlanAndOverrides(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	st, err := store.Open()
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	prev, err := st.Create(ws, "prev-model", "earlier")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := st.AppendMessage(prev.ID, model.Message{Role: "user", Content: "prior message"}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	srv := newCLIChatServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"from responses\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":3,\"output_tokens\":2,\"total_tokens\":5}}}\n\n")
	})

	code, stdout, stderr := runHeadlessCLI(t, []string{
		"--continue",
		"--plan",
		"--allow-write",
		"--allow-shell",
		"--allow-web",
		"--show-thinking",
		"-m", "override-model",
		"--base-url", srv.URL(),
		"--api", "responses",
		"--workdir", ws,
		"--prompt", "check continue",
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	if stdout != "from responses\n" {
		t.Errorf("stdout = %q, want %q", stdout, "from responses\n")
	}
	if paths := srv.requestPaths(); len(paths) != 1 || paths[0] != "/responses" {
		t.Errorf("requestPaths = %v, want [/responses]", paths)
	}
	if models := srv.requestModels(); len(models) != 1 || models[0] != "override-model" {
		t.Errorf("requestModels = %v, want [override-model]", models)
	}
	msgs, err := st.LoadMessages(prev.ID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	if len(msgs) != 3 {
		t.Errorf("continued session message count = %d, want 3", len(msgs))
	}
}

func TestInteractiveLanguageUpdatesClientLang(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"insufficient quota","code":"insufficient_quota"}}`)
	})
	configureProfile(t, srv.URL(), "mock-model")

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/lang ja\rhello\r/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	wantQuotaJA := i18n.T("ja", "quota_error_advice", "insufficient_quota")
	if !strings.Contains(out, wantQuotaJA) {
		t.Errorf("output missing Japanese quota advice %q:\n%s", wantQuotaJA, out)
	}
	if !strings.Contains(out, i18n.T("ja", "goodbye")) {
		t.Errorf("output missing Japanese goodbye:\n%s", out)
	}
}

func TestInteractiveCDReloadsProjectPermissions(t *testing.T) {
	ws1, _, _ := setupEnv(t, "en")
	ws2 := t.TempDir()
	pm2, err := permissions.NewManager(ws2, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if err := pm2.SetRule(permissions.ScopeProject, permissions.CapWrite, permissions.Deny); err != nil {
		t.Fatal(err)
	}
	configureProfile(t, "https://example.invalid/v1", "mock-model")

	script := "/status\r/cd " + ws2 + "\r/status\r/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws1}, script)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(out, "Workspace switched to: "+ws2) {
		t.Fatalf("missing workspace switch output:\n%s", out)
	}
	if !strings.Contains(out, "Workspace: "+ws2) {
		t.Fatalf("status after /cd did not update workspace:\n%s", out)
	}
	if !strings.Contains(out, "write=deny") {
		t.Fatalf("permissions after /cd did not reload write=deny from ws2:\n%s", out)
	}
}

func TestTrustCommand(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	script := "/status\r" +
		"/trust\r\x1b[B\r" +
		"/trust\r\x1b[A\r" +
		"/status\r" +
		"/trust\r\x1b[B\r" +
		"/status\r" +
		"/trust allow\r/trust on\r/trust bogus\r/trust off\r" +
		"/help\r/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	untrusted := i18n.T("en", "trust_status_untrusted", ws)
	for want, count := range map[string]int{
		untrusted:                                2,
		i18n.T("en", "trust_status_trusted", ws): 1,
		i18n.T("en", "trust_allowed", ws):        3,
		i18n.T("en", "trust_revoked", ws):        2,
		"  Trust: untrusted":                     2,
		"  Trust: trusted":                       1,
		"Usage: /trust [allow|revoke]":           1,
	} {
		if got := strings.Count(out, want); got != count {
			t.Errorf("%q appears %d times, want %d:\n%s", want, got, count, out)
		}
	}
	for _, want := range []string{i18n.T("en", "cmd_trust"), i18n.T("en", "trust_action_allow"), i18n.T("en", "trust_action_revoke")} {
		if !strings.Contains(out, want) {
			t.Errorf("menu missing %q:\n%s", want, out)
		}
	}
	if first, trusted, last := strings.Index(out, "  Trust: untrusted"), strings.Index(out, "  Trust: trusted"), strings.LastIndex(out, "  Trust: untrusted"); !(first < trusted && trusted < last) {
		t.Errorf("trust status order = untrusted@%d trusted@%d untrusted@%d, want toggling:\n%s", first, trusted, last, out)
	}
	if !strings.Contains(out, "  /trust ") {
		t.Errorf("/help does not list /trust:\n%s", out)
	}
	if trusted, err := permissions.IsWorkspaceTrusted(ws); err != nil || trusted {
		t.Errorf("workspace trusted after final revoke: trusted=%v err=%v", trusted, err)
	}
}

func TestTrustAllowPersistsWorkspace(t *testing.T) {
	ws, cfgDir, _ := setupEnv(t, "en")
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/trust yes\r/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	if !strings.Contains(out, i18n.T("en", "trust_allowed", ws)) {
		t.Errorf("output missing trust confirmation:\n%s", out)
	}
	data, err := os.ReadFile(filepath.Join(cfgDir, "lyon-business", "trusted.json"))
	var tf struct {
		Workspaces []string `json:"workspaces"`
	}
	if err != nil || json.Unmarshal(data, &tf) != nil || len(tf.Workspaces) != 1 {
		t.Errorf("trusted.json = (%s, %v)", data, err)
	}
	if trusted, err := permissions.IsWorkspaceTrusted(ws); err != nil || !trusted {
		t.Errorf("workspace not trusted after /trust yes: trusted=%v err=%v", trusted, err)
	}
}

func writeConfigFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStartupHooksFallbackKeepsGlobalHooks(t *testing.T) {
	ws, cfgDir, _ := setupEnv(t, "en")
	if err := permissions.TrustWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	writeConfigFile(t, filepath.Join(cfgDir, "lyon-business", "hooks.json"),
		`{"pre_tool":[{"matcher":"write_file","command":"echo blocked-by-global; exit 1"}]}`)
	writeConfigFile(t, filepath.Join(ws, ".lyon-business", "hooks.json"), `{"pre_tool": [`)
	srv := newCLIChatServer(t, sseHandler("", "", []model.ToolCall{
		toolCall("w", "write_file", `{"path":"out","content":"x"}`),
	}), sseHandler("done", "", nil))
	configureProfile(t, srv.URL(), "mock-model")

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--auto"}, "/status\rwrite file\r/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	if !strings.Contains(stderr, "warning: load hooks: parse ") || !strings.Contains(stderr, filepath.Join(".lyon-business", "hooks.json")) {
		t.Errorf("stderr missing project hooks warning: %q", stderr)
	}
	if strings.Count(stderr, "warning: load hooks") != 1 {
		t.Errorf("stderr = %q, want exactly one hooks warning", stderr)
	}
	if !strings.Contains(out, "Hooks: 1 pre_tool, 0 post_tool") {
		t.Errorf("global hooks lost after an invalid project hooks.json:\n%s", out)
	}
	if result, ok := findToolMessage(srv.bodies[1], "w"); !ok || !strings.Contains(result, "blocked-by-global") {
		t.Errorf("global hook did not run: ok=%v result=%q", ok, result)
	}
	if _, err := os.Stat(filepath.Join(ws, "out")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("write should have been blocked by the global hook: %v", err)
	}
}

func TestStartupHooksFallbackWithBrokenGlobalHooks(t *testing.T) {
	ws, cfgDir, _ := setupEnv(t, "en")
	if err := permissions.TrustWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	writeConfigFile(t, filepath.Join(cfgDir, "lyon-business", "hooks.json"), `{`)
	writeConfigFile(t, filepath.Join(ws, ".lyon-business", "hooks.json"), `{"pre_tool":[{"matcher":"write_file","command":"echo blocked-by-project; exit 1"}]}`)
	srv := newCLIChatServer(t, sseHandler("done", "", nil))
	configureProfile(t, srv.URL(), "mock-model")

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--auto"}, "/hooks\r\r/status\r/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	if strings.Count(stderr, "warning: load hooks") != 1 || !strings.Contains(stderr, "hooks.json") {
		t.Errorf("stderr = %q, want one hooks warning", stderr)
	}
	for _, want := range []string{"pre_tool (0)", "post_tool (0)", "Hooks: 0 pre_tool, 0 post_tool"} {
		if !strings.Contains(out, want) {
			t.Errorf("hooks should be empty when global and project hooks.json are invalid, missing %q:\n%s", want, out)
		}
	}
}

func TestWorkspaceSwitchKeepsGlobalHooksWhenProjectHooksInvalid(t *testing.T) {
	ws, cfgDir, _ := setupEnv(t, "en")
	next := filepath.Join(ws, "next")
	if err := permissions.TrustWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	if err := permissions.TrustWorkspace(next); err != nil {
		t.Fatal(err)
	}
	writeConfigFile(t, filepath.Join(cfgDir, "lyon-business", "hooks.json"),
		`{"pre_tool":[{"matcher":"list_dir","command":"echo blocked-by-global; exit 1"}]}`)
	writeConfigFile(t, filepath.Join(ws, ".lyon-business", "hooks.json"),
		`{"pre_tool":[{"matcher":"write_file","command":"echo blocked-by-project; exit 1"}]}`)
	writeConfigFile(t, filepath.Join(next, ".lyon-business", "hooks.json"), `{invalid`)
	calls := []model.ToolCall{
		toolCall("l", "list_dir", `{"path":"."}`),
		toolCall("w", "write_file", `{"path":"b","content":"b"}`),
	}
	srv := newCLIChatServer(t,
		sseHandler("", "", calls),
		sseHandler("first", "", nil),
		sseHandler("", "", []model.ToolCall{
			toolCall("l2", "list_dir", `{"path":"."}`),
			toolCall("w2", "write_file", `{"path":"b","content":"b"}`),
		}),
		sseHandler("second", "", nil),
	)
	configureProfile(t, srv.URL(), "mock-model")

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--auto"}, "list\r/status\r/cd next\r/status\rlist\r/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	if result, ok := findToolMessage(srv.bodies[1], "l"); !ok || !strings.Contains(result, "blocked-by-global") {
		t.Errorf("global hook should block before /cd: ok=%v result=%q", ok, result)
	}
	if result, ok := findToolMessage(srv.bodies[1], "w"); !ok || !strings.Contains(result, "blocked-by-project") {
		t.Errorf("project hook should block before /cd: ok=%v result=%q", ok, result)
	}
	if !strings.Contains(stderr, "warning: parse ") || !strings.Contains(stderr, filepath.Join("next", ".lyon-business", "hooks.json")) {
		t.Errorf("stderr missing /cd hooks warning: %q", stderr)
	}
	first, second := strings.Index(out, "Hooks: 2 pre_tool, 0 post_tool"), strings.LastIndex(out, "Hooks: 1 pre_tool, 0 post_tool")
	if first < 0 || second < first {
		t.Errorf("hooks after /cd should drop only the stale project rules:\n%s", out)
	}
	if result, ok := findToolMessage(srv.bodies[3], "l2"); !ok || !strings.Contains(result, "blocked-by-global") {
		t.Errorf("global hooks lost after /cd: ok=%v result=%q", ok, result)
	}
	if result, ok := findToolMessage(srv.bodies[3], "w2"); !ok || strings.Contains(result, "blocked-by-project") {
		t.Errorf("stale project hook still ran after /cd: ok=%v result=%q", ok, result)
	}
	if _, err := os.Stat(filepath.Join(ws, "b")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("write before /cd should have been blocked by the project hook: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(next, "b")); err != nil || string(data) != "b" {
		t.Errorf("write after /cd should succeed once the project hook is dropped: (%q, %v)", data, err)
	}
}

func seedInterruptedSession(t *testing.T, ws, title string) *store.SessionMeta {
	t.Helper()
	st, err := store.Open()
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	meta, err := st.Create(ws, "mock-model", title)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	msgs := []model.Message{
		{Role: "user", Content: "read it"},
		{Role: "assistant", ToolCalls: []model.ToolCall{toolCall("c1", "read_file", `{"path":"a.txt"}`)}},
	}
	if _, err := st.ReplaceMessages(meta.ID, msgs, meta.Revision); err != nil {
		t.Fatalf("ReplaceMessages: %v", err)
	}
	entry := store.WALEntry{ToolCallID: "c1", ToolName: "read_file", Args: `{"path":"a.txt"}`, Status: store.WALStatusRunning}
	if err := st.RecordWAL(meta.ID, entry); err != nil {
		t.Fatalf("RecordWAL: %v", err)
	}
	return meta
}

func assertSessionRecovered(t *testing.T, notice, stream, other string) {
	t.Helper()
	if !strings.Contains(stream, notice+"\n") {
		t.Errorf("stream missing %q:\n%s", notice, stream)
	}
	if strings.Contains(other, "interrupted tool WAL record") {
		t.Errorf("recovery notice on the wrong stream:\n%s", other)
	}
}

func TestResumeRecoversInterruptedToolWAL(t *testing.T) {
	t.Run("--resume flag", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		meta := seedInterruptedSession(t, ws, "flag")
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--resume", meta.ID}, "/status\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
		}
		assertSessionRecovered(t, fmt.Sprintf("Recovered 1 interrupted tool WAL record(s) into session %s.", meta.ID), stderr, out)
		if !strings.Contains(out, "Session: "+meta.ID+" (4 messages)") {
			t.Errorf("status does not show the repaired transcript:\n%s", out)
		}
		st, err := store.Open()
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		loaded, err := st.LoadMessages(meta.ID)
		if err != nil || len(loaded) != 4 || loaded[2].Role != "tool" || loaded[2].ToolCallID != "c1" || !strings.Contains(loaded[2].Content, "Recovered from interrupted session: tool read_file") {
			t.Fatalf("repaired transcript = (%+v, %v)", loaded, err)
		}
		if entries, err := st.ReadWAL(meta.ID); err != nil || len(entries) != 0 {
			t.Errorf("WAL not cleared after recovery: %v %v", entries, err)
		}
		code, out, stderr = runInteractiveCLI(t, []string{"-C", ws, "--resume", meta.ID}, "/status\r/exit\r")
		if code != 0 || strings.Contains(out+stderr, "interrupted tool WAL record") || !strings.Contains(out, "Session: "+meta.ID+" (4 messages)") {
			t.Errorf("second resume code=%d:\n%s%s", code, out, stderr)
		}
		if !strings.Contains(out, "--- Session replay") || !strings.Contains(out, "Recovered from interrupted session: tool read_file") {
			t.Errorf("second resume missing replay output:\n%s", out)
		}
	})

	t.Run("--continue flag", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		meta := seedInterruptedSession(t, ws, "continue")
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--continue"}, "/status\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
		}
		assertSessionRecovered(t, fmt.Sprintf("Recovered 1 interrupted tool WAL record(s) into session %s.", meta.ID), stderr, out)
		if !strings.Contains(out, "Session: "+meta.ID+" (4 messages)") {
			t.Errorf("status does not show the repaired transcript:\n%s", out)
		}
	})

	t.Run("/resume by id", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		meta := seedInterruptedSession(t, ws, "direct")
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/resume "+meta.ID+"\r/status\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
		}
		assertSessionRecovered(t, fmt.Sprintf("Recovered 1 interrupted tool WAL record(s) for session %s.", meta.ID), out, stderr)
		want := fmt.Sprintf("Recovered 1 interrupted tool WAL record(s) for session %s.\nResumed session: %s (4 messages)", meta.ID, meta.ID)
		if !strings.Contains(out, want) {
			t.Errorf("recovery notice must precede the resume notice:\n%s", out)
		}
	})

	t.Run("/resume picker", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		meta := seedInterruptedSession(t, ws, "picker")
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/resume\r\x1b[B\r/status\r/exit\r")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
		}
		assertSessionRecovered(t, fmt.Sprintf("Recovered 1 interrupted tool WAL record(s) for session %s.", meta.ID), out, stderr)
		if !strings.Contains(out, "Session: "+meta.ID+" (4 messages)") {
			t.Errorf("status does not show the repaired transcript:\n%s", out)
		}
	})
}

func TestRedactURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://user:pass@127.0.0.1:1234/mcp": "http://127.0.0.1:1234/mcp",
		"https://example.com/mcp?x=1":         "https://example.com/mcp?x=1",
		"http://[::1":                         "",
		"user:pass@host/mcp":                  "",
		"http:user:pass@host/mcp":             "",
		"":                                    "",
	} {
		if got := redactURL(in); got != want {
			t.Errorf("redactURL(%q) = %q, want %q", in, got, want)
		}
	}
}

var liveSessionLine = regexp.MustCompile(`Session: (\S+) \((\d+) messages\)`)

// A /models switch in the REPL reaches the engine before the next turn, lands
// in profiles.json and the session index, and leaves the running session
// (history, background task, id) untouched.
func TestInteractiveModelsLiveSwitchKeepsSession(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	var mu sync.Mutex
	var chatModels []string
	chatStep := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"alpha","owned_by":"demo"},{"id":"beta","owned_by":"demo"}]}`)
		case "/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			m, _ := body["model"].(string)
			chatModels = append(chatModels, m)
			idx := chatStep
			chatStep++
			mu.Unlock()
			switch idx {
			case 0:
				sseHandler("", "", []model.ToolCall{
					toolCall("bg_1", "background_run", `{"command":"echo task-live && sleep 30"}`),
				})(w, r)
			case 1:
				sseHandler("task started", "", nil)(w, r)
			case 2:
				sseHandler("hello from beta", "", nil)(w, r)
			default:
				http.Error(w, "unexpected chat call", http.StatusInternalServerError)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	configureProfile(t, srv.URL, "mock-model")

	// status (baseline) -> turn 1 with a background task -> /models: Down picks
	// "beta" -> turn 2 -> status -> /tasks: Enter inspects task-1, Enter kills it
	// -> /sessions shows the switched model on the same session -> exit.
	script := "/status\rstart task\r/models\r\x1b[B\r\rhello again\r/status\r/tasks\r\r\r/sessions\r/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--auto"}, script)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	assertNoForbiddenCLI(t, out)
	if strings.Contains(stderr, "warning") {
		t.Errorf("stderr = %q, want no warnings", stderr)
	}

	for _, want := range []string{
		"Fetching available models...",
		"Switched model to: beta",
		"task started",
		"hello from beta",
		"task-1 [running]",
		"killed task-1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}

	// Same session before and after the switch; the model line follows the switch.
	sessions := liveSessionLine.FindAllStringSubmatch(out, -1)
	if len(sessions) != 2 {
		t.Fatalf("status lines = %v, want two (before and after the switch):\n%s", sessions, out)
	}
	if sessions[0][1] != sessions[1][1] {
		t.Errorf("session id changed across the switch: %s -> %s", sessions[0][1], sessions[1][1])
	}
	if sessions[0][2] != "0" || sessions[1][2] != "6" {
		t.Errorf("message counts = %s then %s, want 0 then 6", sessions[0][2], sessions[1][2])
	}
	if first, switched := strings.Index(out, "Model: mock-model"), strings.Index(out, "Model: beta"); first < 0 || switched < first {
		t.Errorf("status must show mock-model before the switch and beta after (indices %d, %d):\n%s", first, switched, out)
	}
	if strings.Count(out, "Model: beta") != 1 || strings.Count(out, "Model: mock-model") != 1 {
		t.Errorf("unexpected model lines:\n%s", out)
	}
	if want := "  * " + sessions[1][1] + " — start task  [beta]  6 msgs"; !strings.Contains(out, want) {
		t.Errorf("sessions list missing %q:\n%s", want, out)
	}

	// The request after the switch carries the new model; the ones before do not.
	mu.Lock()
	gotModels := append([]string(nil), chatModels...)
	mu.Unlock()
	if want := []string{"mock-model", "mock-model", "beta"}; !reflect.DeepEqual(gotModels, want) {
		t.Errorf("chat request models = %v, want %v", gotModels, want)
	}

	pf, err := config.LoadProfiles()
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	if active, ok := pf.ActiveProfile(); !ok || active.Model != "beta" || active.Name != "test" {
		t.Errorf("expected last model beta, got %+v", active)
	}

	st, err := store.Open()
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	list, err := st.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("List: %v, %+v", err, list)
	}
	if meta := list[0]; meta.ID != sessions[1][1] || meta.Model != "beta" || meta.MessageCount != 6 {
		t.Errorf("session index after the switch = %+v", meta)
	}
	loaded, err := st.LoadMessages(sessions[1][1])
	if err != nil || len(loaded) != 6 {
		t.Fatalf("stored messages = %d, %v", len(loaded), err)
	}
	if loaded[0].Role != "user" || loaded[0].Content != "start task" || loaded[5].Role != "assistant" || loaded[5].Content != "hello from beta" {
		t.Errorf("stored transcript changed across the switch: %+v", loaded)
	}
}

func TestMCPStatusShowsTransportAndRedactsURL(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	cfg := config.MCPConfig{MCPServers: map[string]config.MCPServerConfig{
		"remote": {URL: "http://user:pass@127.0.0.1:1234/mcp", Disabled: true},
	}}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeConfigFile(t, filepath.Join(ws, ".lyon-business", "mcp.json"), string(data))
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/mcps\r\r/status\r/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	for _, want := range []string{
		"  remote: connected=false disabled=true tools=0 transport=http url=http://127.0.0.1:1234/mcp error=\"\"\n",
		"    remote: disabled\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out+stderr, "user:pass") {
		t.Errorf("MCP URL credentials leaked:\n%s%s", out, stderr)
	}
}

func TestBrandAndDensity(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	code, out, err := runInteractiveCLI(t, []string{"-C", ws}, "/theme sigil\r/density compact\r/theme edge\r/density plain\r/density rich\r/exit\r")
	if code != 0 {
		t.Fatal(err)
	}
	for _, v := range []string{"SIGIL", "◥  ◤", "◥ ◤  L Y O N", "╱╱ LYON", "/density plain", "/density rich"} {
		if !strings.Contains(out, v) {
			t.Fatalf("missing %q: %s", v, out)
		}
	}
}

func TestHeadlessFallbackPreservesToolResult(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t, sseHandler("", "", []model.ToolCall{toolCall("c1", "write_file", `{"path":"out.txt","content":"hello"}`)}),
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(429) }, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }, sseHandler("done", "", nil))
	configureProfile(t, srv.URL(), "primary")
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "-p", "write", "--auto", "--fallback-model", "a,b"})
	if code != 0 || out != "done\n" || !strings.Contains(stderr, "--resume") || !reflect.DeepEqual(srv.requestModels(), []string{"primary", "primary", "a", "b"}) {
		t.Fatalf("%d %s %s %v", code, out, stderr, srv.requestModels())
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if !reflect.DeepEqual(srv.bodies[1]["messages"], srv.bodies[3]["messages"]) {
		t.Fatal("fallback changed history")
	}
}
func TestProbeJSONCache(t *testing.T) {
	setupEnv(t, "en")
	srv := newCLIChatServer(t, sseHandler("OK", "", nil))
	configureProfile(t, srv.URL(), "test")
	for _, cached := range []bool{false, true} {
		var out, stderr bytes.Buffer
		_, code, done := parseFlags([]string{"--list-models", "--probe", "--json"}, &out, &stderr)
		var rows []listedModel
		if !done || code != 0 || json.Unmarshal(out.Bytes(), &rows) != nil || len(rows) != 1 || rows[0].Status != "ok" || rows[0].Cached != cached || len(srv.requestModels()) != 1 {
			t.Fatalf("%s %s", out.String(), stderr.String())
		}
	}
}
func TestZeroReadBudget(t *testing.T) {
	opts, _, done := parseFlags([]string{"--max-read-calls", "0"}, io.Discard, io.Discard)
	if done || opts.MaxReadCalls == nil || *opts.MaxReadCalls != 0 {
		t.Fatal("explicit zero lost")
	}
}

func TestRunCommandFlags(t *testing.T) {
	id := strings.Repeat("a", 32)
	for _, tc := range []struct {
		args           []string
		follow, cancel string
		list           bool
	}{
		{[]string{"--follow-run=" + id}, id, "", false},
		{[]string{"--cancel-run=" + id}, "", id, false},
		{[]string{"--follow-run", id}, id, "", false},
		{[]string{"--cancel-run", id}, "", id, false},
		{[]string{"--list-runs"}, "", "", true},
	} {
		opts, code, done := parseFlags(tc.args, io.Discard, io.Discard)
		if done || code != 0 || opts.FollowRun != tc.follow || opts.CancelRun != tc.cancel || opts.ListRuns != tc.list {
			t.Errorf("%s: done=%v code=%d follow=%q cancel=%q list=%v", strings.Join(tc.args, " "), done, code, opts.FollowRun, opts.CancelRun, opts.ListRuns)
		}
	}
	for _, args := range [][]string{
		{"--follow-run=" + id, "--plan"},
		{"--cancel-run=" + id, "-p", "x"},
		{"--follow-run=" + id, "--cancel-run=" + id},
		{"--follow-run=" + id, "--follow-run=" + id},
		{"--follow-run="},
		{"--cancel-run="},
	} {
		if _, code, done := parseFlags(args, io.Discard, io.Discard); !done || code != 2 {
			t.Errorf("%s: accepted", strings.Join(args, " "))
		}
	}
}
