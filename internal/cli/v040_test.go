package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sharing"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/ui"
)

// listingAttemptsPerFailure is how often a /models refresh tries an endpoint
// that answers with a transient upstream error.
const listingAttemptsPerFailure = 2

// v040SetupEnv isolates config, data and home directories and leaves
// background model refreshes enabled; a test opts out with t.Setenv itself.
func v040SetupEnv(t *testing.T) (workspace, cfgDir string) {
	t.Helper()
	ws, cfg, _ := e2eSetupEnv(t, "en")
	t.Setenv("LYON_BUSINESS_NO_BG_REFRESH", "")
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "test-key")
	t.Setenv("LYON_BUSINESS_TEST_API_KEY_B", "test-key-b")
	return ws, cfg
}

// v040Provider is a fake OpenAI-compatible provider that records model
// listings and chat requests.
type v040Provider struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	models   string // body served for /models; "" answers with an upstream error
	listings int
	chats    []v040ChatRequest
}

type v040ChatRequest struct {
	Model string
	Auth  string
}

func newV040Provider(t *testing.T, models string) *v040Provider {
	t.Helper()
	p := &v040Provider{t: t, models: models}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			p.mu.Lock()
			p.listings++
			body := p.models
			p.mu.Unlock()
			if body == "" {
				http.Error(w, `{"error":{"message":"listing unavailable"}}`, http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, body)
		case "/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(raw, &req)
			p.mu.Lock()
			p.chats = append(p.chats, v040ChatRequest{Model: req.Model, Auth: r.Header.Get("Authorization")})
			p.mu.Unlock()
			sseHandler("ok from "+req.Model, "", nil)(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *v040Provider) URL() string { return p.srv.URL }

func (p *v040Provider) setModels(body string) {
	p.mu.Lock()
	p.models = body
	p.mu.Unlock()
}

func (p *v040Provider) listingCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.listings
}

func (p *v040Provider) chatRequests() []v040ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]v040ChatRequest(nil), p.chats...)
}

func v040ModelsJSON(ids ...string) string {
	data := make([]map[string]string, 0, len(ids))
	for _, id := range ids {
		data = append(data, map[string]string{"id": id, "owned_by": "vendor"})
	}
	b, _ := json.Marshal(map[string]any{"data": data})
	return string(b)
}

func v040Profile(name, baseURL, modelID, keyEnv string) config.Profile {
	return config.Profile{Name: name, Provider: "custom", BaseURL: baseURL, Model: modelID, API: "chat", APIKeyEnv: keyEnv}
}

func v040SaveProfiles(t *testing.T, active string, profiles ...config.Profile) {
	t.Helper()
	if err := config.SaveProfiles(&config.ProfilesFile{Active: active, Profiles: profiles}); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}
}

func v040ActiveProfile(t *testing.T) config.Profile {
	t.Helper()
	pf, err := config.LoadProfiles()
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	active, ok := pf.ActiveProfile()
	if !ok {
		t.Fatal("no active profile")
	}
	return *active
}

func v040Endpoint(baseURL, profile string, ids ...string) config.EndpointModelCache {
	entry := config.EndpointModelCache{Endpoint: config.CanonicalModelEndpoint(baseURL), Provider: "custom", Profile: profile}
	for _, id := range ids {
		entry.Models = append(entry.Models, config.CachedModelInfo{ID: id})
	}
	return entry
}

// v040WriteCache writes model-cache.json directly so entries can carry a
// chosen age.
func v040WriteCache(t *testing.T, cfgDir string, age time.Duration, entries ...config.EndpointModelCache) {
	t.Helper()
	cache := &config.ModelCache{Endpoints: map[string]config.EndpointModelCache{}}
	pf, _ := config.LoadProfiles()
	for _, entry := range entries {
		for _, p := range pf.Profiles {
			if p.Name == entry.Profile {
				entry.Endpoint = p.ModelScope()
			}
		}
		entry.UpdatedAt = time.Now().UTC().Add(-age)
		cache.Endpoints[entry.Endpoint] = entry
	}
	data, err := json.Marshal(cache)
	if err != nil {
		t.Fatalf("marshal model cache: %v", err)
	}
	writeConfigFile(t, filepath.Join(cfgDir, "lyon-business", "model-cache.json"), string(data))
}

func v040CachedIDs(t *testing.T, baseURL string) []string {
	t.Helper()
	cache, err := config.LoadModelCache()
	if err != nil {
		t.Fatalf("LoadModelCache: %v", err)
	}
	var ids []string
	pf, _ := config.LoadProfiles()
	for _, p := range pf.Profiles {
		if p.BaseURL == baseURL {
			baseURL = p.ModelScope()
			break
		}
	}
	for _, m := range cache.ModelsForEndpoint(baseURL) {
		ids = append(ids, m.ID)
	}
	return ids
}

