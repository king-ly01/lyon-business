package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseAPIAcceptsEveryLabelAndRejectsUnknown(t *testing.T) {
	for _, label := range APILabels {
		api, err := ParseAPI("  " + strings.ToUpper(label) + " ")
		if err != nil || string(api) != label {
			t.Fatalf("ParseAPI(%q) = %q, %v", label, api, err)
		}
	}
	for _, raw := range []string{"", "auto", "Claude", "gpt", "bedrock-runtime", " responses extra", "CHAT/"} {
		if _, err := ParseAPI(raw); err == nil || !errors.Is(err, ErrUnknownAPI) {
			t.Fatalf("ParseAPI(%q) = %v, want ErrUnknownAPI", raw, err)
		} else if raw != "" && raw != "auto" && strings.Contains(err.Error(), strings.TrimSpace(raw)) {
			t.Fatalf("error for %q quotes the raw input: %v", raw, err)
		}
	}
	if !ValidSelector("auto") || !ValidSelector("") || !ValidSelector(" Ollama ") || ValidSelector("claude") {
		t.Fatal("ValidSelector disagrees with ParseAPI")
	}
	if reflect.DeepEqual(APILabels, []string{"chat", "responses", "anthropic", "gemini", "azure", "azure-responses", "ollama", "bedrock"}) == false {
		t.Fatalf("label order changed: %v", APILabels)
	}
}

func TestResolveAPIPrecedence(t *testing.T) {
	cases := []struct {
		name, selector, base, model string
		want                        API
	}{
		// An explicit selector wins over any host or path, including native ones.
		{"explicit chat on anthropic", "chat", "https://api.anthropic.com", "claude-3-5-sonnet", APIChat},
		{"explicit responses on gemini", "responses", "https://generativelanguage.googleapis.com/v1beta", "gemini-2.0-flash", APIResponses},
		{"explicit ollama on v1", "ollama", "http://127.0.0.1:11434/v1", "qwen:7b", APIOllama},
		{"explicit anthropic on a gateway", "anthropic", "https://gw.example.org/anthropic", "claude-3", APIAnthropic},
		{"explicit azure-responses on bare resource", "azure-responses", "https://r.openai.azure.com", "gpt-4o", APIAzureResponses},
		{"explicit bedrock", "bedrock", "http://127.0.0.1:1", "anything", APIBedrock},
		// Host detection by exact DNS labels.
		{"anthropic host", "", "https://api.anthropic.com/v1/messages", "claude", APIAnthropic},
		{"anthropic lookalike stays chat", "", "https://api.anthropic.com.evil.test/v1", "claude", APIChat},
		{"gemini host", "", "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.0-flash:streamGenerateContent", "gemini-2.0-flash", APIGemini},
		{"gemini openai compat path", "", "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions", "gemini-2.0-flash", APIChat},
		{"bedrock regional host", "", "https://bedrock-runtime.us-east-1.amazonaws.com/model/x/converse-stream", "x", APIBedrock},
		{"bedrock cn host", "", "https://bedrock-runtime.cn-north-1.amazonaws.com.cn", "x", APIBedrock},
		{"bedrock lookalike stays chat", "", "https://bedrock-runtime.us-east-1.amazonaws.com.evil.test", "x", APIChat},
		// Loopback 11434 without /v1 is Ollama; /v1 is the OpenAI-compatible surface.
		{"ollama root", "", "http://127.0.0.1:11434", "qwen:7b", APIOllama},
		{"ollama localhost", "", "http://localhost:11434/", "llama:8b", APIOllama},
		{"ollama api chat copied", "", "http://127.0.0.1:11434/api/chat", "qwen:7b", APIOllama},
		{"ollama v1 is openai", "", "http://127.0.0.1:11434/v1", "qwen:7b", APIChat},
		{"ollama v1 gpt-5 is responses", "", "http://127.0.0.1:11434/v1", "gpt-5", APIResponses},
		{"other loopback port is chat", "", "http://127.0.0.1:8080", "qwen:7b", APIChat},
		{"remote 11434 is chat", "", "https://ollama.example.org:11434", "qwen:7b", APIChat},
		// Azure suffixes and paths.
		{"azure root gpt-5", "", "https://r.openai.azure.com", "gpt-5", APIAzureResponses},
		{"azure root other", "", "https://r.openai.azure.com", "gpt-4o", APIAzure},
		{"azure openai root", "", "https://r.openai.azure.com/openai", "gpt-4o", APIAzure},
		{"azure deployment chat copied", "", "https://r.openai.azure.com/openai/deployments/gpt-4o/chat/completions", "gpt-4o", APIAzure},
		{"azure deployment root", "", "https://r.openai.azure.com/openai/deployments/gpt-4o", "gpt-4o", APIAzure},
		{"azure responses copied", "", "https://r.openai.azure.com/openai/responses", "gpt-4o", APIAzureResponses},
		{"azure v1 responses copied", "", "https://r.openai.azure.com/openai/v1/responses", "gpt-4o", APIAzureResponses},
		{"azure v1 root is openai compat", "", "https://r.openai.azure.com/openai/v1", "gpt-4o", APIChat},
		{"azure v1 chat copied", "", "https://r.openai.azure.com/openai/v1/chat/completions", "gpt-4o", APIChat},
		{"cognitive services suffix", "", "https://r.cognitiveservices.azure.com/openai/deployments/d", "gpt-4o", APIAzure},
		{"services.ai suffix", "", "https://r.services.ai.azure.com/openai/deployments/d", "gpt-4o", APIAzure},
		{"azure lookalike stays chat", "", "https://r.openai.azure.com.evil.test/openai/deployments/d", "gpt-4o", APIChat},
		{"azure unknown path", "", "https://r.openai.azure.com/other", "gpt-4o", APIChat},
		// Model family on unknown hosts; never a native family from a model name.
		{"gpt-5 family", "", "https://api.openai.com/v1", "gpt-5-mini", APIResponses},
		{"o3 family", "", "https://gw.example.org/v1", "o3-mini", APIResponses},
		{"codex family", "", "https://gw.example.org/v1", "codex-1", APIResponses},
		{"o4 family", "", "https://gw.example.org/v1", "o4-mini", APIResponses},
		{"gpt-4o family", "", "https://api.openai.com/v1", "gpt-4o", APIChat},
		{"claude on openrouter stays chat", "", "https://openrouter.ai/api/v1", "anthropic/claude-3.5-sonnet", APIChat},
		{"gemini on openrouter stays chat", "", "https://openrouter.ai/api/v1", "google/gemini-2.0-flash", APIChat},
		{"claude with gpt-5 substring edge", "", "https://gw.example.org/v1", "my-gpt-5-proxy", APIResponses},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveAPI(tc.selector, tc.base, tc.model)
			if err != nil {
				t.Fatalf("ResolveAPI: %v", err)
			}
			if got != tc.want {
				t.Fatalf("ResolveAPI(%q, %q, %q) = %q, want %q", tc.selector, tc.base, tc.model, got, tc.want)
			}
		})
	}
	if _, err := ResolveAPI("claude", "", "x"); !errors.Is(err, ErrUnknownAPI) {
		t.Fatalf("unknown selector: %v", err)
	}
	// A blank selector and a blank endpoint resolve by model family alone.
	if got, _ := ResolveAPI("", "", "gpt-6"); got != APIResponses {
		t.Fatalf("blank endpoint gpt-6 = %q", got)
	}
	if got, _ := ResolveAPI("auto", "", "llama"); got != APIChat {
		t.Fatalf("blank endpoint llama = %q", got)
	}
}

