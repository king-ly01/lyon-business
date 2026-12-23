package config

import "strings"

// providerCredentialEnv lists environment variables that carry a model
// provider credential. They are inherited by lyon-business from the shell and are
// never forwarded to MCP servers or hooks: a tool subprocess has no reason to
// sign upstream requests with the user's keys, and a project-level hook
// config must not be able to exfiltrate them. An explicit cfg.Env entry on
// the server or rule still wins because it is merged after the filter.
var providerCredentialEnv = map[string]struct{}{
	"AWS_ACCESS_KEY_ID":        {},
	"AWS_SECRET_ACCESS_KEY":    {},
	"AWS_SESSION_TOKEN":        {},
	"AWS_BEARER_TOKEN_BEDROCK": {},
	"ANTHROPIC_API_KEY":        {},
	"GEMINI_API_KEY":           {},
	"GOOGLE_API_KEY":           {},
	"AZURE_OPENAI_API_KEY":     {},
	"OPENAI_API_KEY":           {},
	"DEEPSEEK_API_KEY":         {},
	"OPENROUTER_API_KEY":       {},
	"LYONEX_API_KEY":           {},
	"LYON_BUSINESS_API_KEY":    {},
	"LYON_API_KEY":             {},
}

// IsProviderCredentialEnv reports whether name is a provider credential
// variable stripped from child processes.
func IsProviderCredentialEnv(name string) bool {
	_, ok := providerCredentialEnv[name]
	return ok
}

// WithoutProviderCredentials returns env minus every provider credential
// entry (exact, case-sensitive key match; every variable in the set is
// spelled in upper case on both Windows and Unix). nil stays nil.
func WithoutProviderCredentials(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if key, _, ok := strings.Cut(kv, "="); ok && IsProviderCredentialEnv(key) {
			continue
		}
		out = append(out, kv)
	}
	return out
}