func TestV040ModelsRefreshKeepsCachedModelsWhenUpstreamFails(t *testing.T) {
	ws, cfgDir := v040SetupEnv(t)
	providerA := newV040Provider(t, "")
	providerB := newV040Provider(t, v040ModelsJSON("m-gamma"))
	v040SaveProfiles(t, "prof-a",
		v040Profile("prof-a", providerA.URL(), "m-alpha", "LYON_BUSINESS_TEST_API_KEY"),
		v040Profile("prof-b", providerB.URL(), "m-gamma", "LYON_BUSINESS_TEST_API_KEY_B"))
	v040WriteCache(t, cfgDir, 0,
		v040Endpoint(providerA.URL(), "prof-a", "m-alpha", "m-beta"),
		v040Endpoint(providerB.URL(), "prof-b", "m-gamma"))

	// Upstream error on A: B refreshes, A keeps every cached model, and A's
	// retries cannot eat the budget B needs.
	started := time.Now()
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/models refresh\r/exit\r")
	if code != 0 || !strings.Contains(out, "Refreshed model cache: 1 provider(s), 3 models") {
		t.Fatalf("refresh over upstream error: code=%d out=\n%s stderr=%q", code, out, stderr)
	}
	if elapsed := time.Since(started); elapsed >= modelsFetchTimeout {
		t.Errorf("refresh over a failing endpoint took %s, want well within %s", elapsed, modelsFetchTimeout)
	}
	if got := v040CachedIDs(t, providerA.URL()); !slices.Equal(got, []string{"m-alpha", "m-beta"}) {
		t.Errorf("models after upstream error = %v, want [m-alpha m-beta]", got)
	}
	if providerA.listingCount() != listingAttemptsPerFailure || providerB.listingCount() != 1 {
		t.Errorf("listing requests = a:%d b:%d, want %d and 1", providerA.listingCount(), providerB.listingCount(), listingAttemptsPerFailure)
	}

	// Empty listing on A: nothing is dropped either.
	providerA.setModels(`{"data":[]}`)
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/models refresh\r/exit\r")
	if code != 0 || !strings.Contains(out, "Refreshed model cache: 1 provider(s), 3 models") {
		t.Fatalf("refresh over empty listing: code=%d out=\n%s stderr=%q", code, out, stderr)
	}
	if got := v040CachedIDs(t, providerA.URL()); !slices.Equal(got, []string{"m-alpha", "m-beta"}) {
		t.Errorf("models after empty listing = %v, want [m-alpha m-beta]", got)
	}

	// A recovered with a new model: the merge is additive on both providers.
	providerA.setModels(v040ModelsJSON("m-alpha", "m-beta", "m-delta"))
	providerB.setModels(v040ModelsJSON("m-gamma", "m-epsilon"))
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/models refresh\r/exit\r")
	if code != 0 || !strings.Contains(out, "Refreshed model cache: 2 provider(s), 5 models") {
		t.Fatalf("refresh with new models: code=%d out=\n%s stderr=%q", code, out, stderr)
	}
	if got := v040CachedIDs(t, providerA.URL()); !slices.Equal(got, []string{"m-alpha", "m-beta", "m-delta"}) {
		t.Errorf("provider A models = %v, want [m-alpha m-beta m-delta]", got)
	}
	if got := v040CachedIDs(t, providerB.URL()); !slices.Equal(got, []string{"m-epsilon", "m-gamma"}) {
		t.Errorf("provider B models = %v, want [m-epsilon m-gamma]", got)
	}
	// A: two attempts on the error, then one each for the empty and the good
	// listing; B: one per refresh.
	if providerA.listingCount() != listingAttemptsPerFailure+2 || providerB.listingCount() != 3 {
		t.Errorf("listing requests = a:%d b:%d, want %d and 3", providerA.listingCount(), providerB.listingCount(), listingAttemptsPerFailure+2)
	}
	for _, unwanted := range []string{"test-key", "Fetching available models"} {
		if strings.Contains(out, unwanted) || strings.Contains(stderr, unwanted) {
			t.Errorf("refresh output leaked %q", unwanted)
		}
	}
	assertNoForbiddenCLI(t, out)
}
func TestModelPickerDistinctRows(t *testing.T) {
	ws, dir := v040SetupEnv(t)
	p := newV040Provider(t, v040ModelsJSON("m-one"))
	v040SaveProfiles(t, "prof-a", v040Profile("prof-a", p.URL(), "m-one", "LYON_BUSINESS_TEST_API_KEY"))
	v040WriteCache(t, dir, 0, v040Endpoint(p.URL(), "prof-a", "m-one", "m-two", "m-two", "M-two"))
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/model\r\r/exit\r")
	first, _, found := strings.Cut(out, "Refresh model cache")
	if code != 0 || !found || strings.Count(first, "m-two") != 1 || strings.Count(first, "M-two") != 1 || strings.Count(first, endpointHostLabel(p.URL())) > 1 {
		t.Fatalf("%d %s: %s", code, stderr, first)
	}
}