func TestResolvedAPIOnClientUsesRawEndpoint(t *testing.T) {
	// A copied Responses route must be detected before the legacy suffix
	// stripping would turn it into the bare resource.
	c := NewClient("https://r.openai.azure.com/openai/v1/responses", "k", "", "en")
	if got, err := c.ResolvedAPI("gpt-4o"); err != nil || got != APIAzureResponses {
		t.Fatalf("ResolvedAPI = %q, %v", got, err)
	}
	if c.BaseURL != "https://r.openai.azure.com/openai/v1" || c.RawBaseURL != "https://r.openai.azure.com/openai/v1/responses" {
		t.Fatalf("BaseURL=%q RawBaseURL=%q", c.BaseURL, c.RawBaseURL)
	}
	c = NewClient(" HTTP://127.0.0.1:11434/v1/ ", "", "auto", "en")
	if got, err := c.ResolvedAPI("qwen:7b"); err != nil || got != APIChat {
		t.Fatalf("legacy ollama /v1 must stay chat, got %q, %v", got, err)
	}
	if got := c.ReasoningSource("Qwen:7B"); got != "http://127.0.0.1:11434/v1|chat|qwen:7b" {
		t.Fatalf("ReasoningSource = %q", got)
	}
	// Options that name a credential family the route lacks are refused at
	// resolution, so a transient auto switch cannot carry them elsewhere.
	c = NewClient("https://gw.example.org/v1", "k", "", "en")
	if err := c.Configure(Options{AuthMode: AuthBearer}); err != nil {
		t.Fatalf("configure without explicit selector: %v", err)
	}
	if _, err := c.ResolvedAPI("gpt-4o"); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("bearer on chat must be refused, got %v", err)
	}
	c.API = "azure"
	if got, err := c.ResolvedAPI("gpt-4o"); err != nil || got != APIAzure {
		t.Fatalf("bearer on azure = %q, %v", got, err)
	}
}

func TestClientConfigureValidatesAndCloneCopiesEverything(t *testing.T) {
	c := NewClient("https://r.openai.azure.com", "k", "azure", "en")
	maxTokens, numCtx := 4096, 8192
	opts := Options{APIVersion: "2025-01-01-preview", AuthMode: AuthBearer, MaxTokens: &maxTokens, PromptCache: true, NumCtx: &numCtx, KeepAlive: "15m", Profile: " Work "}
	if err := c.Configure(opts); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	clone := c.CloneWithMaxRetries(2)
	got := clone.Options()
	if got.Profile != "work" || clone.profile != "work" || c.profile != "work" {
		t.Fatalf("profile binding lost: opts=%q client=%q clone=%q", got.Profile, c.profile, clone.profile)
	}
	if got.APIVersion != opts.APIVersion || got.AuthMode != AuthBearer || *got.MaxTokens != 4096 || !got.PromptCache || *got.NumCtx != 8192 || got.KeepAlive != "15m" {
		t.Fatalf("clone lost options: %+v", got)
	}
	if clone.RawBaseURL != c.RawBaseURL || clone.API != "azure" || clone.APIKey != "k" || clone.MaxRetries != 2 {
		t.Fatalf("clone lost identity: %+v", clone)
	}
	// The pointers are copied, not shared: editing one client never edits the other.
	*got.MaxTokens = 1
	if *clone.Options().MaxTokens != 4096 {
		t.Fatal("Options() must return a copy")
	}
	bedrock := NewClient("https://bedrock-runtime.us-east-1.amazonaws.com", "", "bedrock", "en")
	if err := bedrock.Configure(Options{AWSRegion: "us-east-1", AWSSecretKeyEnv: "AWS_SECRET_ACCESS_KEY", AWSSessionTokenEnv: "AWS_SESSION_TOKEN", AuthMode: AuthSigV4}); err != nil {
		t.Fatalf("bedrock options: %v", err)
	}
	if bc := bedrock.CloneWithMaxRetries(0); !reflect.DeepEqual(bc.Options(), bedrock.Options()) {
		t.Fatal("clone dropped AWS options")
	}
}

