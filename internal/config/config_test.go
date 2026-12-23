package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProfilesAndKeysSecurity(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)

	pf, err := LoadProfiles()
	if err != nil {
		t.Fatalf("LoadProfiles empty: %v", err)
	}
	if _, ok := pf.ActiveProfile(); ok {
		t.Fatalf("expected no active profile")
	}

	prof := Profile{
		Name:      "openai-main",
		Provider:  "openai",
		BaseURL:   "https://api.openai.com/v1",
		Model:     "gpt-4o",
		API:       "chat",
		APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY",
	}
	pf.UpsertProfile(prof)
	if err := SaveProfiles(pf); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}
	if err := SaveAPIKey(prof.Name, "sk-test-12345"); err != nil {
		t.Fatalf("SaveAPIKey: %v", err)
	}

	// Verify file modes
	cfgDir, _ := ConfigDir()
	info, err := os.Stat(cfgDir)
	if err != nil {
		t.Fatalf("stat cfgDir: %v", err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("cfgDir mode = %o, want 700", info.Mode().Perm())
	}

	keyInfo, err := os.Stat(filepath.Join(cfgDir, "keys", "openai-main.key"))
	if err != nil {
		t.Fatalf("stat key file: %v", err)
	}
	if keyInfo.Mode().Perm() != 0o600 {
		t.Errorf("key file mode = %o, want 600", keyInfo.Mode().Perm())
	}

	// Key resolution: file fallback first, env var overrides
	if got := ResolveAPIKey(prof); got != "sk-test-12345" {
		t.Errorf("ResolveAPIKey from file = %q, want sk-test-12345", got)
	}
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "sk-from-env")
	if got := ResolveAPIKey(prof); got != "sk-from-env" {
		t.Errorf("ResolveAPIKey from env = %q, want sk-from-env", got)
	}

	// Language persistence
	if err := SaveLanguage("ja"); err != nil {
		t.Fatalf("SaveLanguage: %v", err)
	}
	if got := LoadLanguage(); got != "ja" {
		t.Errorf("LoadLanguage = %q, want ja", got)
	}
}

func TestStartupLanguageHonorsLyonexLangEnv(t *testing.T) {
	// The resolver is pure: a blank value keeps the saved code, anything else
	// is normalized exactly like /language, unknown codes included.
	for _, tc := range []struct{ env, saved, want string }{
		{"", "en", "en"}, {"   ", "en", "en"}, {"\t\n", "fr", "fr"},
		{"ja", "en", "ja"}, {" JA_jp ", "en", "ja"}, {"zh_tw", "en", "zh-TW"}, {"xx", "en", "zh-CN"},
	} {
		if got := envLanguage(tc.env, tc.saved); got != tc.want {
			t.Errorf("envLanguage(%q, %q) = %q, want %q", tc.env, tc.saved, got, tc.want)
		}
	}

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(LangEnvVar, "")
	if err := SaveLanguage("en"); err != nil {
		t.Fatalf("SaveLanguage: %v", err)
	}
	if got := StartupLanguage(); got != "en" {
		t.Errorf("StartupLanguage without %s = %q, want en", LangEnvVar, got)
	}
	t.Setenv(LangEnvVar, "ja")
	if got := StartupLanguage(); got != "ja" {
		t.Errorf("StartupLanguage with %s=ja = %q, want ja", LangEnvVar, got)
	}
	// The override lasts for this run only: the file still says en.
	if got := LoadLanguage(); got != "en" {
		t.Errorf("%s rewrote the persisted language: %q, want en", LangEnvVar, got)
	}
}