func TestV040ModelsPickerListsOtherProviders(t *testing.T) {
	ws, cfgDir := v040SetupEnv(t)
	providerA := newV040Provider(t, v040ModelsJSON("m-alpha", "m-beta"))
	providerB := newV040Provider(t, v040ModelsJSON("m-gamma"))
	v040SaveProfiles(t, "prof-a",
		v040Profile("prof-a", providerA.URL(), "m-alpha", "LYON_BUSINESS_TEST_API_KEY"),
		v040Profile("prof-b", providerB.URL(), "m-gamma", "LYON_BUSINESS_TEST_API_KEY_B"))
	v040WriteCache(t, cfgDir, 0,
		v040Endpoint(providerA.URL(), "prof-a", "m-alpha", "m-beta"),
		v040Endpoint(providerB.URL(), "prof-b", "m-gamma"))

	// The cache answers the picker: active endpoint first, then the other
	// provider, then refresh and custom. Filter "m-beta" + Enter picks it.
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/models\rm-beta\r/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	for _, want := range []string{"m-alpha", "m-beta", "prof-b/m-gamma", providerB.URL(), "Refresh model cache", "Custom input", "Switched model to: m-beta"} {
		if !strings.Contains(out, want) {
			t.Errorf("picker output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Fetching available models") || strings.Contains(out, "test-key") {
		t.Errorf("cache-backed picker discovered live or leaked a key:\n%s", out)
	}
	if providerA.listingCount() != 0 || providerB.listingCount() != 0 {
		t.Errorf("listing requests = a:%d b:%d, want none for a fresh cache", providerA.listingCount(), providerB.listingCount())
	}
	if active := v040ActiveProfile(t); active.Name != "prof-a" || active.Model != "m-beta" {
		t.Errorf("last selection = %+v, want prof-a/m-beta", active)
	}
	assertNoForbiddenCLI(t, out)
}
func TestV040ModelsRefreshFromPickerReopensMenu(t *testing.T) {
	ws, cfgDir := v040SetupEnv(t)
	providerA := newV040Provider(t, v040ModelsJSON("m-alpha", "m-beta", "m-delta"))
	providerB := newV040Provider(t, v040ModelsJSON("m-gamma"))
	v040SaveProfiles(t, "prof-a",
		v040Profile("prof-a", providerA.URL(), "m-alpha", "LYON_BUSINESS_TEST_API_KEY"),
		v040Profile("prof-b", providerB.URL(), "m-gamma", "LYON_BUSINESS_TEST_API_KEY_B"))
	v040WriteCache(t, cfgDir, 0,
		v040Endpoint(providerA.URL(), "prof-a", "m-alpha", "m-beta"),
		v040Endpoint(providerB.URL(), "prof-b", "m-gamma"))

	// Pick "Refresh model cache": the refresh runs in the foreground and the
	// menu reopens with the newly listed model, which the filter then picks.
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/models\rRefresh\rm-delta\r/exit\r")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)\n%s", code, stderr, out)
	}
	refreshed := i18n.T("en", "models_cache_refreshed", 2, 4)
	if !v030InOrder(out, "Refresh model cache", refreshed, "Switched model to: m-delta") {
		t.Errorf("picker refresh did not reopen on the refreshed list:\n%s", out)
	}
	if providerA.listingCount() != 1 || providerB.listingCount() != 1 {
		t.Errorf("listing requests = a:%d b:%d, want one each", providerA.listingCount(), providerB.listingCount())
	}
	if got := v040CachedIDs(t, providerA.URL()); !slices.Equal(got, []string{"m-alpha", "m-beta", "m-delta"}) {
		t.Errorf("provider A models = %v, want [m-alpha m-beta m-delta]", got)
	}
	if active := v040ActiveProfile(t); active.Name != "prof-a" || active.Model != "m-delta" {
		t.Errorf("last selection = %+v, want prof-a/m-delta", active)
	}
	assertNoForbiddenCLI(t, out)
}
func TestV040ModelsSwitchMovesSessionAcrossProviders(t *testing.T) {
	ws, cfgDir := v040SetupEnv(t)
	providerA := newV040Provider(t, v040ModelsJSON("m-alpha", "m-beta"))
	providerB := newV040Provider(t, v040ModelsJSON("m-gamma"))
	v040SaveProfiles(t, "prof-a",
		v040Profile("prof-a", providerA.URL(), "m-alpha", "LYON_BUSINESS_TEST_API_KEY"),
		v040Profile("prof-b", providerB.URL(), "m-gamma", "LYON_BUSINESS_TEST_API_KEY_B"))
	v040WriteCache(t, cfgDir, 0,
		v040Endpoint(providerA.URL(), "prof-a", "m-alpha", "m-beta"),
		v040Endpoint(providerB.URL(), "prof-b", "m-gamma"))

	// <profile>/<model>: the next chat request goes to provider B with the
	// profile's own key and model.
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/models prof-b/m-gamma\rhello\r/exit\r")
	if code != 0 {
		t.Fatalf("switch to prof-b: code=%d stderr=%q\n%s", code, stderr, out)
	}
	if !strings.Contains(out, "Switched model to: m-gamma") || !strings.Contains(out, `"prof-b"`) {
		t.Errorf("switch to prof-b output:\n%s", out)
	}
	if !strings.Contains(out, "ok from m-gamma") {
		t.Errorf("chat after switch did not use provider B:\n%s", out)
	}
	if chats := providerB.chatRequests(); len(chats) != 1 || chats[0].Model != "m-gamma" || chats[0].Auth != "Bearer test-key-b" {
		t.Errorf("provider B chats = %+v, want one m-gamma request with the profile key", chats)
	}
	if chats := providerA.chatRequests(); len(chats) != 0 {
		t.Errorf("provider A chats = %+v, want none", chats)
	}
	if active := v040ActiveProfile(t); active.Name != "prof-b" || active.Model != "m-gamma" {
		t.Errorf("last selection = %+v, want prof-b/m-gamma", active)
	}

	// Switch to prof-b/m-gamma, then bare <model> m-alpha in the same session:
	// m-alpha moves the active profile and client back to provider A without
	// mutating profiles.json.
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/models prof-b/m-gamma\rhello\r/models m-alpha\rhello\r/status\r/exit\r")
	if code != 0 {
		t.Fatalf("switch back to m-alpha: code=%d stderr=%q\n%s", code, stderr, out)
	}
	if !strings.Contains(out, "Switched model to: m-alpha") || !strings.Contains(out, `"prof-a"`) || !strings.Contains(out, "Model: m-alpha") {
		t.Errorf("switch to m-alpha output:\n%s", out)
	}
	if chats := providerA.chatRequests(); len(chats) != 1 || chats[0].Model != "m-alpha" || chats[0].Auth != "Bearer test-key" {
		t.Errorf("provider A chats = %+v, want one m-alpha request with the profile key", chats)
	}
	if chats := providerB.chatRequests(); len(chats) != 2 {
		t.Errorf("provider B chats = %+v, want one per run", chats)
	}
	if active := v040ActiveProfile(t); active.Name != "prof-a" || active.Model != "m-alpha" {
		t.Errorf("last selection = %+v, want prof-a/m-alpha", active)
	}
	assertNoForbiddenCLI(t, out)
}
func TestV040ModelsSlashDisambiguationStaysOnActiveProvider(t *testing.T) {
	ws, cfgDir := v040SetupEnv(t)
	providerA := newV040Provider(t, v040ModelsJSON("vendor/m-nested"))
	providerVendor := newV040Provider(t, v040ModelsJSON("m-other"))
	v040SaveProfiles(t, "prof-a",
		v040Profile("prof-a", providerA.URL(), "m-alpha", "LYON_BUSINESS_TEST_API_KEY"),
		v040Profile("vendor", providerVendor.URL(), "m-other", "LYON_BUSINESS_TEST_API_KEY_B"))
	v040WriteCache(t, cfgDir, 0,
		v040Endpoint(providerA.URL(), "prof-a", "vendor/m-nested"),
		v040Endpoint(providerVendor.URL(), "vendor", "m-other"))

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/models vendor/m-nested\rhello\r/exit\r")
	if code != 0 {
		t.Fatalf("code=%d stderr=%q\n%s", code, stderr, out)
	}
	if !strings.Contains(out, "Switched model to: vendor/m-nested") || !strings.Contains(out, "ok from vendor/m-nested") {
		t.Errorf("unexpected output:\n%s", out)
	}
	if chats := providerA.chatRequests(); len(chats) != 1 || chats[0].Model != "vendor/m-nested" {
		t.Errorf("provider A chats = %+v, want vendor/m-nested", chats)
	}
	if chats := providerVendor.chatRequests(); len(chats) != 0 {
		t.Errorf("vendor profile should not receive request: %+v", chats)
	}
	if active := v040ActiveProfile(t); active.Name != "prof-a" || active.Model != "vendor/m-nested" {
		t.Errorf("last selection = %+v, want prof-a/vendor/m-nested", active)
	}
	assertNoForbiddenCLI(t, out)
}
func TestV040BackgroundModelRefresh(t *testing.T) {
	setup := func(t *testing.T) (workspace string, cfgDir string, providerA, providerB *v040Provider) {
		t.Helper()
		ws, cfg := v040SetupEnv(t)
		providerA = newV040Provider(t, v040ModelsJSON("m-alpha", "m-beta", "m-delta"))
		providerB = newV040Provider(t, v040ModelsJSON("m-gamma"))
		v040SaveProfiles(t, "prof-a",
			v040Profile("prof-a", providerA.URL(), "m-alpha", "LYON_BUSINESS_TEST_API_KEY"),
			v040Profile("prof-b", providerB.URL(), "m-gamma", "LYON_BUSINESS_TEST_API_KEY_B"))
		return ws, cfg, providerA, providerB
	}
	entries := func(providerA, providerB *v040Provider) []config.EndpointModelCache {
		return []config.EndpointModelCache{
			v040Endpoint(providerA.URL(), "prof-a", "m-alpha", "m-beta"),
			v040Endpoint(providerB.URL(), "prof-b", "m-gamma"),
		}
	}

	t.Run("stale cache refreshes silently at startup", func(t *testing.T) {
		ws, cfgDir, providerA, providerB := setup(t)
		v040WriteCache(t, cfgDir, time.Hour, entries(providerA, providerB)...)

		// Exit cancels background work, so the session stays open until the
		// refresh has landed.
		session := v040StartSession(t, ws)
		v040WaitCached(t, providerA.URL(), "m-delta")
		deadline := time.Now().Add(5 * time.Second)
		for providerB.listingCount() < 1 {
			if time.Now().After(deadline) {
				t.Fatal("provider B background refresh did not run before exit")
			}
			time.Sleep(10 * time.Millisecond)
		}
		session.send(t, "/exit\r")
		code, out, stderr := session.finish(t)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		if providerA.listingCount() != 1 || providerB.listingCount() != 1 {
			t.Errorf("listing requests = a:%d b:%d, want one each", providerA.listingCount(), providerB.listingCount())
		}
		if got := v040CachedIDs(t, providerA.URL()); !slices.Equal(got, []string{"m-alpha", "m-beta", "m-delta"}) {
			t.Errorf("provider A models = %v, want the refreshed [m-alpha m-beta m-delta]", got)
		}
		for _, unwanted := range []string{"Fetching available models", "Refreshed model cache", "Switched model to:", "test-key"} {
			if strings.Contains(out, unwanted) || strings.Contains(stderr, unwanted) {
				t.Errorf("background refresh printed %q (stderr=%q)", unwanted, stderr)
			}
		}
		if active := v040ActiveProfile(t); active.Name != "prof-a" || active.Model != "m-alpha" {
			t.Errorf("background refresh changed the active profile: %+v", active)
		}
	})

	t.Run("fresh cache is left alone", func(t *testing.T) {
		ws, cfgDir, providerA, providerB := setup(t)
		v040WriteCache(t, cfgDir, 0, entries(providerA, providerB)...)

		if code, _, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/exit\r"); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		if providerA.listingCount() != 0 || providerB.listingCount() != 0 {
			t.Errorf("listing requests = a:%d b:%d, want none for a fresh cache", providerA.listingCount(), providerB.listingCount())
		}
	})

	t.Run("no cache means no refresh", func(t *testing.T) {
		ws, _, providerA, providerB := setup(t)
		if code, _, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/exit\r"); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		if providerA.listingCount() != 0 || providerB.listingCount() != 0 {
			t.Errorf("listing requests = a:%d b:%d, want none without a cache", providerA.listingCount(), providerB.listingCount())
		}
	})

	t.Run("LYON_BUSINESS_NO_BG_REFRESH opts out", func(t *testing.T) {
		ws, cfgDir, providerA, providerB := setup(t)
		v040WriteCache(t, cfgDir, time.Hour, entries(providerA, providerB)...)
		t.Setenv("LYON_BUSINESS_NO_BG_REFRESH", "1")

		if code, _, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/exit\r"); code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		if providerA.listingCount() != 0 || providerB.listingCount() != 0 {
			t.Errorf("listing requests = a:%d b:%d, want none when disabled", providerA.listingCount(), providerB.listingCount())
		}
	})

	t.Run("/models opens from the cache and refreshes stale endpoints", func(t *testing.T) {
		ws, cfgDir, providerA, providerB := setup(t)
		v040WriteCache(t, cfgDir, 0, entries(providerA, providerB)...)

		session := v040StartSession(t, ws)
		// The cache ages after startup, so only the picker's own check can
		// notice it.
		v040WriteCache(t, cfgDir, time.Hour, entries(providerA, providerB)...)
		session.send(t, "/models\r")
		v040WaitCached(t, providerA.URL(), "m-delta")
		session.send(t, "m-beta\r\r/exit\r")
		code, out, stderr := session.finish(t)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		if !strings.Contains(out, "Switched model to: m-beta") || !strings.Contains(out, "prof-b/m-gamma") {
			t.Errorf("picker output:\n%s", out)
		}
		if providerA.listingCount() != 1 || providerB.listingCount() != 1 {
			t.Errorf("listing requests = a:%d b:%d, want one each from the background refresh", providerA.listingCount(), providerB.listingCount())
		}
		if ids := v040CachedIDs(t, providerA.URL()); !slices.Equal(ids, []string{"m-alpha", "m-beta", "m-delta"}) {
			t.Errorf("provider A models = %v, want the refreshed [m-alpha m-beta m-delta]", ids)
		}
		for _, unwanted := range []string{"Fetching available models", "Refreshed model cache", "test-key"} {
			if strings.Contains(out, unwanted) || strings.Contains(stderr, unwanted) {
				t.Errorf("picker refresh printed %q (stderr=%q)", unwanted, stderr)
			}
		}
		if active := v040ActiveProfile(t); active.Name != "prof-a" || active.Model != "m-beta" {
			t.Errorf("last selection = %+v, want prof-a/m-beta", active)
		}
		assertNoForbiddenCLI(t, out)
	})
}

