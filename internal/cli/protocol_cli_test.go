package cli

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
)

const cliNativeKey = "sk-ant-cli-key-0123456789"

// nativeServer records every request's path, headers and JSON body before
// handing the reply to the writer.
type nativeServer struct {
	mu      sync.Mutex
	paths   []string
	headers []http.Header
	bodies  []map[string]any
	srv     *httptest.Server
}

func newNativeServer(t *testing.T, reply func(w http.ResponseWriter)) *nativeServer {
	t.Helper()
	return newNativeServerAt(t, "/v1/messages", reply)
}

// newNativeServerAt is newNativeServer for a native endpoint serving one
// other route, such as the Bedrock Converse Stream path.
func newNativeServerAt(t *testing.T, route string, reply func(w http.ResponseWriter)) *nativeServer {
	t.Helper()
	n := &nativeServer{}
	n.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(raw, &parsed)
		n.mu.Lock()
		n.paths = append(n.paths, r.URL.Path)
		n.headers = append(n.headers, r.Header.Clone())
		n.bodies = append(n.bodies, parsed)
		n.mu.Unlock()
		// A native endpoint serves its own wire only.
		if r.URL.Path != route {
			http.NotFound(w, r)
			return
		}
		reply(w)
	}))
	t.Cleanup(n.srv.Close)
	return n
}

func (n *nativeServer) URL() string { return n.srv.URL }

// reset drops the recorded requests so a later run starts from a clean count.
func (n *nativeServer) reset() {
	n.mu.Lock()
	n.paths, n.headers, n.bodies = nil, nil, nil
	n.mu.Unlock()
}

func (n *nativeServer) requests() (paths []string, headers []http.Header, bodies []map[string]any) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.paths...), append([]http.Header(nil), n.headers...), append([]map[string]any(nil), n.bodies...)
}

