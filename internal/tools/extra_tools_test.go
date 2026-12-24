package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/permissions"
)

func TestWebSearchTool(t *testing.T) {
	ctx := context.Background()
	env, _ := newTestEnv(t)

	clearSearchEnv := func(t *testing.T) {
		t.Helper()
		t.Setenv("TAVILY_API_KEY", "")
		t.Setenv("BRAVE_API_KEY", "")
		t.Setenv("SEARXNG_URL", "")
	}

	t.Run("MetadataAndValidation", func(t *testing.T) {
		clearSearchEnv(t)
		tool := &WebSearchTool{}
		if tool.Name() != "web_search" {
			t.Errorf("Name() = %q, want web_search", tool.Name())
		}
		if tool.Capability() != permissions.CapWeb {
			t.Errorf("Capability() = %v, want CapWeb", tool.Capability())
		}
		if _, err := tool.Execute(ctx, mustJSON(t, map[string]any{"query": "   "}), env); err == nil {
			t.Errorf("expected error for empty query")
		}
		if _, err := tool.Execute(ctx, json.RawMessage(`{invalid`), env); err == nil {
			t.Errorf("expected error for invalid JSON")
		}
	})

	t.Run("DuckDuckGoHTMLParsing", func(t *testing.T) {
		clearSearchEnv(t)
		var seenQuery string
		ddgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenQuery = r.URL.Query().Get("q")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, "%s", `<!doctype html>
<html><body>
<div class="result">
  <a class="result__a" href="/l/?kh=-1&amp;uddg=https%3A%2F%2Fexample.org%2Fdocs%3Fa%3D1%26b%3D2">Go <b>Documentation</b> &amp; Guide</a>
  <a class="result__snippet" href="#">Official <em>Go</em> language docs &amp; tutorials.</a>
</div>
<div class="result">
  <a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fpkg.go.dev%2Fstd">Standard Library</a>
  <div class="result__snippet">Browse Go standard library packages.</div>
</div>
<div class="result">
  <a class="result__a" href="https://golang.example.net/blog">Release Notes</a>
  <div class="result__snippet">Latest release highlights.</div>
</div>
</body></html>`)
		}))
		defer ddgSrv.Close()

		tool := &WebSearchTool{
			DuckDuckGoEndpoint:  ddgSrv.URL,
			AllowPrivateForTest: true,
		}
		out, err := tool.Execute(ctx, mustJSON(t, map[string]any{
			"query":       "golang docs",
			"max_results": 2,
		}), env)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if seenQuery != "golang docs" {
			t.Errorf("seenQuery = %q, want %q", seenQuery, "golang docs")
		}
		if !strings.Contains(out, "[source: duckduckgo]") {
			t.Errorf("expected duckduckgo source header:\n%s", out)
		}
		if !strings.Contains(out, "1. Go Documentation & Guide\n   URL: https://example.org/docs?a=1&b=2\n   Snippet: Official Go language docs & tutorials.") {
			t.Errorf("missing decoded first result:\n%s", out)
		}
		if !strings.Contains(out, "2. Standard Library\n   URL: https://pkg.go.dev/std\n   Snippet: Browse Go standard library packages.") {
			t.Errorf("missing decoded second result:\n%s", out)
		}
		if strings.Contains(out, "Release Notes") {
			t.Errorf("max_results=2 should omit third result:\n%s", out)
		}
	})

	t.Run("FailoverOn503ToWikipedia", func(t *testing.T) {
		clearSearchEnv(t)
		ddgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		}))
		defer ddgSrv.Close()

		wikiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("action") != "opensearch" {
				t.Errorf("unexpected wikipedia action: %q", r.URL.Query().Get("action"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[
				"Go",
				["Go (programming language)"],
				["Statically typed, compiled programming language."],
				["https://en.wikipedia.org/wiki/Go_(programming_language)"]
			]`)
		}))
		defer wikiSrv.Close()

		tool := &WebSearchTool{
			DuckDuckGoEndpoint:  ddgSrv.URL,
			WikipediaEndpoint:   wikiSrv.URL,
			AllowPrivateForTest: true,
		}
		out, err := tool.Execute(ctx, mustJSON(t, map[string]any{
			"query": "Go",
		}), env)
		if err != nil {
			t.Fatalf("Execute failover: %v", err)
		}
		if !strings.Contains(out, "[source: wikipedia]") {
			t.Errorf("expected wikipedia fallback source:\n%s", out)
		}
		if !strings.Contains(out, "Go (programming language)") || !strings.Contains(out, "https://en.wikipedia.org/wiki/Go_(programming_language)") {
			t.Errorf("unexpected wikipedia output:\n%s", out)
		}
	})

	t.Run("FailoverOnTimeoutToWikipedia", func(t *testing.T) {
		clearSearchEnv(t)
		release := make(chan struct{})
		defer close(release)

		ddgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			case <-time.After(2 * time.Second):
			}
		}))
		defer ddgSrv.Close()

		wikiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[
				"Concurrency",
				["Concurrent computing"],
				["Form of computing with overlapping time periods."],
				["https://en.wikipedia.org/wiki/Concurrent_computing"]
			]`)
		}))
		defer wikiSrv.Close()

		tool := &WebSearchTool{
			DuckDuckGoEndpoint:  ddgSrv.URL,
			WikipediaEndpoint:   wikiSrv.URL,
			SourceTimeout:       50 * time.Millisecond,
			AllowPrivateForTest: true,
		}
		start := time.Now()
		out, err := tool.Execute(ctx, mustJSON(t, map[string]any{
			"query": "Concurrency",
		}), env)
		if err != nil {
			t.Fatalf("Execute timeout failover: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Errorf("failover took too long (%v), expected fast SourceTimeout", elapsed)
		}
		if !strings.Contains(out, "[source: wikipedia]") || !strings.Contains(out, "Concurrent computing") {
			t.Errorf("unexpected timeout fallback output:\n%s", out)
		}
	})

	t.Run("OptionalTavilyProvider", func(t *testing.T) {
		clearSearchEnv(t)
		t.Setenv("TAVILY_API_KEY", "test-tavily-token")

		tavilySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				t.Errorf("method = %s, want POST", r.Method)
			}
			var req struct {
				APIKey     string `json:"api_key"`
				Query      string `json:"query"`
				MaxResults int    `json:"max_results"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode tavily request: %v", err)
			}
			if req.APIKey != "test-tavily-token" || req.Query != "lyon-business" || req.MaxResults != 3 {
				t.Errorf("unexpected tavily payload: %+v", req)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"results":[{"title":"Tavily Hit","url":"https://example.com/tavily","content":"Tavily snippet"}]}`)
		}))
		defer tavilySrv.Close()

		tool := &WebSearchTool{
			TavilyEndpoint:      tavilySrv.URL,
			AllowPrivateForTest: true,
		}
		out, err := tool.Execute(ctx, mustJSON(t, map[string]any{
			"query":       "lyon-business",
			"max_results": 3,
		}), env)
		if err != nil {
			t.Fatalf("Execute tavily: %v", err)
		}
		if !strings.Contains(out, "[source: tavily]") || !strings.Contains(out, "Tavily Hit") || !strings.Contains(out, "Tavily snippet") {
			t.Errorf("unexpected tavily output:\n%s", out)
		}
	})

	t.Run("OptionalBraveProvider", func(t *testing.T) {
		clearSearchEnv(t)
		t.Setenv("BRAVE_API_KEY", "test-brave-token")

		braveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("X-Subscription-Token"); got != "test-brave-token" {
				t.Errorf("X-Subscription-Token = %q, want test-brave-token", got)
			}
			if r.URL.Query().Get("q") != "search query" || r.URL.Query().Get("count") != "4" {
				t.Errorf("unexpected brave query: %s", r.URL.RawQuery)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"web":{"results":[{"title":"Brave Hit","url":"https://example.com/brave","description":"Brave desc"}]}}`)
		}))
		defer braveSrv.Close()

		tool := &WebSearchTool{
			BraveEndpoint:       braveSrv.URL,
			AllowPrivateForTest: true,
		}
		out, err := tool.Execute(ctx, mustJSON(t, map[string]any{
			"query":       "search query",
			"max_results": 4,
		}), env)
		if err != nil {
			t.Fatalf("Execute brave: %v", err)
		}
		if !strings.Contains(out, "[source: brave]") || !strings.Contains(out, "Brave Hit") || !strings.Contains(out, "Brave desc") {
			t.Errorf("unexpected brave output:\n%s", out)
		}
	})

	t.Run("OptionalSearxngProvider", func(t *testing.T) {
		clearSearchEnv(t)
		searxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/search" {
				t.Errorf("path = %q, want /search", r.URL.Path)
			}
			if r.URL.Query().Get("q") != "local search" || r.URL.Query().Get("format") != "json" {
				t.Errorf("unexpected searxng query: %s", r.URL.RawQuery)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"results":[
				{"title":"SX One","url":"https://example.com/sx1","content":"First snippet"},
				{"title":"SX Two","url":"https://example.com/sx2","content":"Second snippet"}
			]}`)
		}))
		defer searxSrv.Close()

		t.Setenv("SEARXNG_URL", searxSrv.URL)
		tool := &WebSearchTool{
			AllowPrivateForTest: true,
		}
		out, err := tool.Execute(ctx, mustJSON(t, map[string]any{
			"query":       "local search",
			"max_results": 1,
		}), env)
		if err != nil {
			t.Fatalf("Execute searxng: %v", err)
		}
		if !strings.Contains(out, "[source: searxng]") || !strings.Contains(out, "SX One") {
			t.Errorf("unexpected searxng output:\n%s", out)
		}
		if strings.Contains(out, "SX Two") {
			t.Errorf("max_results=1 should cap searxng output:\n%s", out)
		}
	})

	t.Run("SSRFBlocksPrivateAndLocalSearxng", func(t *testing.T) {
		clearSearchEnv(t)

		hitServer := false
		localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitServer = true
			_, _ = fmt.Fprint(w, `{"results":[{"title":"Leak","url":"https://example.com","content":"nope"}]}`)
		}))
		defer localSrv.Close()

		strictTool := &WebSearchTool{
			DuckDuckGoEndpoint:  "https://127.0.0.1:9/ddg",
			WikipediaEndpoint:   "https://localhost:9/wiki",
			AllowPrivateForTest: false,
		}

		// Plain http://127.0.0.1 via SEARXNG_URL is blocked before dialing.
		t.Setenv("SEARXNG_URL", localSrv.URL)
		_, err := strictTool.Execute(ctx, mustJSON(t, map[string]any{"query": "ssrf"}), env)
		if err == nil {
			t.Fatalf("expected SSRF/HTTPS error for local SearXNG URL")
		}
		if hitServer {
			t.Errorf("local SearXNG server should never have been dialed")
		}
		if !strings.Contains(err.Error(), "searxng:") || !strings.Contains(err.Error(), "https://") {
			t.Errorf("unexpected error for http://127.0.0.1 SearXNG URL: %v", err)
		}

		// https://127.0.0.1 and https://localhost are blocked by checkHostSafe.
		for _, target := range []string{"https://127.0.0.1:8080", "https://localhost:8080"} {
			t.Setenv("SEARXNG_URL", target)
			_, err := strictTool.Execute(ctx, mustJSON(t, map[string]any{"query": "ssrf"}), env)
			if err == nil || !strings.Contains(err.Error(), "SSRF blocked") {
				t.Errorf("target %q: expected SSRF blocked error, got %v", target, err)
			}
		}
	})
}