// v040PromptBuffer captures Run's output and signals once the first prompt
// is on screen, which is after startup decided about a background refresh.
type v040PromptBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	ready chan struct{}
	shown bool
}

func (b *v040PromptBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	if !b.shown && strings.Contains(b.buf.String(), "lyon-business>") {
		b.shown = true
		close(b.ready)
	}
	return n, err
}

func (b *v040PromptBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// v040Session is an interactive Run on a pipe, so a test can hold the
// session open until a background refresh has landed: exit cancels it.
type v040Session struct {
	out    *v040PromptBuffer
	stderr bytes.Buffer
	pw     *io.PipeWriter
	done   chan int
}

func v040StartSession(t *testing.T, ws string) *v040Session {
	t.Helper()
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	s := &v040Session{out: &v040PromptBuffer{ready: make(chan struct{})}, pw: pw, done: make(chan int, 1)}
	term := ui.NewTestTerminal(pr, s.out, 100, 30, false)
	go func() { s.done <- Run([]string{"-C", ws}, term, s.out, &s.stderr) }()
	select {
	case <-s.out.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("first prompt was not shown")
	}
	return s
}

func (s *v040Session) send(t *testing.T, script string) {
	t.Helper()
	if _, err := io.WriteString(s.pw, script); err != nil {
		t.Fatal(err)
	}
}

// finish sends the script and waits for Run to return.
func (s *v040Session) finish(t *testing.T) (int, string, string) {
	t.Helper()
	select {
	case code := <-s.done:
		return code, s.out.String(), s.stderr.String()
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
		return 0, "", ""
	}
}

// v040WaitCached blocks until the model cache lists want for baseURL.
func v040WaitCached(t *testing.T, baseURL, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Contains(v040CachedIDs(t, baseURL), want) {
		if time.Now().After(deadline) {
			t.Fatalf("model cache never listed %s for %s", want, baseURL)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestV040CorruptPermissionsFailClosed(t *testing.T) {
	ws, cfgDir := v040SetupEnv(t)
	writeConfigFile(t, filepath.Join(cfgDir, "lyon-business", "permissions.json"), `{"mode":"plan",`)

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/exit\r")
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 for unreadable permissions (out=%q stderr=%q)", code, out, stderr)
	}
	if !strings.Contains(stderr, "permissions") || strings.Contains(out, "lyon-business>") {
		t.Errorf("unreadable permissions must stop before the prompt: out=%q stderr=%q", out, stderr)
	}
}

func TestV040VersionAndHelp(t *testing.T) {
	v040SetupEnv(t)
	code, out, stderr := runHeadlessCLI(t, []string{"--version"})
	wantVersion := fmt.Sprintf("Lyon Business 0.22.0 (%s/%s)", runtime.GOOS, runtime.GOARCH)
	if code != 0 || !strings.Contains(out, wantVersion) {
		t.Fatalf("--version: code=%d out=%q stderr=%q, want %q", code, out, stderr, wantVersion)
	}

	code, out, stderr = runHeadlessCLI(t, []string{"--help"})
	if code != 0 {
		t.Fatalf("--help: code=%d stderr=%q", code, stderr)
	}
	for _, want := range []string{"Lyon Business 0.22.0 - AI coding agent CLI", "/models [refresh | default [<profile>/<model> | <model>] | <profile>/<model> | <model>]", "model-cache.json"} {
		if !strings.Contains(out, want) {
			t.Errorf("--help output missing %q:\n%s", want, out)
		}
	}
	assertNoForbiddenCLI(t, out)
}

func TestV040LastSelectionPersistenceAndContinueOrder(t *testing.T) {
	ws, _, providerA, providerB := func(t *testing.T) (string, string, *v040Provider, *v040Provider) {
		ws, cfg := v040SetupEnv(t)
		pA := newV040Provider(t, `{"data":[{"id":"m-alpha"}]}`)
		pB := newV040Provider(t, `{"data":[{"id":"m-beta"}]}`)
		pf := &config.ProfilesFile{
			Active: "prof-a",
			Profiles: []config.Profile{
				{Name: "prof-a", Provider: "openai", BaseURL: pA.URL(), Model: "m-alpha", API: "chat", APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY"},
				{Name: "prof-b", Provider: "deepseek", BaseURL: pB.URL(), Model: "m-beta", API: "chat", APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY_B"},
			},
		}
		if err := config.SaveProfiles(pf); err != nil {
			t.Fatal(err)
		}
		return ws, cfg, pA, pB
	}(t)
	_ = providerA
	_ = providerB

	// A switch remembers the route without changing the configured default.
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/models prof-b/m-beta\r/exit\r")
	if code != 0 {
		t.Fatalf("switch exit=%d stderr=%q\n%s", code, stderr, out)
	}
	pf, err := config.LoadProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if pf.LastProfile != "prof-b" || pf.LastModel != "m-beta" || pf.Active != "prof-a" {
		t.Fatalf("unexpected selection/default: %+v", pf)
	}

	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/models default prof-b/m-beta\r/exit\r")
	if code != 0 {
		t.Fatalf("default switch exit=%d stderr=%q\n%s", code, stderr, out)
	}
	pf, err = config.LoadProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if pf.LastProfile != "prof-b" || pf.LastModel != "m-beta" {
		t.Fatalf("persisted last selection = (%q, %q), want (prof-b, m-beta)", pf.LastProfile, pf.LastModel)
	}
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/status\r/exit\r")
	if code != 0 || !strings.Contains(out, "Model: m-beta") || !strings.Contains(out, "Provider: deepseek") {
		t.Fatalf("restarted status = code=%d stderr=%q\n%s", code, stderr, out)
	}

	// Pin older session and ensure -c always resumes newest UpdatedAt session.
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	older, err := st.Create(ws, "m-beta", "older-pinned")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	newest, err := st.Create(ws, "m-beta", "newest-session")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendMessage(newest.ID, model.Message{Role: "user", Content: "latest marker"}); err != nil {
		t.Fatal(err)
	}
	if err := config.SavePinned([]string{older.ID}); err != nil {
		t.Fatal(err)
	}
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws, "-c"}, "/status\r/exit\r")
	if code != 0 || !strings.Contains(out, "Session: "+newest.ID) || strings.Contains(out, "Session: "+older.ID) {
		t.Fatalf("-c picked wrong session (want %s): code=%d stderr=%q\n%s", newest.ID, code, stderr, out)
	}
}

func TestV040SessionPermissionIsolationAndTaskAttribution(t *testing.T) {
	ws, _ := v040SetupEnv(t)
	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch step.Add(1) {
		case 1:
			writeSSEStream(w, nil, nil, []model.ToolCall{{
				ID:       "call-w1",
				Type:     "function",
				Function: model.FunctionCall{Name: "write_file", Arguments: `{"path":"a.txt","content":"1"}`},
			}}, nil)
		case 2:
			writeSSEStream(w, nil, []string{"wrote a"}, nil, nil)
		case 3:
			writeSSEStream(w, nil, nil, []model.ToolCall{{
				ID:       "call-w2",
				Type:     "function",
				Function: model.FunctionCall{Name: "write_file", Arguments: `{"path":"b.txt","content":"2"}`},
			}}, nil)
		default:
			writeSSEStream(w, nil, []string{"denied b"}, nil, nil)
		}
	}))
	defer srv.Close()
	configureProfile(t, srv.URL+"/v1", "mock-model")

	// Session 1: grant write_file for session ("a\r"), switch via /new -> session 2
	// still prompts and hitting "n\r" denies write_file (no permission leak!).
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws},
		"write a\ra\r/new\rwrite b\rn\r/status\r/exit\r")
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q\n%s", code, stderr, out)
	}
	if !strings.Contains(out, "allow session: write_file") {
		t.Fatalf("expected session grant in session 1:\n%s", out)
	}
	if !strings.Contains(out, "deny: write_file") {
		t.Fatalf("expected write_file to prompt and be denied in new session:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(ws, "b.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("b.txt should not exist when denied in session 2: %v", err)
	}
}