func TestOptionsValidateRejectsBadValues(t *testing.T) {
	one, over, zero := 1, MaxMaxTokens+1, 0
	bad := []Options{
		{APIVersion: "2024-13-01"}, {APIVersion: "2024-02-30"}, {APIVersion: "preview"}, {APIVersion: "2024-10-21-preview-extra"}, {APIVersion: "20241021"}, {APIVersion: "2024-10-21-Preview"},
		{AuthMode: "oauth"}, {AWSRegion: "us-east-1-extra"}, {AWSRegion: "useast1"},
		{AWSSecretKeyEnv: "BAD-NAME"}, {AWSSessionTokenEnv: "1X"},
		{MaxTokens: &zero}, {MaxTokens: &over},
		{NumCtx: &zero},
		{KeepAlive: "1x"}, {KeepAlive: "01"}, {KeepAlive: "1.5h"}, {KeepAlive: strings.Repeat("1", 40)},
	}
	for i, o := range bad {
		if err := o.Validate(); !errors.Is(err, ErrInvalidOptions) {
			t.Fatalf("case %d (%+v) accepted: %v", i, o, err)
		}
	}
	good := []Options{
		{}, {APIVersion: "2024-10-21"}, {APIVersion: "2025-03-01-preview"}, {AuthMode: AuthAPIKey}, {AuthMode: AuthBearer}, {AuthMode: AuthSigV4},
		{AWSRegion: "us-east-1"}, {AWSRegion: "cn-north-1"}, {AWSRegion: "ap-southeast-2"}, {AWSSecretKeyEnv: "MY_SECRET"},
		{MaxTokens: &one}, {NumCtx: &one}, {KeepAlive: "0"}, {KeepAlive: "-1"}, {KeepAlive: "10"}, {KeepAlive: "5m"}, {KeepAlive: "24h"}, {KeepAlive: "3s"},
	}
	for i, o := range good {
		if err := o.Validate(); err != nil {
			t.Fatalf("good case %d (%+v) rejected: %v", i, o, err)
		}
	}
	for _, err := range []error{Options{APIVersion: "nope"}.Validate(), Options{AuthMode: "sso"}.Validate(), Options{KeepAlive: "forever"}.Validate()} {
		if strings.Contains(err.Error(), "nope") || strings.Contains(err.Error(), "sso") || strings.Contains(err.Error(), "forever") {
			t.Fatalf("validation error quotes raw input: %v", err)
		}
	}
	// checkFor: a credential family on a protocol without one is refused;
	// tuning a protocol merely lacks is ignored.
	if err := (Options{AuthMode: AuthBearer}).checkFor(APIChat); !errors.Is(err, ErrInvalidOptions) {
		t.Fatal("bearer must require azure/bedrock")
	}
	if err := (Options{AuthMode: AuthSigV4}).checkFor(APIAzure); !errors.Is(err, ErrInvalidOptions) {
		t.Fatal("sigv4 must require bedrock")
	}
	if err := (Options{AWSRegion: "us-east-1"}).checkFor(APIAnthropic); !errors.Is(err, ErrInvalidOptions) {
		t.Fatal("region must require bedrock")
	}
	if err := (Options{NumCtx: &one, MaxTokens: &one, PromptCache: true, KeepAlive: "5m", APIVersion: "2024-10-21"}).checkFor(APIChat); err != nil {
		t.Fatalf("unrelated tuning must be ignored on chat: %v", err)
	}
}

func TestValidateModelIDAndStripSuffixes(t *testing.T) {
	for _, bad := range []string{"", " ", ".", "..", "a/../b", "/a/./b", "a/..", "a/.", "a%2Fb", "a?b", "a#b", "a\\b", "a\nb", "a\x00", strings.Repeat("a", 257)} {
		if _, err := validateModelID(bad, true); !errors.Is(err, errInvalidModelID) {
			t.Fatalf("%q accepted with slash allowed", bad)
		}
		if _, err := validateModelID(bad, false); !errors.Is(err, errInvalidModelID) {
			t.Fatalf("%q accepted", bad)
		}
	}
	if id, err := validateModelID(" gpt-4o ", false); err != nil || id != "gpt-4o" {
		t.Fatalf("trim: %q %v", id, err)
	}
	if _, err := validateModelID("org/model:tag", false); !errors.Is(err, errInvalidModelID) {
		t.Fatal("slash must be refused unless allowed")
	}
	if id, err := validateModelID("org/model:tag", true); err != nil || id != "org/model:tag" {
		t.Fatalf("slash allowed: %q %v", id, err)
	}
	cases := map[string]string{
		"/api/chat": "", "/api/tags/": "", "/api": "", "/v1": "", "/prefix/api/chat": "/prefix",
		"/myapi": "/myapi", "/API/CHAT": "", "/api/chat/completions": "/api/chat/completions", "/openai/deployments": "/openai/deployments",
		"": "",
	}
	for in, want := range cases {
		if got := stripSuffixes(in, "/api/chat", "/api/tags", "/api", "/v1"); got != want {
			t.Errorf("stripSuffixes(%q) = %q, want %q", in, got, want)
		}
	}
	if got := stripSuffixes("/v1/messages", "/messages"); got != "/v1" {
		t.Errorf("/v1/messages -> %q", got)
	}
	if got := stripSuffixes("/v1/models", "/models"); got != "/v1" {
		t.Errorf("/v1/models -> %q", got)
	}
	if got := stripSuffixes("/v1/chat/completions", "/chat/completions"); got != "/v1" {
		t.Errorf("copied chat -> %q", got)
	}
}

