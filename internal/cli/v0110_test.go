package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
)

func TestVisionProbeIndependentCache(t *testing.T) {
	setupEnv(t, "en")
	srv := newCLIChatServer(t, sseHandler("OK", "", nil), sseHandler("OK", "", nil))
	configureProfile(t, srv.URL(), "test")
	for i, vision := range []bool{false, true, true, false} {
		args := []string{"--list-models", "--probe", "--output-format", "json"}
		want := "ok"
		if vision {
			args = append(args, "--vision")
			want = "mismatch"
		}
		code, out, stderr := runHeadlessCLI(t, args)
		var rows []listedModel
		if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 1 || rows[0].Status != want || rows[0].Cached != (i >= 2) || (rows[0].Vision != "") != vision || len(srv.requestModels()) != min(i+1, 2) {
			t.Fatalf("run %d: %d %s %s", i, code, out, stderr)
		}
		if i == 0 || i == 1 {
			code, out, stderr := runHeadlessCLI(t, []string{"--runtime-info", "--json"})
			var info struct{ Vision string }
			wantVision := []string{"unknown", "mismatch"}[i]
			if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &info) != nil || info.Vision != wantVision || len(srv.requestPaths()) != i+1 {
				t.Fatalf("runtime after probe %d: %d %s %s", i, code, out, stderr)
			}
		}
	}
	for _, vision := range []bool{false, true} {
		raw, err := os.ReadFile(probePath(vision))
		if err != nil || bytes.Contains(raw, []byte("base64")) || bytes.Contains(raw, []byte("test-key")) {
			t.Fatalf("unsafe or missing cache: %v", err)
		}
	}
}

func TestVisionProbeWithoutProfileAPI(t *testing.T) {
	setupEnv(t, "en")
	srv := newCLIChatServer(t, sseHandler("OK", "", nil), func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n")
		io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{}}\n\n")
	})
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "test-key")
	p := config.Profile{Name: "local", Model: "main", BaseURL: srv.URL(), APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY"}
	save := func() {
		t.Helper()
		if err := config.SaveProfiles(&config.ProfilesFile{Active: p.Name, Profiles: []config.Profile{p}}); err != nil {
			t.Fatal(err)
		}
	}
	probe := func(cached bool) {
		t.Helper()
		code, out, stderr := runHeadlessCLI(t, []string{"--list-models", "--probe", "--vision", "--output-format", "json"})
		var rows []listedModel
		if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 1 || rows[0].Vision != "mismatch" || rows[0].Cached != cached {
			t.Fatalf("probe (want cached=%v): %d %s %s", cached, code, out, stderr)
		}
	}
	check := func(protocol, vision string) {
		t.Helper()
		code, out, stderr := runHeadlessCLI(t, []string{"--runtime-info", "--json"})
		var info struct{ Protocol, Vision string }
		if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &info) != nil || info.Protocol != protocol || info.Vision != vision {
			t.Fatalf("want %s/%s: %d %s %s", protocol, vision, code, out, stderr)
		}
	}

	save()
	probe(false)
	check("chat", "mismatch")
	t.Setenv("LYON_BUSINESS_API", "responses")
	check("responses", "unknown")
	probe(false)
	check("responses", "mismatch")
	p.API = "chat"
	save()
	probe(true)
	check("chat", "mismatch")
	if paths := srv.requestPaths(); len(paths) != 2 || paths[0] != "/chat/completions" || paths[1] != "/responses" {
		t.Fatalf("unexpected probe requests: %v", paths)
	}
}