func TestV040MCPConfigFingerprintSkipsUnchangedCD(t *testing.T) {
	ws1, cfgDir := v040SetupEnv(t)
	ws2 := t.TempDir()
	ws3 := t.TempDir()

	var initCount atomic.Int32
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "initialize" {
			initCount.Add(1)
			w.Header().Set("Mcp-Session-Id", "sess-mcp-1")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "fake", "version": "1"}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": []any{}},
		})
	}))
	defer mcpSrv.Close()

	// Global MCP config shared across ws1 and ws2 -> /cd ws2 must NOT restart MCP.
	writeConfigFile(t, filepath.Join(cfgDir, "lyon-business", "mcp.json"),
		fmt.Sprintf(`{"mcpServers":{"demo":{"url":%q}}}`, mcpSrv.URL))
	// ws3 overrides MCP config -> /cd ws3 MUST restart MCP cleanly.
	if err := permissions.TrustWorkspace(ws3); err != nil {
		t.Fatal(err)
	}
	writeConfigFile(t, filepath.Join(ws3, ".lyon-business", "mcp.json"),
		fmt.Sprintf(`{"mcpServers":{"demo":{"url":%q},"extra":{"url":%q,"disabled":true}}}`, mcpSrv.URL, mcpSrv.URL))

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws1},
		"/cd "+ws2+"\r/cd "+ws3+"\r/mcps reload\r/exit\r")
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q\n%s", code, stderr, out)
	}
	if got := initCount.Load(); got != 3 {
		t.Fatalf("MCP initialize count = %d, want 3 (1 startup + 0 unchanged /cd + 1 changed /cd + 1 explicit reload)", got)
	}
}