func TestTodoTools(t *testing.T) {
	ctx := context.Background()
	updateTool := &UpdateTasksTool{}
	readTool := &ReadTasksTool{}

	if updateTool.Capability() != permissions.CapRead || readTool.Capability() != permissions.CapRead {
		t.Errorf("expected CapRead for update_tasks (%v) and read_tasks (%v)", updateTool.Capability(), readTool.Capability())
	}

	t.Run("EmptyAndNilStore", func(t *testing.T) {
		out, err := readTool.Execute(ctx, json.RawMessage(`{}`), &Env{})
		if err != nil || out != "(no tasks)" {
			t.Errorf("nil TodoStore read_tasks = (%q, %v), want ((no tasks), nil)", out, err)
		}
		if _, err := updateTool.Execute(ctx, mustJSON(t, map[string]any{
			"todos": []map[string]any{{"content": "a"}},
		}), &Env{}); err == nil {
			t.Errorf("expected error when env.Todos is nil")
		}
	})

	t.Run("DefaultsNormalizationAndRead", func(t *testing.T) {
		env, _ := newTestEnv(t)
		env.Todos = NewTodoStore()

		out, err := updateTool.Execute(ctx, mustJSON(t, map[string]any{
			"todos": []map[string]any{
				{"content": "First task"},
				{"id": "custom-2", "content": "Second task", "status": " IN_PROGRESS ", "priority": " HIGH "},
				{"id": "t3", "content": "Third task", "status": "completed", "priority": "low"},
				{"id": "t4", "content": "Fourth task", "status": "cancelled"},
			},
		}), env)
		if err != nil {
			t.Fatalf("update_tasks: %v", err)
		}

		expectedLines := []string{
			"[ ] task-1 (pending, medium): First task",
			"[~] custom-2 (in_progress, high): Second task",
			"[x] t3 (completed, low): Third task",
			"[-] t4 (cancelled, medium): Fourth task",
		}
		for _, want := range expectedLines {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in update output:\n%s", want, out)
			}
		}

		readOut, err := readTool.Execute(ctx, json.RawMessage(`{}`), env)
		if err != nil {
			t.Fatalf("read_tasks: %v", err)
		}
		if readOut != out {
			t.Errorf("read_tasks output mismatch:\ngot:\n%s\nwant:\n%s", readOut, out)
		}
	})

	t.Run("ValidationErrors", func(t *testing.T) {
		env, _ := newTestEnv(t)
		env.Todos = NewTodoStore()

		cases := []struct {
			name string
			arg  any
			want string
		}{
			{
				name: "empty_content",
				arg:  map[string]any{"todos": []map[string]any{{"id": "t1", "content": "   "}}},
				want: "content cannot be empty",
			},
			{
				name: "duplicate_id",
				arg: map[string]any{"todos": []map[string]any{
					{"id": "dup", "content": "one"},
					{"id": "dup", "content": "two"},
				}},
				want: "duplicate task id",
			},
			{
				name: "invalid_status",
				arg:  map[string]any{"todos": []map[string]any{{"id": "t1", "content": "one", "status": "blocked"}}},
				want: "invalid task status",
			},
			{
				name: "invalid_priority",
				arg:  map[string]any{"todos": []map[string]any{{"id": "t1", "content": "one", "priority": "urgent"}}},
				want: "invalid task priority",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := updateTool.Execute(ctx, mustJSON(t, tc.arg), env)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("got err=%v, want substring %q", err, tc.want)
				}
			})
		}
	})

	t.Run("ConcurrentAccess", func(t *testing.T) {
		env, _ := newTestEnv(t)
		env.Todos = NewTodoStore()

		var wg sync.WaitGroup
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, err := updateTool.Execute(ctx, mustJSON(t, map[string]any{
					"todos": []map[string]any{
						{"id": fmt.Sprintf("w-%d", idx), "content": fmt.Sprintf("work %d", idx), "status": "in_progress"},
					},
				}), env)
				if err != nil {
					t.Errorf("concurrent update %d: %v", idx, err)
				}
				if _, err := readTool.Execute(ctx, json.RawMessage(`{}`), env); err != nil {
					t.Errorf("concurrent read %d: %v", idx, err)
				}
			}(i)
		}
		wg.Wait()

		items := env.Todos.List()
		if len(items) != 1 {
			t.Errorf("expected final list length 1, got %d", len(items))
		}
	})
}