// anthropicCLIReply writes one Anthropic Messages reply with a single text
// block.
func anthropicCLIReply(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, ev := range []struct{ name, data string }{
		{"message_start", `{"type":"message_start","message":{"id":"msg_1","role":"assistant","usage":{"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		{"content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`, text)},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`},
		{"message_stop", `{"type":"message_stop"}`},
	} {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, ev.data)
	}
}

func saveNativeProfiles(t *testing.T, active string, profiles ...config.Profile) {
	t.Helper()
	if err := config.SaveProfiles(&config.ProfilesFile{Active: active, Profiles: profiles}); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}
}

func activeSavedProfile(t *testing.T) config.Profile {
	t.Helper()
	pf, err := config.LoadProfiles()
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	p, ok := pf.ActiveProfile()
	if !ok {
		t.Fatal("no active profile")
	}
	return *p
}

// TestParseFlagsProtocolSelectors pins the flag surface: the selector is
// normalized and refused with fixed text, and the tuning flags are checked
// before anything reads a profile.
func TestParseFlagsProtocolSelectors(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	run := func(args ...string) (cliOptions, int, string) {
		var stdout, stderr strings.Builder
		opts, code, _ := parseFlags(append([]string{"-C", ws}, args...), &stdout, &stderr)
		return opts, code, stderr.String()
	}
	for _, raw := range []string{"weird", "claude", "gpt"} {
		_, code, stderr := run("--api", raw)
		if code != 2 || !strings.Contains(stderr, model.ErrUnknownAPI.Error()) || strings.Contains(stderr, raw) {
			t.Errorf("--api %q: code %d stderr %q", raw, code, stderr)
		}
	}
	if _, code, stderr := run("--api", "  "); code != 2 || !strings.Contains(stderr, "--api requires a protocol label or auto") {
		t.Errorf("blank --api: code %d stderr %q", code, stderr)
	}
	for _, tc := range []struct{ raw, want string }{
		{"chat", "chat"}, {"responses", "responses"}, {" Anthropic ", "anthropic"}, {"GEMINI", "gemini"},
		{"Azure", "azure"}, {"azure-responses", "azure-responses"}, {"Ollama", "ollama"}, {"bedrock", "bedrock"}, {"AUTO", "auto"},
	} {
		opts, code, stderr := run("--api", tc.raw)
		if code != 0 || opts.API != tc.want || !opts.APISet {
			t.Errorf("--api %q: code %d api %q set %v stderr %q", tc.raw, code, opts.API, opts.APISet, stderr)
		}
	}
	for _, v := range []string{"2024-10-21", "2025-03-01-preview"} {
		if _, code, stderr := run("--api-version", v); code != 0 || stderr != "" {
			t.Errorf("--api-version %s: code %d stderr %q", v, code, stderr)
		}
	}
	if _, code, stderr := run("--api-version", "20241021"); code != 2 || !strings.Contains(stderr, "invalid --api-version") || strings.Contains(stderr, "20241021") {
		t.Errorf("bad --api-version: code %d stderr %q", code, stderr)
	}
	if _, code, stderr := run("--aws-region", "us-east-1"); code != 0 || stderr != "" {
		t.Errorf("--aws-region: code %d stderr %q", code, stderr)
	}
	if _, code, stderr := run("--aws-region", "us-east-1-extra"); code != 2 || !strings.Contains(stderr, "invalid --aws-region") {
		t.Errorf("bad --aws-region: code %d stderr %q", code, stderr)
	}
	var stdout strings.Builder
	if _, code, _ := parseFlags([]string{"--help"}, &stdout, &stdout); code != 0 {
		t.Fatalf("--help: %d", code)
	}
	for _, want := range []string{"--api <chat|responses|anthropic|gemini|azure|azure-responses|ollama|bedrock|auto>", "--api-version", "--aws-region"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("help lacks %q:\n%s", want, stdout.String())
		}
	}
}

// TestHeadlessNativeProtocolRun: an explicit native selector sends the
// Anthropic wire to the saved endpoint with the key opted in for that family
// (ANTHROPIC_API_KEY), never the compatible chat fallback, and leaves the
// saved selection as it was. A key bound to the saved chat
// profile is a chat credential: it is not reused as an Anthropic key.
func TestHeadlessNativeProtocolRun(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newNativeServer(t, func(w http.ResponseWriter) { anthropicCLIReply(w, "Hello from Claude") })
	configureProfile(t, srv.URL(), "claude-sonnet-4-5")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-opted-in")
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "--api", "anthropic", "-p", "hi"})
	if code != 0 || !strings.Contains(out, "Hello from Claude") {
		t.Fatalf("exit %d: %s %s", code, out, stderr)
	}
	paths, headers, bodies := srv.requests()
	if len(paths) != 1 || paths[0] != "/v1/messages" {
		t.Fatalf("requests = %v, want one Messages call", paths)
	}
	if headers[0].Get("x-api-key") != "sk-ant-opted-in" || headers[0].Get("authorization") != "" || headers[0].Get("anthropic-version") == "" {
		t.Fatalf("headers = %v", headers[0])
	}
	if bodies[0]["model"] != "claude-sonnet-4-5" || bodies[0]["max_tokens"] == nil {
		t.Fatalf("body = %v", bodies[0])
	}
	if strings.Contains(out+stderr, "test-key") || strings.Contains(out+stderr, "sk-ant-opted-in") {
		t.Fatal("key leaked into output")
	}
	if active := activeSavedProfile(t); active.API != "chat" || active.AutoAPI {
		t.Fatalf("transient flag rewrote the saved selection: %+v", active)
	}
	// Without the flag the pinned chat selection stays on the compatible
	// wire, which the Messages-only server does not serve.
	t.Setenv("ANTHROPIC_API_KEY", "")
	code, _, stderr = runHeadlessCLI(t, []string{"-C", ws, "-p", "hi"})
	if code == 0 || !strings.Contains(stderr, "HTTP 404") {
		t.Fatalf("pinned chat on a native endpoint: exit %d stderr %q", code, stderr)
	}
	if paths, _, _ := srv.requests(); len(paths) != 2 || paths[1] != "/chat/completions" {
		t.Fatalf("requests = %v, want a chat completion attempt only", paths)
	}
}

// TestHeadlessNativeProtocolRefusesChatCredential: the key bound to a saved
// chat profile is a chat credential. Selecting a native protocol over the
// same endpoint without opting a key in for that family fails before any
// request, and the key never reaches the wire.
func TestHeadlessNativeProtocolRefusesChatCredential(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newNativeServer(t, func(w http.ResponseWriter) { anthropicCLIReply(w, "Hello from Claude") })
	configureProfile(t, srv.URL(), "claude-sonnet-4-5")
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "--api", "anthropic", "-p", "hi"})
	if code == 0 {
		t.Fatalf("native run reused a chat credential: exit %d out %q", code, out)
	}
	if paths, _, _ := srv.requests(); len(paths) != 0 {
		t.Fatalf("requests = %v, want none without a native credential", paths)
	}
	if strings.Contains(out+stderr, "test-key") {
		t.Fatal("key leaked into output")
	}
	// Chat and responses are one family: the same key serves both.
	srv = newNativeServerAt(t, "/responses", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"model\":\"m\",\"status\":\"completed\",\"output\":[]}}\n\n")
	})
	configureProfile(t, srv.URL(), "gpt-4.1")
	if code, _, stderr = runHeadlessCLI(t, []string{"-C", ws, "--api", "responses", "-p", "hi"}); code != 0 {
		t.Fatalf("responses run: exit %d stderr %q", code, stderr)
	}
	_, headers, _ := srv.requests()
	if len(headers) == 0 || headers[0].Get("authorization") != "Bearer test-key" {
		t.Fatalf("headers = %v, want the chat key on the responses wire", headers)
	}
}

// TestHeadlessSelectorRefusals: a selection the CLI cannot honor fails
// before any request, with the fixed text of its reason.
func TestHeadlessSelectorRefusals(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	for _, tc := range []struct {
		name   string
		args   []string
		reason error
	}{
		{"bedrock without region", []string{"--api", "bedrock"}, config.ErrRegionRequired},
		{"azure without resource", []string{"--api", "azure"}, config.ErrResourceURLRequired},
		{"azure responses without resource", []string{"--api", "azure-responses"}, config.ErrResourceURLRequired},
		{"native without model", []string{"--api", "anthropic"}, config.ErrModelRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := runHeadlessCLI(t, append([]string{"-C", ws, "-p", "hi"}, tc.args...))
			if code != 1 || !strings.Contains(stderr, tc.reason.Error()) {
				t.Fatalf("exit %d stderr %q, want %v", code, stderr, tc.reason)
			}
		})
	}
	srv := newNativeServer(t, func(w http.ResponseWriter) { anthropicCLIReply(w, "unused") })
	configureProfile(t, srv.URL(), "claude-sonnet-4-5")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-opted-in")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"api version on chat", []string{"--api-version", "2024-10-21"}, "--api-version requires azure or azure-responses"},
		{"api version on native", []string{"--api", "anthropic", "--api-version", "2024-10-21"}, "--api-version requires azure or azure-responses"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := runHeadlessCLI(t, append([]string{"-C", ws, "-p", "hi"}, tc.args...))
			if code != 1 || !strings.Contains(stderr, tc.want) || !strings.Contains(stderr, model.ErrInvalidOptions.Error()) {
				t.Fatalf("exit %d stderr %q", code, stderr)
			}
		})
	}
	if paths, _, _ := srv.requests(); len(paths) != 0 {
		t.Fatalf("refused selections reached the endpoint: %v", paths)
	}
	// The environment version is ignored outside Azure, and a region is
	// Bedrock's alone: the explicit flag is refused on any other wire.
	t.Setenv(config.EnvAPIVersion, "2024-10-21")
	if code, _, stderr := runHeadlessCLI(t, []string{"-C", ws, "-p", "hi"}); code == 0 || !strings.Contains(stderr, "HTTP 404") {
		t.Fatalf("env version should not block a chat selection: exit %d stderr %q", code, stderr)
	}
	if code, _, stderr := runHeadlessCLI(t, []string{"-C", ws, "--aws-region", "us-east-1", "-p", "hi"}); code != 1 || !strings.Contains(stderr, "--aws-region requires bedrock") {
		t.Fatalf("region on chat: exit %d stderr %q", code, stderr)
	}
	// Only the env-version run reached the endpoint; every refusal is local.
	if paths, _, _ := srv.requests(); len(paths) != 1 {
		t.Fatalf("refused selections reached the endpoint: %v", paths)
	}
}

// TestRuntimeInfoNativeProtocol: the reported protocol is the one a request
// would use, for a pinned label and for auto on a native host, and the
// doctor carries a refused selection's fixed text.
func TestRuntimeInfoNativeProtocol(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	saveNativeProfiles(t, "claude",
		config.Profile{Name: "claude", Provider: "anthropic", BaseURL: "https://api.anthropic.com/v1", Model: "claude-sonnet-4-5", API: "anthropic", APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY"},
		config.Profile{Name: "gem", Provider: "custom", BaseURL: "https://generativelanguage.googleapis.com/v1beta", Model: "gemini-2.5-flash", APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY"},
		config.Profile{Name: "az", Provider: "azure", BaseURL: "https://work.openai.azure.com/openai/deployments/dep", Model: "dep", APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY"},
		config.Profile{Name: "local", Provider: "ollama", BaseURL: "http://127.0.0.1:11434", Model: "qwen2.5-coder:7b", API: "ollama"},
	)
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "test-key")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--profile", "claude"}, "anthropic"},
		{[]string{"--profile", "claude", "--api", "auto"}, "anthropic"},
		{[]string{"--profile", "claude", "--api", "chat"}, "chat"},
		{[]string{"--profile", "gem"}, "gemini"},
		{[]string{"--profile", "gem", "--api", "chat"}, "chat"},
		{[]string{"--profile", "az"}, "azure"},
		{[]string{"--profile", "local"}, "ollama"},
		{[]string{"--profile", "gem", "--api", "ollama"}, "ollama"},
	} {
		code, out, stderr := runHeadlessCLI(t, append([]string{"-C", ws, "--runtime-info", "--json"}, tc.args...))
		var info struct{ Model, Protocol string }
		if code != 0 || json.Unmarshal([]byte(out), &info) != nil || info.Protocol != tc.want {
			t.Errorf("%v: code %d protocol %q stderr %q", tc.args, code, info.Protocol, stderr)
		}
	}
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "--runtime-info", "--profile", "claude"})
	if code != 0 || !strings.Contains(out, "Protocol: anthropic") {
		t.Fatalf("text runtime info: code %d stderr %q\n%s", code, stderr, out)
	}
}

// TestDoctorBedrockNeedsRegion: with no saved base URL and no ambient
// region, a Bedrock selection fails the doctor's model_config check with
// the fixed reason and names --api in its fix; naming the region derives
// the runtime root, reports it under provider_tuning and needs no key.
func TestDoctorBedrockNeedsRegion(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	t.Setenv("DISPLAY", ":0")
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "--doctor", "--json", "--sandbox", "off", "--api", "bedrock", "--model", cliBedrockModel})
	var report struct{ Checks []doctorCheck }
	if code != 1 || json.Unmarshal([]byte(out), &report) != nil {
		t.Fatalf("doctor: code %d stderr %q", code, stderr)
	}
	var row *doctorCheck
	for i := range report.Checks {
		if report.Checks[i].ID == "model_config" {
			row = &report.Checks[i]
		}
	}
	if row == nil || row.Status != doctorFail || !strings.Contains(row.Summary, config.ErrRegionRequired.Error()) || !strings.Contains(row.Fix, "--api") {
		t.Fatalf("model_config = %+v", row)
	}
	assertNoForbiddenCLI(t, out)

	code, doc, checks := decodeDoctorJSON(t, []string{"--doctor", "--output-format", "json", "-C", ws, "--sandbox", "off",
		"--api", "bedrock", "--model", cliBedrockModel, "--aws-region", "eu-west-1"})
	if code != 0 || doctorFailed(checks) {
		t.Fatalf("regional doctor: code %d checks %+v", code, checks)
	}
	var tuning map[string]string
	var protocol string
	if json.Unmarshal(doc["protocol"], &protocol) != nil || protocol != "bedrock" ||
		json.Unmarshal(doc["provider_tuning"], &tuning) != nil || len(tuning) != 1 || tuning["region"] != "eu-west-1" {
		t.Fatalf("protocol %q tuning %v", protocol, tuning)
	}
	if strings.Contains(string(doc["model"]), "amazonaws") || strings.Contains(out, "AKIA") {
		t.Fatalf("doctor leaked the endpoint or a credential: %s", out)
	}
}

// TestModelSwitchToNativeProfile: /model onto a pinned native profile
// routes the next turn over that wire and saves the model on the profile
// with its selection intact.
func TestModelSwitchToNativeProfile(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	chat := newCLIChatServer(t, sseHandler("chat answer", "", nil))
	srv := newNativeServer(t, func(w http.ResponseWriter) { anthropicCLIReply(w, "native answer") })
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "test-key")
	saveNativeProfiles(t, "test",
		config.Profile{Name: "test", Provider: "custom", BaseURL: chat.URL(), Model: "mock-model", API: "chat", APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY"},
		config.Profile{Name: "claude", Provider: "anthropic", BaseURL: srv.URL(), Model: "claude-sonnet-4-5", API: "anthropic", APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY"},
	)
	script := "/model claude/claude-opus-4-1\rhi\r/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("exit %d stderr %q\n%s", code, stderr, out)
	}
	if !strings.Contains(out, i18n.T("en", "models_switched", "claude-opus-4-1")) || !strings.Contains(out, "native answer") {
		t.Fatalf("switch or native answer missing:\n%s", out)
	}
	paths, headers, bodies := srv.requests()
	if len(paths) != 1 || paths[0] != "/v1/messages" || headers[0].Get("x-api-key") != "test-key" || bodies[0]["model"] != "claude-opus-4-1" {
		t.Fatalf("native request = %v %v %v", paths, headers, bodies)
	}
	if len(chat.paths) != 0 {
		t.Fatalf("the switch still used the compatible wire: %v", chat.paths)
	}
	// A typed switch is remembered for routing, not saved as the profile
	// default, and never touches the pinned selection.
	pf, err := config.LoadProfiles()
	if err != nil || pf.LastProfile != "claude" || pf.LastModel != "claude-opus-4-1" || pf.Active != "test" {
		t.Fatalf("last selection = %q/%q active %q %v", pf.LastProfile, pf.LastModel, pf.Active, err)
	}
	var claude *config.Profile
	for i := range pf.Profiles {
		if pf.Profiles[i].Name == "claude" {
			claude = &pf.Profiles[i]
		}
	}
	if claude == nil || claude.Model != "claude-sonnet-4-5" || claude.API != "anthropic" || claude.AutoAPI {
		t.Fatalf("saved claude profile = %+v", claude)
	}
}

// TestInteractiveConnectNativePresets: the picker offers the native
// families with their own defaults; the Azure families ask for the
// resource URL before anything is saved; a preset ID never replaces a saved
// profile on another endpoint.
func TestInteractiveConnectNativePresets(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	down := "\x1b[B"
	script := "/connect\r" + strings.Repeat(down, 4) + "\r" +
		"\r" +
		"\r" +
		"\r" +
		"\r" +
		cliNativeKey + "\r" +
		"/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("exit %d stderr %q\n%s", code, stderr, out)
	}
	if !strings.Contains(out, `Saved profile "anthropic" (https://api.anthropic.com/v1 / claude-sonnet-4-5)`) {
		t.Fatalf("saved notice missing:\n%s", out)
	}
	if strings.Contains(out, cliNativeKey) {
		t.Fatal("key leaked into output")
	}
	active := activeSavedProfile(t)
	if active.Name != "anthropic" || active.Provider != "anthropic" || active.BaseURL != "https://api.anthropic.com/v1" ||
		active.Model != "claude-sonnet-4-5" || active.API != "anthropic" || active.AutoAPI {
		t.Fatalf("saved anthropic profile = %+v", active)
	}
	if got := config.ResolveAPIKey(active); got != cliNativeKey {
		t.Fatalf("resolved key = %q", got)
	}
	for _, want := range []string{"Anthropic Messages", "Google Gemini", "Azure OpenAI Chat", "Azure OpenAI Responses", "ollama-openai"} {
		if !strings.Contains(out, want) {
			t.Errorf("picker lacks %q:\n%s", want, out)
		}
	}
	assertNoForbiddenCLI(t, out)

	// Azure: the resource URL is the user's; the default is empty and the
	// command stops with the fixed reason, saving nothing. The picker opens
	// on the active profile's family, so two steps down reach Azure.
	before := active
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/connect\r"+strings.Repeat(down, 2)+"\r\r\r/exit\r")
	if code != 0 || !strings.Contains(out+stderr, config.ErrResourceURLRequired.Error()) {
		t.Fatalf("azure connect: exit %d stderr %q\n%s", code, stderr, out)
	}
	if after := activeSavedProfile(t); !reflect.DeepEqual(after, before) {
		t.Fatalf("a refused connect changed the profiles: %+v", after)
	}

	// A saved "anthropic" profile on a proxy keeps its name and endpoint;
	// the official preset, chosen with its own URL, lands on a fresh name.
	proxied := config.Profile{Name: "anthropic", Provider: "anthropic", BaseURL: "https://proxy.example/anthropic", Model: "claude-sonnet-4-5", API: "anthropic"}
	saveNativeProfiles(t, "anthropic", proxied)
	script = "/connect\r" + "\r" +
		"\r" +
		"https://api.anthropic.com/v1\r" +
		"\r" +
		"\r" +
		cliNativeKey + "\r" +
		"/exit\r"
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 || !strings.Contains(out, `Saved profile "anthropic-2" (https://api.anthropic.com/v1 / claude-sonnet-4-5)`) {
		t.Fatalf("fresh name: exit %d stderr %q\n%s", code, stderr, out)
	}
	pf, err := config.LoadProfiles()
	if err != nil || len(pf.Profiles) != 2 {
		t.Fatalf("profiles = %+v %v", pf, err)
	}
	if pf.Profiles[0].Name != "anthropic" || pf.Profiles[0].BaseURL != "https://proxy.example/anthropic" || pf.Profiles[1].Name != "anthropic-2" || pf.Active != "anthropic-2" {
		t.Fatalf("profiles after connect = %+v", pf.Profiles)
	}

	// Keyless loopback Ollama: no key prompt answer is needed and the
	// profile carries no key binding.
	t.Setenv("LYON_BUSINESS_API_KEY", "")
	script = "/connect\r" + strings.Repeat(down, 4) + "\r" +
		"\r" +
		"\r" +
		"\r" +
		"\r" +
		"\r" +
		"/exit\r"
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 || !strings.Contains(out, `Saved profile "ollama" (http://127.0.0.1:11434 / qwen2.5-coder:7b)`) {
		t.Fatalf("ollama connect: exit %d stderr %q\n%s", code, stderr, out)
	}
	if active := activeSavedProfile(t); active.Name != "ollama" || active.API != "ollama" || active.APIKeyEnv != "" || active.Provider != "ollama" {
		t.Fatalf("saved ollama profile = %+v", active)
	}
}

