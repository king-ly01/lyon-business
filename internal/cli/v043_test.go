package cli

import (
	"bytes"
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/agents"
	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/sharing"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
	"github.com/king-ly01/lyon-business/internal/ui"
)

type v043SyncBuffer struct {
	mu          sync.Mutex
	buf         bytes.Buffer
	readyOnce   sync.Once
	ready       chan struct{}
	promptCount atomic.Int32
}

func newV043SyncBuffer() *v043SyncBuffer {
	return &v043SyncBuffer{ready: make(chan struct{})}
}

func (b *v043SyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.buf.Write(p)
	s := b.buf.String()
	b.mu.Unlock()
	if strings.Contains(s, "lyon-business> ") {
		b.readyOnce.Do(func() { close(b.ready) })
	}
	if bytes.Contains(p, []byte("lyon-business> ")) {
		b.promptCount.Add(int32(bytes.Count(p, []byte("lyon-business> "))))
	}
	return n, err
}

func (b *v043SyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func v043FastRetries(t *testing.T) {
	t.Helper()
	orig := newModelClient
	newModelClient = func(baseURL, apiKey, api, lang string) *model.Client {
		c := orig(baseURL, apiKey, api, lang)
		c.RetryBaseDelay = time.Millisecond
		return c
	}
	t.Cleanup(func() { newModelClient = orig })
}

func v043NonTTYRun(t *testing.T, args []string, input string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	term := ui.NewTerminal(strings.NewReader(input), &stdout, ^uintptr(0), ^uintptr(0))
	code := Run(args, term, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func v043WriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func v043InitGit(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	run("config", "user.name", "Tester")
	run("config", "user.email", "tester@example.invalid")
	v043WriteFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc main() {}\n")
	run("add", "main.go")
	run("commit", "-q", "-m", "initial")
}

func v043SSEWithUsage(content, reasoning string, usage *model.Usage) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if reasoning != "" {
			b, _ := json.Marshal(sseDelta("", reasoning, nil))
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		if content != "" {
			b, _ := json.Marshal(sseDelta(content, "", nil))
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		if usage != nil {
			b, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"finish_reason": "stop", "delta": map[string]any{}}},
				"usage":   usage,
			})
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
}

func TestV043HeadlessTruncatedSSEExitNonZeroAndRetries(t *testing.T) {
	v043FastRetries(t)

	t.Run("exhausted truncated reasoning-only SSE retries and exits 1 with no empty assistant msg", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"partial thought without finish\"}}]}\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Abrupt EOF: no content, no tool_calls, no finish_reason, no [DONE].
		}))
		defer srv.Close()
		configureProfile(t, srv.URL, "mock-model")

		code, stdout, stderr := runHeadlessCLI(t, []string{"-C", ws, "-p", "explain this"})
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 (stdout=%q stderr=%q)", code, stdout, stderr)
		}
		if stdout != "" {
			t.Fatalf("stdout = %q, want empty on truncated SSE failure", stdout)
		}
		if !strings.Contains(stderr, model.ErrTruncatedStream.Error()) {
			t.Fatalf("stderr = %q, want %q", stderr, model.ErrTruncatedStream.Error())
		}
		if got := int(attempts.Load()); got != model.DefaultMaxRetries+1 {
			t.Fatalf("attempts = %d, want %d (initial + %d retries)", got, model.DefaultMaxRetries+1, model.DefaultMaxRetries)
		}

		st, err := store.Open()
		if err != nil {
			t.Fatal(err)
		}
		sessions, err := st.List()
		if err != nil || len(sessions) != 1 {
			t.Fatalf("sessions = %+v, err=%v", sessions, err)
		}
		msgs, err := st.LoadMessages(sessions[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			if m.Role == "assistant" {
				t.Fatalf("unexpected saved assistant message after truncated stream: %+v", m)
			}
		}
	})

	t.Run("truncated SSE retries and succeeds when subsequent attempt completes", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if attempts.Add(1) <= 2 {
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"leaked-draft\"}}]}\n\n")
				return
			}
			v043SSEWithUsage("final answer", "", nil)(w, r)
		}))
		defer srv.Close()
		configureProfile(t, srv.URL, "mock-model")

		code, stdout, stderr := runHeadlessCLI(t, []string{"-C", ws, "-p", "hello"})
		if code != 0 || stdout != "final answer\n" {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		if attempts.Load() != 3 {
			t.Fatalf("attempts = %d, want 3", attempts.Load())
		}
		if strings.Contains(stderr, "leaked-draft") || strings.Contains(stdout, "leaked-draft") {
			t.Fatalf("partial thinking from truncated attempts leaked: stdout=%q stderr=%q", stdout, stderr)
		}
	})
}

