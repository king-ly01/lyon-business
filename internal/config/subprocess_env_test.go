package config

import "testing"

func TestWithoutProviderCredentials(t *testing.T) {
	in := []string{"PATH=/bin", "OPENAI_API_KEY=sk-1", "HOME=/h", "AWS_SESSION_TOKEN=tok", "CUSTOM_X=1", "OPENAI_API_KEY_EXTRA=keep", "openai_api_key=keep"}
	got := WithoutProviderCredentials(in)
	want := []string{"PATH=/bin", "HOME=/h", "CUSTOM_X=1", "OPENAI_API_KEY_EXTRA=keep", "openai_api_key=keep"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_BEARER_TOKEN_BEDROCK", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "AZURE_OPENAI_API_KEY", "OPENAI_API_KEY", "DEEPSEEK_API_KEY", "OPENROUTER_API_KEY", "LYONEX_API_KEY", "LYON_API_KEY"} {
		if !IsProviderCredentialEnv(name) {
			t.Errorf("%s must be stripped", name)
		}
	}
	if IsProviderCredentialEnv("PATH") || IsProviderCredentialEnv("LYONEX_API") {
		t.Fatal("non-credential stripped")
	}
	if got := WithoutProviderCredentials(nil); got == nil || len(got) != 0 {
		t.Fatalf("nil in: %v", got)
	}
}