func TestParseEndpointURLAndSecureRule(t *testing.T) {
	for _, bad := range []string{"", "ftp://x", "x", "https://", "https://u:p@h", "https://h?x=1", "https://h#f", "https://h/a//b", "https://h/a\\b", "https://h/a\nb", "https://h\x7f", "https://h/a\tb", "https://h/a\x00"} {
		if _, err := parseEndpointURL(bad); err == nil {
			t.Errorf("%q accepted", bad)
		} else if err != errInvalidEndpoint {
			t.Errorf("%q: %v", bad, err)
		}
	}
	for _, ok := range []string{"https://h", "https://H:8443/Path", "http://127.0.0.1:11434", "http://[::1]:1", "http://localhost", " https://h/v1 ", "https://h/\n"} {
		u, err := parseEndpointURL(ok)
		if err != nil {
			t.Errorf("%q rejected: %v", ok, err)
			continue
		}
		if err := requireSecureURL(u); err != nil {
			t.Errorf("%q secure rule: %v", ok, err)
		}
	}
	for _, insecure := range []string{"http://example.org", "http://10.0.0.1", "http://172.16.0.1", "http://192.168.1.2", "http://[2001:db8::1]"} {
		u, err := parseEndpointURL(insecure)
		if err != nil {
			t.Fatal(err)
		}
		if err := requireSecureURL(u); !errors.Is(err, errInsecureEndpoint) {
			t.Errorf("%s must need https, got %v", insecure, err)
		}
	}
	if !loopbackAuthority("127.0.0.1:11434") || !loopbackAuthority("localhost:11434") || !loopbackAuthority("[::1]:11434") || loopbackAuthority("example.org:11434") {
		t.Fatal("loopbackAuthority")
	}
}