func TestV043CustomAgentsDiscoveryActivationResetAndSwarm(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	v043WriteFile(t, filepath.Join(ws, ".lyon", "agents", "planner.md"),
		"---\nname: planner\ndescription: Architecture planner\nmode: readonly\neffort: high\n---\nLYON_PLANNER_PROMPT\n")
	v043WriteFile(t, filepath.Join(ws, ".lyon-business", "agents", "coder.md"),
		"---\nname: coder\ndescription: Careful coder\nmode: auto\neffort: medium\n---\nLYON_BUSINESS_CODER_PROMPT\n")

	var mu sync.Mutex
	var reqBodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		reqBodies = append(reqBodies, body)
		mu.Unlock()
		v043SSEWithUsage("turn ok", "", nil)(w, r)
	}))
	defer srv.Close()
	configureProfile(t, srv.URL, "mock-model")

	// Start with --effort low, test missing agent, activate planner, bare /agents marks * planner,
	// run turn (check system prompt + effort=high), switch to coder, reset with /agents off (restores low),
	// run turn (no custom override + effort=low), and run /swarm.
	script := "/agents missing\n" +
		"/agents planner\n" +
		"/agents\n" +
		"plan task\n" +
		"/agents coder\n" +
		"code task\n" +
		"/agents off\n" +
		"normal task\n" +
		"/swarm verify release\n" +
		"/exit\n"

	code, out, stderr := v043NonTTYRun(t, []string{"-C", ws, "--effort", "low"}, script)
	if code != 0 {
		t.Fatalf("code=%d stderr=%q\n%s", code, stderr, out)
	}
	for _, want := range []string{
		`agent "missing" not found`,
		"coder",
		"planner",
		i18n.T("en", "agent_switched", "planner"),
		"* planner",
		".lyon/agents",
		".lyon-business/agents",
		i18n.T("en", "agent_switched", "coder"),
		i18n.T("en", "agent_reset"),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}

	mu.Lock()
	bodies := append([]map[string]any(nil), reqBodies...)
	mu.Unlock()
	if len(bodies) != 4 {
		t.Fatalf("chat calls = %d, want 4", len(bodies))
	}

	sysOf := func(b map[string]any) string {
		msgs, _ := b["messages"].([]any)
		if len(msgs) == 0 {
			return ""
		}
		m, _ := msgs[0].(map[string]any)
		s, _ := m["content"].(string)
		return s
	}
	userLast := func(b map[string]any) string {
		msgs, _ := b["messages"].([]any)
		if len(msgs) == 0 {
			return ""
		}
		m, _ := msgs[len(msgs)-1].(map[string]any)
		s, _ := m["content"].(string)
		return s
	}

	if !strings.Contains(sysOf(bodies[0]), "LYON_PLANNER_PROMPT") || bodies[0]["reasoning_effort"] != "high" {
		t.Fatalf("turn 0 planner activation failed: effort=%v sys=%s", bodies[0]["reasoning_effort"], sysOf(bodies[0]))
	}
	if !strings.Contains(sysOf(bodies[1]), "LYON_BUSINESS_CODER_PROMPT") || bodies[1]["reasoning_effort"] != "medium" {
		t.Fatalf("turn 1 coder activation failed: effort=%v sys=%s", bodies[1]["reasoning_effort"], sysOf(bodies[1]))
	}
	if strings.Contains(sysOf(bodies[2]), "LYON_BUSINESS_CODER_PROMPT") || strings.Contains(sysOf(bodies[2]), "LYON_PLANNER_PROMPT") || bodies[2]["reasoning_effort"] != "low" {
		t.Fatalf("turn 2 /agents off restore failed: effort=%v sys=%s", bodies[2]["reasoning_effort"], sysOf(bodies[2]))
	}
	swarmPrompt := userLast(bodies[3])
	if strings.Contains(swarmPrompt, `"verifier"`) || strings.Contains(swarmPrompt, "agent: verifier") {
		t.Fatalf("swarm prompt referenced nonexistent verifier: %s", swarmPrompt)
	}
	if !strings.Contains(swarmPrompt, "coder") || !strings.Contains(swarmPrompt, "planner") {
		t.Fatalf("swarm prompt did not mention loaded agents: %s", swarmPrompt)
	}

	// Verify bare /agents in TTY activates selected agent and allows resetting via selector.
	// Items: [coder, planner, Done] -> Down + Enter activates planner -> bare /agents -> Down (Reset) + Enter resets.
	ttyScript := "/agents\r\x1b[B\r/agents\r\x1b[B\r/exit\r"
	ttyCode, ttyOut, ttyErr := runInteractiveCLI(t, []string{"-C", ws}, ttyScript)
	if ttyCode != 0 {
		t.Fatalf("TTY bare /agents code=%d stderr=%q\n%s", ttyCode, ttyErr, ttyOut)
	}
	if !strings.Contains(ttyOut, i18n.T("en", "agent_switched", "planner")) || !strings.Contains(ttyOut, i18n.T("en", "agent_reset")) {
		t.Fatalf("TTY bare /agents selector did not activate & reset:\n%s", ttyOut)
	}
}

func TestV043NewSlashCommands(t *testing.T) {
	t.Run("btw rename handoff timeline context usage add-dir boost review", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		ws, _, _ := setupEnv(t, "en")
		v043InitGit(t, ws)
		extraDir := t.TempDir()
		relSub := filepath.Join(ws, "relsub")
		if err := os.MkdirAll(relSub, 0o700); err != nil {
			t.Fatal(err)
		}
		v043WriteFile(t, filepath.Join(ws, "main.go"), "package main\n\nfunc main() { println(\"changed\") }\n")
		v043WriteFile(t, filepath.Join(ws, ".lyon-business", "skills", "demo", "SKILL.md"), "---\nname: demo\ndescription: demo skill\n---\nSkill body.\n")
		v043WriteFile(t, filepath.Join(ws, ".lyon-business", "agents", "helper.md"), "---\nname: helper\ndescription: Helper\n---\nHelp.\n")

		var mu sync.Mutex
		var bodies []map[string]any
		var call atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			switch call.Add(1) {
			case 1:
				v043SSEWithUsage("first main reply", "", &model.Usage{PromptTokens: 40, CompletionTokens: 10, TotalTokens: 50})(w, r)
			case 2:
				v043SSEWithUsage("side answer from btw", "", nil)(w, r)
			case 3:
				v043SSEWithUsage("model handoff summary", "", nil)(w, r)
			case 4:
				v043SSEWithUsage("after add-dir and boost", "", &model.Usage{PromptTokens: 60, CompletionTokens: 15, TotalTokens: 75})(w, r)
			default:
				v043SSEWithUsage("review looks good", "", nil)(w, r)
			}
		}))
		defer srv.Close()
		configureProfile(t, srv.URL, "mock-model")

		script := "initial question\n" +
			"/btw quick side question\n" +
			"/rename Custom Title\n" +
			"/handoff finish release\n" +
			"/add-dir " + extraDir + " @docs\n" +
			"/add-dir relsub\n" +
			"/add-dir\n" +
			"/boost on\n" +
			"after changes\n" +
			"/boost off\n" +
			"/context\n" +
			"/usage\n" +
			"/timeline\n" +
			"/add-dir remove @relsub\n" +
			"/add-dir clear\n" +
			"/review main.go\n" +
			"/exit\n"

		code, out, stderr := v043NonTTYRun(t, []string{"-C", ws, "--effort", "low"}, script)
		if code != 0 {
			t.Fatalf("code=%d stderr=%q\n%s", code, stderr, out)
		}

		for _, want := range []string{
			"first main reply",
			"side answer from btw",
			i18n.T("en", "rename_saved", "Custom Title"),
			i18n.T("en", "handoff_title"),
			"model handoff summary",
			i18n.T("en", "add_dir_added", fmt.Sprintf("@docs (%s)", extraDir)),
			i18n.T("en", "add_dir_added", fmt.Sprintf("@relsub (%s)", relSub)),
			"- @docs: " + extraDir,
			i18n.T("en", "boost_enabled"),
			"after add-dir and boost",
			i18n.T("en", "boost_disabled"),
			i18n.T("en", "context_title"),
			"Skills (1):",
			"Agents (1):",
			"Extra dirs (2):",
			fmt.Sprintf("/ %d tokens", agent.DefaultAutoCompactTokens),
			i18n.T("en", "usage_title"),
			"Prompt tokens:     100",
			"Completion tokens: 25",
			"Total tokens:      125",
			i18n.T("en", "timeline_title"),
			"Turn 1 · user: initial question",
			"Removed extra directory: @relsub",
			"Cleared all extra directories.",
			"review looks good",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}

		// Verify store title, usage, and non-pollution from /btw & /handoff.
		st, err := store.Open()
		if err != nil {
			t.Fatal(err)
		}
		list, err := st.List()
		if err != nil || len(list) != 1 {
			t.Fatalf("sessions = %+v, err=%v", list, err)
		}
		if list[0].Title != "Custom Title" {
			t.Errorf("saved title = %q, want Custom Title", list[0].Title)
		}
		if list[0].TotalUsage == nil || list[0].TotalUsage.TotalTokens != 125 {
			t.Errorf("saved TotalUsage = %+v, want 125", list[0].TotalUsage)
		}
		msgs, err := st.LoadMessages(list[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			if strings.Contains(m.Content, "quick side question") || strings.Contains(m.Content, "side answer from btw") || strings.Contains(m.Content, "model handoff summary") {
				t.Fatalf("/btw or /handoff polluted stored messages: %+v", m)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 5 {
			t.Fatalf("chat calls = %d, want 5", len(bodies))
		}
		// Turn 4 (call index 3): after /add-dir and /boost on.
		// On non-Responses Chat models, /boost preserves current reasoning_effort to protect Prompt Cache.
		turn4Msgs, _ := bodies[3]["messages"].([]any)
		turn4JSON, _ := json.Marshal(turn4Msgs)
		if strings.Contains(string(turn4JSON), "quick side question") || strings.Contains(string(turn4JSON), "side answer from btw") {
			t.Fatalf("/btw leaked into next turn messages: %s", turn4JSON)
		}
		if !strings.Contains(string(turn4JSON), "@docs: "+extraDir) {
			t.Fatalf("extra dir @docs missing from system prompt: %s", turn4JSON)
		}
		if bodies[3]["reasoning_effort"] != "low" {
			t.Fatalf("boost on Chat model should preserve effort=low for Prompt Cache, got %v", bodies[3]["reasoning_effort"])
		}
		// Turn 5 (call index 4): /review after /boost off (restored to low) and git diff included.
		if bodies[4]["reasoning_effort"] != "low" {
			t.Fatalf("/boost off did not restore reasoning_effort to low: %v", bodies[4]["reasoning_effort"])
		}
		reviewMsgs, _ := bodies[4]["messages"].([]any)
		reviewJSON, _ := json.Marshal(reviewMsgs)
		if !strings.Contains(string(reviewJSON), "println") || !strings.Contains(string(reviewJSON), "main.go") {
			t.Fatalf("/review prompt missing git diff of main.go: %s", reviewJSON)
		}
	})

	t.Run("boost preserves MaxStepOverride and handoff deterministic fallback without model", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		v043InitGit(t, ws)
		var out bytes.Buffer
		eng := &agent.Engine{
			Workspace:       ws,
			Lang:            "en",
			ReasoningEffort: "low",
			MaxStepOverride: 16,
			Messages: []model.Message{
				{Role: "user", Content: "build parser"},
				{Role: "assistant", Content: "done parser", LyonElapsedMS: 1500, ToolCalls: []model.ToolCall{
					{ID: "tc1", Type: "function", Function: model.FunctionCall{Name: "shell", Arguments: `{"command":"echo a && b"}`}},
				}},
			},
		}
		a := &app{
			stdout:    &out,
			stderr:    io.Discard,
			lang:      "en",
			workspace: ws,
			engine:    eng,
			registry:  tools.NewDefaultRegistry(),
			signals:   &turnSignalState{},
			agents:    []agents.AgentDef{{Name: "alpha", Description: "d"}},
		}

		// Default /boost preserves effort="low" on non-Responses models while raising MaxStepOverride.
		if err := a.cmdBoost(""); err != nil {
			t.Fatal(err)
		}
		if eng.CurrentReasoningEffort() != "low" || eng.MaxStepOverride != agent.MaxSteps {
			t.Fatalf("cache-safe boost on: effort=%q maxSteps=%d", eng.CurrentReasoningEffort(), eng.MaxStepOverride)
		}
		// Explicit --effort high overrides effort and warns about Prompt Cache; second /boost on must not overwrite saved preBoostEffort/preBoostMaxSteps.
		if err := a.cmdBoost("on --effort high"); err != nil {
			t.Fatal(err)
		}
		if eng.CurrentReasoningEffort() != "high" || eng.MaxStepOverride != agent.MaxSteps {
			t.Fatalf("explicit boost --effort high: effort=%q maxSteps=%d", eng.CurrentReasoningEffort(), eng.MaxStepOverride)
		}
		if err := a.cmdBoost("off"); err != nil {
			t.Fatal(err)
		}
		if eng.CurrentReasoningEffort() != "low" || eng.MaxStepOverride != 16 {
			t.Fatalf("boost off did not restore: effort=%q maxSteps=%d", eng.CurrentReasoningEffort(), eng.MaxStepOverride)
		}

		if err := a.cmdHandoff(""); err != nil {
			t.Fatal(err)
		}
		if err := a.cmdTimeline(); err != nil {
			t.Fatal(err)
		}
		if err := a.cmdReview(""); err != nil {
			t.Fatal(err)
		}
		got := out.String()
		for _, want := range []string{
			i18n.T("en", "handoff_title"),
			ws,
			"build parser",
			"1.5s",
			`echo a && b`,
			i18n.T("en", "no_model_hint"),
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in:\n%s", want, got)
			}
		}
		if strings.Contains(got, `\u0026`) {
			t.Fatalf("timeline escaped &&: %s", got)
		}
	})

	t.Run("btw and handoff work on attached read-only peer while rename guards read-only", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		st, err := store.Open()
		if err != nil {
			t.Fatal(err)
		}
		meta, err := st.Create(ws, "mock-model", "orig")
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AppendMessage(meta.ID, model.Message{Role: "user", Content: "host turn"}); err != nil {
			t.Fatal(err)
		}
		host, err := sharing.NewHost(sharing.HostConfig{SessionID: meta.ID})
		if err != nil {
			t.Fatal(err)
		}
		defer host.Close()

		srv := newCLIChatServer(t,
			v043SSEWithUsage("peer btw ok", "", nil),
			v043SSEWithUsage("peer handoff ok", "", nil),
		)
		client := newModelClient(srv.URL(), "k", "chat", "en")
		var out bytes.Buffer
		peer := &app{
			stdout:      &out,
			stderr:      io.Discard,
			lang:        "en",
			workspace:   ws,
			store:       st,
			signals:     &turnSignalState{},
			shareClient: sharing.NewAttachClient(host.Descriptor()),
			engine: &agent.Engine{
				Client:          client,
				Store:           st,
				SessionID:       meta.ID,
				Model:           "mock-model",
				ReadOnlyHistory: true,
			},
		}
		if peer.handleSlashCommand("/rename hacked") {
			t.Fatal("unexpected exit")
		}
		if err := peer.cmdBTW("side question"); err != nil {
			t.Fatalf("peer btw: %v", err)
		}
		if err := peer.cmdHandoff("next"); err != nil {
			t.Fatalf("peer handoff: %v", err)
		}
		got := out.String()
		if !strings.Contains(got, agent.ErrReadOnlySession.Error()) {
			t.Fatalf("peer /rename should reject read-only session: %s", got)
		}
		if !strings.Contains(got, "peer btw ok") || !strings.Contains(got, "peer handoff ok") {
			t.Fatalf("peer btw/handoff missing expected output: %s", got)
		}
		loadedMeta, err := st.Get(meta.ID)
		if err != nil || loadedMeta.Title != "orig" {
			t.Fatalf("peer mutated title: %+v, err=%v", loadedMeta, err)
		}
	})
}

func TestV043ReplayAndTimelineSetEscapeHTMLFalse(t *testing.T) {
	formatted := formatReplayArgs(`{"command":"echo ok && cat <in.txt >out.txt"}`)
	if !strings.Contains(formatted, `echo ok && cat <in.txt >out.txt`) {
		t.Fatalf("formatReplayArgs lost operators: %q", formatted)
	}
	for _, escaped := range []string{`\u0026`, `\u003c`, `\u003e`} {
		if strings.Contains(formatted, escaped) {
			t.Fatalf("formatReplayArgs HTML-escaped %s: %q", escaped, formatted)
		}
	}

	var replayOut bytes.Buffer
	renderSessionReplay(&replayOut, "en", []model.Message{
		{Role: "user", Content: "run cmd"},
		{Role: "assistant", ToolCalls: []model.ToolCall{
			{ID: "c1", Type: "function", Function: model.FunctionCall{Name: "shell", Arguments: `{"command":"a && b <c >d"}`}},
		}},
		{Role: "tool", ToolCallID: "c1", Name: "shell", Content: "ok"},
	}, false, nil)
	if !strings.Contains(replayOut.String(), `a && b <c >d`) || strings.Contains(replayOut.String(), `\u0026`) {
		t.Fatalf("renderSessionReplay HTML-escaped tool args:\n%s", replayOut.String())
	}
}