func TestRuntimeInfoPlanAndYolo(t *testing.T) {
	ws, _, data := setupEnv(t, "en")
	profile := config.Profile{Name: "local", Model: "main", API: "responses", BaseURL: "https://hidden:secret@invalid.test/v1?token=private", Env: map[string]string{"PRIVATE": "hidden"}}
	if err := config.SaveProfiles(&config.ProfilesFile{Profiles: []config.Profile{profile}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		flags              []string
		mode, write, shell string
	}{
		{[]string{"--auto"}, "auto", "allow", "allow"},
		{[]string{"--yolo"}, "auto", "allow", "allow"},
		{[]string{"--plan", "--yolo"}, "plan", "deny", "deny"},
		{[]string{"--auto", "--plan"}, "plan", "deny", "deny"},
		{nil, "auto", "ask", "ask"},
	} {
		args := append([]string{"--runtime-info", "--output-format", "json", "-C", ws}, tc.flags...)
		code, out, stderr := runHeadlessCLI(t, args)
		var info struct {
			Runtime, Vision, Version, Model, Protocol, Executor, Mode, Sandbox string
			Permissions                                                        map[string]string
		}
		if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &info) != nil || info.Version != Version || info.Model != "main" || info.Protocol != "responses" || info.Executor == "" || info.Mode != tc.mode || info.Sandbox != "workspace-write" || info.Permissions["write"] != tc.write || info.Permissions["shell"] != tc.shell {
			t.Fatalf("%v: %d %s %s", args, code, out, stderr)
		}
		if info.Runtime != "lyon-business-go" || info.Vision != "unknown" || info.Executor == info.Runtime {
			t.Fatalf("unexpected runtime identity or vision: %s", out)
		}
		for _, forbidden := range []string{"hidden", "secret", "invalid.test", "private", ws} {
			if strings.Contains(out, forbidden) {
				t.Fatalf("runtime info leaked %q", forbidden)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(data, "lyon-business", "sessions")); !os.IsNotExist(err) {
		t.Fatal("runtime-info opened session store")
	}
}

func TestRuntimeInfoVisionCache(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t)
	endpoint := srv.URL() + "/v1"
	p := config.Profile{Name: "local", Model: "main", API: "chat", BaseURL: endpoint + "/?token=private"}
	other := p
	other.Name = "other"
	if err := config.SaveProfiles(&config.ProfilesFile{Active: p.Name, Profiles: []config.Profile{other, p}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, tc := range []struct {
		name, status, want string
		checked            time.Time
		flags              []string
	}{
		{"hit", "ok", "ok", now, nil},
		{"canonical endpoint", "http_403", "http_403", now, []string{"--base-url", endpoint}},
		{"other endpoint", "ok", "unknown", now, []string{"--base-url", endpoint + "/other"}},
		{"other model", "ok", "unknown", now, []string{"--model", "other"}},
		{"other api", "ok", "unknown", now, []string{"--api", "responses"}},
		{"expired", "ok", "unknown", now.Add(-25 * time.Hour), nil},
		{"unsafe status", "https://secret@invalid.test", "unknown", now, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := configuredModels([]config.Profile{p, other})
			data, err := json.Marshal(map[string]probeResult{
				rows[0].key(): {Status: tc.status, Checked: tc.checked},
				rows[1].key(): {Status: "quota", Checked: now},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(probePath(true), data, 0o600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"--runtime-info", "--output-format", "json", "--sandbox", "off", "-C", ws}, tc.flags...)
			code, out, stderr := runHeadlessCLI(t, args)
			var info struct{ Runtime, Executor, Vision string }
			if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &info) != nil || info.Runtime != "lyon-business-go" || info.Executor != "off" || info.Vision != tc.want {
				t.Fatalf("runtime info: %d %s %s", code, out, stderr)
			}
			if strings.Contains(out, srv.URL()) || strings.Contains(out, "private") || strings.Contains(out, "secret") {
				t.Fatalf("runtime info leaked endpoint or credentials: %s", out)
			}
		})
	}
	if paths := srv.requestPaths(); len(paths) != 0 {
		t.Fatalf("runtime-info sent requests: %v", paths)
	}
}

func TestQualityAndVerifyFlags(t *testing.T) {
	for _, quality := range []string{"fast", "standard", "thorough"} {
		for _, verify := range []string{"auto", "game", "visual", "e2e", "code"} {
			opts, _, done := parseFlags([]string{"--quality", quality, "--verify", verify, "--vision-model", "org/vision:1", "--review-model", "review"}, io.Discard, io.Discard)
			if done || opts.Quality != quality || opts.Verify != verify || opts.VisionModel != "org/vision:1" || opts.ReviewModel != "review" {
				t.Fatalf("%s %s", quality, verify)
			}
		}
	}
	for _, args := range [][]string{{"--quality", "high"}, {"--verify", "none"}, {"--vision-model", "https://example.invalid"}, {"--review-model", "a,b"}, {"--vision"}, {"--list-models", "--vision"}, {"--runtime-info", "--list-models", "--probe"}} {
		if _, code, done := parseFlags(args, io.Discard, io.Discard); !done || code != 2 {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestYoloAlias(t *testing.T) {
	setupEnv(t, "en")
	for _, args := range [][]string{{"--auto"}, {"--yolo"}, {"--auto", "--yolo=false"}, {"--yolo", "--auto=false"}} {
		opts, code, done := parseFlags(args, io.Discard, io.Discard)
		if done || code != 0 || opts.Auto != (len(args) == 1) || opts.SandboxSet {
			t.Fatalf("%v: auto=%v sandbox=%q code=%d", args, opts.Auto, opts.Sandbox, code)
		}
	}
	var help bytes.Buffer
	printHelp(&help)
	for _, want := range []string{"--auto, --yolo", "this process only", "does not disable the sandbox"} {
		if !strings.Contains(strings.ToLower(help.String()), want) {
			t.Errorf("missing %q in help", want)
		}
	}
}
