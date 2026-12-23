package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/king-ly01/lyon-business/internal/config"
)

// A native (Anthropic) profile with a resolved credential is probed, not
// skipped: the scope probeOne compares against is the profile's native
// scope, the same value probeModels stored on the row, so the legacy
// auth- scope must never be consulted for a native API.
func TestProbeNativeProfileMatchesScope(t *testing.T) {
	for _, key := range []string{"LYON_BUSINESS_BASE_URL", "LYON_BUSINESS_API", "LYON_BUSINESS_API_KEY", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "LYON_BUSINESS_API_VERSION"} {
		t.Setenv(key, "")
	}
	cfgDir := filepath.Join(t.TempDir(), "config")
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "data"))
	if err := os.MkdirAll(filepath.Join(cfgDir, "lyon-business"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "sk-ant-test")
	sse := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"OK\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		} {
			fmt.Fprint(w, ev)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(sse))
	defer srv.Close()
	pf := &config.ProfilesFile{Active: "ant", Profiles: []config.Profile{{
		Name: "ant", Provider: "anthropic", BaseURL: srv.URL, Model: "claude-test", API: "anthropic", APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY",
	}}}
	if err := config.SaveProfiles(pf); err != nil {
		t.Fatal(err)
	}
	rows := configuredModels(pf.Profiles)
	if len(rows) != 1 {
		t.Fatalf("rows = %d", len(rows))
	}
	row := rows[0]
	if row.profile.API != "anthropic" {
		t.Fatalf("api = %s", row.profile.API)
	}
	scope := row.profile.ModelScope()
	if scope == "" || scope[:7] != "native-" {
		t.Fatalf("native profile scope = %q", scope)
	}
	if scope == config.ModelScope(srv.URL, "sk-ant-test") {
		t.Fatal("native scope collapsed into the legacy scope")
	}
	row.scope = scope
	if got := probeOne(row, false); got != "ok" {
		t.Fatalf("probe status = %s, want ok", got)
	}
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "")
	row.scope = row.profile.ModelScope()
	if row.scope != "" {
		t.Fatalf("scope without credential = %q", row.scope)
	}
	if got := probeOne(row, false); got != "missing_key" {
		t.Fatalf("credential-less probe = %s, want missing_key", got)
	}
}
