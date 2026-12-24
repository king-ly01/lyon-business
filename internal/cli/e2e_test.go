package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/store"
)

const e2eTestPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAusB9Wl2ZQAAAABJRU5ErkJggg=="

// TestE2EHelperMCPServer acts as a self-contained stdio MCP server when invoked by TestE2EMCPStdioImageMultimodal.
func TestE2EHelperMCPServer(t *testing.T) {
	if os.Getenv("LYON_BUSINESS_E2E_MCP_HELPER") != "1" {
		return
	}

	writer := bufio.NewWriter(os.Stdout)
	writeJSON := func(v any) {
		data, err := json.Marshal(v)
		if err != nil {
			os.Exit(2)
		}
		_, _ = writer.Write(data)
		_ = writer.WriteByte('\n')
		_ = writer.Flush()
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		if req.Method == "" || len(req.ID) == 0 {
			continue
		}

		switch req.Method {
		case "initialize":
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2024-11-05",
					"capabilities":    map[string]any{},
					"serverInfo":      map[string]any{"name": "e2e-vision", "version": "0.1.0"},
				},
			})
		case "tools/list":
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "snapshot",
							"description": "Capture a test PNG image",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"label": map[string]any{"type": "string"},
								},
							},
						},
					},
				},
			})
		case "tools/call":
			var params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &params)
			var args struct {
				Label string `json:"label"`
			}
			_ = json.Unmarshal(params.Arguments, &args)
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": "snapshot: " + args.Label},
						{"type": "image", "mimeType": "image/png", "data": e2eTestPNGBase64},
					},
					"isError": false,
				},
			})
		}
	}
	os.Exit(0)
}

func writeSSEStream(w http.ResponseWriter, thinkingParts []string, textParts []string, calls []model.ToolCall, usage *model.Usage) {
	w.Header().Set("Content-Type", "text/event-stream")
	emit := func(payload any) {
		b, _ := json.Marshal(payload)
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	for _, th := range thinkingParts {
		emit(sseDelta("", th, nil))
	}
	for _, tx := range textParts {
		emit(sseDelta(tx, "", nil))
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
		emit(sseDelta("", "", parts))
	}
	if usage != nil {
		emit(map[string]any{"choices": []any{}, "usage": usage})
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func findToolMessage(body map[string]any, callID string) (string, bool) {
	msgs, ok := body["messages"].([]any)
	if !ok {
		return "", false
	}
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if m["role"] == "tool" && m["tool_call_id"] == callID {
			content, _ := m["content"].(string)
			return content, true
		}
	}
	return "", false
}

func e2eSetupEnv(t *testing.T, lang string) (workspace, cfgDir, dataDir string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return setupEnv(t, lang)
}

func runGitForE2E(t *testing.T, ws string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, out)
	}
}