func TestRedactManyCanaries(t *testing.T) {
	key := "sk-ant-canary-0123456789abcdef0123"
	google := "AIzaSyA-canary-0123456789abcdefghijklmnopqr"
	access := "AKIAIOSFODNN7EXAMPLE"
	token := "SESSION-canary-token-value-0123456789"
	sig := "aa0c6340d3fac69a354fcdacda041a46fa6b587f7c93118ff70f2c40c3ffd711"
	secrets := []string{key, google, access, token, sig}
	text := "x-api-key: " + key + " x-goog-api-key=" + google + ` api-key: "` + access + `" Authorization: Bearer ` + token + ` X-Amz-Security-Token: ` + token +
		" Credential=" + access + "/20250102/us-east-1/bedrock/aws4_request, Signature=" + sig + " https://h/v1/models?key=" + google + "&alt=sse sk-ant-api03-otherkey0123456789abcdef AKIAOTHERACCESSID00 AIzaAnotherGoogleKey0123456789abcdefghi Token " + token + "\n"
	out := redactMany(text, secrets)
	for _, s := range secrets {
		if strings.Contains(out, s) {
			t.Fatalf("canary %q survived: %s", s, out)
		}
	}
	if strings.Contains(out, "sk-ant-api03-otherkey") || strings.Contains(out, "AKIAOTHERACCESSID000") || strings.Contains(out, "AIzaAnotherGoogleKey") || strings.Contains(out, "key=AIza") {
		t.Fatalf("credential-shaped text survived: %s", out)
	}
	for _, want := range []string{"x-api-key: [redacted]", "x-goog-api-key=[redacted]", `api-key: "[redacted]"`, "Authorization: Bearer [redacted]", "X-Amz-Security-Token: [redacted]", "Credential=[redacted]", "Signature=[redacted]", "key=[redacted]"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	// Legacy shape stays as the existing tests expect it.
	if got := redactSecrets("rejected Bearer "+key+" (Token "+key+")", key); got != "rejected Bearer "+redactedMarker+" (Token "+redactedMarker+")" {
		t.Fatalf("redactSecrets = %q", got)
	}
	// A foreign credential behind a scheme keeps the single-marker shape.
	if got := redactMany("Authorization: Bearer abc123def456 authorization=Basic dXNlcjpwYXNz X-Api-Key=zzz", nil); got != "Authorization: Bearer "+redactedMarker+" authorization=Basic "+redactedMarker+" X-Api-Key="+redactedMarker {
		t.Fatalf("scheme-aware redaction = %q", got)
	}
	// Display channels strip literals only, so prose that mentions a scheme is kept.
	prose := "Pass the header Authorization: Bearer <token> to " + key
	if got := redactLiterals(prose, secrets); got != "Pass the header Authorization: Bearer <token> to "+redactedMarker {
		t.Fatalf("redactLiterals = %q", got)
	}
	if got := redactLiterals("key AKIAIOSFODNN7EXAMPLE here", secrets); !strings.Contains(got, redactedMarker) || strings.Contains(got, "AKIAIOSFODNN7EXAMPLE") {
		t.Fatalf("redactLiterals provider prefix: %q", got)
	}
	if !containsSecret("a "+key+" b", secrets) || containsSecret("nothing here", secrets) {
		t.Fatal("containsSecret")
	}
}

func TestSafeLegacyMessageKeepsPlainSentencesOnly(t *testing.T) {
	key := "sk-canary-0123456789"
	cases := map[string]string{
		"missing key":                      "missing key",
		"upstream error":                   "upstream error",
		"retry":                            "retry",
		"busy\n\x1b[31m":                   "busy",
		`{"error":{"message":"nope"}}`:     "",
		"<html>Bad Gateway</html>":         "",
		"https://h/v1?x=1":                 "",
		"token " + key:                     "",
		"Bearer " + key:                    "",
		"0123456789abcdef0123456789abcdef": "",
		"a sentence mentioning " + key:     "",
		"":                                 "",
		strings.Repeat("word ", 100):       strings.TrimSpace(strings.Repeat("word ", 40)),
	}
	for in, want := range cases {
		if got := safeLegacyMessage(in, []string{key}); got != want {
			t.Errorf("safeLegacyMessage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDisplayFilterHoldsSplitSecretUntilFlush(t *testing.T) {
	key := "sk-ant-split-secret-0123456789"
	f := newDisplayFilter([]string{key})
	half := key[:len(key)/2]
	var seen []string
	push := func(d string) {
		if out := f.push(d); out != "" {
			seen = append(seen, out)
		}
	}
	push("The key is " + half)
	if joined := strings.Join(seen, ""); strings.Contains(joined, half) || !strings.HasSuffix(joined, "The key is ") {
		t.Fatalf("first half leaked or prefix lost: %q", joined)
	}
	push(key[len(half)/2:])
	joined := strings.Join(seen, "")
	if strings.Contains(joined, key) || strings.Contains(joined, key[len(half):]) {
		t.Fatalf("second half leaked: %q", joined)
	}
	push(" and then prose.")
	joined = strings.Join(seen, "") + f.flush()
	if joined != "The key is "+redactedMarker+" and then prose." {
		t.Fatalf("final = %q", joined)
	}
	// A failed stream discards the held tail.
	f = newDisplayFilter([]string{key})
	f.push(half)
	if out := f.push(""); out != "" {
		t.Fatal("empty push emitted")
	}
	f.held = ""
	_ = f.flush()
	// A secret split across a UTF-8 boundary is held whole.
	unicode := "clé-secrète-0123456789"
	f = newDisplayFilter([]string{unicode})
	f.push("x" + unicode[:3])
	if f.held != unicode[:3] {
		t.Fatalf("held %q", f.held)
	}
}

func TestParseNativeImage(t *testing.T) {
	png := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
	good := "data:image/png;base64," + png
	img, err := parseNativeImage(good)
	if err != nil || img.MIME != "image/png" || img.Data != png {
		t.Fatalf("png: %+v %v", img, err)
	}
	for _, bad := range []string{"", "https://x/a.png", png, "data:image/png," + png, "data:image/svg+xml;base64," + png, "data:image/png;base64,!!!", "data:image/png;base64," + png[:len(png)-4] + "!!!!", "data:image/jpeg;base64," + png, "data:image/png;base64," + png[:10] + "\n" + png[10:]} {
		if _, err := parseNativeImage(bad); err != errInvalidImage {
			t.Errorf("%q accepted: %v", bad, err)
		}
	}
}

func TestReplaySourceBindsEveryIdentityField(t *testing.T) {
	base := replaySource(APIGemini, "https://generativelanguage.googleapis.com/v1beta", "gemini-2.0-flash", "", "", "", "k", "")
	same := replaySource(APIGemini, "https://generativelanguage.googleapis.com/v1beta", "gemini-2.0-flash", "", "", "", "k", "")
	if base != same || len(base) != 64 {
		t.Fatalf("unstable source: %q vs %q", base, same)
	}
	variants := []string{
		replaySource(APIAnthropic, "https://generativelanguage.googleapis.com/v1beta", "gemini-2.0-flash", "", "", "", "k", ""),
		replaySource(APIGemini, "https://Other.googleapis.com/v1beta", "gemini-2.0-flash", "", "", "", "k", ""),
		replaySource(APIGemini, "https://generativelanguage.googleapis.com/v1", "gemini-2.0-flash", "", "", "", "k", ""),
		replaySource(APIGemini, "https://generativelanguage.googleapis.com/v1beta", "gemini-2.5-flash", "", "", "", "k", ""),
		replaySource(APIGemini, "https://generativelanguage.googleapis.com/v1beta", "gemini-2.0-flash", "2025-01-01", "", "", "k", ""),
		replaySource(APIGemini, "https://generativelanguage.googleapis.com/v1beta", "gemini-2.0-flash", "", "us-east-1", "", "k", ""),
		replaySource(APIGemini, "https://generativelanguage.googleapis.com/v1beta", "gemini-2.0-flash", "", "", AuthBearer, "k", ""),
		replaySource(APIGemini, "https://generativelanguage.googleapis.com/v1beta", "gemini-2.0-flash", "", "", "", "other", ""),
		replaySource(APIGemini, "https://generativelanguage.googleapis.com/v1beta", "gemini-2.0-flash", "", "", "", "", ""),
		replaySource(APIGemini, "https://generativelanguage.googleapis.com/v1beta", "gemini-2.0-flash", "", "", "", "k", "work"),
	}
	for i, v := range variants {
		if v == base {
			t.Errorf("variant %d shares the source", i)
		}
		if strings.Contains(v, "gemini") {
			t.Errorf("variant %d leaks identity text", i)
		}
	}
	if replaySource(APIGemini, "r", "m", "", "", "", "k", " Work ") != replaySource(APIGemini, "r", "m", "", "", "", "k", "work") {
		t.Fatal("profile name must be normalized before binding")
	}
	if credentialScope("") != "anonymous" || credentialScope("k") == credentialScope("") {
		t.Fatal("credentialScope")
	}
}

func TestReadersHandleEveryFraming(t *testing.T) {
	// SSE: BOM, comments, CRLF, multi-line data and a final unterminated event.
	raw := "\ufeff: keepalive\r\nevent: message\r\ndata: {\"a\":\r\ndata: 1}\r\n\r\ndata: {\"b\":2}"
	r := newSSEReader(strings.NewReader(raw))
	ev, err := r.next()
	if err != nil || ev.Event != "message" || ev.Data != "{\"a\":\n1}" {
		t.Fatalf("first event: %+v %v", ev, err)
	}
	ev, err = r.next()
	if err != nil || ev.Data != `{"b":2}` {
		t.Fatalf("second event: %+v %v", ev, err)
	}
	if _, err := r.next(); !errors.Is(err, io.EOF) {
		t.Fatalf("want EOF, got %v", err)
	}
	// A record over the cap fails instead of growing.
	big := strings.NewReader("data: " + strings.Repeat("x", maxStreamRecord+1) + "\n\n")
	if _, err := newSSEReader(big).next(); !errors.Is(err, errStreamRecordTooLarge) {
		t.Fatalf("oversized record: %v", err)
	}
	// NDJSON: CRLF, blank lines, no final LF.
	n := newNDJSONReader(strings.NewReader("\n{\"a\":1}\r\n\n{\"b\":2}"))
	if l, err := n.next(); err != nil || l != `{"a":1}` {
		t.Fatalf("ndjson 1: %q %v", l, err)
	}
	if l, err := n.next(); err != nil || l != `{"b":2}` {
		t.Fatalf("ndjson 2: %q %v", l, err)
	}
	if _, err := n.next(); !errors.Is(err, io.EOF) {
		t.Fatalf("ndjson EOF: %v", err)
	}
	// Lone CR terminates a line too.
	lr := newLineReader(strings.NewReader("a\rb"))
	if s, err := lr.readLine(); err != nil || s != "a" {
		t.Fatalf("CR line: %q %v", s, err)
	}
	if s, err := lr.readLine(); err != nil || s != "b" {
		t.Fatalf("last line: %q %v", s, err)
	}
	// Strict JSON: one value, numbers preserved.
	var m map[string]any
	if err := decodeJSONStrict(`{"n":12345678901234567890,"e":1e400}`, &m); err != nil {
		t.Fatal(err)
	}
	if n, ok := m["n"].(json.Number); !ok || n.String() != "12345678901234567890" {
		t.Fatalf("number precision lost: %T %v", m["n"], m["n"])
	}
	for _, bad := range []string{`{} {}`, `{"a":1} trailing`, `[1]`, ``, `null`, `{"a":}`} {
		if _, err := parseJSONObject(bad); err == nil {
			t.Errorf("parseJSONObject(%q) accepted", bad)
		}
	}
	if out, err := encodeJSON(map[string]any{"s": "<a>&"}); err != nil || string(out) != `{"s":"<a>&"}` {
		t.Fatalf("encodeJSON escaped: %s %v", out, err)
	}
}

func TestFramingOK(t *testing.T) {
	mk := func(ct string) *http.Response {
		h := http.Header{}
		if ct != "" {
			h.Set("Content-Type", ct)
		}
		return &http.Response{Header: h}
	}
	for _, ok := range []string{"text/event-stream", "text/event-stream; charset=utf-8", "TEXT/EVENT-STREAM"} {
		if err := framingOK(mk(ok), framingSSE, false); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	if err := framingOK(mk("application/json"), framingSSE, false); err == nil {
		t.Error("json on a strict SSE route accepted")
	}
	if err := framingOK(mk("application/json; charset=utf-8"), framingSSE, true); err != nil {
		t.Errorf("json fallback: %v", err)
	}
	for _, ok := range []string{"", "application/x-ndjson", "application/ndjson", "application/json", "application/x-ndjson; charset=utf-8"} {
		if err := framingOK(mk(ok), framingNDJSON, false); err != nil {
			t.Errorf("ndjson %q: %v", ok, err)
		}
	}
	if err := framingOK(mk("text/event-stream"), framingNDJSON, false); !errors.Is(err, errStreamMalformed) {
		t.Error("SSE must never pass as NDJSON")
	}
}

func TestListModelsRefusesAzureWithoutHTTP(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
	}))
	defer srv.Close()
	for _, sel := range []string{"azure", "azure-responses"} {
		c := NewClient(srv.URL, "k", sel, "en")
		if _, err := c.ListModels(context.Background()); !errors.Is(err, ErrUnsupportedList) {
			t.Fatalf("%s: %v", sel, err)
		}
	}
	if hits != 0 {
		t.Fatalf("%d HTTP requests made for unsupported listings", hits)
	}
}

// TestBedrockSelectorWithoutCredentialsIsFinal: a bedrock route with no key
// pair and no bearer token fails before any request leaves, names no secret,
// and is neither retried nor switched to another model.
func TestBedrockSelectorWithoutCredentialsIsFinal(t *testing.T) {
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_BEARER_TOKEN_BEDROCK",
		"LYONEX_AWS_REGION", "AWS_REGION", "AWS_DEFAULT_REGION"} {
		t.Setenv(name, "")
	}
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
	}))
	defer srv.Close()
	// A custom host without a bound key is refused by the route itself;
	// the official runtime without a key pair is refused by the signer.
	c := NewClient(srv.URL, "", "bedrock", "en")
	_, err := c.StreamChat(context.Background(), ChatRequest{Model: "anthropic.claude-3-v2", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
	if !errors.Is(err, errBedrockCustom) {
		t.Fatalf("custom host: %v", err)
	}
	c = NewClient("https://bedrock-runtime.us-east-1.amazonaws.com", "", "bedrock", "en")
	_, err = c.StreamChat(context.Background(), ChatRequest{Model: "anthropic.claude-3-v2", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
	if !errors.Is(err, errAWSCredentials) {
		t.Fatalf("regional host: %v", err)
	}
	if strings.Contains(err.Error(), "Wave B") {
		t.Fatalf("bedrock error text: %v", err)
	}
	if fallbackWorthy(err) || isRetryableStreamErr(err) {
		t.Fatal("a missing credential must not retry or switch models")
	}
	if hits != 0 {
		t.Fatalf("%d HTTP requests made without a credential", hits)
	}
	if _, err := c.ListModels(context.Background()); !errors.Is(err, ErrUnsupportedList) {
		t.Fatalf("list without credentials: %v", err)
	}
}

func TestEnvironmentRegionOrder(t *testing.T) {
	t.Setenv("LYON_BUSINESS_AWS_REGION", " eu-west-1 ")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_DEFAULT_REGION", "ap-south-1")
	if got := awsRegionFromEnv(os.Getenv); got != "eu-west-1" {
		t.Fatalf("LYON_BUSINESS_AWS_REGION must win: %q", got)
	}
	t.Setenv("LYON_BUSINESS_AWS_REGION", "")
	if got := awsRegionFromEnv(os.Getenv); got != "us-east-1" {
		t.Fatalf("AWS_REGION must come next: %q", got)
	}
	t.Setenv("AWS_REGION", "")
	if got := awsRegionFromEnv(os.Getenv); got != "ap-south-1" {
		t.Fatalf("AWS_DEFAULT_REGION must come last: %q", got)
	}
	t.Setenv("AWS_DEFAULT_REGION", "")
	if awsRegionFromEnv(os.Getenv) != "" {
		t.Fatal("no region expected")
	}
}

func TestRedirectsAreNeverFollowed(t *testing.T) {
	var followed atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed.Add(1)
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/chat/completions", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	for _, sel := range []string{"chat", "anthropic", "ollama"} {
		c := NewClient(srv.URL, "k", sel, "en")
		c.MaxRetries = 0
		start := time.Now()
		_, err := c.StreamChat(context.Background(), ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		if err == nil {
			t.Fatalf("%s: redirect followed", sel)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTemporaryRedirect {
			t.Fatalf("%s: %v", sel, err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("%s: a 3xx must fail at once", sel)
		}
	}
	if followed.Load() != 0 {
		t.Fatalf("redirect target hit %d times", followed.Load())
	}
}

func TestLegacyRoutesFilterDisplayChannels(t *testing.T) {
	const key = "sk-live-SECRET1234567890abcdef"
	half := key[:len(key)/2]
	tail := key[len(half):]
	for _, tc := range []struct {
		api    string
		model  string
		text   func(w http.ResponseWriter)
		reflec func(w http.ResponseWriter)
	}{
		{"chat", "gpt-4o",
			func(w http.ResponseWriter) {
				sse(w, data(`{"choices":[{"delta":{"content":"the key is `+half+`"}}]}`), data(`{"choices":[{"delta":{"content":"`+tail+` and a trailing t"}}]}`), data(`{"choices":[{"delta":{"reasoning_content":"think `+key+`"}}]}`), data(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`), data(`{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8}}`), data("[DONE]"))
			},
			func(w http.ResponseWriter) {
				sse(w, data(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"`+key+`\"}"}}]},"finish_reason":"tool_calls"}]}`), data("[DONE]"))
			}},
		{"responses", "gpt-5",
			func(w http.ResponseWriter) {
				sse(w, data(`{"type":"response.output_text.delta","delta":"the key is `+half+`"}`), data(`{"type":"response.output_text.delta","delta":"`+tail+` and a trailing t"}`), data(`{"type":"response.completed","response":{"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`))
			},
			func(w http.ResponseWriter) {
				sse(w, data(`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_a","type":"function_call","call_id":"call_a","name":"read_file","arguments":""}}`), data(`{"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":0,"delta":"{\"path\":\"`+key+`\"}"}`), data(`{"type":"response.completed","response":{"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`))
			}},
	} {
		t.Run(tc.api, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
				if n == 1 {
					tc.text(w)
					return
				}
				tc.reflec(w)
			})
			c := NewClient(srv.URL+"/v1", key, tc.api, "en")
			var events []StreamEvent
			resp, err := c.StreamChat(context.Background(), ChatRequest{Model: tc.model, Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) { events = append(events, ev) })
			if err != nil {
				t.Fatal(err)
			}
			shown := collect(nil, events)
			want := "the key is " + redactedMarker + " and a trailing t"
			if resp.Content != want || shown != want {
				t.Fatalf("content %q shown %q, want %q", resp.Content, shown, want)
			}
			if tc.api == "chat" && resp.ReasoningContent != "think "+redactedMarker {
				t.Fatalf("reasoning %q", resp.ReasoningContent)
			}
			if n := len(m.take()); n != 1 {
				t.Fatalf("%d sends", n)
			}
			// A tool call whose arguments carry the key is refused on the
			// legacy routes too, before anything executes, and the
			// failure neither retries nor switches models.
			events = nil
			resp, err = c.StreamChat(context.Background(), ChatRequest{Model: tc.model, Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) { events = append(events, ev) })
			if !errors.Is(err, errReflectedSecret) || resp != nil {
				t.Fatalf("%s: %+v %v", tc.api, resp, err)
			}
			if isRetryableStreamErr(err) || fallbackWorthy(err) || len(events) != 0 || m.count() != 2 {
				t.Fatalf("%s: retry=%v switch=%v events=%+v sends=%d", tc.api, isRetryableStreamErr(err), fallbackWorthy(err), events, m.count())
			}
		})
	}
}

func TestSecretsNeverRideInURLsOrErrors(t *testing.T) {
	key := "sk-ant-url-canary-0123456789abcdef"
	var urls []string
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		urls = append(urls, r.URL.String())
		if r.URL.Query().Get("key") != "" || r.URL.Query().Get("api_key") != "" {
			t.Errorf("credential query on %s", r.URL.String())
		}
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		bodies = append(bodies, m)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad request for ` + key + `"}`))
	}))
	defer srv.Close()
	for _, sel := range []string{"chat", "responses", "anthropic", "gemini", "azure", "azure-responses", "ollama"} {
		c := NewClient(srv.URL, key, sel, "en")
		c.MaxRetries = 0
		_, err := c.StreamChat(context.Background(), ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		if err == nil {
			t.Fatalf("%s: expected failure", sel)
		}
		if strings.Contains(err.Error(), key) {
			t.Fatalf("%s: key in error %v", sel, err)
		}
		for _, u := range urls {
			if strings.Contains(u, key) {
				t.Fatalf("%s: key in URL %s", sel, u)
			}
		}
	}
	for i, b := range bodies {
		raw, _ := json.Marshal(b)
		if strings.Contains(string(raw), key) {
			t.Fatalf("request body %d carries the key: %s", i, raw)
		}
	}
}

