package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func isolateConfigEnv(t *testing.T) string {
	t.Helper()
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	for _, k := range []string{
		"LYON_BUSINESS_BASE_URL",
		"LYON_BUSINESS_MODEL",
		"LYON_BUSINESS_API",
		"LYON_BUSINESS_API_KEY",
		"OPENAI_BASE_URL",
		"OPENAI_API_KEY",
		"DEEPSEEK_API_KEY",
		"OPENROUTER_API_KEY",
		EnvAPIVersion,
		EnvAWSRegion,
		"AWS_REGION",
		"AWS_DEFAULT_REGION",
	} {
		t.Setenv(k, "")
	}
	return cfgHome
}

func TestScopedMCPConfigs(t *testing.T) {
	home, ws := isolateConfigEnv(t), t.TempDir()
	if got, err := LoadGlobalMCPConfigs(); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("missing global: %v, %v", got, err)
	}
	for _, dir := range []string{"", " \t", ws} {
		if got, err := LoadProjectMCPConfigs(dir); err != nil || got == nil || len(got) != 0 || HasProjectMCPConfig(dir) {
			t.Fatalf("missing project %q: %v, %v", dir, got, err)
		}
	}
	project := filepath.Join(ws, ".lyon-business", "mcp.json")
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	if HasProjectMCPConfig(ws) {
		t.Fatal("directory reported as file")
	}
	if err := os.Remove(project); err != nil {
		t.Fatal(err)
	}
	globalPath := filepath.Join(home, "lyon-business", "mcp.json")
	for path, name := range map[string]string{globalPath: "global", project: "project"} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"mcpServers":{"`+name+`":{"command":"echo"}," ":{}}}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := LoadGlobalMCPConfigs(); err != nil || len(got) != 1 || got["global"].Command != "echo" {
		t.Fatalf("global: %v, %v", got, err)
	}
	if got, err := LoadProjectMCPConfigs(ws); err != nil || len(got) != 1 || got["project"].Command != "echo" || !HasProjectMCPConfig(ws) {
		t.Fatalf("project: %v, %v", got, err)
	}

	// Scope isolation: malformed project config does not affect LoadGlobalMCPConfigs, and vice versa.
	if err := os.WriteFile(project, []byte(`{broken`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadProjectMCPConfigs(ws); err == nil || !strings.Contains(err.Error(), "parse") {
		t.Fatalf("expected parse error from LoadProjectMCPConfigs, got: %v", err)
	}
	if got, err := LoadGlobalMCPConfigs(); err != nil || len(got) != 1 || got["global"].Command != "echo" {
		t.Fatalf("LoadGlobalMCPConfigs affected by project file: %v, %v", got, err)
	}

	if err := os.WriteFile(project, []byte(`{"mcpServers":{"project":{"command":"proj"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(globalPath, []byte(`{broken`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadGlobalMCPConfigs(); err == nil || !strings.Contains(err.Error(), "parse") {
		t.Fatalf("expected parse error from LoadGlobalMCPConfigs, got: %v", err)
	}
	if got, err := LoadProjectMCPConfigs(ws); err != nil || len(got) != 1 || got["project"].Command != "proj" {
		t.Fatalf("LoadProjectMCPConfigs affected by global file: %v, %v", got, err)
	}
}

func TestLoadMCPConfigs(t *testing.T) {
	t.Run("HTTPOverrideKeepsOnlyEnvironmentName", func(t *testing.T) {
		home, ws := isolateConfigEnv(t), t.TempDir()
		t.Setenv("TEST_MCP_TOKEN", "runtime-only-value")
		files := map[string]string{
			filepath.Join(home, "lyon-business", "mcp.json"): `{"mcpServers":{"local":{"command":"helper"},"shared":{"command":"old"}}}`,
			filepath.Join(ws, ".lyon-business", "mcp.json"):  `{"mcpServers":{"shared":{"url":"https://example.com/mcp","bearer_env":"TEST_MCP_TOKEN","headers":{"X-Project":"demo"}}}}`,
		}
		for path, data := range files {
			if err := os.MkdirAll(filepath.Dir(path), DirMode); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(data), FileMode); err != nil {
				t.Fatal(err)
			}
		}
		got, err := LoadMCPConfigs(ws)
		if err != nil {
			t.Fatal(err)
		}
		want := MCPServerConfig{URL: "https://example.com/mcp", BearerEnv: "TEST_MCP_TOKEN", Headers: map[string]string{"X-Project": "demo"}}
		if !reflect.DeepEqual(got["shared"], want) || got["local"].Command != "helper" {
			t.Fatal("HTTP override did not replace the old server or preserve the local server")
		}
		data, err := json.Marshal(got)
		if err != nil || strings.Contains(string(data), os.Getenv("TEST_MCP_TOKEN")) || !strings.Contains(string(data), `"bearer_env":"TEST_MCP_TOKEN"`) {
			t.Fatalf("config serialization failed or exposed a runtime value: %v", err)
		}
		for path, original := range files {
			if data, err := os.ReadFile(path); err != nil || string(data) != original {
				t.Fatalf("config changed during load: %s (%v)", path, err)
			}
		}
	})

	t.Run("MissingFilesReturnsEmptyMap", func(t *testing.T) {
		isolateConfigEnv(t)
		ws := t.TempDir()

		got, err := LoadMCPConfigs(ws)
		if err != nil {
			t.Fatalf("LoadMCPConfigs missing files: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected empty map, got %+v", got)
		}
	})

	t.Run("GlobalAndProjectMergeWithProjectOverride", func(t *testing.T) {
		cfgHome := isolateConfigEnv(t)
		ws := t.TempDir()

		globalDir := filepath.Join(cfgHome, "lyon-business")
		if err := os.MkdirAll(globalDir, 0o700); err != nil {
			t.Fatal(err)
		}
		globalJSON := `{
			"mcpServers": {
				"global-srv": {
					"command": "mcp-global",
					"args": ["--mode", "global"],
					"env": {"G": "1"}
				},
				"shared": {
					"command": "mcp-shared-global",
					"args": ["--old"],
					"disabled": false
				},
				"   ": {
					"command": "should-be-ignored"
				}
			}
		}`
		if err := os.WriteFile(filepath.Join(globalDir, "mcp.json"), []byte(globalJSON), 0o600); err != nil {
			t.Fatal(err)
		}

		projDir := filepath.Join(ws, ".lyon-business")
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatal(err)
		}
		projJSON := `{
			"mcpServers": {
				"shared": {
					"command": "mcp-shared-project",
					"args": ["--new"],
					"env": {"P": "2"},
					"disabled": true
				},
				"proj-srv": {
					"command": "mcp-proj"
				}
			}
		}`
		if err := os.WriteFile(filepath.Join(projDir, "mcp.json"), []byte(projJSON), 0o600); err != nil {
			t.Fatal(err)
		}

		got, err := LoadMCPConfigs(ws)
		if err != nil {
			t.Fatalf("LoadMCPConfigs merge: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("expected 3 servers (blank key skipped), got %d: %+v", len(got), got)
		}

		wantShared := MCPServerConfig{
			Command:  "mcp-shared-project",
			Args:     []string{"--new"},
			Env:      map[string]string{"P": "2"},
			Disabled: true,
		}
		if !reflect.DeepEqual(got["shared"], wantShared) {
			t.Errorf("shared server = %+v, want %+v", got["shared"], wantShared)
		}
		if got["global-srv"].Command != "mcp-global" {
			t.Errorf("global-srv = %+v", got["global-srv"])
		}
		if got["proj-srv"].Command != "mcp-proj" {
			t.Errorf("proj-srv = %+v", got["proj-srv"])
		}

		// Empty workspace only reads global config cleanly.
		globalOnly, err := LoadMCPConfigs("")
		if err != nil {
			t.Fatalf("LoadMCPConfigs empty workspace: %v", err)
		}
		if len(globalOnly) != 2 || globalOnly["shared"].Command != "mcp-shared-global" {
			t.Errorf("unexpected globalOnly map: %+v", globalOnly)
		}
	})

	t.Run("InvalidGlobalJSONReturnsError", func(t *testing.T) {
		cfgHome := isolateConfigEnv(t)
		globalDir := filepath.Join(cfgHome, "lyon-business")
		if err := os.MkdirAll(globalDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir, "mcp.json"), []byte(`{"mcpServers": {broken`), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := LoadMCPConfigs(t.TempDir()); err == nil || !strings.Contains(err.Error(), "parse") {
			t.Fatalf("expected parse error for invalid global JSON, got: %v", err)
		}
	})

	t.Run("InvalidProjectJSONReturnsError", func(t *testing.T) {
		isolateConfigEnv(t)
		ws := t.TempDir()
		projDir := filepath.Join(ws, ".lyon-business")
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projDir, "mcp.json"), []byte(`not json`), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := LoadMCPConfigs(ws); err == nil || !strings.Contains(err.Error(), "parse") {
			t.Fatalf("expected parse error for invalid project JSON, got: %v", err)
		}
	})
}

func TestLastSelectionAfterRestart(t *testing.T) {
	isolateConfigEnv(t)
	t.Setenv("LYON_BUSINESS_BASE_URL", "https://env.invalid")
	t.Setenv("LYON_BUSINESS_MODEL", "env-model")
	pf := &ProfilesFile{
		Active:      "first",
		LastProfile: "work",
		LastModel:   "selected",
		Profiles: []Profile{
			{Name: "first", Model: "first-model"},
			{Name: "work", BaseURL: "https://work.invalid", Model: "default", API: "chat"},
		},
	}
	if err := SaveProfiles(pf); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.LastProfile != "work" || loaded.LastModel != "selected" {
		t.Fatalf("restored selection: %+v", loaded)
	}
	p, _, ok := ResolveActiveConnection("", "", "")
	if !ok || p.Name != "work" || p.BaseURL != "https://work.invalid" || p.Model != "selected" {
		t.Fatalf("resolved selection: %+v (configured=%v)", p, ok)
	}
	p, _, ok = ResolveActiveConnection("https://cli.invalid", "cli-model", "responses")
	if !ok || p.Name != "work" || p.BaseURL != "https://cli.invalid" || p.Model != "cli-model" || p.API != "responses" {
		t.Fatalf("CLI overrides: %+v (configured=%v)", p, ok)
	}

	// Recording a new selection and saving persists across a fresh load/resolve.
	loaded.RecordLastSelection("first", "first-v2")
	if err := SaveProfiles(loaded); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.LastProfile != "first" || reloaded.LastModel != "first-v2" || reloaded.Active != "first" {
		t.Fatalf("reloaded after RecordLastSelection: %+v", reloaded)
	}
	p, _, ok = ResolveActiveConnection("", "", "")
	if !ok || p.Name != "first" || p.Model != "first-v2" {
		t.Fatalf("resolved after RecordLastSelection restart: %+v (configured=%v)", p, ok)
	}
}

func TestRecordLastSelection(t *testing.T) {
	isolateConfigEnv(t)
	var pf ProfilesFile
	pf.UpsertProfile(Profile{Name: "first", Model: "one"})
	pf.UpsertProfile(Profile{Name: "second", Model: "two"})
	if pf.LastProfile != "second" || pf.LastModel != "two" {
		t.Fatalf("upsert selection: %+v", pf)
	}
	pf.RecordLastSelection("first", "   ")
	if pf.Active != "first" || pf.LastModel != "" || pf.Profiles[0].Model != "one" {
		t.Fatalf("blank model: %+v", pf)
	}
	pf.RecordLastSelection(" second ", " new ")
	if pf.Active != "second" || pf.LastProfile != "second" || pf.LastModel != "new" || pf.Profiles[1].Model != "new" {
		t.Fatalf("matching selection: %+v", pf)
	}
	pf.RecordLastSelection("missing", "other")
	if pf.LastProfile != "missing" || pf.LastModel != "other" || pf.Active != "second" {
		t.Fatalf("missing selection: %+v", pf)
	}
	if p, ok := pf.ActiveProfile(); !ok || p.Name != "second" || p.Model != "new" {
		t.Fatalf("active fallback: %+v", p)
	}
	pf.Active = "removed"
	if p, ok := pf.ActiveProfile(); !ok || p.Name != "first" || p.Model != "one" {
		t.Fatalf("first fallback: %+v", p)
	}
}

func TestActiveProfileReturnsCopy(t *testing.T) {
	isolateConfigEnv(t)
	original := Profile{Name: "work", Model: "default"}
	pf := ProfilesFile{Profiles: []Profile{original}, LastModel: " selected "}
	p, ok := pf.ActiveProfile()
	if !ok || p.Model != "selected" {
		t.Fatalf("model-only selection: %+v", p)
	}
	p.Name = "changed"
	if !reflect.DeepEqual(pf.Profiles[0], original) {
		t.Fatalf("stored profile changed: %+v", pf.Profiles[0])
	}
}

func TestRuntimeModelWithoutKeyInference(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("LYON_BUSINESS_BASE_URL", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("OPENAI_API_KEY", "fake")
	t.Setenv("LYON_BUSINESS_MODEL", "env-model")
	t.Setenv("LYON_BUSINESS_API", "responses")
	if model, api := RuntimeModel("", "", ""); model != "env-model" || api != "responses" {
		t.Fatalf("model=%q api=%q", model, api)
	}
	if model, api := RuntimeModel("", "override", "chat"); model != "override" || api != "chat" {
		t.Fatalf("model=%q api=%q", model, api)
	}
}

func TestResolveActiveConnection(t *testing.T) {
	t.Run("UnconfiguredWhenNoProfileEnvOrOverrides", func(t *testing.T) {
		isolateConfigEnv(t)

		p, key, ok := ResolveActiveConnection("", "", "")
		if ok {
			t.Fatalf("expected configured=false, got true with profile %+v", p)
		}
		if key != "" {
			t.Errorf("expected empty key, got %q", key)
		}
		if p.API != "chat" {
			t.Errorf("default API = %q, want chat", p.API)
		}
	})

	t.Run("ProfileTakesPriorityOverEnvVars", func(t *testing.T) {
		isolateConfigEnv(t)

		pf := &ProfilesFile{}
		pf.UpsertProfile(Profile{
			Name:      "saved-main",
			Provider:  "openai",
			BaseURL:   "https://saved.example.invalid/v1",
			Model:     "saved-model",
			API:       "responses",
			APIKeyEnv: "TEST_PROFILE_KEY_ENV",
		})
		if err := SaveProfiles(pf); err != nil {
			t.Fatalf("SaveProfiles: %v", err)
		}
		if err := SaveAPIKey("saved-main", "dummy-saved-key"); err != nil {
			t.Fatalf("SaveAPIKey: %v", err)
		}

		// Set competing env vars; saved profile and saved key should still win.
		t.Setenv("LYON_BUSINESS_BASE_URL", "https://env.example.invalid/v1")
		t.Setenv("LYON_BUSINESS_MODEL", "env-model")
		t.Setenv("LYON_BUSINESS_API", "chat")
		t.Setenv("LYON_BUSINESS_API_KEY", "dummy-lyon-business-env-key")
		t.Setenv("OPENAI_API_KEY", "dummy-openai-env-key")

		p, key, ok := ResolveActiveConnection("", "", "")
		if !ok {
			t.Fatalf("expected configured=true")
		}
		if p.Name != "saved-main" || p.BaseURL != "https://saved.example.invalid/v1" || p.Model != "saved-model" || p.API != "responses" {
			t.Errorf("unexpected resolved profile: %+v", p)
		}
		if key != "dummy-saved-key" {
			t.Errorf("key = %q, want dummy-saved-key", key)
		}

		// If profile's custom APIKeyEnv is set, it takes precedence over key file.
		t.Setenv("TEST_PROFILE_KEY_ENV", "dummy-profile-env-key")
		_, keyFromEnv, ok := ResolveActiveConnection("", "", "")
		if !ok || keyFromEnv != "dummy-profile-env-key" {
			t.Errorf("keyFromEnv = %q (ok=%v), want dummy-profile-env-key", keyFromEnv, ok)
		}
	})

	t.Run("ProfileFallsBackToLyonexAPIKeyWhenNoSavedKey", func(t *testing.T) {
		isolateConfigEnv(t)

		pf := &ProfilesFile{}
		pf.UpsertProfile(Profile{
			Name:     "nokey-profile",
			Provider: "custom",
			BaseURL:  "https://custom.example.invalid/v1",
			Model:    "custom-model",
			API:      "chat",
		})
		if err := SaveProfiles(pf); err != nil {
			t.Fatalf("SaveProfiles: %v", err)
		}
		t.Setenv("LYON_BUSINESS_API_KEY", "dummy-fallback-lyon-business-key")

		p, key, ok := ResolveActiveConnection("", "", "")
		if !ok {
			t.Fatalf("expected configured=true")
		}
		if p.Name != "nokey-profile" || key != "dummy-fallback-lyon-business-key" {
			t.Errorf("got profile=%+v key=%q", p, key)
		}
	})

	t.Run("EnvVarFallbacks", func(t *testing.T) {
		cases := []struct {
			name         string
			env          map[string]string
			wantProvider string
			wantURL      string
			wantModel    string
			wantAPI      string
			wantKey      string
			wantOK       bool
		}{
			{
				name: "LYON_BUSINESS_BASE_URL_with_LYON_BUSINESS_MODEL_and_KEY",
				env: map[string]string{
					"LYON_BUSINESS_BASE_URL": "https://lyon-business.example.invalid/v1",
					"LYON_BUSINESS_MODEL":    "lyon-business-model",
					"LYON_BUSINESS_API":      "responses",
					"LYON_BUSINESS_API_KEY":  "dummy-lyon-business-key",
					"OPENAI_API_KEY":         "dummy-openai-ignored",
				},
				wantProvider: "custom",
				wantURL:      "https://lyon-business.example.invalid/v1",
				wantModel:    "lyon-business-model",
				wantAPI:      "responses",
				wantKey:      "dummy-lyon-business-key",
				wantOK:       true,
			},
			{
				name: "OPENAI_BASE_URL_with_LYON_BUSINESS_MODEL_and_OPENAI_API_KEY",
				env: map[string]string{
					"OPENAI_BASE_URL":     "https://openai-proxy.example.invalid/v1",
					"LYON_BUSINESS_MODEL": "gpt-4o-mini",
					"OPENAI_API_KEY":      "dummy-openai-key",
				},
				wantProvider: "openai",
				wantURL:      "https://openai-proxy.example.invalid/v1",
				wantModel:    "gpt-4o-mini",
				wantAPI:      "chat",
				wantKey:      "dummy-openai-key",
				wantOK:       true,
			},
			{
				name: "OPENAI_API_KEY_preset",
				env: map[string]string{
					"OPENAI_API_KEY": "dummy-openai-only",
				},
				wantProvider: "openai",
				wantURL:      "https://api.openai.com/v1",
				wantModel:    "gpt-4o",
				wantAPI:      "chat",
				wantKey:      "dummy-openai-only",
				wantOK:       true,
			},
			{
				name: "DEEPSEEK_API_KEY_preset",
				env: map[string]string{
					"DEEPSEEK_API_KEY": "dummy-deepseek-only",
				},
				wantProvider: "deepseek",
				wantURL:      "https://api.deepseek.com/v1",
				wantModel:    "deepseek-chat",
				wantAPI:      "chat",
				wantKey:      "dummy-deepseek-only",
				wantOK:       true,
			},
			{
				name: "OPENROUTER_API_KEY_preset",
				env: map[string]string{
					"OPENROUTER_API_KEY": "dummy-openrouter-only",
				},
				wantProvider: "openrouter",
				wantURL:      "https://openrouter.ai/api/v1",
				wantModel:    "openai/gpt-4o-mini",
				wantAPI:      "chat",
				wantKey:      "dummy-openrouter-only",
				wantOK:       true,
			},
			{
				name: "LYON_BUSINESS_BASE_URL_without_model_not_configured",
				env: map[string]string{
					"LYON_BUSINESS_BASE_URL": "https://incomplete.example.invalid/v1",
				},
				wantProvider: "custom",
				wantURL:      "https://incomplete.example.invalid/v1",
				wantModel:    "",
				wantAPI:      "chat",
				wantKey:      "",
				wantOK:       false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				isolateConfigEnv(t)
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				p, key, ok := ResolveActiveConnection("", "", "")
				if ok != tc.wantOK {
					t.Fatalf("configured = %v, want %v (profile=%+v)", ok, tc.wantOK, p)
				}
				if p.Provider != tc.wantProvider {
					t.Errorf("Provider = %q, want %q", p.Provider, tc.wantProvider)
				}
				if p.BaseURL != tc.wantURL {
					t.Errorf("BaseURL = %q, want %q", p.BaseURL, tc.wantURL)
				}
				if p.Model != tc.wantModel {
					t.Errorf("Model = %q, want %q", p.Model, tc.wantModel)
				}
				if p.API != tc.wantAPI {
					t.Errorf("API = %q, want %q", p.API, tc.wantAPI)
				}
				if key != tc.wantKey {
					t.Errorf("key = %q, want %q", key, tc.wantKey)
				}
			})
		}
	})

	t.Run("FlagOverridesWinOverProfileAndEnv", func(t *testing.T) {
		isolateConfigEnv(t)

		pf := &ProfilesFile{}
		pf.UpsertProfile(Profile{
			Name:     "base-profile",
			Provider: "openai",
			BaseURL:  "https://saved.example.invalid/v1",
			Model:    "saved-model",
			API:      "chat",
		})
		if err := SaveProfiles(pf); err != nil {
			t.Fatal(err)
		}
		if err := SaveAPIKey("base-profile", "dummy-profile-key"); err != nil {
			t.Fatal(err)
		}

		t.Setenv("LYON_BUSINESS_BASE_URL", "https://env.example.invalid/v1")
		t.Setenv("LYON_BUSINESS_MODEL", "env-model")
		t.Setenv("LYON_BUSINESS_API", "chat")

		p, key, ok := ResolveActiveConnection(
			"  https://saved.example.invalid:443/override  ",
			"  override-model ",
			"  RESPONSES ",
		)
		if !ok {
			t.Fatalf("expected configured=true")
		}
		if p.BaseURL != "https://saved.example.invalid:443/override" {
			t.Errorf("BaseURL = %q", p.BaseURL)
		}
		if p.Model != "override-model" {
			t.Errorf("Model = %q", p.Model)
		}
		if p.API != "responses" {
			t.Errorf("API = %q, want responses", p.API)
		}
		if key != "dummy-profile-key" {
			t.Errorf("key = %q, want dummy-profile-key", key)
		}

		// Overrides alone without profile/env set Provider & Name to "custom".
		isolateConfigEnv(t)
		t.Setenv("LYON_BUSINESS_API_KEY", "dummy-override-env-key")
		p2, key2, ok2 := ResolveActiveConnection("https://flag-only.example.invalid/v1", "flag-model", "")
		if !ok2 {
			t.Fatalf("expected configured=true with flag overrides")
		}
		if p2.Provider != "custom" || p2.Name != "custom" || p2.API != "chat" || key2 != "dummy-override-env-key" {
			t.Errorf("unexpected flag-only profile=%+v key=%q", p2, key2)
		}
	})
}

func TestLockPathCanonicalAndPlacement(t *testing.T) {
	cfgHome := isolateConfigEnv(t)
	cfgDir, err := ConfigDir()
	if err != nil {
		t.Fatalf("ConfigDir: %v", err)
	}

	realDir := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "ws-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	// Lock paths match across symlinked vs real ancestors even before subdirs exist.
	targetReal := filepath.Join(realDir, ".lyon-business", "permissions.json")
	targetLink := filepath.Join(linkDir, ".lyon-business", "permissions.json")
	lockReal, err := lockPathForTarget(targetReal)
	if err != nil {
		t.Fatalf("lockPathForTarget real: %v", err)
	}
	lockLink, err := lockPathForTarget(targetLink)
	if err != nil {
		t.Fatalf("lockPathForTarget link: %v", err)
	}
	if lockReal != lockLink {
		t.Fatalf("lock path mismatch for symlinked parent:\nreal=%s\nlink=%s", lockReal, lockLink)
	}
	expectedPrefix := filepath.Join(cfgDir, ".locks") + string(filepath.Separator)
	if !strings.HasPrefix(lockReal, expectedPrefix) || !strings.HasSuffix(lockReal, ".lock") {
		t.Fatalf("lockReal = %q, want under %q ending in .lock", lockReal, expectedPrefix)
	}

	// Writing into a project directory creates no .lock clutter inside that directory.
	if err := WriteFileSecure(targetLink, []byte(`{"mode":"auto"}`+"\n")); err != nil {
		t.Fatalf("WriteFileSecure: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(realDir, ".lyon-business"))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "permissions.json" {
		t.Fatalf("unexpected entries in project dir: %+v", entries)
	}

	if err := WithFileLock("  ", func() error { return nil }); err == nil {
		t.Fatal("WithFileLock with empty path must fail")
	}

	// Corrupt profiles.json fails UpdateProfiles without clobbering disk.
	profilesFile := filepath.Join(cfgHome, "lyon-business", "profiles.json")
	if err := WriteFileSecure(profilesFile, []byte("{corrupt")); err != nil {
		t.Fatalf("WriteFileSecure corrupt profiles: %v", err)
	}
	if err := UpdateProfiles(func(pf *ProfilesFile) error {
		pf.UpsertProfile(Profile{Name: "should-not-write", BaseURL: "https://example.invalid/v1", Model: "m"})
		return nil
	}); err == nil {
		t.Fatal("UpdateProfiles on corrupt profiles.json must fail")
	}
	after, err := os.ReadFile(profilesFile)
	if err != nil || string(after) != "{corrupt" {
		t.Fatalf("corrupt profiles.json modified: err=%v content=%q", err, string(after))
	}

	// Fallback lock dir when ConfigDir() cannot be resolved.
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	fallbackTarget := filepath.Join(t.TempDir(), "fallback.json")
	fallbackLock, err := lockPathForTarget(fallbackTarget)
	if err != nil {
		t.Fatalf("lockPathForTarget fallback: %v", err)
	}
	wantFallbackDir := filepath.Join(os.TempDir(), fmt.Sprintf("lyon-business-locks-%d", os.Getuid()))
	if filepath.Dir(fallbackLock) != wantFallbackDir {
		t.Fatalf("fallback lock dir = %q, want %q", filepath.Dir(fallbackLock), wantFallbackDir)
	}
	if err := WriteFileSecure(fallbackTarget, []byte("ok\n")); err != nil {
		t.Fatalf("WriteFileSecure fallback: %v", err)
	}
	info, err := os.Stat(fallbackTarget)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("fallback target stat = %v (err=%v), want mode 0600", info, err)
	}
}

func TestConcurrentGoroutinesWriteFileSecureAndUpdateProfiles(t *testing.T) {
	isolateConfigEnv(t)

	target := filepath.Join(t.TempDir(), "shared.json")
	type payload struct {
		Worker  int    `json:"worker"`
		Iter    int    `json:"iter"`
		Padding string `json:"padding"`
	}

	const workers = 12
	const iters = 10

	var inCrit atomic.Int32
	var maxCrit atomic.Int32
	var critErrs sync.Mutex
	var firstCritErr error

	var wg sync.WaitGroup
	stopReader := make(chan struct{})
	readerErr := make(chan error, 1)
	go func() {
		defer close(readerErr)
		for {
			select {
			case <-stopReader:
				return
			default:
			}
			data, err := os.ReadFile(target)
			if err != nil {
				continue
			}
			var p payload
			if err := json.Unmarshal(data, &p); err != nil {
				readerErr <- fmt.Errorf("corrupt JSON observed: %w (len=%d)", err, len(data))
				return
			}
			if len(p.Padding) != 2048 {
				readerErr <- fmt.Errorf("truncated payload len=%d", len(p.Padding))
				return
			}
		}
	}()

	pad := strings.Repeat("a", 2048)
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range iters {
				if err := WithTargetLock(target, func() error {
					cur := inCrit.Add(1)
					for {
						prev := maxCrit.Load()
						if cur <= prev || maxCrit.CompareAndSwap(prev, cur) {
							break
						}
					}
					if cur != 1 {
						critErrs.Lock()
						if firstCritErr == nil {
							firstCritErr = fmt.Errorf("concurrent entry in WithTargetLock: %d", cur)
						}
						critErrs.Unlock()
					}
					raw, err := json.Marshal(payload{Worker: worker, Iter: i, Padding: pad})
					if err != nil {
						inCrit.Add(-1)
						return err
					}
					err = WriteFileSecureUnlocked(target, raw)
					inCrit.Add(-1)
					return err
				}); err != nil {
					critErrs.Lock()
					if firstCritErr == nil {
						firstCritErr = err
					}
					critErrs.Unlock()
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(stopReader)
	if err := <-readerErr; err != nil {
		t.Fatal(err)
	}
	if firstCritErr != nil {
		t.Fatal(firstCritErr)
	}
	if maxCrit.Load() != 1 {
		t.Fatalf("max concurrent WithTargetLock holders = %d, want 1", maxCrit.Load())
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("target stat = %v (err=%v), want 0600", info, err)
	}

	// Multi-goroutine UpdateProfiles must retain every profile.
	const profWorkers = 16
	errs := make(chan error, profWorkers)
	var pwg sync.WaitGroup
	for w := range profWorkers {
		pwg.Add(1)
		go func(worker int) {
			defer pwg.Done()
			name := fmt.Sprintf("goroutine-prof-%02d", worker)
			errs <- UpdateProfiles(func(pf *ProfilesFile) error {
				pf.UpsertProfile(Profile{
					Name:     name,
					Provider: "custom",
					BaseURL:  "https://example.invalid/v1",
					Model:    "model-" + name,
					API:      "chat",
				})
				return nil
			})
		}(w)
	}
	pwg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("UpdateProfiles goroutine error: %v", err)
		}
	}
	pf, err := LoadProfiles()
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	if len(pf.Profiles) != profWorkers {
		t.Fatalf("got %d profiles, want %d: %+v", len(pf.Profiles), profWorkers, pf.Profiles)
	}
}

func TestConfigFlockHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_CONFIG_FLOCK_HELPER") != "1" {
		return
	}
	mode := os.Getenv("GO_CONFIG_HELPER_MODE")
	switch mode {
	case "target-lock-mutex":
		target := os.Getenv("GO_TARGET_PATH")
		critMarker := os.Getenv("GO_CRIT_MARKER")
		counterPath := os.Getenv("GO_COUNTER_PATH")
		holdMS, err := strconv.Atoi(os.Getenv("GO_HOLD_MS"))
		if err != nil {
			t.Fatalf("invalid GO_HOLD_MS: %v", err)
		}
		if err := WithTargetLock(target, func() error {
			f, err := os.OpenFile(critMarker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return fmt.Errorf("critical section overlap at %s: %w", critMarker, err)
			}
			_ = f.Close()
			defer func() {
				_ = os.Remove(critMarker)
			}()

			count := 0
			if raw, err := os.ReadFile(counterPath); err == nil {
				count, err = strconv.Atoi(strings.TrimSpace(string(raw)))
				if err != nil {
					return err
				}
			} else if !os.IsNotExist(err) {
				return err
			}
			time.Sleep(time.Duration(holdMS) * time.Millisecond)
			return WriteFileSecureUnlocked(counterPath, []byte(strconv.Itoa(count+1)+"\n"))
		}); err != nil {
			t.Fatalf("target-lock-mutex: %v", err)
		}

	case "write-stress":
		target := os.Getenv("GO_TARGET_PATH")
		workerID, err := strconv.Atoi(os.Getenv("GO_WORKER_ID"))
		if err != nil {
			t.Fatalf("invalid GO_WORKER_ID: %v", err)
		}
		iters, err := strconv.Atoi(os.Getenv("GO_ITERS"))
		if err != nil {
			t.Fatalf("invalid GO_ITERS: %v", err)
		}
		pad := strings.Repeat("z", 4096)
		for i := range iters {
			body, err := json.Marshal(struct {
				Worker  int    `json:"worker"`
				Iter    int    `json:"iter"`
				Padding string `json:"padding"`
			}{Worker: workerID, Iter: i, Padding: pad})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			body = append(body, '\n')
			if err := WriteFileSecure(target, body); err != nil {
				t.Fatalf("WriteFileSecure(w=%d,i=%d): %v", workerID, i, err)
			}
		}

	case "update-profiles":
		workerID, err := strconv.Atoi(os.Getenv("GO_WORKER_ID"))
		if err != nil {
			t.Fatalf("invalid GO_WORKER_ID: %v", err)
		}
		perWorker, err := strconv.Atoi(os.Getenv("GO_PROFILES_PER_WORKER"))
		if err != nil {
			t.Fatalf("invalid GO_PROFILES_PER_WORKER: %v", err)
		}
		for i := range perWorker {
			name := fmt.Sprintf("subproc-p-%02d-%02d", workerID, i)
			if err := UpdateProfiles(func(pf *ProfilesFile) error {
				pf.UpsertProfile(Profile{
					Name:     name,
					Provider: "custom",
					BaseURL:  "https://example.invalid/v1",
					Model:    "model-" + name,
					API:      "chat",
				})
				return nil
			}); err != nil {
				t.Fatalf("UpdateProfiles(%s): %v", name, err)
			}
		}

	default:
		t.Fatalf("unknown GO_CONFIG_HELPER_MODE: %q", mode)
	}
}

func runConfigHelperSubprocess(t *testing.T, extraEnv ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestConfigFlockHelperProcess$")
	cmd.Env = append(os.Environ(), "GO_WANT_CONFIG_FLOCK_HELPER=1")
	cmd.Env = append(cmd.Env, extraEnv...)
	return cmd
}

func TestSubprocessWriteFileSecureAndTargetLockFlock(t *testing.T) {
	t.Run("MutualExclusionAndSymlinkCanonicalization", func(t *testing.T) {
		isolateConfigEnv(t)
		realDir := t.TempDir()
		linkDir := filepath.Join(t.TempDir(), "ws-link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		critMarker := filepath.Join(t.TempDir(), "in-critical")
		counterPath := filepath.Join(t.TempDir(), "counter.txt")

		const workers = 6
		cmds := make([]*exec.Cmd, workers)
		outs := make([]strings.Builder, workers)
		for w := range workers {
			baseDir := realDir
			if w%2 == 1 {
				baseDir = linkDir
			}
			target := filepath.Join(baseDir, "nested", "state.json")
			cmd := runConfigHelperSubprocess(t,
				"GO_CONFIG_HELPER_MODE=target-lock-mutex",
				"GO_TARGET_PATH="+target,
				"GO_CRIT_MARKER="+critMarker,
				"GO_COUNTER_PATH="+counterPath,
				"GO_HOLD_MS=20",
			)
			cmd.Stdout = &outs[w]
			cmd.Stderr = &outs[w]
			if err := cmd.Start(); err != nil {
				t.Fatalf("start helper %d: %v", w, err)
			}
			cmds[w] = cmd
		}
		for w, cmd := range cmds {
			if err := cmd.Wait(); err != nil {
				t.Fatalf("helper %d failed: %v\n%s", w, err, outs[w].String())
			}
		}

		if _, err := os.Stat(critMarker); !os.IsNotExist(err) {
			t.Fatalf("critMarker left behind: err=%v", err)
		}
		raw, err := os.ReadFile(counterPath)
		if err != nil {
			t.Fatalf("read counter: %v", err)
		}
		if got := strings.TrimSpace(string(raw)); got != strconv.Itoa(workers) {
			t.Fatalf("counter = %q, want %d (lost increment under flock)", got, workers)
		}
	})

	t.Run("ConcurrentWriteFileSecureZeroCorruption", func(t *testing.T) {
		isolateConfigEnv(t)
		projDir := filepath.Join(t.TempDir(), "proj", ".lyon-business")
		target := filepath.Join(projDir, "state.json")

		stopReader := make(chan struct{})
		readerErr := make(chan error, 1)
		go func() {
			defer close(readerErr)
			for {
				select {
				case <-stopReader:
					return
				default:
				}
				data, err := os.ReadFile(target)
				if err != nil {
					continue
				}
				var parsed struct {
					Worker  int    `json:"worker"`
					Iter    int    `json:"iter"`
					Padding string `json:"padding"`
				}
				if err := json.Unmarshal(data, &parsed); err != nil {
					readerErr <- fmt.Errorf("corrupt JSON during cross-process WriteFileSecure: %w", err)
					return
				}
				if len(parsed.Padding) != 4096 {
					readerErr <- fmt.Errorf("truncated padding len=%d, want 4096", len(parsed.Padding))
					return
				}
			}
		}()

		const workers = 6
		const iters = 12
		cmds := make([]*exec.Cmd, workers)
		outs := make([]strings.Builder, workers)
		for w := range workers {
			cmd := runConfigHelperSubprocess(t,
				"GO_CONFIG_HELPER_MODE=write-stress",
				"GO_TARGET_PATH="+target,
				fmt.Sprintf("GO_WORKER_ID=%d", w),
				fmt.Sprintf("GO_ITERS=%d", iters),
			)
			cmd.Stdout = &outs[w]
			cmd.Stderr = &outs[w]
			if err := cmd.Start(); err != nil {
				t.Fatalf("start write worker %d: %v", w, err)
			}
			cmds[w] = cmd
		}
		for w, cmd := range cmds {
			if err := cmd.Wait(); err != nil {
				close(stopReader)
				t.Fatalf("write worker %d failed: %v\n%s", w, err, outs[w].String())
			}
		}
		close(stopReader)
		if err := <-readerErr; err != nil {
			t.Fatal(err)
		}

		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("stat target: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("target mode = %o, want 0600", info.Mode().Perm())
		}
		entries, err := os.ReadDir(projDir)
		if err != nil {
			t.Fatalf("ReadDir(projDir): %v", err)
		}
		if len(entries) != 1 || entries[0].Name() != "state.json" {
			t.Fatalf("unexpected files in projDir: %+v", entries)
		}
	})
}

func TestSubprocessUpdateProfilesNoLostUpdates(t *testing.T) {
	cfgHome := isolateConfigEnv(t)

	const workers = 8
	const perWorker = 2
	cmds := make([]*exec.Cmd, workers)
	outs := make([]strings.Builder, workers)
	for w := range workers {
		cmd := runConfigHelperSubprocess(t,
			"GO_CONFIG_HELPER_MODE=update-profiles",
			fmt.Sprintf("GO_WORKER_ID=%d", w),
			fmt.Sprintf("GO_PROFILES_PER_WORKER=%d", perWorker),
		)
		cmd.Stdout = &outs[w]
		cmd.Stderr = &outs[w]
		if err := cmd.Start(); err != nil {
			t.Fatalf("start profile worker %d: %v", w, err)
		}
		cmds[w] = cmd
	}
	for w, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("profile worker %d failed: %v\n%s", w, err, outs[w].String())
		}
	}

	pf, err := LoadProfiles()
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	wantTotal := workers * perWorker
	if len(pf.Profiles) != wantTotal {
		t.Fatalf("got %d profiles, want %d: %+v", len(pf.Profiles), wantTotal, pf.Profiles)
	}
	byName := make(map[string]Profile, len(pf.Profiles))
	for _, p := range pf.Profiles {
		byName[p.Name] = p
	}
	for w := range workers {
		for i := range perWorker {
			name := fmt.Sprintf("subproc-p-%02d-%02d", w, i)
			got, ok := byName[name]
			if !ok {
				t.Fatalf("missing profile %q after concurrent subprocess updates", name)
			}
			if got.Model != "model-"+name || got.BaseURL != "https://example.invalid/v1" {
				t.Fatalf("unexpected profile %q: %+v", name, got)
			}
		}
	}

	dirInfo, err := os.Stat(filepath.Join(cfgHome, "lyon-business"))
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("config dir stat = %v (err=%v), want 0700", dirInfo, err)
	}
	fileInfo, err := os.Stat(filepath.Join(cfgHome, "lyon-business", "profiles.json"))
	if err != nil || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("profiles.json stat = %v (err=%v), want 0600", fileInfo, err)
	}
}

func TestProfileEnvironmentAndTimeout(t *testing.T) {
	var pf ProfilesFile
	if err := json.Unmarshal([]byte(`{"env":{"A":"1"},"tmpdir":"a","profiles":[{"env":{"B":"2"},"tmpdir":"b","fallback":["f"]}]}`), &pf); err != nil {
		t.Fatal(err)
	}
	p := pf.Profiles[0]
	if pf.Env["A"] != "1" || p.Env["B"] != "2" || pf.TmpDir != "a" || p.TmpDir != "b" || p.Fallback[0] != "f" {
		t.Fatal("profile fields lost")
	}
	for _, v := range []string{"0", "-1", "3601", "null", "1.5"} {
		var srv MCPServerConfig
		if json.Unmarshal([]byte(`{"tool_timeout_secs":`+v+`}`), &srv) == nil {
			t.Errorf("accepted %s", v)
		}
	}
	var srv MCPServerConfig
	if err := json.Unmarshal([]byte(`{"command":"x","tool_timeout_secs":3600}`), &srv); err != nil || srv.Command != "x" || srv.ToolTimeoutSecs != 3600 {
		t.Fatalf("%+v %v", srv, err)
	}
}

// ModelCredentialMetadata reports the same availability as ModelCredential
// without ever reading keys/<name>.key; the returned key is always empty.
func TestModelCredentialMetadataNeverReadsKeyFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_DATA_HOME", dir)
	for _, k := range []string{"LYON_BUSINESS_API_KEY", "LYON_BUSINESS_BASE_URL", "LYON_BUSINESS_TEST_META_KEY"} {
		t.Setenv(k, "")
	}
	pf := &ProfilesFile{Active: "meta", Profiles: []Profile{{Name: "meta", Provider: "custom", BaseURL: "https://example.test/v1", Model: "m", API: "chat", APIKeyEnv: "LYON_BUSINESS_TEST_META_KEY"}}}
	if err := SaveProfiles(pf); err != nil {
		t.Fatal(err)
	}
	p := pf.Profiles[0]
	if key, ok := p.ModelCredential(); ok || key != "" {
		t.Fatalf("no credential yet: %q %v", key, ok)
	}
	if _, ok := p.ModelCredentialMetadata(); ok {
		t.Fatal("metadata: available without key")
	}
	if err := os.MkdirAll(filepath.Join(dir, "lyon-business", "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "lyon-business", "keys", "meta.key")
	if err := os.WriteFile(keyPath, []byte("sk-file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, ok := p.ModelCredential()
	if !ok || key != "sk-file-secret" {
		t.Fatalf("file credential: %q %v", key, ok)
	}
	mkey, mok := p.ModelCredentialMetadata()
	if !mok || mkey != "" {
		t.Fatalf("metadata: %q %v, want empty key and available", mkey, mok)
	}
	// Metadata is stat-based: a file that exists but holds only whitespace
	// still counts, which is the documented limit of not reading the key.
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.ModelCredentialMetadata(); ok {
		t.Fatal("metadata: available after key file removed")
	}
	t.Setenv("LYON_BUSINESS_TEST_META_KEY", "sk-env")
	if mk, ok := p.ModelCredentialMetadata(); !ok || mk != "" {
		t.Fatalf("metadata env: %q %v", mk, ok)
	}
}

// TestCredentialFamilyIsolation: a saved credential follows the protocol
// family it was saved with. Chat and responses, and the two Azure variants,
// share one; a native selection over the same endpoint is refused unless a
// key is opted in through that family's own variable.
func TestCredentialFamilyIsolation(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"chat", "responses", true},
		{"responses", "chat", true},
		{"azure", "azure-responses", true},
		{"chat", "anthropic", false},
		{"chat", "gemini", false},
		{"chat", "azure", false},
		{"anthropic", "gemini", false},
		{"auto", "chat", false},
		{"", "", false},
	} {
		if got := SameFamily(tc.a, tc.b); got != tc.want {
			t.Errorf("SameFamily(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
	home := isolateConfigEnv(t)
	saveActiveProfile(t, Profile{Name: "chat", Provider: "custom", BaseURL: "https://gw.example/v1", Model: "m", API: "chat", APIKeyEnv: "LYON_BUSINESS_FAMILY_KEY"})
	t.Setenv("LYON_BUSINESS_FAMILY_KEY", "sk-chat")
	t.Setenv("ANTHROPIC_API_KEY", "")
	native, err := ResolveRuntimeProfile("", "", "claude-sonnet-4-5", "anthropic")
	if err != nil {
		t.Fatalf("native selection: %v", err)
	}
	if key, ok := native.ModelCredential(); ok || key != "" {
		t.Fatalf("chat credential reused for anthropic: %q %v", key, ok)
	}
	if _, ok := native.ModelCredentialMetadata(); ok {
		t.Fatal("metadata path reported a credential for the wrong family")
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant")
	if key, ok := native.ModelCredential(); !ok || key != "sk-ant" {
		t.Fatalf("opted-in anthropic key: %q %v", key, ok)
	}
	same, err := ResolveRuntimeProfile("", "", "gpt-4.1", "responses")
	if err != nil {
		t.Fatalf("responses selection: %v", err)
	}
	if key, ok := same.ModelCredential(); !ok || key != "sk-chat" {
		t.Fatalf("chat key must serve responses: %q %v", key, ok)
	}
	_ = filepath.Join(home, "profiles.json")
}

// TestAmbientTuningPrecedence: the environment version beats the saved
// value and the saved value beats the wire default; LYON_BUSINESS_BASE_URL is read
// before a native preset root, and Azure direct mode accepts it.
func TestAmbientTuningPrecedence(t *testing.T) {
	isolateConfigEnv(t)
	saveActiveProfile(t, Profile{Name: "az", BaseURL: "https://r.openai.azure.com/openai/deployments", Model: "dep", API: "azure", APIVersion: "2024-10-21"})
	t.Setenv(EnvAPIVersion, "2025-01-01-preview")
	if p, err := ResolveRuntimeProfile("", "", "", ""); err != nil || p.APIVersion != "2025-01-01-preview" {
		t.Fatalf("env must beat saved: %+v %v", p, err)
	}
	t.Setenv(EnvAPIVersion, "")
	if p, err := ResolveRuntimeProfile("", "", "", ""); err != nil || p.APIVersion != "2024-10-21" {
		t.Fatalf("saved must beat default: %+v %v", p, err)
	}
	t.Setenv("LYON_BUSINESS_BASE_URL", "https://gw.example/anthropic")
	if p, err := ResolveRuntimeProfile("", "", "claude-sonnet-4-5", "anthropic"); err != nil || p.BaseURL != "https://gw.example/anthropic" {
		t.Fatalf("env root must precede the native preset: %+v %v", p, err)
	}
	// A saved root of the same family is the user's own selection: the
	// environment does not override it.
	if p, err := ResolveRuntimeProfile("", "", "dep", "azure"); err != nil || p.BaseURL != "https://r.openai.azure.com/openai/deployments" {
		t.Fatalf("saved azure root must stand: %+v %v", p, err)
	}
	isolateConfigEnv(t)
	t.Setenv("LYON_BUSINESS_BASE_URL", "https://gw.example/azure/openai")
	if p, err := ResolveRuntimeProfile("", "", "dep", "azure"); err != nil || p.BaseURL != "https://gw.example/azure/openai" {
		t.Fatalf("azure direct mode must accept the env root: %+v %v", p, err)
	}
	isolateConfigEnv(t)
	t.Setenv("LYON_BUSINESS_BASE_URL", "")
	saveActiveProfile(t, Profile{Name: "az", BaseURL: "", Model: "dep", API: "azure", APIVersion: "2024-10-21"})
	if _, err := ResolveRuntimeProfile("", "", "dep", "azure"); !errors.Is(err, ErrResourceURLRequired) {
		t.Fatalf("azure without any root: %v", err)
	}
	t.Setenv("LYON_BUSINESS_BASE_URL", "https://gw.example/v1")
	if p, err := ResolveRuntimeProfile("", "", "gpt-4.1", "chat"); err != nil || p.BaseURL != "https://gw.example/v1" {
		t.Fatalf("chat takes the env root: %+v %v", p, err)
	}
	t.Setenv("LYON_BUSINESS_BASE_URL", "")
	if p, err := ResolveRuntimeProfile("", "", "gpt-4.1", "chat"); err != nil || p.BaseURL != PresetRoots["chat"] {
		t.Fatalf("chat keeps its preset root: %+v %v", p, err)
	}
}