func TestV043HeadlessUsageNewlineAndEffortFlag(t *testing.T) {
	t.Run("headless writes leading newline before usage line on stderr", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		srv := newCLIChatServer(t, v043SSEWithUsage("answer", "", &model.Usage{
			PromptTokens:     10,
			CompletionTokens: 5,
			TotalTokens:      15,
		}))
		configureProfile(t, srv.URL(), "mock-model")

		var combined bytes.Buffer
		var mu sync.Mutex
		syncCombined := &lockedWriter{mu: &mu, w: &combined}
		var stdout, stderr bytes.Buffer
		term := ui.NewTerminal(strings.NewReader(""), io.Discard, ^uintptr(0), ^uintptr(0))
		code := Run([]string{"-C", ws, "-p", "hi"}, term, io.MultiWriter(&stdout, syncCombined), io.MultiWriter(&stderr, syncCombined))
		if code != 0 {
			t.Fatalf("code=%d stderr=%q", code, stderr.String())
		}
		if stdout.String() != "answer\n" {
			t.Fatalf("stdout = %q, want %q", stdout.String(), "answer\n")
		}
		st, err := store.Open()
		if err != nil {
			t.Fatal(err)
		}
		sessions, err := st.List()
		if err != nil {
			t.Fatal(err)
		}
		if len(sessions) != 1 || sessions[0].ID == "" {
			t.Fatalf("want one new session with a nonempty ID, got %+v", sessions)
		}
		id := sessions[0].ID
		wantStderr := fmt.Sprintf("Session ID: %s · Resume: lyon-business --resume %s -p \"continue\"\n\n⛁ Tokens: 10 prompt, 5 completion, 15 total\n", id, id)
		if got := stderr.String(); got != wantStderr {
			t.Fatalf("stderr = %q, want %q", got, wantStderr)
		}
		if strings.Contains(combined.String(), "answer⛁") {
			t.Fatalf("combined terminal stream collided stdout and usage: %q", combined.String())
		}
	})

	t.Run("--effort flag validates invalid values with exit 2 and sends valid levels", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		code, _, stderr := runHeadlessCLI(t, []string{"--effort", "bogus", "-C", ws, "-p", "hi"})
		if code != 2 || !strings.Contains(stderr, "invalid reasoning effort") {
			t.Fatalf("invalid --effort code=%d stderr=%q", code, stderr)
		}

		srv := newCLIChatServer(t,
			v043SSEWithUsage("ok1", "", nil),
			v043SSEWithUsage("ok2", "", nil),
		)
		configureProfile(t, srv.URL(), "mock-model")

		code, out, stderr := runHeadlessCLI(t, []string{"--effort", "med", "-C", ws, "-p", "hi"})
		if code != 0 || out != "ok1\n" {
			t.Fatalf("valid --effort med failed: code=%d out=%q stderr=%q", code, out, stderr)
		}
		if srv.bodies[0]["reasoning_effort"] != "medium" {
			t.Fatalf("reasoning_effort = %v, want medium", srv.bodies[0]["reasoning_effort"])
		}

		code, out, stderr = runHeadlessCLI(t, []string{"--effort", "off", "-C", ws, "-p", "hi"})
		if code != 0 || out != "ok2\n" {
			t.Fatalf("valid --effort off failed: code=%d out=%q stderr=%q", code, out, stderr)
		}
		if _, has := srv.bodies[1]["reasoning_effort"]; has {
			t.Fatalf("off/none should omit reasoning_effort on wire: %+v", srv.bodies[1])
		}

		helpCode, helpOut, _ := runHeadlessCLI(t, []string{"--help"})
		if helpCode != 0 {
			t.Fatalf("--help exit=%d", helpCode)
		}
		for _, want := range []string{"--effort <none|low|medium|high>", "/btw", "/rename", "/handoff", "/timeline", "/context", "/usage", "/add-dir", "/boost", "/review"} {
			if !strings.Contains(helpOut, want) {
				t.Errorf("--help missing %q:\n%s", want, helpOut)
			}
		}
	})
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestV043ModeSinglePrefixModelsEscCancelAndTakeoverTokenSync(t *testing.T) {
	t.Run("/mode has single prefix without duplicate auto or plan", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		code, out, stderr := v043NonTTYRun(t, []string{"-C", ws}, "/mode\n2\n/exit\n")
		if code != 0 {
			t.Fatalf("code=%d stderr=%q\n%s", code, stderr, out)
		}
		for _, want := range []string{
			"1. auto — normal execution (permissions apply)",
			"2. plan — read-only planning (blocks write & shell)",
			"Mode switched to: plan",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in /mode output:\n%s", want, out)
			}
		}
		if strings.Contains(out, "auto — auto") || strings.Contains(out, "plan — plan") {
			t.Fatalf("duplicate prefix in /mode output:\n%s", out)
		}
	})

	t.Run("/models discovery and refresh Esc cancel leaks zero keys to subsequent prompt", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			cached bool
			cmd    string
		}{
			{name: "discoverModels", cached: false, cmd: "/models\r"},
			{name: "cmdModelsRefresh", cached: true, cmd: "/models refresh\r"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ws, _, _ := setupEnv(t, "en")
				started := make(chan struct{}, 1)
				canceled := make(chan struct{}, 1)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/models" {
						http.NotFound(w, r)
						return
					}
					select {
					case started <- struct{}{}:
					default:
					}
					<-r.Context().Done()
					select {
					case canceled <- struct{}{}:
					default:
					}
				}))
				defer srv.Close()
				configureProfile(t, srv.URL, "mock-model")
				if tc.cached {
					if _, err := config.MergeEndpointModels(srv.URL, "custom", "test", []config.CachedModelInfo{{ID: "mock-model"}}); err != nil {
						t.Fatal(err)
					}
				}

				pr, pw := io.Pipe()
				t.Cleanup(func() { _ = pw.Close() })
				out := newV043SyncBuffer()
				var stderr bytes.Buffer
				term := ui.NewTestTerminal(pr, out, 100, 30, false)
				done := make(chan int, 1)
				go func() {
					done <- Run([]string{"-C", ws}, term, out, &stderr)
				}()

				select {
				case <-out.ready:
				case <-time.After(5 * time.Second):
					t.Fatal("initial prompt did not appear")
				}

				beforePrompts := out.promptCount.Load()
				if _, err := io.WriteString(pw, tc.cmd); err != nil {
					t.Fatal(err)
				}
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("model fetch did not reach server")
				}

				if _, err := io.WriteString(pw, "\x1b"); err != nil {
					t.Fatal(err)
				}
				select {
				case <-canceled:
				case <-time.After(5 * time.Second):
					t.Fatal("Esc did not cancel model fetch request")
				}

				deadline := time.Now().Add(5 * time.Second)
				for !strings.Contains(out.String(), i18n.T("en", "cancelled")) || out.promptCount.Load() <= beforePrompts {
					if time.Now().After(deadline) {
						t.Fatalf("did not return to prompt after Esc cancel:\n%s", out.String())
					}
					time.Sleep(10 * time.Millisecond)
				}

				if _, err := io.WriteString(pw, "/status\r/exit\r"); err != nil {
					t.Fatal(err)
				}
				_ = pw.Close()

				select {
				case code := <-done:
					if code != 0 {
						t.Fatalf("exit=%d stderr=%q\n%s", code, stderr.String(), out.String())
					}
				case <-time.After(5 * time.Second):
					t.Fatal("session did not exit")
				}

				got := out.String()
				plain := ui.StripANSI(got)
				if strings.Contains(got, "Unknown command") || strings.Contains(plain, "\x1b") {
					t.Fatalf("escaped key leaked into prompt or output:\n%q", plain)
				}
				if !strings.Contains(plain, "lyon-business> /status\n") {
					t.Fatalf("subsequent /status prompt was disrupted after Esc:\n%s", plain)
				}
				if !strings.Contains(got, "Model: mock-model") || !strings.Contains(got, i18n.T("en", "goodbye")) {
					t.Fatalf("post-cancel /status or /exit missing:\n%s", got)
				}
			})
		}
	})

	t.Run("Host takeover preserves accumulated tokens in /status, /usage, and resume", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		var turn atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.NotFound(w, r)
				return
			}
			switch turn.Add(1) {
			case 1:
				v043SSEWithUsage("host reply 1", "", &model.Usage{
					PromptTokens:     120,
					CompletionTokens: 30,
					TotalTokens:      150,
				})(w, r)
			default:
				v043SSEWithUsage("takeover reply 2", "", &model.Usage{
					PromptTokens:     80,
					CompletionTokens: 20,
					TotalTokens:      100,
				})(w, r)
			}
		}))
		defer srv.Close()
		configureProfile(t, srv.URL+"/v1", "mock-model")

		st, err := store.Open()
		if err != nil {
			t.Fatal(err)
		}
		meta, err := st.Create(ws, "mock-model", "usage-sync")
		if err != nil {
			t.Fatal(err)
		}

		hostPr, hostPw := io.Pipe()
		t.Cleanup(func() { _ = hostPw.Close() })
		hostOut := newV043SyncBuffer()
		var hostErr bytes.Buffer
		hostDone := make(chan int, 1)
		go func() {
			hostDone <- Run([]string{"-C", ws, "-r", meta.ID}, ui.NewTestTerminal(hostPr, hostOut, 100, 30, false), hostOut, &hostErr)
		}()
		select {
		case <-hostOut.ready:
		case <-time.After(5 * time.Second):
			t.Fatal("host did not start")
		}

		if _, err := io.WriteString(hostPw, "turn one\r"); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(hostOut.String(), "host reply 1") {
			if time.Now().After(deadline) {
				t.Fatalf("host turn 1 failed:\n%s", hostOut.String())
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Attach peer after Host has accumulated 120/30/150 tokens.
		clientPr, clientPw := io.Pipe()
		t.Cleanup(func() { _ = clientPw.Close() })
		clientOut := newV043SyncBuffer()
		var clientErr bytes.Buffer
		clientDone := make(chan int, 1)
		go func() {
			clientDone <- Run([]string{"-C", ws, "-r", meta.ID}, ui.NewTestTerminal(clientPr, clientOut, 100, 30, false), clientOut, &clientErr)
		}()
		deadline = time.Now().Add(5 * time.Second)
		for !strings.Contains(clientOut.String(), "Attached to live session "+meta.ID) {
			if time.Now().After(deadline) {
				t.Fatalf("client did not attach:\n%s", clientOut.String())
			}
			time.Sleep(10 * time.Millisecond)
		}

		if _, err := io.WriteString(clientPw, "/status\r"); err != nil {
			t.Fatal(err)
		}
		deadline = time.Now().Add(5 * time.Second)
		for !strings.Contains(clientOut.String(), "Tokens: 120 prompt, 30 completion, 150 total") {
			if time.Now().After(deadline) {
				t.Fatalf("attached client /status missing host tokens:\n%s", clientOut.String())
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Host exits -> client takes over as Host and must preserve exact 120/30/150 tokens.
		if _, err := io.WriteString(hostPw, "/exit\r"); err != nil {
			t.Fatal(err)
		}
		_ = hostPw.Close()
		if code := <-hostDone; code != 0 {
			t.Fatalf("host exit=%d stderr=%q", code, hostErr.String())
		}

		deadline = time.Now().Add(5 * time.Second)
		for !strings.Contains(clientOut.String(), "took over as host") {
			if time.Now().After(deadline) {
				t.Fatalf("client did not take over:\n%s", clientOut.String())
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Check /status and /usage right after takeover (before running another turn).
		if _, err := io.WriteString(clientPw, "/status\r/usage\r"); err != nil {
			t.Fatal(err)
		}
		deadline = time.Now().Add(5 * time.Second)
		for strings.Count(clientOut.String(), "Tokens: 120 prompt, 30 completion, 150 total") < 2 ||
			!strings.Contains(clientOut.String(), "Total tokens:      150") {
			if time.Now().After(deadline) {
				t.Fatalf("post-takeover /status or /usage lost prior tokens:\n%s", clientOut.String())
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Run turn 2 as new Host (+80/+20/+100 -> 200/50/250) then check /status and exit.
		if _, err := io.WriteString(clientPw, "turn two\r/status\r/exit\r"); err != nil {
			t.Fatal(err)
		}
		_ = clientPw.Close()
		select {
		case code := <-clientDone:
			if code != 0 {
				t.Fatalf("client exit=%d stderr=%q\n%s", code, clientErr.String(), clientOut.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("takeover host did not exit")
		}
		if !strings.Contains(clientOut.String(), "Tokens: 200 prompt, 50 completion, 250 total") {
			t.Fatalf("new host did not accumulate tokens accurately:\n%s", clientOut.String())
		}

		// Resume session fresh with -r -> store TotalUsage must restore 200/50/250!
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "-r", meta.ID}, "/status\r/usage\r/exit\r")
		if code != 0 {
			t.Fatalf("resume exit=%d stderr=%q\n%s", code, stderr, out)
		}
		if !strings.Contains(out, "Tokens: 200 prompt, 50 completion, 250 total") || !strings.Contains(out, "Total tokens:      250") {
			t.Fatalf("resumed session did not restore TotalUsage:\n%s", out)
		}
	})
}