func TestOverflowReaderFailsClosed(t *testing.T) {
	// transportError: a *url.Error echo is cut to scheme://host/path and
	// every credential is cut from the message, with the cause preserved.
	t.Run("transportError", func(t *testing.T) {
		redact := func(s string) string { return strings.ReplaceAll(s, "sk-secret", "[REDACTED]") }
		inner := &url.Error{Op: "Get", URL: "https://user:pw@gw.example/v1/x?q=sk-secret#frag", Err: io.ErrUnexpectedEOF}
		got := transportError(inner, redact)
		var ue *url.Error
		if !errors.As(got, &ue) || ue.URL != "https://gw.example/v1/x" {
			t.Fatalf("url.Error not sanitised: %v / %v", got, ue)
		}
		if strings.Contains(got.Error(), "sk-secret") || strings.Contains(got.Error(), "user:pw") || !strings.Contains(got.Error(), "[REDACTED]") {
			t.Fatalf("credential survived: %v", got)
		}
		if !errors.Is(got, io.ErrUnexpectedEOF) {
			t.Fatalf("cause lost: %v", got)
		}
		// No secret in the message: the same error value is returned.
		plain := errors.New("dial tcp: connection refused")
		if transportError(plain, redact) != plain || transportError(nil, redact) != nil {
			t.Fatal("a clean error must pass through unchanged")
		}
	})

	exact := bytes.Repeat([]byte("a"), maxDecodedBody)
	if got, err := io.ReadAll(limitedBody(bytes.NewReader(exact))); err != nil || len(got) != maxDecodedBody {
		t.Fatalf("exact limit: %d bytes, %v", len(got), err)
	}
	over := append(append([]byte{}, exact...), 'b')
	_, err := io.ReadAll(limitedBody(bytes.NewReader(over)))
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("one byte past limit: %v", err)
	}
	// A trickle source returning (0, nil) between chunks must not end the read early.
	trickle := func() *trickleReader {
		return &trickleReader{chunks: [][]byte{bytes.Repeat([]byte("x"), 10), nil, bytes.Repeat([]byte("y"), 10)}}
	}
	got, err := io.ReadAll(&overflowReader{r: trickle(), remaining: 20})
	if err != nil || string(got) != "xxxxxxxxxx"+"yyyyyyyyyy" {
		t.Fatalf("trickle: %q %v", got, err)
	}
	_, err = io.ReadAll(&overflowReader{r: trickle(), remaining: 15})
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("trickle overflow: %v", err)
	}
	if _, err := io.ReadAll(&overflowReader{r: failingReader{err: io.ErrUnexpectedEOF}, remaining: 5}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("source error must pass through: %v", err)
	}
}

type trickleReader struct{ chunks [][]byte }

func (t *trickleReader) Read(p []byte) (int, error) {
	for len(t.chunks) > 0 {
		c := t.chunks[0]
		if c == nil {
			t.chunks = t.chunks[1:]
			return 0, nil
		}
		n := copy(p, c)
		if n == len(c) {
			t.chunks = t.chunks[1:]
		} else {
			t.chunks[0] = c[n:]
		}
		return n, nil
	}
	return 0, io.EOF
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }
