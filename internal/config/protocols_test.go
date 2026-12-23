package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
)

func intp(n int) *int { return &n }

// TestBuiltinProviderPresets pins the picker: the compatible providers keep
// their order, the legacy Ollama /v1 entry survives under its own ID, the
// native selections precede Custom, and every default API is a real label.
func TestBuiltinProviderPresets(t *testing.T) {
	presets := BuiltinProviders()
	var ids []string
	for _, p := range presets {
		ids = append(ids, p.ID)
		if _, err := model.ParseAPI(p.DefaultAPI); err != nil {
			t.Errorf("%s: default API %q: %v", p.ID, p.DefaultAPI, err)
		}
		if p.URLRequired && p.DefaultURL != "" {
			t.Errorf("%s: a preset that requires the resource URL must not default one", p.ID)
		}
	}
	want := []string{"openai", "deepseek", "openrouter", "ollama-openai", "anthropic", "gemini", "azure", "azure-responses", "ollama", "bedrock", "custom"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("preset order = %v, want %v", ids, want)
	}
	byID := map[string]ProviderPreset{}
	for _, p := range presets {
		byID[p.ID] = p
		if p.RegionRequired && (p.DefaultURL != "" || p.URLRequired) {
			t.Errorf("%s: a regional preset derives its root and must not default or require a URL", p.ID)
		}
	}
	legacy := byID["ollama-openai"]
	if legacy.DefaultURL != "http://localhost:11434/v1" || legacy.DefaultAPI != "chat" || !legacy.KeyOptional || legacy.DefaultKeyEnv != "" {
		t.Fatalf("legacy ollama picker changed: %+v", legacy)
	}
	native := byID["ollama"]
	if native.DefaultURL != "http://127.0.0.1:11434" || native.DefaultAPI != "ollama" || !native.KeyOptional || native.DefaultKeyEnv != "" || native.DefaultModel != "qwen2.5-coder:7b" {
		t.Fatalf("native ollama preset = %+v", native)
	}
	for id, p := range map[string]ProviderPreset{
		"anthropic":       {ID: "anthropic", DisplayName: "Anthropic Messages", DefaultURL: "https://api.anthropic.com/v1", DefaultModel: "claude-sonnet-4-5", DefaultAPI: "anthropic", DefaultKeyEnv: "ANTHROPIC_API_KEY"},
		"gemini":          {ID: "gemini", DisplayName: "Google Gemini", DefaultURL: "https://generativelanguage.googleapis.com/v1beta", DefaultModel: "gemini-2.5-flash", DefaultAPI: "gemini", DefaultKeyEnv: "GEMINI_API_KEY", AltKeyEnv: "GOOGLE_API_KEY"},
		"azure":           {ID: "azure", DisplayName: "Azure OpenAI Chat", DefaultAPI: "azure", DefaultKeyEnv: "AZURE_OPENAI_API_KEY", URLRequired: true, ModelRequired: true},
		"azure-responses": {ID: "azure-responses", DisplayName: "Azure OpenAI Responses", DefaultAPI: "azure-responses", DefaultKeyEnv: "AZURE_OPENAI_API_KEY", URLRequired: true, ModelRequired: true},
		"bedrock":         {ID: "bedrock", DisplayName: "Amazon Bedrock", DefaultAPI: "bedrock", KeyOptional: true, ModelRequired: true, RegionRequired: true},
	} {
		if !reflect.DeepEqual(byID[id], p) {
			t.Errorf("%s = %+v, want %+v", id, byID[id], p)
		}
	}
	for _, id := range []string{"anthropic", "gemini", "ollama"} {
		if PresetRoots[id] != byID[id].DefaultURL {
			t.Errorf("preset root %s = %q, picker shows %q", id, PresetRoots[id], byID[id].DefaultURL)
		}
	}
	if _, has := PresetRoots["azure"]; has {
		t.Fatal("azure has no preset root: the resource URL is the user's")
	}
	if _, has := PresetRoots["bedrock"]; has {
		t.Fatal("bedrock has no fixed preset root: the region names the runtime")
	}
}