func TestLoadSkillTool(t *testing.T) {
	ctx := context.Background()
	tool := &LoadSkillTool{}

	if tool.Capability() != permissions.CapRead {
		t.Errorf("Capability() = %v, want CapRead", tool.Capability())
	}
	if _, err := tool.Execute(ctx, mustJSON(t, map[string]any{"name": "   "}), &Env{}); err == nil {
		t.Errorf("expected error for empty skill name")
	}

	t.Run("CallbackTakesPrecedence", func(t *testing.T) {
		var gotName string
		env := &Env{
			LoadSkill: func(name string) (string, error) {
				gotName = name
				return "Loaded from callback: " + name, nil
			},
		}
		out, err := tool.Execute(ctx, mustJSON(t, map[string]any{"name": "  deploy-check  "}), env)
		if err != nil {
			t.Fatalf("Execute callback: %v", err)
		}
		if gotName != "deploy-check" || out != "Loaded from callback: deploy-check" {
			t.Errorf("gotName=%q out=%q", gotName, out)
		}

		errEnv := &Env{
			LoadSkill: func(name string) (string, error) {
				return "", errors.New("loader failed")
			},
		}
		if _, err := tool.Execute(ctx, mustJSON(t, map[string]any{"name": "x"}), errEnv); err == nil || !strings.Contains(err.Error(), "loader failed") {
			t.Errorf("expected callback error propagation, got %v", err)
		}
	})

	t.Run("WorkspaceFallbackAndMissingListing", func(t *testing.T) {
		env, realWS := newTestEnv(t)

		// Empty workspace skills directory -> no skills available.
		_, err := tool.Execute(ctx, mustJSON(t, map[string]any{"name": "missing"}), env)
		if err == nil || !strings.Contains(err.Error(), "no skills available") {
			t.Errorf("expected no skills available error, got %v", err)
		}

		// Opt in to external .agents skill directory for this compatibility test.
		t.Setenv("LYON_EXTERNAL_SKILLS", "1")
		// Populate .lyon-business/skills/my-skill/SKILL.md and .agents/skills/helper-skill/SKILL.md.
		mySkillDir := filepath.Join(realWS, ".lyon-business", "skills", "my-skill")
		if err := os.MkdirAll(mySkillDir, 0o755); err != nil {
			t.Fatalf("mkdir my-skill: %v", err)
		}
		mySkillPath := filepath.Join(mySkillDir, "SKILL.md")
		if err := os.WriteFile(mySkillPath, []byte("# My Skill\n\nFollow these steps carefully.\n"), 0o644); err != nil {
			t.Fatalf("write my-skill: %v", err)
		}

		agentSkillDir := filepath.Join(realWS, ".agents", "skills", "helper-skill")
		if err := os.MkdirAll(agentSkillDir, 0o755); err != nil {
			t.Fatalf("mkdir helper-skill: %v", err)
		}
		if err := os.WriteFile(filepath.Join(agentSkillDir, "SKILL.md"), []byte("# Helper\n"), 0o644); err != nil {
			t.Fatalf("write helper-skill: %v", err)
		}

		out, err := tool.Execute(ctx, mustJSON(t, map[string]any{"name": "MY-SKILL"}), env)
		if err != nil {
			t.Fatalf("load_skill fallback: %v", err)
		}
		if !strings.Contains(out, "Skill: my-skill") || !strings.Contains(out, mySkillPath) || !strings.Contains(out, "Follow these steps carefully.") {
			t.Errorf("unexpected skill output:\n%s", out)
		}

		// Missing skill lists available skills sorted alphabetically.
		_, err = tool.Execute(ctx, mustJSON(t, map[string]any{"name": "unknown-skill"}), env)
		if err == nil {
			t.Fatalf("expected error for missing skill")
		}
		if !strings.Contains(err.Error(), "available: helper-skill, my-skill") {
			t.Errorf("missing skill error should list available skills, got: %v", err)
		}
	})
}