func TestV040AsyncManualUpdateNonBlockingAndPreservesOldBackup(t *testing.T) {
	ws, _ := v040SetupEnv(t)
	oldURL, oldPath := releaseAPIURL, executablePath
	t.Cleanup(func() { releaseAPIURL, executablePath = oldURL, oldPath })

	binDir := t.TempDir()
	fakeBin := filepath.Join(binDir, "lyon-business-bin")
	oldBackup := fakeBin + ".old"
	if err := os.WriteFile(fakeBin, []byte("old-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldBackup, []byte("user-backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	executablePath = func() (string, error) { return fakeBin, nil }

	assetName := "lyon-business-" + runtime.GOOS + "-" + runtime.GOARCH
	newBinary := []byte("#!/bin/sh\necho new-bin\n")
	sum := sha256.Sum256(newBinary)
	sumHex := hex.EncodeToString(sum[:])

	downloadStarted := make(chan struct{})
	allowDownload := make(chan struct{})
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"tag_name":"v0.22.1","assets":[{"name":%q,"size":%d,"browser_download_url":%q},{"name":"SHA256SUMS","size":%d,"browser_download_url":%q}]}`,
				assetName, len(newBinary), srv.URL+"/bin", len(sumHex)+len(assetName)+3, srv.URL+"/sums")
		case "/sums":
			fmt.Fprintf(w, "%s  %s\n", sumHex, assetName)
		case "/bin":
			close(downloadStarted)
			<-allowDownload
			_, _ = w.Write(newBinary)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	releaseAPIURL = srv.URL + "/latest"

	sess := v040StartSession(t, ws)
	sess.send(t, "/update apply\r")
	select {
	case <-downloadStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("background /update apply did not start downloading")
	}

	// Interactive commands must execute immediately while /bin download is still blocked.
	sess.send(t, "/status\r")
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(sess.out.String(), "Version: 0.22.0") {
		if time.Now().After(deadline) {
			t.Fatalf("/status blocked while async /update apply was in progress:\n%s", sess.out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	close(allowDownload)
	sess.send(t, "/exit\r")
	code, out, stderr := sess.finish(t)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q\n%s", code, stderr, out)
	}
	if !strings.Contains(out, "Updated Lyon Business 0.22.0 -> 0.22.1") {
		t.Fatalf("expected completion notice before exit:\n%s", out)
	}
	if got, err := os.ReadFile(oldBackup); err != nil || string(got) != "user-backup" {
		t.Fatalf(".old user backup was altered or deleted: (%q, %v)", got, err)
	}
}

func TestV040ReplayThinkingAndCircuitBreakerCLI(t *testing.T) {
	ws, _ := v040SetupEnv(t)

	var seenRequests []string
	var mu sync.Mutex
	var call atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		bodyBytes, _ := io.ReadAll(r.Body)
		mu.Lock()
		seenRequests = append(seenRequests, string(bodyBytes))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		switch call.Add(1) {
		case 1:
			writeSSEStream(w, []string{"analyze workspace first"}, nil, []model.ToolCall{{
				ID:       "call-w1",
				Type:     "function",
				Function: model.FunctionCall{Name: "write_file", Arguments: `{"path":"notes.txt","content":"hello world"}`},
			}}, nil)
		case 2:
			writeSSEStream(w, []string{"confirm file saved"}, []string{"saved notes"}, nil, nil)
		case 3:
			writeSSEStream(w, nil, []string{"follow-up ok"}, nil, nil)
		default:
			writeSSEStream(w, nil, nil, []model.ToolCall{{
				ID:       fmt.Sprintf("loop-%d", call.Load()),
				Type:     "function",
				Function: model.FunctionCall{Name: "read_file", Arguments: `{"path":"does-not-exist.txt"}`},
			}}, nil)
		}
	}))
	defer srv.Close()
	configureProfile(t, srv.URL+"/v1", "mock-model")

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws, "--allow-write", "--show-thinking"}, "save notes\r/exit\r")
	if code != 0 || !strings.Contains(out, "saved notes") {
		t.Fatalf("first run failed: code=%d stderr=%q\n%s", code, stderr, out)
	}

	// Re-open with --continue: full replay must render thinking, tool args, and result preview.
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws, "-c", "--show-thinking"}, "follow up\rkeep failing\r/exit\r")
	if code != 0 {
		t.Fatalf("second run failed: code=%d stderr=%q\n%s", code, stderr, out)
	}
	for _, want := range []string{
		"--- Session replay",
		"analyze workspace first",
		"[tool] write_file(",
		"notes.txt",
		"-> write_file:",
		"confirm file saved",
		"follow-up ok",
		"circuit breaker",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("second run output missing %q:\n%s", want, out)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	for i, body := range seenRequests {
		if strings.Contains(body, "lyon_thinking") {
			t.Errorf("request %d leaked lyon_thinking onto the wire: %s", i, body)
		}
	}
}

func TestV040MultiTerminalLiveSessionSharingCLI(t *testing.T) {
	ws, _ := v040SetupEnv(t)

	var srvCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch srvCalls.Add(1) {
		case 1:
			writeSSEStream(w, []string{"host checks approval"}, nil, []model.ToolCall{{
				ID:       "call-shared",
				Type:     "function",
				Function: model.FunctionCall{Name: "write_file", Arguments: `{"path":"shared.txt","content":"from-peers"}`},
			}}, nil)
		case 2:
			writeSSEStream(w, nil, []string{"shared turn finished"}, nil, nil)
		case 3:
			writeSSEStream(w, nil, []string{"takeover turn answered"}, nil, nil)
		default:
			writeSSEStream(w, nil, []string{"ok"}, nil, nil)
		}
	}))
	defer srv.Close()
	configureProfile(t, srv.URL+"/v1", "mock-model")

	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "shared")
	if err != nil {
		t.Fatal(err)
	}

	// Start Host terminal.
	hostPr, hostPw := io.Pipe()
	hostOut := &v040PromptBuffer{ready: make(chan struct{})}
	var hostErr bytes.Buffer
	hostDone := make(chan int, 1)
	hostTerm := ui.NewTestTerminal(hostPr, hostOut, 100, 30, false)
	go func() {
		hostDone <- Run([]string{"-C", ws, "-r", meta.ID}, hostTerm, hostOut, &hostErr)
	}()
	select {
	case <-hostOut.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("host prompt not ready")
	}

	var desc sharing.Descriptor
	deadline := time.Now().Add(3 * time.Second)
	for {
		desc, err = sharing.LoadDescriptor(meta.ID)
		if err == nil && desc.Addr != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("host sharing descriptor not written: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Start Client terminal attached to the same session.
	clientPr, clientPw := io.Pipe()
	clientOut := &v040PromptBuffer{ready: make(chan struct{})}
	var clientErr bytes.Buffer
	clientDone := make(chan int, 1)
	clientTerm := ui.NewTestTerminal(clientPr, clientOut, 100, 30, false)
	go func() {
		clientDone <- Run([]string{"-C", ws, "-r", meta.ID}, clientTerm, clientOut, &clientErr)
	}()
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(clientOut.String(), "Attached to live session "+meta.ID) {
		if time.Now().After(deadline) {
			t.Fatalf("client did not attach:\n%s", clientOut.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Host initiates turn requiring write_file approval; Client approves from peer terminal.
	if _, err := io.WriteString(hostPw, "create shared file\r"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(clientOut.String(), "Tool approval required: write_file") {
		if time.Now().After(deadline) {
			t.Fatalf("client never saw live approval request:\n%s\nhost:\n%s", clientOut.String(), hostOut.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := io.WriteString(clientPw, "y\r"); err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(clientOut.String(), "shared turn finished") {
		if time.Now().After(deadline) {
			t.Fatalf("client did not receive streamed turn completion:\n%s", clientOut.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(hostOut.String(), "shared turn finished") {
		t.Fatalf("host missing turn output:\n%s", hostOut.String())
	}
	if data, err := os.ReadFile(filepath.Join(ws, "shared.txt")); err != nil || string(data) != "from-peers" {
		t.Fatalf("shared.txt = (%q, %v), want from-peers", data, err)
	}

	// Host exits -> Client automatically takes over Host role and handles a prompt.
	if _, err := io.WriteString(hostPw, "/exit\r"); err != nil {
		t.Fatal(err)
	}
	_ = hostPw.Close()
	if code := <-hostDone; code != 0 {
		t.Fatalf("host exit=%d stderr=%q", code, hostErr.String())
	}

	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(clientOut.String(), "took over as host") {
		if time.Now().After(deadline) {
			t.Fatalf("client did not take over after host exited:\n%s", clientOut.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	newDesc, err := sharing.LoadDescriptor(meta.ID)
	if err != nil || newDesc.Token == "" || newDesc.Token == desc.Token {
		t.Fatalf("expected fresh takeover descriptor token, old=%q new=%+v err=%v", desc.Token, newDesc, err)
	}

	if _, err := io.WriteString(clientPw, "after takeover\r/exit\r"); err != nil {
		t.Fatal(err)
	}
	_ = clientPw.Close()
	select {
	case code := <-clientDone:
		if code != 0 {
			t.Fatalf("client exit=%d stderr=%q\n%s", code, clientErr.String(), clientOut.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("client did not exit after takeover turn")
	}
	if !strings.Contains(clientOut.String(), "takeover turn answered") {
		t.Fatalf("client missing takeover turn response:\n%s", clientOut.String())
	}
}
