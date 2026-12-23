package cli

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
)

func seedVisionFallback(t *testing.T, endpoint string) config.Profile {
	t.Helper()
	configureProfile(t, endpoint, "main")
	p := config.RuntimeProfile("", "", "")
	cache := make(map[string]probeResult)
	add := func(profile config.Profile, id, status string, age time.Duration) {
		row := listedModel{Profile: profile.Name, BaseURL: config.CanonicalModelEndpoint(profile.BaseURL), Model: id, profile: profile}
		cache[row.key()] = probeResult{Scope: profile.ModelScope(), Status: status, Checked: time.Now().Add(-age)}
	}
	add(p, "main", "mismatch", 0)
	add(p, "stale", "ok", 25*time.Hour)
	add(p, "a", "ok", 0)
	add(p, "b", "ok", 0)
	other := p
	other.Name = "other"
	add(other, "foreign", "ok", 0)
	other = p
	other.BaseURL += "/other"
	add(other, "remote", "ok", 0)
	other = p
	other.API = "responses"
	add(other, "different-api", "ok", 0)
	data, err := json.Marshal(cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(probePath(true), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCachedVisionFallbackScopeAndOrder(t *testing.T) {
	setupEnv(t, "en")
	p := seedVisionFallback(t, "https://example.invalid/v1/")
	skip := []string{"main", "unknown", "foreign", "remote", "different-api", "stale"}
	for _, tc := range []struct {
		primary  string
		fallback []string
		want     string
	}{
		{"main", skip, ""},
		{"main", append(skip, " b ", "a"), "b"},
		{"a", []string{"b"}, ""},
		{"unknown", []string{"a"}, ""},
	} {
		if got := cachedVisionFallback(p, tc.primary, tc.fallback); got != tc.want {
			t.Errorf("primary %q fallback %v: got %q, want %q", tc.primary, tc.fallback, got, tc.want)
		}
	}
}

func TestHeadlessVisionFallbackAudit(t *testing.T) {
	for _, tc := range []struct{ explicit, want string }{{"", "b"}, {"manual", "manual"}} {
		t.Run(tc.want, func(t *testing.T) {
			ws, _, _ := e2eSetupEnv(t, "en")
			if err := permissions.TrustWorkspace(ws); err != nil {
				t.Fatal(err)
			}
			configureVisionMCP(t, ws)
			srv := newCLIChatServer(t,
				sseHandler("", "", []model.ToolCall{toolCall("1", "mcp__vision__snapshot", `{"label":"screen-1"}`)}),
				sseHandler("PASS clear frame", "", nil), sseHandler("done", "", nil))
			seedVisionFallback(t, srv.URL())
			args := []string{"-C", ws, "-p", "take snapshot", "--auto", "--fallback-model", "foreign,b,a"}
			if tc.explicit != "" {
				args = append(args, "--vision-model", tc.explicit)
			}
			code, out, stderr := runHeadlessCLI(t, args)
			if got := srv.requestModels(); code != 0 || !slices.Equal(got, []string{"main", tc.want, "main"}) {
				t.Fatalf("requests %v: %d %s %s", got, code, out, stderr)
			}
			srv.mu.Lock()
			defer srv.mu.Unlock()
			for i, body := range srv.bodies {
				msgs, _ := json.Marshal(body["messages"])
				if strings.Contains(string(msgs), "data:image/png;base64,") != (i == 1) {
					t.Fatalf("unexpected image routing at request %d", i)
				}
			}
		})
	}
}

func TestRuntimeInfoVisionOverrideAndTextOnlyTurn(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t, sseHandler("done", "", nil))
	seedVisionFallback(t, srv.URL())
	for _, tc := range []struct{ id, want string }{{"", "mismatch"}, {"b", "ok"}, {"missing", "unknown"}} {
		args := []string{"-C", ws, "--runtime-info", "--json", "--sandbox", "read-only", "--auto", "--fallback-model", "a"}
		if tc.id != "" {
			args = append(args, "--vision-model", tc.id)
		}
		code, out, stderr := runHeadlessCLI(t, args)
		var info struct {
			Model, Vision string
			VisionModel   string `json:"vision_model"`
			Permissions   map[string]string
		}
		if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &info) != nil || info.Model != "main" || info.VisionModel != tc.id || info.Vision != tc.want || info.Permissions["write"] != "deny" {
			t.Fatalf("vision model %q: %d %s %s", tc.id, code, out, stderr)
		}
	}
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "-p", "hello", "--fallback-model", "a,b"})
	if code != 0 || len(srv.requestPaths()) != 1 || !slices.Equal(srv.requestModels(), []string{"main"}) {
		t.Fatalf("unexpected probe or audit: %v, %d %s %s", srv.requestPaths(), code, out, stderr)
	}
}