// TestProfileValidate covers every saved tuning field: ranges and formats,
// the protocol each field belongs to, and the fixed text that never quotes
// the saved value.
func TestProfileValidate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile Profile
		want    error
	}{
		{name: "bare", profile: Profile{Name: "p"}},
		{name: "anthropic tuned", profile: Profile{API: "anthropic", MaxTokens: intp(12000), PromptCache: true}},
		{name: "azure version", profile: Profile{API: "azure", APIVersion: "2024-10-21", Auth: model.AuthAPIKey}},
		{name: "azure responses bearer", profile: Profile{API: "azure-responses", APIVersion: "2025-03-01-preview", Auth: model.AuthBearer}},
		{name: "bedrock signed", profile: Profile{API: "bedrock", Auth: model.AuthSigV4, Region: "us-east-1", MaxTokens: intp(1), PromptCache: true}},
		{name: "bedrock cn region", profile: Profile{API: "bedrock", Region: "cn-north-1"}},
		{name: "ollama options", profile: Profile{API: "ollama", NumCtx: intp(1), KeepAlive: "-1"}},
		{name: "max_tokens lower bound", profile: Profile{API: "anthropic", MaxTokens: intp(0)}, want: model.ErrInvalidOptions},
		{name: "max_tokens upper bound", profile: Profile{API: "gemini", MaxTokens: intp(model.MaxMaxTokens + 1)}, want: model.ErrInvalidOptions},
		{name: "num_ctx zero", profile: Profile{API: "ollama", NumCtx: intp(0)}, want: model.ErrInvalidOptions},
		{name: "num_ctx range", profile: Profile{API: "ollama", NumCtx: intp(model.MaxNumCtx + 1)}, want: model.ErrInvalidOptions},
		{name: "keep_alive unit", profile: Profile{API: "ollama", KeepAlive: "10x"}, want: model.ErrInvalidOptions},
		{name: "keep_alive fraction", profile: Profile{API: "ollama", KeepAlive: "1.5h"}, want: model.ErrInvalidOptions},
		{name: "keep_alive bytes", profile: Profile{API: "ollama", KeepAlive: "1" + strings.Repeat("0", 40)}, want: model.ErrInvalidOptions},
		{name: "api_version shape", profile: Profile{API: "azure", APIVersion: "20241021"}, want: model.ErrInvalidOptions},
		{name: "api_version calendar", profile: Profile{API: "azure", APIVersion: "2024-02-30"}, want: model.ErrInvalidOptions},
		{name: "api_version on chat", profile: Profile{API: "chat", APIVersion: "2024-10-21"}, want: model.ErrInvalidOptions},
		{name: "api_version on anthropic", profile: Profile{API: "anthropic", APIVersion: "2024-10-21"}, want: model.ErrInvalidOptions},
		{name: "auth shape", profile: Profile{API: "azure", Auth: "sso"}, want: model.ErrInvalidOptions},
		{name: "auth on anthropic", profile: Profile{API: "anthropic", Auth: model.AuthBearer}, want: model.ErrInvalidOptions},
		{name: "auth on chat", profile: Profile{API: "chat", Auth: model.AuthAPIKey}, want: model.ErrInvalidOptions},
		{name: "sigv4 on azure", profile: Profile{API: "azure", Auth: model.AuthSigV4}, want: model.ErrInvalidOptions},
		{name: "region on anthropic", profile: Profile{API: "anthropic", Region: "us-east-1"}, want: model.ErrInvalidOptions},
		{name: "region shape", profile: Profile{API: "bedrock", Region: "us-east-1-extra"}, want: model.ErrInvalidOptions},
		{name: "region case", profile: Profile{API: "bedrock", Region: "US-EAST-1"}, want: nil},
		{name: "unknown label", profile: Profile{API: "weird"}, want: model.ErrUnknownAPI},
		{name: "auto profile skips compatibility", profile: Profile{AutoAPI: true, API: "chat", Auth: model.AuthBearer, APIVersion: "2024-10-21", Region: "us-east-1"}},
		{name: "unpinned profile skips compatibility", profile: Profile{API: "auto", APIVersion: "2024-10-21"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.profile.Validate()
			if tc.want == nil {
				if err != nil {
					t.Fatalf("rejected: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
		})
	}
	secret := "sk-live-0123456789abcdef"
	for _, p := range []Profile{
		{API: "ollama", KeepAlive: secret},
		{API: "azure", APIVersion: secret},
		{API: "azure", Auth: secret},
		{API: "bedrock", Region: secret},
		{API: secret},
	} {
		err := p.Validate()
		if err == nil || !errors.Is(err, model.ErrInvalidOptions) && !errors.Is(err, model.ErrUnknownAPI) {
			t.Fatalf("%+v: %v", p, err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error quotes the saved value: %v", err)
		}
	}
	// Options maps the saved fields onto the model's tuning one to one.
	p := Profile{APIVersion: "2024-10-21", Auth: model.AuthBearer, Region: "us-east-1", MaxTokens: intp(5), PromptCache: true, NumCtx: intp(6), KeepAlive: "7m"}
	want := model.Options{APIVersion: "2024-10-21", AuthMode: model.AuthBearer, AWSRegion: "us-east-1", MaxTokens: intp(5), PromptCache: true, NumCtx: intp(6), KeepAlive: "7m"}
	if got := p.Options(); !reflect.DeepEqual(got, want) || got.MaxTokens == p.MaxTokens {
		t.Fatalf("Options = %+v, want %+v (and copied pointers)", got, want)
	}
}

// TestProfileTuningJSON checks the saved shape: the tuning fields round-trip
// under their own names, stay absent when unset, and a wrong type is a
// load failure rather than a silently ignored value.
func TestProfileTuningJSON(t *testing.T) {
	full := Profile{Name: "work", Provider: "azure-responses", BaseURL: "https://work.openai.azure.com/openai", Model: "deployment-a", API: "azure-responses", APIKeyEnv: "AZURE_OPENAI_API_KEY", APIVersion: "2025-03-01-preview", MaxTokens: intp(12000), PromptCache: true, NumCtx: intp(4096), KeepAlive: "10m", Auth: model.AuthAPIKey, Region: "us-east-1"}
	data, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	var back Profile
	if err := json.Unmarshal(data, &back); err != nil || !reflect.DeepEqual(back, full) {
		t.Fatalf("round trip: %+v %v", back, err)
	}
	for _, key := range []string{`"api_version":"2025-03-01-preview"`, `"max_tokens":12000`, `"prompt_cache":true`, `"num_ctx":4096`, `"keep_alive":"10m"`, `"auth":"api-key"`, `"region":"us-east-1"`} {
		if !strings.Contains(string(data), key) {
			t.Errorf("saved JSON lacks %s: %s", key, data)
		}
	}
	bare, _ := json.Marshal(Profile{Name: "bare"})
	for _, key := range []string{"api_version", "max_tokens", "prompt_cache", "num_ctx", "keep_alive", `"auth"`, "region"} {
		if strings.Contains(string(bare), key) {
			t.Errorf("unset tuning persisted: %s in %s", key, bare)
		}
	}
	isolateConfigEnv(t)
	dir, _ := ConfigDir()
	if err := os.MkdirAll(dir, DirMode); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"string max_tokens":   `{"profiles":[{"name":"p","api":"anthropic","max_tokens":"12000"}]}`,
		"float num_ctx":       `{"profiles":[{"name":"p","api":"ollama","num_ctx":1.5}]}`,
		"string prompt_cache": `{"profiles":[{"name":"p","prompt_cache":"true"}]}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, "profiles.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadProfiles(); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	// A negative value has the right type, so it loads; the resolver
	// refuses it.
	if err := os.WriteFile(filepath.Join(dir, "profiles.json"), []byte(`{"active":"p","profiles":[{"name":"p","api":"anthropic","base_url":"https://api.anthropic.com/v1","model":"claude-sonnet-4-5","max_tokens":-1}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ResolveConnection("", "", "", ""); !errors.Is(err, model.ErrInvalidOptions) {
		t.Fatalf("negative max_tokens: %v", err)
	}
}

func saveActiveProfile(t *testing.T, p Profile) {
	t.Helper()
	pf := &ProfilesFile{}
	pf.UpsertProfile(p)
	if err := SaveProfiles(pf); err != nil {
		t.Fatal(err)
	}
}

// TestResolveProfileSelectors walks the selection order with the real
// resolver: an explicit label beats the saved api, which beats LYONEX_API;
// auto reads the final URL and model, so native hosts select their own
// protocol while the profile keeps recording the choice as automatic.
func TestResolveProfileSelectors(t *testing.T) {
	for _, tc := range []struct {
		name         string
		base, model_ string
		want         string
	}{
		{"anthropic host", "https://api.anthropic.com/v1", "claude-sonnet-4-5", "anthropic"},
		{"anthropic unversioned", "https://api.anthropic.com", "claude-sonnet-4-5", "anthropic"},
		{"gemini host", "https://generativelanguage.googleapis.com/v1beta", "gemini-2.5-flash", "gemini"},
		{"gemini openai path stays compatible", "https://generativelanguage.googleapis.com/v1beta/openai", "gemini-2.5-flash", "chat"},
		{"loopback 11434", "http://127.0.0.1:11434", "qwen2.5-coder:7b", "ollama"},
		{"loopback /api", "http://localhost:11434/api", "qwen2.5-coder:7b", "ollama"},
		{"loopback /v1 stays compatible", "http://localhost:11434/v1", "qwen2.5-coder:7b", "chat"},
		{"azure chat suffix", "https://work.openai.azure.com/openai/deployments/dep/chat/completions", "dep", "azure"},
		{"azure root", "https://work.openai.azure.com", "gpt-5", "azure-responses"},
		{"gateway gpt-5", "https://gateway.example/v1", "gpt-5-mini", "responses"},
		{"gateway claude is chat", "https://gateway.example/v1", "claude-sonnet-4-5", "chat"},
		{"gateway gemini is chat", "https://gateway.example/v1", "gemini-2.5-flash", "chat"},
		{"lookalike host is not anthropic", "https://api.anthropic.com.evil.example/v1", "claude-sonnet-4-5", "chat"},
		{"unconfigured", "", "", "chat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateConfigEnv(t)
			p, err := ResolveRuntimeProfile("", tc.base, tc.model_, "")
			if err != nil {
				t.Fatal(err)
			}
			if p.API != tc.want || !p.AutoAPI {
				t.Fatalf("api = %q auto = %v, want %q auto", p.API, p.AutoAPI, tc.want)
			}
			if tc.base != "" && p.BaseURL != tc.base || tc.model_ != "" && p.Model != tc.model_ {
				t.Fatalf("overrides lost: %+v", p)
			}
		})
	}
	t.Run("explicit labels win on native hosts", func(t *testing.T) {
		isolateConfigEnv(t)
		p, err := ResolveRuntimeProfile("", "https://api.anthropic.com/v1", "claude-sonnet-4-5", "chat")
		if err != nil || p.API != "chat" || p.AutoAPI {
			t.Fatalf("%+v %v", p, err)
		}
		for _, raw := range []string{" Anthropic ", "GEMINI", "Azure-Responses", "OLLAMA"} {
			p, err := ResolveRuntimeProfile("", "https://gateway.example/v1", "m", raw)
			if err != nil || p.AutoAPI || p.API != strings.ToLower(strings.TrimSpace(raw)) {
				t.Fatalf("%q: api %q auto %v err %v", raw, p.API, p.AutoAPI, err)
			}
		}
	})
	t.Run("selector precedence", func(t *testing.T) {
		isolateConfigEnv(t)
		saveActiveProfile(t, Profile{Name: "saved", Provider: "custom", BaseURL: "https://gateway.example/v1", Model: "m", API: "chat"})
		if p, _ := ResolveRuntimeProfile("", "", "", ""); p.API != "chat" || p.AutoAPI {
			t.Fatalf("saved: %+v", p)
		}
		t.Setenv("LYONEX_API", "responses")
		if p, _ := ResolveRuntimeProfile("", "", "", ""); p.API != "chat" {
			t.Fatalf("saved must beat env: %+v", p)
		}
		if p, _ := ResolveRuntimeProfile("", "", "", "auto"); p.API != "chat" || !p.AutoAPI {
			t.Fatalf("explicit auto bypasses saved and env: %+v", p)
		}
		if p, _ := ResolveRuntimeProfile("", "", "", "responses"); p.API != "responses" || p.AutoAPI {
			t.Fatalf("override beats saved and env: %+v", p)
		}
		saveActiveProfile(t, Profile{Name: "saved", Provider: "custom", BaseURL: "https://gateway.example/v1", Model: "gpt-5", API: "chat"})
		if p, _ := ResolveRuntimeProfile("", "", "", "auto"); p.API != "responses" || !p.AutoAPI {
			t.Fatalf("auto re-resolves against the model: %+v", p)
		}
	})
	t.Run("unknown labels", func(t *testing.T) {
		isolateConfigEnv(t)
		check := func(err error) {
			t.Helper()
			if !errors.Is(err, model.ErrUnknownAPI) {
				t.Fatalf("%v", err)
			}
			if strings.Contains(err.Error(), "weird") {
				t.Fatalf("error quotes the label: %v", err)
			}
		}
		if p, err := ResolveRuntimeProfile("", "", "", "weird"); true {
			check(err)
			if p.API != "weird" || p.AutoAPI {
				t.Fatalf("failed selection reported as %+v", p)
			}
		}
		t.Setenv("LYONEX_API", "weird")
		_, err := ResolveRuntimeProfile("", "", "", "")
		check(err)
		t.Setenv("LYONEX_API", "")
		saveActiveProfile(t, Profile{Name: "saved", BaseURL: "https://gateway.example/v1", Model: "m", API: "weird"})
		_, err = ResolveRuntimeProfile("", "", "", "")
		check(err)
		// A valid override still selects over a saved label no route knows.
		saveActiveProfile(t, Profile{Name: "saved", BaseURL: "https://gateway.example/v1", Model: "m", API: "weird"})
		if p, err := ResolveRuntimeProfile("", "", "", "chat"); err != nil || p.API != "chat" {
			t.Fatalf("%+v %v", p, err)
		}
	})
	t.Run("explicit native direct mode", func(t *testing.T) {
		isolateConfigEnv(t)
		t.Setenv("OPENAI_API_KEY", "sk-openai-0123456789")
		for api, root := range PresetRoots {
			p, _, _, err := ResolveConnection("", "", "some-model", api)
			if err != nil || p.BaseURL != root || p.API != api || p.APIKeyEnv != "" || p.Provider != api {
				t.Fatalf("%s: %+v %v", api, p, err)
			}
		}
		if p, _ := ResolveRuntimeProfile("", "", "m", "gemini"); p.APIKeyEnv == "OPENAI_API_KEY" {
			t.Fatalf("openai inference leaked a key binding: %+v", p)
		}
		if _, _, ok, err := ResolveConnection("", "", "", "anthropic"); err == nil || !errors.Is(err, ErrModelRequired) || ok {
			t.Fatalf("native without a model: ok=%v err=%v", ok, err)
		}
		for _, api := range []string{"azure", "azure-responses"} {
			if _, err := ResolveRuntimeProfile("", "", "dep", api); !errors.Is(err, ErrResourceURLRequired) {
				t.Fatalf("%s without a resource URL: %v", api, err)
			}
		}
		// Bedrock's root is regional: the ambient region names it, the
		// profile keeps that region, and nothing is derived without one.
		if _, err := ResolveRuntimeProfile("", "", "m", "bedrock"); !errors.Is(err, ErrRegionRequired) {
			t.Fatalf("bedrock without a region: %v", err)
		}
		t.Setenv("AWS_REGION", "eu-west-1")
		if p, _, _, err := ResolveConnection("", "", "m", "bedrock"); err != nil || p.BaseURL != model.BedrockRuntimeRoot("eu-west-1") || p.Region != "eu-west-1" || p.API != "bedrock" || p.APIKeyEnv != "" || p.Provider != "bedrock" {
			t.Fatalf("bedrock: %+v %v", p, err)
		}
		t.Setenv("AWS_REGION", "cn-north-1")
		if p, err := ResolveRuntimeProfile("", "", "m", "bedrock"); err != nil || p.BaseURL != "https://bedrock-runtime.cn-north-1.amazonaws.com.cn" {
			t.Fatalf("bedrock cn partition: %+v %v", p, err)
		}
		t.Setenv("AWS_REGION", "not a region")
		if _, err := ResolveRuntimeProfile("", "", "m", "bedrock"); !errors.Is(err, model.ErrInvalidOptions) {
			t.Fatalf("bedrock with a malformed ambient region: %v", err)
		}
		// The transient --aws-region is ahead of the ambient region: it
		// names the root over a malformed ambient one and with none at
		// all, and a malformed flag is the option error even beside a
		// valid ambient region rather than a silent fallback.
		if p, _, _, err := ResolveConnectionWithRegion("", "", "m", "bedrock", "us-west-2"); err != nil || p.BaseURL != model.BedrockRuntimeRoot("us-west-2") || p.Region != "us-west-2" || p.API != "bedrock" || p.Provider != "bedrock" {
			t.Fatalf("bedrock flag region over the ambient: %+v %v", p, err)
		}
		t.Setenv("AWS_REGION", "")
		if p, _, _, err := ResolveConnectionWithRegion("", "", "m", "bedrock", "us-west-2"); err != nil || p.BaseURL != model.BedrockRuntimeRoot("us-west-2") || p.Region != "us-west-2" {
			t.Fatalf("bedrock flag region without ambient: %+v %v", p, err)
		}
		t.Setenv("AWS_REGION", "eu-west-1")
		if _, _, _, err := ResolveConnectionWithRegion("", "", "m", "bedrock", "not a region"); !errors.Is(err, model.ErrInvalidOptions) {
			t.Fatalf("bedrock with a malformed flag region: %v", err)
		}
		t.Setenv("AWS_REGION", "")
		// A given base is kept as typed and the ambient region still lands.
		t.Setenv("AWS_REGION", "eu-west-1")
		if p, err := ResolveRuntimeProfile("", "https://bedrock-proxy.corp", "m", "bedrock"); err != nil || p.BaseURL != "https://bedrock-proxy.corp" || p.Region != "eu-west-1" {
			t.Fatalf("bedrock custom base: %+v %v", p, err)
		}
		// With a base the native selection is complete and keeps the base.
		p, err := ResolveRuntimeProfile("", "https://proxy.example/anthropic", "m", "anthropic")
		if err != nil || p.BaseURL != "https://proxy.example/anthropic" {
			t.Fatalf("%+v %v", p, err)
		}
	})
	t.Run("ambient tuning feeds only its family", func(t *testing.T) {
		isolateConfigEnv(t)
		t.Setenv(EnvAPIVersion, "2025-01-01-preview")
		t.Setenv("AWS_REGION", "eu-west-1")
		t.Setenv(EnvAWSRegion, "ap-south-1")
		p, err := ResolveRuntimeProfile("", "https://gateway.example/v1", "m", "")
		if err != nil || p.APIVersion != "" || p.Region != "" {
			t.Fatalf("ambient tuning reached chat: %+v %v", p, err)
		}
		p, err = ResolveRuntimeProfile("", "https://work.openai.azure.com/openai/deployments/dep", "dep", "")
		if err != nil || p.API != "azure" || p.APIVersion != "2025-01-01-preview" || p.Region != "" {
			t.Fatalf("azure: %+v %v", p, err)
		}
		saveActiveProfile(t, Profile{Name: "az", BaseURL: "https://work.openai.azure.com/openai", Model: "dep", API: "azure", APIVersion: "2024-10-21"})
		if p, _ := ResolveRuntimeProfile("", "", "", ""); p.APIVersion != "2025-01-01-preview" {
			t.Fatalf("environment version must beat the saved value: %+v", p)
		}
		t.Setenv(EnvAPIVersion, "")
		if p, _ := ResolveRuntimeProfile("", "", "", ""); p.APIVersion != "2024-10-21" {
			t.Fatalf("saved version must beat the default: %+v", p)
		}
		saveActiveProfile(t, Profile{Name: "bed", Provider: "bedrock", BaseURL: "https://bedrock-runtime.us-east-1.amazonaws.com", Model: "vendor.model-v1:0", API: "bedrock"})
		if p, _ := ResolveRuntimeProfile("", "", "", ""); p.API != "bedrock" || p.Region != "ap-south-1" {
			t.Fatalf("bedrock: %+v", p)
		}
		t.Setenv(EnvAWSRegion, "")
		if p, _ := ResolveRuntimeProfile("", "", "", ""); p.Region != "eu-west-1" {
			t.Fatalf("AWS_REGION: %+v", p)
		}
		t.Setenv("AWS_REGION", "")
		t.Setenv("AWS_DEFAULT_REGION", "sa-east-1")
		if p, _ := ResolveRuntimeProfile("", "", "", ""); p.Region != "sa-east-1" {
			t.Fatalf("AWS_DEFAULT_REGION: %+v", p)
		}
	})
	t.Run("saved tuning is judged against the saved protocol", func(t *testing.T) {
		isolateConfigEnv(t)
		saveActiveProfile(t, Profile{Name: "az", Provider: "azure", BaseURL: "https://work.openai.azure.com/openai", Model: "dep", API: "azure", APIVersion: "2024-10-21", Auth: model.AuthBearer})
		if _, _, _, err := ResolveConnection("", "", "", ""); err != nil {
			t.Fatalf("valid azure profile: %v", err)
		}
		// A transient switch to chat keeps the saved tuning but cannot
		// honor its auth family: the model refuses the mismatch.
		p, err := ResolveRuntimeProfile("", "", "", "chat")
		if err != nil || p.Auth != model.AuthBearer || p.API != "chat" {
			t.Fatalf("%+v %v", p, err)
		}
		if err := model.CheckOptions(model.APIChat, p.Options()); !errors.Is(err, model.ErrInvalidOptions) {
			t.Fatalf("auth family mismatch accepted: %v", err)
		}
		saveActiveProfile(t, Profile{Name: "bad", Provider: "custom", BaseURL: "https://gateway.example/v1", Model: "m", API: "chat", APIVersion: "2024-10-21"})
		if _, _, _, err := ResolveConnection("", "", "", ""); !errors.Is(err, model.ErrInvalidOptions) {
			t.Fatalf("api_version saved on chat: %v", err)
		}
		if _, _, _, err := ResolveConnection("", "", "", "azure-responses"); err != nil {
			t.Fatalf("an override is not judged by the saved protocol: %v", err)
		}
		saveActiveProfile(t, Profile{Name: "auto", Provider: "custom", BaseURL: "https://work.openai.azure.com/openai", Model: "dep", Auth: model.AuthBearer, APIVersion: "2024-06-01"})
		if p, _, _, err := ResolveConnection("", "", "", ""); err != nil || p.API != "azure" || !p.AutoAPI {
			t.Fatalf("auto azure profile: %+v %v", p, err)
		}
	})
	t.Run("legacy wrappers keep their shape", func(t *testing.T) {
		isolateConfigEnv(t)
		if model_, api := RuntimeModel("https://api.anthropic.com/v1", "claude-sonnet-4-5", ""); model_ != "claude-sonnet-4-5" || api != "anthropic" {
			t.Fatalf("RuntimeModel = %q %q", model_, api)
		}
		p, key, ok := SelectedConnection("", "", "", "weird")
		if ok || key != "" || p.API != "weird" || p.AutoAPI {
			t.Fatalf("legacy wrapper on an unknown label: %+v %v %q", p, ok, key)
		}
	})
}

// TestUpsertProfileKeepsSelectionShape: an automatic selection is saved as
// an omission, a pinned one as its label, and the tuning fields travel with
// the profile unchanged.
func TestUpsertProfileKeepsSelectionShape(t *testing.T) {
	isolateConfigEnv(t)
	pf := &ProfilesFile{}
	pf.UpsertProfile(Profile{Name: "auto", BaseURL: "https://api.anthropic.com/v1", Model: "claude-sonnet-4-5", API: "anthropic", AutoAPI: true, MaxTokens: intp(9000), PromptCache: true})
	pf.UpsertProfile(Profile{Name: "pinned", BaseURL: "https://api.anthropic.com/v1", Model: "claude-sonnet-4-5", API: "chat", KeepAlive: "5m"})
	if err := SaveProfiles(pf); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadProfiles()
	if err != nil || len(loaded.Profiles) != 2 {
		t.Fatalf("%+v %v", loaded, err)
	}
	auto, pinned := loaded.Profiles[0], loaded.Profiles[1]
	if auto.API != "" || auto.MaxTokens == nil || *auto.MaxTokens != 9000 || !auto.PromptCache {
		t.Fatalf("automatic profile saved as a label: %+v", auto)
	}
	if pinned.API != "chat" || pinned.KeepAlive != "5m" || pinned.MaxTokens != nil {
		t.Fatalf("pinned profile: %+v", pinned)
	}
	p, _, _, err := ResolveConnection("", "", "", "")
	if err != nil || p.AutoAPI || p.API != "chat" || p.Name != "pinned" || p.KeepAlive != "5m" {
		t.Fatalf("pinned: %+v %v", p, err)
	}
	// The loaded automatic profile resolves to the native protocol while
	// staying automatic, so a re-save keeps the omission.
	if err := UpdateProfiles(func(pf *ProfilesFile) error { pf.Active, pf.LastProfile = "auto", "auto"; return nil }); err != nil {
		t.Fatal(err)
	}
	p, _, _, err = ResolveConnection("", "", "", "")
	if err != nil || !p.AutoAPI || p.API != "anthropic" || p.Name != "auto" || *p.MaxTokens != 9000 || !p.PromptCache {
		t.Fatalf("%+v %v", p, err)
	}
	if err := UpdateProfiles(func(pf *ProfilesFile) error { pf.UpsertProfile(p); return nil }); err != nil {
		t.Fatal(err)
	}
	again, _ := LoadProfiles()
	if got := again.profileByName("auto"); got == nil || got.API != "" || got.MaxTokens == nil || *got.MaxTokens != 9000 {
		t.Fatalf("re-saved automatic profile: %+v", got)
	}
}

// TestNativeModelScope binds a native listing to the whole identity while
// the compatible wires keep their legacy key, and never stores a credential.
func TestNativeModelScope(t *testing.T) {
	isolateConfigEnv(t)
	base := Profile{Name: "claude", Provider: "anthropic", BaseURL: "https://api.anthropic.com/v1", Model: "claude-sonnet-4-5", API: "anthropic", APIKeyEnv: "CLAUDE_TEST_KEY"}
	t.Setenv("CLAUDE_TEST_KEY", "sk-ant-scope-key-0123456789")
	scope := base.ModelScope()
	if !strings.HasPrefix(scope, "native-") || len(scope) != len("native-")+64 {
		t.Fatalf("scope = %q", scope)
	}
	for name, change := range map[string]func(Profile) Profile{
		"model":          func(p Profile) Profile { p.Model = "claude-opus-4-1"; return p },
		"trailing slash": func(p Profile) Profile { p.BaseURL += "/"; return p },
		"case of host":   func(p Profile) Profile { p.BaseURL = "https://API.Anthropic.com/v1"; return p },
	} {
		if got := change(base).ModelScope(); got != scope {
			t.Errorf("%s changed the scope: %q", name, got)
		}
	}
	for name, change := range map[string]func(Profile) Profile{
		"base":    func(p Profile) Profile { p.BaseURL = "https://proxy.example/anthropic"; return p },
		"version": func(p Profile) Profile { p.APIVersion = "2024-10-21"; return p },
		"auth":    func(p Profile) Profile { p.Auth = model.AuthBearer; return p },
		"region":  func(p Profile) Profile { p.Region = "us-east-1"; return p },
		"api":     func(p Profile) Profile { p.API = "gemini"; return p },
		"key":     func(p Profile) Profile { p.APIKeyEnv = "OTHER_KEY"; return p },
	} {
		t.Setenv("OTHER_KEY", "sk-ant-other-key-0123456789")
		if got := change(base).ModelScope(); got == scope {
			t.Errorf("%s kept the scope", name)
		}
	}
	if scope == ModelScope(base.BaseURL, "sk-ant-scope-key-0123456789") {
		t.Fatal("native scope collapsed into the legacy key")
	}
	for _, secret := range []string{"sk-ant-scope-key-0123456789", "api.anthropic.com", "anthropic"} {
		if strings.Contains(scope, secret) {
			t.Fatalf("scope carries %q: %s", secret, scope)
		}
	}
	// An automatic profile on a native host gets the native scope too.
	auto := base
	auto.API, auto.AutoAPI = "", true
	if got := auto.ModelScope(); got != scope {
		t.Fatalf("automatic profile scope = %q, want %q", got, scope)
	}
	// Explicit chat on the same host stays on the legacy key.
	chat := base
	chat.API = "chat"
	if got := chat.ModelScope(); got != ModelScope(base.BaseURL, "sk-ant-scope-key-0123456789") {
		t.Fatalf("explicit chat scope = %q", got)
	}
	// Keyless loopback Ollama is a real, anonymous scope; a missing bound
	// key has none.
	ollama := Profile{Name: "local", Provider: "ollama", BaseURL: "http://127.0.0.1:11434", Model: "qwen:7b", API: "ollama"}
	if got := ollama.ModelScope(); !strings.HasPrefix(got, "native-") {
		t.Fatalf("keyless ollama scope = %q", got)
	}
	if keyed := func() string { p := ollama; p.APIKeyEnv = "OLLAMA_TEST_KEY"; return p.ModelScope() }(); keyed != "" {
		t.Fatalf("unavailable bound key produced a scope: %q", keyed)
	}
	t.Setenv("OLLAMA_TEST_KEY", "ollama-scope-key-0123456789")
	if keyed := func() string { p := ollama; p.APIKeyEnv = "OLLAMA_TEST_KEY"; return p.ModelScope() }(); keyed == ollama.ModelScope() {
		t.Fatal("the key does not take part in the native scope")
	}
	// The model-side function is stable and documented by its fields.
	if got := model.NativeScope(model.APIAnthropic, "https://api.anthropic.com/v1", model.Options{}, "sk-ant-scope-key-0123456789"); got != scope {
		t.Fatalf("NativeScope = %q, want %q", got, scope)
	}
}

// TestResolveConnectionRequiresNativeKey: Anthropic, Gemini and Azure never
// run anonymous, while loopback Ollama may.
func TestResolveConnectionRequiresNativeKey(t *testing.T) {
	isolateConfigEnv(t)
	for _, p := range []Profile{
		{Name: "claude", Provider: "anthropic", BaseURL: "https://api.anthropic.com/v1", Model: "claude-sonnet-4-5", API: "anthropic", APIKeyEnv: "ANTHROPIC_TEST_KEY"},
		{Name: "gem", Provider: "gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta", Model: "gemini-2.5-flash", API: "gemini", APIKeyEnv: "GEMINI_TEST_KEY"},
		{Name: "az", Provider: "azure", BaseURL: "https://work.openai.azure.com/openai/deployments/dep", Model: "dep", API: "azure", APIKeyEnv: "AZURE_TEST_KEY"},
	} {
		saveActiveProfile(t, p)
		if _, key, ok, err := ResolveConnection("", "", "", ""); err != nil || ok || key != "" {
			t.Fatalf("%s without a key: ok=%v key=%q err=%v", p.Name, ok, key, err)
		}
	}
	saveActiveProfile(t, Profile{Name: "local", Provider: "ollama", BaseURL: "http://127.0.0.1:11434", Model: "qwen:7b", API: "ollama"})
	if _, key, ok, err := ResolveConnection("", "", "", ""); err != nil || !ok || key != "" {
		t.Fatalf("keyless loopback ollama: ok=%v key=%q err=%v", ok, key, err)
	}
	if p, _ := ResolveRuntimeProfile("", "", "", ""); p.API != "ollama" || p.AutoAPI {
		t.Fatalf("%+v", p)
	}
}