func TestMemoryTools(t *testing.T) {
	ctx := context.Background()
	rememberTool := &RememberTool{}
	recallTool := &RecallMemoryTool{}

	if rememberTool.Capability() != permissions.CapWrite {
		t.Errorf("remember capability = %v, want CapWrite", rememberTool.Capability())
	}
	if recallTool.Capability() != permissions.CapRead {
		t.Errorf("recall_memory capability = %v, want CapRead", recallTool.Capability())
	}

	t.Run("CreateUpdateSearchAndDelete", func(t *testing.T) {
		env, realWS := newTestEnv(t)

		// Empty memory file returns clean message.
		out, err := recallTool.Execute(ctx, json.RawMessage(`{}`), env)
		if err != nil || out != "(no matching memories)" {
			t.Errorf("empty recall = (%q, %v)", out, err)
		}

		// Validation errors.
		if _, err := rememberTool.Execute(ctx, mustJSON(t, map[string]any{"key": " ", "content": "abc"}), env); err == nil {
			t.Errorf("expected error for empty key")
		}
		if _, err := rememberTool.Execute(ctx, mustJSON(t, map[string]any{"key": "k1", "content": " "}), env); err == nil {
			t.Errorf("expected error for empty content")
		}

		// Create two entries.
		out, err = rememberTool.Execute(ctx, mustJSON(t, map[string]any{
			"key":     "db-choice",
			"content": "Use SQLite for local session storage",
			"tags":    []string{"architecture", "storage", "  "},
		}), env)
		if err != nil || !strings.Contains(out, `remembered "db-choice" (1 entries total)`) {
			t.Fatalf("remember create 1: out=%q err=%v", out, err)
		}

		out, err = rememberTool.Execute(ctx, mustJSON(t, map[string]any{
			"key":     "build-cmd",
			"content": "Run go test -race before merge",
			"tags":    []string{"ci", "testing"},
		}), env)
		if err != nil || !strings.Contains(out, `remembered "build-cmd" (2 entries total)`) {
			t.Fatalf("remember create 2: out=%q err=%v", out, err)
		}

		// Verify stored JSON file inside workspace.
		memPath := filepath.Join(realWS, ".lyon-business", "memory.json")
		info, err := os.Stat(memPath)
		if err != nil {
			t.Fatalf("Stat memory.json: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("memory.json mode = %o, want 0600", info.Mode().Perm())
		}

		// Update existing entry (case-insensitive key match).
		out, err = rememberTool.Execute(ctx, mustJSON(t, map[string]any{
			"key":     "DB-CHOICE",
			"content": "Use SQLite WAL mode for session storage",
			"tags":    []string{"storage", "wal"},
		}), env)
		if err != nil || !strings.Contains(out, "(2 entries total)") {
			t.Fatalf("remember update: out=%q err=%v", out, err)
		}

		// Key lookup.
		byKey, err := recallTool.Execute(ctx, mustJSON(t, map[string]any{"key": "db-choice"}), env)
		if err != nil {
			t.Fatalf("recall by key: %v", err)
		}
		if !strings.Contains(byKey, "SQLite WAL mode") || strings.Contains(byKey, "build-cmd") {
			t.Errorf("unexpected key lookup output:\n%s", byKey)
		}

		// Tag query search.
		byTag, err := recallTool.Execute(ctx, mustJSON(t, map[string]any{"query": "TESTING"}), env)
		if err != nil {
			t.Fatalf("recall by tag query: %v", err)
		}
		if !strings.Contains(byTag, "[build-cmd]") || strings.Contains(byTag, "SQLite") {
			t.Errorf("unexpected tag query output:\n%s", byTag)
		}

		// Content query search.
		byContent, err := recallTool.Execute(ctx, mustJSON(t, map[string]any{"query": "wal mode"}), env)
		if err != nil {
			t.Fatalf("recall by content query: %v", err)
		}
		if !strings.Contains(byContent, "SQLite WAL mode") {
			t.Errorf("unexpected content query output:\n%s", byContent)
		}

		// Missing filter returns no matches.
		none, err := recallTool.Execute(ctx, mustJSON(t, map[string]any{"query": "nonexistent-term"}), env)
		if err != nil || none != "(no matching memories)" {
			t.Errorf("expected no matching memories, got (%q, %v)", none, err)
		}

		// Delete entry.
		delOut, err := rememberTool.Execute(ctx, mustJSON(t, map[string]any{
			"key":    "build-cmd",
			"delete": true,
		}), env)
		if err != nil || delOut != `deleted memory "build-cmd"` {
			t.Fatalf("delete remember: out=%q err=%v", delOut, err)
		}

		// Delete missing key reports not found cleanly.
		missingDel, err := rememberTool.Execute(ctx, mustJSON(t, map[string]any{
			"key":    "build-cmd",
			"delete": true,
		}), env)
		if err != nil || !strings.Contains(missingDel, "not found") {
			t.Errorf("delete missing key: out=%q err=%v", missingDel, err)
		}

		// Remaining memories should only have DB-CHOICE.
		allOut, err := recallTool.Execute(ctx, json.RawMessage(`{}`), env)
		if err != nil {
			t.Fatalf("recall remaining: %v", err)
		}
		if strings.Contains(allOut, "build-cmd") || !strings.Contains(allOut, "SQLite WAL mode") {
			t.Errorf("unexpected remaining memories:\n%s", allOut)
		}
	})

	t.Run("SymlinkAndTraversalSafety", func(t *testing.T) {
		outside := t.TempDir()
		outsideSecret := filepath.Join(outside, "outside_memory.json")
		if err := os.WriteFile(outsideSecret, []byte(`[{"key":"secret","content":"leaked"}]`), 0o600); err != nil {
			t.Fatalf("write outsideSecret: %v", err)
		}

		// Case 1: .lyon-business is a symlink pointing outside workspace.
		envDirEscape, realWS1 := newTestEnv(t)
		if err := os.Symlink(outside, filepath.Join(realWS1, ".lyon-business")); err != nil {
			t.Fatalf("symlink .lyon-business: %v", err)
		}
		if _, err := rememberTool.Execute(ctx, mustJSON(t, map[string]any{
			"key":     "k",
			"content": "v",
		}), envDirEscape); err == nil {
			t.Errorf("expected remember to reject symlinked .lyon-business directory")
		}
		if _, err := recallTool.Execute(ctx, json.RawMessage(`{}`), envDirEscape); err == nil {
			t.Errorf("expected recall_memory to reject symlinked .lyon-business directory")
		}

		// Case 2: .lyon-business/memory.json is a symlink pointing outside workspace.
		envFileEscape, realWS2 := newTestEnv(t)
		if err := os.MkdirAll(filepath.Join(realWS2, ".lyon-business"), 0o755); err != nil {
			t.Fatalf("mkdir .lyon-business: %v", err)
		}
		if err := os.Symlink(outsideSecret, filepath.Join(realWS2, ".lyon-business", "memory.json")); err != nil {
			t.Fatalf("symlink memory.json: %v", err)
		}
		if _, err := recallTool.Execute(ctx, json.RawMessage(`{}`), envFileEscape); err == nil {
			t.Errorf("expected recall_memory to reject symlinked memory.json")
		}
		if _, err := rememberTool.Execute(ctx, mustJSON(t, map[string]any{
			"key":     "k",
			"content": "overwrite",
		}), envFileEscape); err == nil {
			t.Errorf("expected remember to reject symlinked memory.json")
		}
		data, err := os.ReadFile(outsideSecret)
		if err != nil || !strings.Contains(string(data), "leaked") {
			t.Errorf("outside target was modified or unreadable: data=%q err=%v", string(data), err)
		}
	})
}

func TestDelegateTool(t *testing.T) {
	ctx := context.Background()
	tool := &DelegateTool{}

	if tool.Name() != "delegate" {
		t.Errorf("Name() = %q, want delegate", tool.Name())
	}
	if tool.Capability() != permissions.CapRead {
		t.Errorf("Capability() = %v, want CapRead", tool.Capability())
	}

	reg := NewDefaultRegistry()
	if alias, ok := reg.Get("task"); !ok || alias.Name() != "delegate" {
		t.Errorf("expected registry alias 'task' -> 'delegate', got ok=%v tool=%v", ok, alias)
	}

	// Empty prompt rejected.
	if _, err := tool.Execute(ctx, mustJSON(t, map[string]any{"prompt": "   "}), &Env{
		Delegate: func(context.Context, DelegateRequest) (string, error) {
			t.Fatal("Delegate should not be called on empty prompt")
			return "", nil
		},
	}); err == nil || !strings.Contains(err.Error(), "prompt cannot be empty") {
		t.Errorf("expected empty prompt error, got %v", err)
	}

	// Unconfigured delegate handler rejected.
	if _, err := tool.Execute(ctx, mustJSON(t, map[string]any{"prompt": "inspect code"}), &Env{}); err == nil {
		t.Errorf("expected error when env.Delegate is nil")
	}

	// Mode normalization cases.
	cases := []struct {
		name         string
		args         map[string]any
		wantMode     string
		wantWorktree bool
		wantSteps    int
	}{
		{
			name:     "model_cannot_request_shared_workspace",
			args:     map[string]any{"prompt": "scan repo", "mode": " Auto "},
			wantMode: "readonly",
		},
		{
			name:         "default_readonly",
			args:         map[string]any{"prompt": "scan repo"},
			wantMode:     "readonly",
			wantWorktree: false,
		},
		{
			name:         "explicit_readonly",
			args:         map[string]any{"prompt": "scan repo", "mode": " READONLY ", "max_steps": 10},
			wantMode:     "readonly",
			wantWorktree: false,
			wantSteps:    10,
		},
		{
			name:         "mode_worktree",
			args:         map[string]any{"prompt": "fix bug", "mode": " Worktree ", "max_steps": 16},
			wantMode:     "worktree",
			wantWorktree: true,
			wantSteps:    16,
		},
		{
			name:         "bool_worktree_shorthand",
			args:         map[string]any{"prompt": "fix bug", "worktree": true},
			wantMode:     "worktree",
			wantWorktree: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var captured DelegateRequest
			env := &Env{
				Delegate: func(_ context.Context, req DelegateRequest) (string, error) {
					captured = req
					return "child completed", nil
				},
			}
			out, err := tool.Execute(ctx, mustJSON(t, tc.args), env)
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if out != "child completed" {
				t.Errorf("out = %q, want child completed", out)
			}
			if captured.Mode != tc.wantMode || captured.Worktree != tc.wantWorktree || captured.MaxSteps != tc.wantSteps {
				t.Errorf("captured = %+v, want mode=%q worktree=%v max_steps=%d", captured, tc.wantMode, tc.wantWorktree, tc.wantSteps)
			}
		})
	}

	t.Run("ParametersSchemaSupportsPromptOrTasks", func(t *testing.T) {
		var schema struct {
			Properties map[string]any `json:"properties"`
			Required   []string       `json:"required"`
		}
		if err := json.Unmarshal(tool.Parameters(), &schema); err != nil {
			t.Fatalf("unmarshal Parameters: %v", err)
		}
		if _, ok := schema.Properties["tasks"]; !ok {
			t.Errorf("Parameters schema missing tasks property")
		}
		if len(schema.Required) != 0 {
			t.Errorf("Parameters top-level required = %v, want empty so either prompt or tasks is accepted", schema.Required)
		}
	})

	t.Run("BatchTasksValidationAndInheritance", func(t *testing.T) {
		if _, err := tool.Execute(ctx, mustJSON(t, map[string]any{
			"tasks": []map[string]any{{"prompt": "ok"}, {"prompt": "   "}},
		}), &Env{
			Delegate: func(context.Context, DelegateRequest) (string, error) {
				t.Fatal("Delegate should not be called with empty task prompt")
				return "", nil
			},
		}); err == nil || !strings.Contains(err.Error(), "tasks[1]: prompt cannot be empty") {
			t.Errorf("expected tasks[1] empty prompt error, got %v", err)
		}

		var captured DelegateRequest
		env := &Env{
			Delegate: func(_ context.Context, req DelegateRequest) (string, error) {
				captured = req
				return "batch done", nil
			},
		}
		out, err := tool.Execute(ctx, mustJSON(t, map[string]any{
			"agent":     "base-agent",
			"worktree":  true,
			"max_steps": 12,
			"tasks": []map[string]any{
				{"title": " Inherited ", "prompt": "do inherited"},
				{"title": "Override", "prompt": "do readonly", "mode": " READONLY ", "agent": "reader", "max_steps": 5},
			},
		}), env)
		if err != nil {
			t.Fatalf("Execute batch: %v", err)
		}
		if out != "batch done" {
			t.Fatalf("out = %q, want batch done", out)
		}
		if len(captured.Tasks) != 2 {
			t.Fatalf("captured.Tasks len = %d, want 2", len(captured.Tasks))
		}
		t0 := captured.Tasks[0]
		if t0.Title != "Inherited" || t0.Agent != "base-agent" || t0.Mode != "worktree" || !t0.Worktree || t0.MaxSteps != 12 {
			t.Errorf("task[0] = %+v, want inherited defaults", t0)
		}
		t1 := captured.Tasks[1]
		if t1.Title != "Override" || t1.Agent != "reader" || t1.Mode != "readonly" || t1.Worktree || t1.MaxSteps != 5 {
			t.Errorf("task[1] = %+v, want overridden fields", t1)
		}
	})
}