// TestPresetKeyEnv: the environment binding is adopted only where the
// provider's own variable belongs.
func TestPresetKeyEnv(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	_ = ws
	byID := map[string]config.ProviderPreset{}
	for _, p := range config.BuiltinProviders() {
		byID[p.ID] = p
	}
	for _, tc := range []struct {
		preset, base, want string
	}{
		{"anthropic", "https://api.anthropic.com/v1", "ANTHROPIC_API_KEY"},
		{"anthropic", "https://api.anthropic.com", "ANTHROPIC_API_KEY"},
		{"anthropic", "https://proxy.example/anthropic", ""},
		{"anthropic", "https://api.anthropic.com.evil.example/v1", ""},
		{"gemini", "https://generativelanguage.googleapis.com/v1beta", "GEMINI_API_KEY"},
		{"gemini", "https://generativelanguage.googleapis.com/v1beta/openai", "GEMINI_API_KEY"},
		{"gemini", "https://gateway.example/v1", ""},
		{"azure", "https://work.openai.azure.com/openai", "AZURE_OPENAI_API_KEY"},
		{"azure", "https://gateway.example/v1", ""},
		{"azure-responses", "https://work.openai.azure.com/openai", "AZURE_OPENAI_API_KEY"},
		{"azure-responses", "https://work.openai.azure.com.evil.example/openai", ""},
		{"ollama", "http://127.0.0.1:11434", ""},
		{"ollama-openai", "http://localhost:11434/v1", ""},
		{"openai", "", ""},
	} {
		if got := presetKeyEnv(byID[tc.preset], tc.base); got != tc.want {
			t.Errorf("%s %s: key env = %q, want %q", tc.preset, tc.base, got, tc.want)
		}
	}
	taken := map[string]bool{"ollama": true, "ollama-2": true}
	if got := freshProfileName("ollama", func(n string) bool { return taken[n] }); got != "ollama-3" {
		t.Fatalf("freshProfileName = %q", got)
	}
}