func TestE2EHeadlessMultiStepNativeTools(t *testing.T) {
	ws, _, _ := e2eSetupEnv(t, "en")

	var mu sync.Mutex
	var stepBodies []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		mu.Lock()
		step := len(stepBodies)
		stepBodies = append(stepBodies, body)
		mu.Unlock()

		switch step {
		case 0:
			// Verify native tools are advertised to the model.
			rawTools, _ := json.Marshal(body["tools"])
			toolJSON := string(rawTools)
			for _, requiredTool := range []string{"write_file", "read_file", "update_tasks", "remember", "recall_memory"} {
				if !strings.Contains(toolJSON, `"`+requiredTool+`"`) {
					t.Errorf("step 0 request missing tool %q", requiredTool)
				}
			}
			writeSSEStream(w,
				[]string{"Planning file ", "and checklist."},
				nil,
				[]model.ToolCall{
					toolCall("call_w", "write_file", `{"path":"notes/plan.txt","content":"alpha-beta"}`),
					toolCall("call_t1", "update_tasks", `{"todos":[{"id":"t1","content":"Write plan","status":"in_progress","priority":"high"}]}`),
				},
				nil,
			)
		case 1:
			if out, ok := findToolMessage(body, "call_w"); !ok || !strings.Contains(out, "wrote ") {
				t.Errorf("step 1 missing write_file result, got ok=%v out=%q", ok, out)
			}
			if out, ok := findToolMessage(body, "call_t1"); !ok || !strings.Contains(out, "[~] t1 (in_progress, high): Write plan") {
				t.Errorf("step 1 missing update_tasks result, got ok=%v out=%q", ok, out)
			}
			writeSSEStream(w,
				[]string{"Reading file and persisting memory."},
				nil,
				[]model.ToolCall{
					toolCall("call_r", "read_file", `{"path":"notes/plan.txt"}`),
					toolCall("call_m", "remember", `{"key":"project-rule","content":"Always verify E2E","tags":["e2e","qa"]}`),
				},
				nil,
			)
		case 2:
			if out, ok := findToolMessage(body, "call_r"); !ok || !strings.Contains(out, "alpha-beta") {
				t.Errorf("step 2 missing read_file content, got ok=%v out=%q", ok, out)
			}
			if out, ok := findToolMessage(body, "call_m"); !ok || !strings.Contains(out, `remembered "project-rule"`) {
				t.Errorf("step 2 missing remember result, got ok=%v out=%q", ok, out)
			}
			writeSSEStream(w,
				nil,
				nil,
				[]model.ToolCall{
					toolCall("call_rec", "recall_memory", `{"query":"qa"}`),
					toolCall("call_t2", "update_tasks", `{"todos":[{"id":"t1","content":"Write plan","status":"completed","priority":"high"}]}`),
				},
				nil,
			)
		case 3:
			if out, ok := findToolMessage(body, "call_rec"); !ok || !strings.Contains(out, "Always verify E2E") {
				t.Errorf("step 3 missing recall_memory output, got ok=%v out=%q", ok, out)
			}
			if out, ok := findToolMessage(body, "call_t2"); !ok || !strings.Contains(out, "[x] t1 (completed, high): Write plan") {
				t.Errorf("step 3 missing completed task result, got ok=%v out=%q", ok, out)
			}
			writeSSEStream(w,
				nil,
				[]string{"E2E ", "workflow ", "complete!"},
				nil,
				&model.Usage{PromptTokens: 40, CompletionTokens: 15, TotalTokens: 55},
			)
		default:
			http.Error(w, "unexpected extra step", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	configureProfile(t, srv.URL, "mock-e2e")
	code, stdout, stderr := runHeadlessCLI(t, []string{"-p", "execute full workflow", "--auto", "-C", ws})
	if code != 0 {
		t.Fatalf("headless exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	if stdout != "E2E workflow complete!\n" {
		t.Errorf("stdout = %q, want %q", stdout, "E2E workflow complete!\n")
	}
	for _, forbidden := range []string{"write_file", "Planning file", "Running tool", "Tokens:"} {
		if strings.Contains(stdout, forbidden) {
			t.Errorf("stdout leaked %q: %q", forbidden, stdout)
		}
	}
	for _, wantErr := range []string{"Thought (", "write_file", "update_tasks", "read_file", "remember", "recall_memory", "Tokens: 40 prompt, 15 completion, 55 total"} {
		if !strings.Contains(stderr, wantErr) {
			t.Errorf("stderr missing %q:\n%s", wantErr, stderr)
		}
	}

	planData, err := os.ReadFile(filepath.Join(ws, "notes", "plan.txt"))
	if err != nil || string(planData) != "alpha-beta" {
		t.Errorf("notes/plan.txt = (%q, %v), want alpha-beta", string(planData), err)
	}
	memData, err := os.ReadFile(filepath.Join(ws, ".lyon-business", "memory.json"))
	if err != nil || !strings.Contains(string(memData), "Always verify E2E") {
		t.Errorf(".lyon-business/memory.json = (%q, %v)", string(memData), err)
	}
	assertNoForbiddenCLI(t, stdout+stderr)
}

func TestE2EInteractiveREPLLifecycle(t *testing.T) {
	ws, cfgDir, _ := e2eSetupEnv(t, "en")

	// Prepare git repo in workspace for /diff.
	runGitForE2E(t, ws, "init")
	runGitForE2E(t, ws, "config", "user.email", "e2e@example.com")
	runGitForE2E(t, ws, "config", "user.name", "E2E Tester")
	trackedPath := filepath.Join(ws, "tracked.txt")
	if err := os.WriteFile(trackedPath, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForE2E(t, ws, "add", "tracked.txt")
	runGitForE2E(t, ws, "commit", "-m", "initial commit")

	// Prepare workspace skill for /skills.
	skillDir := filepath.Join(ws, ".lyon-business", "skills", "e2e-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: e2e-skill\ndescription: E2E check helper\n---\nFollow E2E steps.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var modelPaths []string
	var chatCalls []map[string]any
	chatStep := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			mu.Lock()
			modelPaths = append(modelPaths, r.URL.Path)
			mu.Unlock()
			http.NotFound(w, r)
		case "/v1/models":
			mu.Lock()
			modelPaths = append(modelPaths, r.URL.Path)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"data":[{"id":"e2e-alpha","owned_by":"mock"},{"id":"e2e-beta","owned_by":"mock"}]}`)
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			idx := chatStep
			chatStep++
			chatCalls = append(chatCalls, body)
			mu.Unlock()

			switch idx {
			case 0:
				// Turn 1 in plan mode: attempt write_file (will be blocked).
				writeSSEStream(w, nil, nil, []model.ToolCall{
					toolCall("plan_w", "write_file", `{"path":"blocked.txt","content":"should not exist"}`),
				}, nil)
			case 1:
				if out, ok := findToolMessage(body, "plan_w"); !ok || !strings.Contains(strings.ToLower(out), "plan") {
					t.Errorf("expected plan-mode block message in step 1, got ok=%v out=%q", ok, out)
				}
				writeSSEStream(w, nil, []string{"Blocked in plan mode."}, nil, nil)
			case 2:
				// Turn 2 in auto mode: update tracked.txt.
				writeSSEStream(w, nil, nil, []model.ToolCall{
					toolCall("auto_w", "write_file", `{"path":"tracked.txt","content":"after\n"}`),
				}, nil)
			case 3:
				if out, ok := findToolMessage(body, "auto_w"); !ok || !strings.Contains(out, "wrote ") {
					t.Errorf("expected write_file success in step 3, got ok=%v out=%q", ok, out)
				}
				writeSSEStream(w, nil, []string{"Updated tracked.txt in auto mode."}, nil, nil)
			case 4:
				// Turn 3: start background task for /tasks.
				writeSSEStream(w, nil, nil, []model.ToolCall{
					toolCall("bg_1", "background_run", `{"command":"echo bg-ok && sleep 30"}`),
				}, nil)
			case 5:
				writeSSEStream(w, nil, []string{"Background task launched."}, nil, nil)
			case 6:
				// /compact model summary request.
				writeSSEStream(w, nil, []string{"Compacted summary of session 1."}, nil, nil)
			default:
				http.Error(w, fmt.Sprintf("unexpected chat call %d", idx), http.StatusInternalServerError)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Script 1:
	// 1) /connect wizard (OpenAI preset -> name "e2e-prof" -> URL with /chat/completions suffix -> default API -> model "e2e-init" -> key "e2e-secret-token")
	// 2) /models (/models 404 -> /v1/models -> Down + Enter selects "e2e-beta")
	// 3) /permissions Project (write=allow), Global (shell=allow), Session (web=deny)
	// 4) /mode plan -> chat "try write" -> /mode auto -> chat "now write"
	// 5) /diff -> chat "start task" -> /tasks -> Enter (task-1) -> Enter (Kill task)
	// 6) /new -> /sessions -> /resume (Down + Enter selects session 1) -> /compact
	// 7) /language (Up from en selects zh-TW) -> /skills -> /status -> /clear -> /exit
	script1 := "/connect\r" +
		"\r" +
		"e2e-prof\r" +
		srv.URL + "/chat/completions\r" +
		"\r" +
		"e2e-init\r" +
		"e2e-secret-token\r\r" +
		"/models\r\x1b[B\r\r" +
		"/permissions\r\r\x1b[B\r\x1b[A\r" +
		"/permissions\r\x1b[B\r\x1b[B\x1b[B\r\x1b[A\r" +
		"/permissions\r\x1b[B\x1b[B\r\x1b[B\x1b[B\x1b[B\r\x1b[B\r" +
		"/mode plan\r" +
		"try write\r" +
		"/mode auto\r" +
		"now write\r" +
		"/diff\r" +
		"start task\r" +
		"/tasks\r\r\r" +
		"/new\r" +
		"/sessions\r" +
		"/resume\r\x1b[B\r" +
		"/compact\r" +
		"/language\r\x1b[A\r" +
		"/skills\r" +
		"/status\r" +
		"/clear\r" +
		"/exit\r"

	code, out1, stderr1 := runInteractiveCLI(t, []string{"-C", ws}, script1)
	if code != 0 {
		t.Fatalf("run 1 exit code = %d, want 0 (stderr=%q)\nout:\n%s", code, stderr1, out1)
	}
	assertNoForbiddenCLI(t, out1)

	if strings.Contains(out1, "e2e-secret-token") {
		t.Errorf("API key leaked into output")
	}

	// Verify /connect stripped /chat/completions and /models switched to e2e-beta.
	if !strings.Contains(out1, fmt.Sprintf(`Saved profile "e2e-prof" (%s / e2e-init)`, srv.URL)) {
		t.Errorf("missing /connect confirmation in output:\n%s", out1)
	}
	if !strings.Contains(out1, "Switched model to: e2e-beta") {
		t.Errorf("missing /models switch confirmation:\n%s", out1)
	}
	mu.Lock()
	gotModelPaths := append([]string(nil), modelPaths...)
	gotChatCalls := append([]map[string]any(nil), chatCalls...)
	mu.Unlock()
	if len(gotModelPaths) < 2 || gotModelPaths[0] != "/models" || gotModelPaths[1] != "/v1/models" {
		t.Errorf("model discovery paths = %v, want [/models /v1/models]", gotModelPaths)
	}
	if len(gotChatCalls) != 7 {
		t.Errorf("chatCalls count = %d, want 7", len(gotChatCalls))
	} else if m, _ := gotChatCalls[0]["model"].(string); m != "e2e-beta" {
		t.Errorf("chat call model = %q, want e2e-beta", m)
	}

	// Verify plan mode blocked blocked.txt and auto mode modified tracked.txt.
	if _, err := os.Stat(filepath.Join(ws, "blocked.txt")); !os.IsNotExist(err) {
		t.Errorf("blocked.txt should not exist in plan mode, stat err=%v", err)
	}
	if data, err := os.ReadFile(trackedPath); err != nil || string(data) != "after\n" {
		t.Errorf("tracked.txt = (%q, %v), want after\\n", string(data), err)
	}

	// Verify output assertions across commands.
	for _, want := range []string{
		"Saved permission (project): write = allow",
		"Saved permission (global): shell = allow",
		"Saved permission (session): web = deny",
		"Mode switched to: plan",
		"Blocked in plan mode.",
		"Mode switched to: auto",
		"Updated tracked.txt in auto mode.",
		"Workspace Git Diff Summary",
		"tracked.txt",
		"-before",
		"+after",
		"Background Tasks",
		"task-1",
		"killed task-1",
		"Started new session:",
		"Saved Sessions",
		"Resumed session:",
		"Compacted session context (12 -> 5 messages).",
		"zh-TW (繁體中文)",
		"e2e-skill",
		"E2E check helper",
		"Lyon Business Status",
		"Language: zh-TW",
		"Model: e2e-beta",
		"Permissions: read=allow write=allow shell=allow web=deny mcp=ask",
		"\x1b[3J\x1b[2J\x1b[H",
		"再見！",
	} {
		if !strings.Contains(out1, want) {
			t.Errorf("run 1 output missing %q\n--- OUTPUT ---\n%s", want, out1)
		}
	}

	// Verify persistence files on disk before reload.
	if gotLang := config.LoadLanguage(); gotLang != "zh-TW" {
		t.Errorf("persisted language = %q, want zh-TW", gotLang)
	}
	projPerm, err := os.ReadFile(filepath.Join(ws, ".lyon-business", "permissions.json"))
	if err != nil || !strings.Contains(string(projPerm), `"write": "allow"`) {
		t.Errorf("project permissions.json = (%q, %v)", string(projPerm), err)
	}
	globPerm, err := os.ReadFile(filepath.Join(cfgDir, "lyon-business", "permissions.json"))
	if err != nil || !strings.Contains(string(globPerm), `"shell": "allow"`) {
		t.Errorf("global permissions.json = (%q, %v)", string(globPerm), err)
	}

	// Verify session compaction persisted in store.
	st, err := store.Open()
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sessions, err := st.List()
	if err != nil || len(sessions) < 2 {
		t.Fatalf("store.List = (%+v, %v)", sessions, err)
	}
	var foundCompacted bool
	for _, sm := range sessions {
		if sm.MessageCount == 5 {
			msgs, lerr := st.LoadMessages(sm.ID)
			if lerr == nil && len(msgs) == 5 && msgs[0].Role == "system" && strings.Contains(msgs[0].Content, "Compacted summary") {
				foundCompacted = true
			}
		}
	}
	if !foundCompacted {
		t.Errorf("expected compacted session with 5 messages in store, sessions=%+v", sessions)
	}

	// Run 2: Reload persisted config, language (zh-TW), Project & Global permissions (Session permission NOT persisted), then switch language back to en.
	code2, out2, stderr2 := runInteractiveCLI(t, []string{"-C", ws}, "/status\r/language en\r/exit\r")
	if code2 != 0 {
		t.Fatalf("run 2 exit code = %d, want 0 (stderr=%q)", code2, stderr2)
	}
	assertNoForbiddenCLI(t, out2)
	for _, want := range []string{
		"Language: zh-TW (繁體中文)",
		"Permissions: read=allow write=allow shell=allow web=ask mcp=ask",
		// The notice speaks zh-TW, the language in effect when /language en was typed.
		"介面語言已切換為: en (English)。重新啟動 Lyon Business 後全部介面生效。",
		"Goodbye!",
	} {
		if !strings.Contains(out2, want) {
			t.Errorf("run 2 output missing %q:\n%s", want, out2)
		}
	}
	if gotLang := config.LoadLanguage(); gotLang != "en" {
		t.Errorf("final persisted language = %q, want en", gotLang)
	}
}

func TestE2EModels404FallbackToPreset(t *testing.T) {
	ws, _, _ := e2eSetupEnv(t, "en")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	configureProfile(t, srv.URL, "init-fallback")

	// Filter "Custom input" -> Enter -> type "manual-e2e-model" -> Enter -> /exit.
	script := "/models\rCustom input\rmanual-e2e-model\r/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(out, "Model discovery unavailable") {
		t.Errorf("missing model discovery fallback message:\n%s", out)
	}
	if !strings.Contains(out, "Switched model to: manual-e2e-model") {
		t.Errorf("missing switched model message:\n%s", out)
	}
	pf, err := config.LoadProfiles()
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	active, ok := pf.ActiveProfile()
	if !ok || active.Model != "manual-e2e-model" {
		t.Errorf("expected last model manual-e2e-model, got %+v", active)
	}
	assertNoForbiddenCLI(t, out)
}

func TestE2EApprovalPopupNavigationAndRecoverableError(t *testing.T) {
	ws, _, _ := e2eSetupEnv(t, "en")
	if err := os.WriteFile(filepath.Join(ws, "present.txt"), []byte("present-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var requests []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		step := len(requests)
		requests = append(requests, body)
		mu.Unlock()

		switch step {
		case 0:
			// First write_file triggers approval popup; missing read_file triggers recoverable error.
			writeSSEStream(w, nil, nil, []model.ToolCall{
				toolCall("w1", "write_file", `{"path":"first.txt","content":"one"}`),
				toolCall("r_miss", "read_file", `{"path":"missing.txt"}`),
			}, nil)
		case 1:
			// Verify missing.txt error reached model cleanly, then issue second write_file (should skip popup!)
			// and shell (which will be denied via Up + Enter).
			if out, ok := findToolMessage(body, "w1"); !ok || !strings.Contains(out, "wrote ") {
				t.Errorf("step 1 missing w1 success, got ok=%v out=%q", ok, out)
			}
			if out, ok := findToolMessage(body, "r_miss"); !ok || !strings.Contains(out, "Error:") {
				t.Errorf("step 1 missing recoverable read_file error, got ok=%v out=%q", ok, out)
			}
			writeSSEStream(w, nil, nil, []model.ToolCall{
				toolCall("w2", "write_file", `{"path":"second.txt","content":"two"}`),
				toolCall("r_ok", "read_file", `{"path":"present.txt"}`),
				toolCall("sh1", "shell", `{"command":"echo should-not-run"}`),
			}, nil)
		case 2:
			if out, ok := findToolMessage(body, "w2"); !ok || !strings.Contains(out, "wrote ") {
				t.Errorf("step 2 missing w2 success, got ok=%v out=%q", ok, out)
			}
			if out, ok := findToolMessage(body, "r_ok"); !ok || !strings.Contains(out, "present-data") {
				t.Errorf("step 2 missing r_ok content, got ok=%v out=%q", ok, out)
			}
			if out, ok := findToolMessage(body, "sh1"); !ok || !strings.Contains(out, "denied") {
				t.Errorf("step 2 missing denied shell notice, got ok=%v out=%q", ok, out)
			}
			writeSSEStream(w, nil, []string{"Completed with session write and recovered error."}, nil, nil)
		default:
			http.Error(w, "unexpected step", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	configureProfile(t, srv.URL, "mock-model")

	// Popup 1 (write_file w1): Down -> Down -> Up -> Enter selects index 1 ("Allow for this session").
	// Tool w2 skips popup!
	// Popup 2 (shell sh1) has four rows: Up wraps from index 0 to index 3 ("Always allow
	// globally"), Up again to index 2 ("Deny") -> Enter.
	script := "run tools\r" +
		"\x1b[B\x1b[B\x1b[A\r" +
		"\x1b[A\x1b[A\r" +
		"/exit\r"

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	assertNoForbiddenCLI(t, out)

	if !strings.Contains(out, "Tool approval required: write_file") || !strings.Contains(out, "  first.txt") {
		t.Errorf("missing first write_file approval popup:\n%s", out)
	}
	_, afterFirst, foundFirst := strings.Cut(out, "wrote 3 bytes to first.txt")
	if !foundFirst {
		t.Fatalf("missing wrote 3 bytes to first.txt in output:\n%s", out)
	}
	if strings.Contains(afterFirst, "Tool approval required: write_file") {
		t.Errorf("second write_file should skip approval popup after session allow:\n%s", afterFirst)
	}
	if !strings.Contains(afterFirst, "wrote 3 bytes to second.txt") {
		t.Errorf("second write_file did not execute:\n%s", afterFirst)
	}
	if !strings.Contains(out, "✓ allow session: write_file") {
		t.Errorf("missing allow session confirmation:\n%s", out)
	}
	if !strings.Contains(out, "✗ deny: shell") {
		t.Errorf("missing deny shell confirmation:\n%s", out)
	}
	if !strings.Contains(afterFirst, "4. Always allow this exact command globally (4)") || !strings.Contains(afterFirst, "\"echo should-not-run\"") {
		t.Errorf("shell approval must offer the global rule for the exact command:\n%s", afterFirst)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "lyon-business", "permission-rules.json")); !os.IsNotExist(err) {
		t.Errorf("a denied call saved a rule: %v", err)
	}
	if !strings.Contains(out, "Completed with session write and recovered error.") {
		t.Errorf("missing final response:\n%s", out)
	}

	if d1, err := os.ReadFile(filepath.Join(ws, "first.txt")); err != nil || string(d1) != "one" {
		t.Errorf("first.txt = (%q, %v), want one", string(d1), err)
	}
	if d2, err := os.ReadFile(filepath.Join(ws, "second.txt")); err != nil || string(d2) != "two" {
		t.Errorf("second.txt = (%q, %v), want two", string(d2), err)
	}
}

func configureVisionMCP(t *testing.T, ws string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	mcpCfg := config.MCPConfig{
		MCPServers: map[string]config.MCPServerConfig{
			"vision": {
				Command: exe,
				Args:    []string{"-test.run=^TestE2EHelperMCPServer$"},
				Env: map[string]string{
					"LYON_BUSINESS_E2E_MCP_HELPER": "1",
				},
			},
		},
	}
	cfgBytes, err := json.MarshalIndent(mcpCfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".lyon-business"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".lyon-business", "mcp.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestE2EMCPReload(t *testing.T) {
	ws, _, _ := e2eSetupEnv(t, "en")
	nextWS := filepath.Join(ws, "next")
	if err := os.MkdirAll(nextWS, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := permissions.TrustWorkspace(nextWS); err != nil {
		t.Fatal(err)
	}
	configureVisionMCP(t, nextWS)
	srv := newCLIChatServer(t, sseHandler("ready", "", nil))
	configureProfile(t, srv.URL(), "mock-model")
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/cd next\r/mcps reload\r/mcp\r\rcheck tools\r/exit\r")
	if code != 0 || !strings.Contains(out, "vision: connected=true") || len(srv.bodies) != 1 {
		t.Fatalf("MCP inspection failed: code=%d %s %s", code, out, stderr)
	}
	defs, err := json.Marshal(srv.bodies[0]["tools"])
	if err != nil || !strings.Contains(string(defs), `"load_mcp_tools"`) || !strings.Contains(string(defs), "vision") {
		t.Fatalf("model did not receive lazy MCP loader for vision: %v", err)
	}
}

func TestE2EMCPStdioImageMultimodal(t *testing.T) {
	ws, _, _ := e2eSetupEnv(t, "en")
	if err := permissions.TrustWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	configureVisionMCP(t, ws)

	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		step := len(bodies)
		bodies = append(bodies, body)
		mu.Unlock()

		switch step {
		case 0:
			rawTools, _ := json.Marshal(body["tools"])
			if !strings.Contains(string(rawTools), `"load_mcp_tools"`) && !strings.Contains(string(rawTools), `"mcp__vision__snapshot"`) {
				t.Errorf("step 0 missing MCP tool mcp__vision__snapshot")
			}
			writeSSEStream(w, nil, nil, []model.ToolCall{
				toolCall("mcp1", "mcp__vision__snapshot", `{"label":"screen-1"}`),
			}, nil)
		case 1:
			// Verify multimodal image_url block was sent to the model.
			msgs, _ := body["messages"].([]any)
			foundImage := false
			for _, rawMsg := range msgs {
				m, _ := rawMsg.(map[string]any)
				if m["role"] != "user" {
					continue
				}
				parts, ok := m["content"].([]any)
				if !ok {
					continue
				}
				for _, rawPart := range parts {
					p, _ := rawPart.(map[string]any)
					if p["type"] == "image_url" {
						imgObj, _ := p["image_url"].(map[string]any)
						urlStr, _ := imgObj["url"].(string)
						if urlStr == "data:image/png;base64,"+e2eTestPNGBase64 {
							foundImage = true
						}
					}
				}
			}
			if !foundImage {
				t.Errorf("step 1 missing multimodal image_url block in messages: %v", body["messages"])
			}
			writeSSEStream(w, nil, []string{"Received MCP PNG snapshot."}, nil, nil)
		default:
			http.Error(w, "unexpected step", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	configureProfile(t, srv.URL, "mock-vision")

	// Interactive prompt -> approve MCP tool (Enter = allow once) -> /status -> /exit.
	script := "take snapshot\r\r/status\r/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	assertNoForbiddenCLI(t, out)

	for _, want := range []string{
		"MCP: 1 · Skills: 0",
		"Tool approval required: mcp__vision__snapshot",
		"capability: " + string(permissions.CapMCP),
		"✓ allow once: mcp__vision__snapshot",
		"Received MCP PNG snapshot.",
		"vision: connected (1 tools)",
		"Goodbye!",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}
