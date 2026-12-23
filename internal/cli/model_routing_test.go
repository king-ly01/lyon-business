package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/config"
)

func TestModelRouteAccountIsolationAndRefresh(t *testing.T) {
	v040SetupEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		switch r.Header.Get("Authorization") {
		case "Bearer test-key":
			fmt.Fprint(w, v040ModelsJSON("vendor/id", "shared", "A B"))
		case "Bearer test-key-b":
			fmt.Fprint(w, v040ModelsJSON("shared", "other"))
		default:
			http.Error(w, "missing key", 401)
		}
	}))
	defer srv.Close()
	a := v040Profile("a", srv.URL, "a-default", "LYON_BUSINESS_TEST_API_KEY")
	b := v040Profile("b", srv.URL, "b-default", "LYON_BUSINESS_TEST_API_KEY_B")
	vendor := v040Profile("vendor", srv.URL+"/vendor", "id", "")
	v040SaveProfiles(t, "vendor", vendor, a, b)
	if _, err := config.ReplaceModels(a.ModelScope(), "custom", "a", []config.CachedModelInfo{{ID: "retired"}}, false); err != nil {
		t.Fatal(err)
	}
	app := &app{profile: vendor, lang: "en"}
	if len(app.refreshTargets()) != 3 {
		t.Fatal("account lost")
	}
	for _, p := range []config.Profile{a, b} {
		c := app.clientFor(p)
		if _, err := app.refreshEndpointModels(context.Background(), p, c); err != nil {
			t.Fatal(err)
		}
		if c.ModelBase() != srv.URL+"/v1" || app.clientFor(p).ModelBase() != srv.URL+"/v1" {
			t.Fatal("discovered path was not adopted")
		}
	}
	cache, err := config.LoadModelCache()
	if err != nil {
		t.Fatal(err)
	}
	if len(cache.ModelsForEndpoint(a.ModelScope())) != 3 || len(cache.ModelsForEndpoint(b.ModelScope())) != 2 {
		t.Fatal("stale or mixed account inventory")
	}
	data, _ := json.Marshal(cache)
	if strings.Contains(string(data), "test-key") {
		t.Fatal("secret in cache")
	}
	if _, _, err := routeModel(vendor, app.allProfiles(), cache, "shared"); err == nil {
		t.Fatal("ambiguous ID routed silently")
	}
	for input, want := range map[string]string{"vendor/id": "a", "@vendor/id": "vendor", "A B": "a", "other": "b"} {
		p, _, err := routeModel(vendor, app.allProfiles(), cache, input)
		if err != nil || p.Name != want {
			t.Errorf("%s: %s, %v", input, p.Name, err)
		}
	}
	app.profile = b
	app.profile.Model = "manual ID"
	if p, id := app.resolveModelTarget("b-default"); p.Name != "b" || id != "b-default" {
		t.Fatal("configured model disappeared after manual switch")
	}
	if p, id := app.resolveModelTarget("shared"); p.Name != "b" || id != "shared" {
		t.Fatal("lost current account")
	}
}

func TestModelProtocolAndJSON(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	p := config.Profile{Name: "primary", Model: "base", BaseURL: "https://u:secret@example.invalid/private?token=secret"}
	v040SaveProfiles(t, p.Name, p)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--profile", "primary", "-m", "gpt-5"}, "responses"},
		{[]string{"-m", "primary/gpt-5"}, "responses"},
		{[]string{"-m", "primary/gpt-5", "--api", "chat"}, "chat"},
	} {
		code, out, stderr := runHeadlessCLI(t, append([]string{"-C", ws, "--runtime-info", "--json"}, tc.args...))
		var info struct{ Model, Protocol string }
		if code != 0 || json.Unmarshal([]byte(out), &info) != nil || info.Model != "gpt-5" || info.Protocol != tc.want {
			t.Fatalf("%v: %s %s", tc.args, out, stderr)
		}
	}
	p.Model = "manual ID"
	if err := config.RememberModel(p); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := runHeadlessCLI(t, []string{"--list-models", "--output-format", "json"})
	var rows []listedModel
	if code != 0 || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 2 || !rows[0].Default || rows[0].Current || !rows[1].Current || rows[1].Model != "manual ID" || rows[1].API != "chat" || rows[0].BaseURL != "https://example.invalid" || strings.Contains(out, "secret") {
		t.Fatalf("bad model inventory: %s %s", out, stderr)
	}
}