// TestTuningFlagsAndClientConfigure: the transient flags tune the client
// only; a saved tuning the pinned protocol cannot honor is an error before
// any request; and the profile's selector reaches the client blank for an
// automatic selection.
func TestTuningFlagsAndClientConfigure(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	_ = ws
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "test-key")
	azure := config.Profile{Name: "az", Provider: "azure", BaseURL: "https://work.openai.azure.com/openai/deployments/dep", Model: "dep", API: "azure", APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY"}
	tuned, err := (cliOptions{APIVersion: "2024-10-21"}).tuning(azure)
	if err != nil || tuned.APIVersion != "2024-10-21" {
		t.Fatalf("azure tuning = %+v %v", tuned, err)
	}
	if _, err := (cliOptions{AWSRegion: "us-east-1"}).tuning(azure); !errors.Is(err, model.ErrInvalidOptions) || !strings.Contains(err.Error(), "--aws-region requires bedrock") {
		t.Fatalf("region on azure accepted: %v", err)
	}
	if _, err := (cliOptions{APIVersion: "2024-10-21"}).tuning(config.Profile{Name: "c", BaseURL: "https://gateway.example/v1", Model: "m", API: "chat"}); !errors.Is(err, model.ErrInvalidOptions) {
		t.Fatalf("api version on chat accepted: %v", err)
	}
	if _, err := (cliOptions{APIVersion: "2024-10-21"}).tuning(config.Profile{Name: "c", BaseURL: "https://gateway.example/v1", Model: "m", API: ""}); !errors.Is(err, model.ErrInvalidOptions) {
		t.Fatalf("api version on auto chat accepted: %v", err)
	}
	if _, err := (cliOptions{APIVersion: "2024-10-21"}).tuning(config.Profile{Name: "c", BaseURL: "https://work.openai.azure.com/openai", Model: "dep", API: ""}); err != nil {
		t.Fatalf("api version on auto azure refused: %v", err)
	}
	if _, err := (cliOptions{AWSRegion: "us-east-1-extra"}).tuning(azure); !errors.Is(err, model.ErrInvalidOptions) {
		t.Fatalf("bad region accepted: %v", err)
	}
	// Saved tuning the pinned protocol cannot honor never builds a client.
	if c := modelClient(config.Profile{Name: "c", BaseURL: "https://gateway.example/v1", Model: "m", API: "chat", Auth: model.AuthBearer}, "test-key", "en"); c != nil {
		t.Fatal("bearer auth on chat built a client")
	}
	// The version belongs to Azure alone at the flag level too; the saved
	// form of that rule lives in Profile.Validate.
	if got, err := (cliOptions{APIVersion: "2025-01-01-preview"}).tuning(config.Profile{Name: "c", BaseURL: "https://work.openai.azure.com/openai", Model: "dep", API: "azure", APIVersion: "2024-06-01"}); err != nil || got.APIVersion != "2025-01-01-preview" {
		t.Fatalf("flag version over saved version: %+v %v", got, err)
	}
	if c := modelClient(config.Profile{Name: "c", BaseURL: "http://proxy.example/anthropic", Model: "m", API: "anthropic"}, "test-key", "en"); c != nil {
		t.Fatal("a native credential on plain http built a client")
	}
	// The selector reaches the client: pinned as its label, automatic as
	// blank so every model change reads the endpoint again.
	for _, tc := range []struct {
		profile config.Profile
		want    string
	}{
		{config.Profile{API: " Anthropic "}, "anthropic"},
		{config.Profile{API: "chat", AutoAPI: true}, ""},
		{config.Profile{API: "auto"}, "auto"},
	} {
		if got := profileSelector(tc.profile); got != tc.want {
			t.Errorf("profileSelector(%+v) = %q, want %q", tc.profile, got, tc.want)
		}
	}
	t.Setenv("LYON_BUSINESS_API", "responses")
	if got := profileSelector(config.Profile{}); got != "responses" {
		t.Fatalf("ambient LYON_BUSINESS_API ignored: %q", got)
	}
	if got := profileSelector(config.Profile{AutoAPI: true}); got != "" {
		t.Fatalf("automatic selection overridden by the environment: %q", got)
	}
	t.Setenv("LYON_BUSINESS_API", "")
	// effectiveAPI reports what one request would use right now.
	auto := config.Profile{BaseURL: "https://api.anthropic.com/v1", Model: "claude-sonnet-4-5", AutoAPI: true}
	if got := effectiveAPI(auto, "claude-sonnet-4-5"); got != "anthropic" {
		t.Fatalf("effectiveAPI auto = %q", got)
	}
	if got := effectiveAPI(auto, "gpt-5"); got != "anthropic" {
		t.Fatalf("effectiveAPI auto by host = %q", got)
	}
	if got := effectiveAPI(config.Profile{BaseURL: "https://gateway.example/v1", Model: "gpt-5", AutoAPI: true}, "gpt-5"); got != "responses" {
		t.Fatalf("effectiveAPI auto by model = %q", got)
	}
	if got := effectiveAPI(config.Profile{BaseURL: "https://gateway.example/v1", Model: "gpt-5", API: "chat"}, "gpt-5"); got != "chat" {
		t.Fatalf("effectiveAPI pinned = %q", got)
	}
	if got := effectiveAPI(config.Profile{BaseURL: "https://gateway.example/v1", Model: "gpt-5", API: "weird"}, "gpt-5"); got != "weird" {
		t.Fatalf("effectiveAPI unknown = %q", got)
	}
}

