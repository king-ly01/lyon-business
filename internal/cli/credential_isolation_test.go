package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/config"
)

func TestMissingProfileCredential(t *testing.T) {
	ws, _ := v040SetupEnv(t)
	t.Setenv("LYONEX_API_KEY", "fake-alpha")
	t.Setenv("QA_BETA", " ")
	alpha := newV040Provider(t, v040ModelsJSON("main"))
	beta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected beta request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer beta.Close()
	a := v040Profile("alpha", alpha.URL(), "main", "")
	b := v040Profile("beta", beta.URL+"/b/v1", "solo", "QA_BETA")
	v040SaveProfiles(t, a.Name, a, b)
	reject := func(args ...string) {
		t.Helper()
		code, out, stderr := runHeadlessCLI(t, append([]string{"-C", ws, "-p", "check"}, args...))
		if code == 0 || !strings.Contains(stderr, "API key unavailable") || strings.Contains(out+stderr, "fake-alpha") {
			t.Fatalf("%v: %d %s %s", args, code, out, stderr)
		}
	}
	reject("-m", "solo")
	reject("-m", "@beta/solo")
	reject("--profile", "beta")
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/models solo\r/models @beta/solo\r/models refresh\rhello\r/exit\r")
	if code != 0 || strings.Count(stderr, "API key unavailable") != 2 || alpha.listingCount() == 0 {
		t.Fatalf("switch/refresh: %d %s %s", code, out, stderr)
	}
	if got := alpha.chatRequests(); len(got) != 1 || got[0].Auth != "Bearer fake-alpha" || got[0].Model != "main" || v040ActiveProfile(t).Name != a.Name {
		t.Fatal("rejected switch changed the active account or model")
	}
	app := &app{profile: a}
	if _, err := app.refreshEndpointModels(context.Background(), b, app.clientFor(a)); err == nil {
		t.Fatal("refresh accepted a foreign client")
	}
	for _, key := range []string{"", "fake-alpha"} {
		if _, err := config.ReplaceModels(config.ModelScope(b.BaseURL, key), "custom", b.Name, []config.CachedModelInfo{{ID: "foreign"}}, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, vision := range []bool{false, true} {
		rows := configuredModels([]config.Profile{b})
		probeModels(rows, vision, io.Discard)
		if len(rows) != 1 || rows[0].Status != "missing_key" || rows[0].Cached || len(readProbes(probePath(vision))) != 0 {
			t.Fatal("missing credential reused inventory or probe result")
		}
	}
	if err := config.RememberModel(b); err != nil {
		t.Fatal(err)
	}
	reject()
	b.APIKeyEnv = ""
	v040SaveProfiles(t, a.Name, a, b)
	reject("-m", "solo")
}

func TestProfileCredentialOrigin(t *testing.T) {
	ws, _ := v040SetupEnv(t)
	t.Setenv("LYONEX_API_KEY", "fake-global")
	owner := newV040Provider(t, "")
	other := newV040Provider(t, "")
	p := v040Profile("beta", owner.URL()+"/v1", "solo", "QA_BETA")
	t.Setenv("QA_BETA", "")
	v040SaveProfiles(t, p.Name, p)
	if err := config.SaveAPIKey(p.Name, "fake-saved"); err != nil {
		t.Fatal(err)
	}
	run := func(base string, args ...string) int {
		code, _, _ := runHeadlessCLI(t, append([]string{"-C", ws, "--base-url", base, "-m", "solo", "-p", "check"}, args...))
		return code
	}
	if run(other.URL(), "--profile", "beta") == 0 || len(other.chatRequests()) != 0 {
		t.Fatal("cross-origin override reached another server")
	}
	if run(owner.URL(), "--profile", "beta") != 0 || len(owner.chatRequests()) != 1 || owner.chatRequests()[0].Auth != "Bearer fake-saved" {
		t.Fatal("same-origin path override lost the saved key")
	}
	v040SaveProfiles(t, "")
	if err := config.SaveAPIKey("custom", "orphaned-key"); err != nil {
		t.Fatal(err)
	}
	if run(other.URL()) != 0 || len(other.chatRequests()) != 1 || other.chatRequests()[0].Auth != "Bearer fake-global" {
		t.Fatal("direct connection without profiles failed")
	}
}

func TestProbeCredentialRotation(t *testing.T) {
	v040SetupEnv(t)
	srv := newV040Provider(t, "")
	p := v040Profile("beta", srv.URL(), "solo", "QA_BETA")
	v040SaveProfiles(t, p.Name, p)
	for _, key := range []string{"first", "", "second", "second"} {
		t.Setenv("QA_BETA", key)
		rows := configuredModels([]config.Profile{p})
		probeModels(rows, false, io.Discard)
		if key == "" && (rows[0].Cached || rows[0].Status != "missing_key") {
			t.Fatal("probe accepted cached success after credential removal")
		}
	}
	if got := srv.chatRequests(); len(got) != 2 || got[0].Auth != "Bearer first" || got[1].Auth != "Bearer second" {
		t.Fatal("probe cache did not follow credential rotation")
	}
}