// awsHeaderBytes encodes one EventStream string header: name length, name,
// type 7 and a two-byte value length before the value.
func awsHeaderBytes(name, value string) []byte {
	out := []byte{byte(len(name))}
	out = append(out, name...)
	out = append(out, 7, byte(len(value)>>8), byte(len(value)))
	return append(out, value...)
}

// bedrockCLIFrame encodes one AWS EventStream message with the
// :message-type and :event-type headers the Converse stream carries.
func bedrockCLIFrame(event, payload string) []byte {
	headers := bytes.Join([][]byte{awsHeaderBytes(":message-type", "event"), awsHeaderBytes(":event-type", event)}, nil)
	total := 12 + len(headers) + len(payload) + 4
	buf := make([]byte, total)
	binary.BigEndian.PutUint32(buf[0:4], uint32(total))
	binary.BigEndian.PutUint32(buf[4:8], uint32(len(headers)))
	binary.BigEndian.PutUint32(buf[8:12], crc32.ChecksumIEEE(buf[:8]))
	copy(buf[12:], headers)
	copy(buf[12+len(headers):], payload)
	binary.BigEndian.PutUint32(buf[total-4:], crc32.ChecksumIEEE(buf[:total-4]))
	return buf
}

// bedrockCLIReply writes one Converse Stream text reply over the event
// stream media type.
func bedrockCLIReply(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	for _, f := range [][]byte{
		bedrockCLIFrame("messageStart", `{"role":"assistant","usage":{"inputTokens":10,"outputTokens":0}}`),
		bedrockCLIFrame("contentBlockStart", `{"contentBlockIndex":0,"start":{"text":""}}`),
		bedrockCLIFrame("contentBlockDelta", fmt.Sprintf(`{"contentBlockIndex":0,"delta":{"text":%q}}`, text)),
		bedrockCLIFrame("contentBlockStop", `{"contentBlockIndex":0}`),
		bedrockCLIFrame("messageStop", `{"stopReason":"end_turn"}`),
		bedrockCLIFrame("metadata", `{"usage":{"inputTokens":10,"outputTokens":4,"totalTokens":14}}`),
	} {
		_, _ = w.Write(f)
	}
}

const cliBedrockModel = "anthropic.claude-3-5-sonnet-20241022-v2:0"

// TestHeadlessBedrockRun: a saved Bedrock profile signs every request with
// SigV4 over the Converse Stream route, a bearer token replaces the
// signature wholesale, the ambient region names a regional selection, and
// the runtime info reports the region and auth mode without a secret.
func TestHeadlessBedrockRun(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newNativeServerAt(t, "/model/"+cliBedrockModel+"/converse-stream", func(w http.ResponseWriter) { bedrockCLIReply(w, "Hello from Bedrock") })
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_BEARER_TOKEN_BEDROCK"} {
		t.Setenv(k, "")
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAIOSFODNN7EXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")
	saveNativeProfiles(t, "bed",
		config.Profile{Name: "bed", Provider: "bedrock", BaseURL: srv.URL(), Model: cliBedrockModel, API: "bedrock", Auth: model.AuthSigV4, Region: "us-east-1"},
	)
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "-p", "hi"})
	if code != 0 || !strings.Contains(out, "Hello from Bedrock") {
		t.Fatalf("exit %d: %s %s", code, out, stderr)
	}
	paths, headers, bodies := srv.requests()
	if len(paths) != 1 || paths[0] != "/model/"+cliBedrockModel+"/converse-stream" {
		t.Fatalf("requests = %v, want one Converse Stream call", paths)
	}
	auth := headers[0].Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/") || !strings.Contains(auth, "/us-east-1/bedrock/aws4_request") || headers[0].Get("x-amz-date") == "" || headers[0].Get("x-amz-security-token") != "" {
		t.Fatalf("signed headers = %v", headers[0])
	}
	if headers[0].Get("Accept") != "application/vnd.amazon.eventstream" || headers[0].Get("x-api-key") != "" {
		t.Fatalf("headers = %v", headers[0])
	}
	// The model rides the path alone; the body is the Converse envelope.
	if _, has := bodies[0]["model"]; has || digCLI(bodies[0], "messages.0.content.0.text") != "hi" {
		t.Fatalf("body = %v", bodies[0])
	}
	for _, secret := range []string{"wJalrXUtnFEMI", "AKIAIOSFODNN7EXAMPLE"} {
		if strings.Contains(out+stderr, secret) {
			t.Fatalf("credential leaked into output: %q", secret)
		}
	}

	// A bearer token is the whole Authorization header: no SigV4 names.
	// The mock host is not the regional runtime, so the token is bound to the
	// profile (an ambient AWS_BEARER_TOKEN_BEDROCK never travels to a custom host).
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	t.Setenv("LYON_BUSINESS_BEARER_TOKEN", "bedrock-api-key-0123456789")
	bearer := config.Profile{Name: "bed", Provider: "bedrock", BaseURL: srv.URL(), Model: cliBedrockModel, API: "bedrock", Auth: model.AuthBearer, Region: "us-east-1", APIKeyEnv: "LYON_BUSINESS_BEARER_TOKEN"}
	saveNativeProfiles(t, "bed", bearer)
	code, out, stderr = runHeadlessCLI(t, []string{"-C", ws, "-p", "hi"})
	if code != 0 || !strings.Contains(out, "Hello from Bedrock") {
		t.Fatalf("bearer: exit %d: %s %s", code, out, stderr)
	}
	paths, headers, _ = srv.requests()
	if len(paths) != 2 || headers[1].Get("Authorization") != "Bearer bedrock-api-key-0123456789" || headers[1].Get("x-amz-date") != "" || headers[1].Get("x-amz-security-token") != "" {
		t.Fatalf("bearer headers = %v", headers[1])
	}
	if strings.Contains(out+stderr, "bedrock-api-key") {
		t.Fatal("bearer token leaked into output")
	}

	// An explicit selection takes its region from the environment when
	// no saved profile carries one; the runtime info reports the region
	// and no auth mode, as JSON too, and nothing reaches the endpoint.
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	t.Setenv("AWS_REGION", "eu-west-1")
	local := config.Profile{Name: "local", Provider: "ollama", BaseURL: "http://127.0.0.1:11434", Model: "qwen2.5-coder:7b", API: "ollama"}
	saveNativeProfiles(t, "local", local)
	before := len(mustRequests(t, srv))
	code, out, stderr = runHeadlessCLI(t, []string{"-C", ws, "--api", "bedrock", "--model", cliBedrockModel, "--runtime-info"})
	if code != 0 || !strings.Contains(out, "Protocol: bedrock\n") || !strings.Contains(out, "Region: eu-west-1\n") || strings.Contains(out, "Auth:") {
		t.Fatalf("regional runtime info: exit %d stderr %q\n%s", code, stderr, out)
	}
	code, out, stderr = runHeadlessCLI(t, []string{"-C", ws, "--api", "bedrock", "--model", cliBedrockModel, "--runtime-info", "--json"})
	var info struct {
		Protocol string
		Tuning   map[string]string `json:"provider_tuning"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &info) != nil || info.Protocol != "bedrock" || info.Tuning["region"] != "eu-west-1" || len(info.Tuning) != 1 {
		t.Fatalf("regional runtime json: exit %d stderr %q\n%s", code, stderr, out)
	}
	if strings.Contains(out, "eu-west-1.amazonaws") || strings.Contains(out, "bedrock-runtime") {
		t.Fatalf("runtime info leaked the endpoint: %s", out)
	}
	// A saved profile keeps its own region over the environment, and the
	// transient flag re-signs a custom host for another region.
	t.Setenv("AWS_REGION", "")
	signed := config.Profile{Name: "bed", Provider: "bedrock", BaseURL: srv.URL(), Model: cliBedrockModel, API: "bedrock", Auth: model.AuthSigV4, Region: "us-east-1"}
	saveNativeProfiles(t, "bed", signed)
	code, out, stderr = runHeadlessCLI(t, []string{"-C", ws, "--profile", "bed", "--aws-region", "eu-west-1", "-p", "hi"})
	if code != 0 || !strings.Contains(out, "Hello from Bedrock") {
		t.Fatalf("flag region: exit %d stderr %q\n%s", code, stderr, out)
	}
	paths, headers, _ = srv.requests()
	if n := len(paths); n != before+1 || !strings.Contains(headers[n-1].Get("Authorization"), "/eu-west-1/bedrock/aws4_request") || !strings.Contains(headers[n-1].Get("Authorization"), "Credential=AKIAIOSFODNN7EXAMPLE/") {
		t.Fatalf("flag-signed requests = %d %v", n, headers[n-1])
	}
	code, out, stderr = runHeadlessCLI(t, []string{"-C", ws, "--profile", "bed", "--runtime-info"})
	if code != 0 || !strings.Contains(out, "Region: us-east-1\n") || !strings.Contains(out, "Auth: sigv4\n") {
		t.Fatalf("saved runtime info: exit %d stderr %q\n%s", code, stderr, out)
	}
	assertNoForbiddenCLI(t, out)
}

// digCLI walks dot-separated keys and numeric indexes into decoded JSON.
func digCLI(v any, path string) any {
	for _, part := range strings.Split(path, ".") {
		switch node := v.(type) {
		case map[string]any:
			v = node[part]
		case []any:
			n, err := strconv.Atoi(part)
			if err != nil || n < 0 || n >= len(node) {
				return nil
			}
			v = node[n]
		default:
			return nil
		}
	}
	return v
}

func mustRequests(t *testing.T, srv *nativeServer) []string {
	t.Helper()
	paths, _, _ := srv.requests()
	return paths
}

// TestInteractiveConnectBedrock: the picker's Bedrock entry asks for the
// region before the base URL, derives the runtime root from it, needs no
// key, and saves the region on the profile; a blank region saves nothing,
// and the saved region is the default the next time.
func TestInteractiveConnectBedrock(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_BEARER_TOKEN_BEDROCK"} {
		t.Setenv(k, "")
	}
	// The picker opens on the active profile's family: ollama is one step
	// above bedrock.
	local := config.Profile{Name: "local", Provider: "ollama", BaseURL: "http://127.0.0.1:11434", Model: "qwen2.5-coder:7b", API: "ollama"}
	saveNativeProfiles(t, "local", local)
	// No saved or ambient region: a blank answer stops with the fixed
	// reason and leaves the profiles as they were.
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/connect\r\x1b[B\r\r\r/exit\r")
	if code != 0 || !strings.Contains(out+stderr, config.ErrRegionRequired.Error()) {
		t.Fatalf("blank region: exit %d stderr %q\n%s", code, stderr, out)
	}
	if after := activeSavedProfile(t); !reflect.DeepEqual(after, local) {
		t.Fatalf("a refused connect changed the profiles: %+v", after)
	}
	script := "/connect\r\x1b[B\r" +
		"\r" +
		"eu-west-1\r" +
		"\r" +
		"\r" +
		cliBedrockModel + "\r" +
		"\r" +
		"/exit\r"
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("exit %d stderr %q\n%s", code, stderr, out)
	}
	for _, want := range []string{"Amazon Bedrock", "bedrock · https://bedrock-runtime.<region>.amazonaws.com", `Saved profile "bedrock" (https://bedrock-runtime.eu-west-1.amazonaws.com / ` + cliBedrockModel + `)`} {
		if !strings.Contains(out, want) {
			t.Errorf("connect output lacks %q:\n%s", want, out)
		}
	}
	active := activeSavedProfile(t)
	if active.Name != "bedrock" || active.Provider != "bedrock" || active.API != "bedrock" || active.Region != "eu-west-1" ||
		active.BaseURL != "https://bedrock-runtime.eu-west-1.amazonaws.com" || active.Model != cliBedrockModel || active.APIKeyEnv != "" || active.Auth != "" {
		t.Fatalf("saved bedrock profile = %+v", active)
	}
	assertNoForbiddenCLI(t, out)

	// The saved region is offered back; every default re-saves the same
	// profile, and a malformed region is refused with the fixed option
	// text without touching it.
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/connect\r\r\r\r\r\r\r/exit\r")
	if code != 0 || !strings.Contains(out, "AWS Region (e.g. us-east-1): eu-west-1") || !strings.Contains(out, "Base URL: https://bedrock-runtime.eu-west-1.amazonaws.com") {
		t.Fatalf("saved defaults: exit %d stderr %q\n%s", code, stderr, out)
	}
	if after := activeSavedProfile(t); !reflect.DeepEqual(after, active) {
		t.Fatalf("defaults re-saved a different profile: %+v", after)
	}
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/connect\r\rnot a region\r/exit\r")
	if code != 0 || !strings.Contains(out+stderr, model.ErrInvalidOptions.Error()) || !strings.Contains(out+stderr, "region must be") {
		t.Fatalf("bad region: exit %d stderr %q\n%s", code, stderr, out)
	}
	if after := activeSavedProfile(t); !reflect.DeepEqual(after, active) {
		t.Fatalf("a refused connect changed the profiles: %+v", after)
	}
}

// TestRuntimeInfoSavedKeyIsNotRead: --runtime-info treats a profile whose only
// credential is keys/<name>.key as configured, and the output never carries
// the key, because the file is only stat'd, never read.
func TestRuntimeInfoSavedKeyIsNotRead(t *testing.T) {
	ws, cfgDir, _ := setupEnv(t, "en")
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "")
	saveNativeProfiles(t, "filekey", config.Profile{Name: "filekey", Provider: "anthropic", BaseURL: "https://api.anthropic.com/v1", Model: "claude-sonnet-4-5", API: "anthropic", APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY"})
	keys := filepath.Join(cfgDir, "lyon-business", "keys")
	if err := os.MkdirAll(keys, 0o700); err != nil {
		t.Fatal(err)
	}
	const secret = "sk-ant-file-secret-0123456789"
	if err := os.WriteFile(filepath.Join(keys, "filekey.key"), []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "--runtime-info", "--json"})
	if code != 0 || !strings.Contains(out, `"model_config"`) || !strings.Contains(out, `"status":"PASS"`) {
		t.Fatalf("code %d stderr %q\n%s", code, stderr, out)
	}
	if strings.Contains(out, secret) || strings.Contains(stderr, secret) {
		t.Fatal("runtime-info leaked the saved key")
	}
	if !strings.Contains(out, "configured: true") {
		t.Fatalf("saved key not recognized as configured:\n%s", out)
	}
	code, out, stderr = runHeadlessCLI(t, []string{"-C", ws, "--runtime-info", "--profile", "filekey"})
	if code != 0 || !strings.Contains(out, "Protocol: anthropic") || strings.Contains(out, secret) {
		t.Fatalf("text: code %d stderr %q\n%s", code, stderr, out)
	}
}
