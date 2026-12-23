package telemetry

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// isolate points the config dir at a temp dir, unsets every telemetry env knob and routes the
// ping client through a transport that can only reach loopback servers, so the suite never
// touches the public network.
func isolate(t *testing.T) string {
	t.Helper()
	for _, k := range []string{"LYON_BUSINESS_NO_TELEMETRY", "LYON_NO_TELEMETRY", "DO_NOT_TRACK", "CI", "LYON_TELEMETRY", "LYON_BUSINESS_TELEMETRY", "LYON_BUSINESS_TELEMETRY_URL", "LYON_TELEMETRY_URL"} {
		unset(t, k)
	}
	old := DefaultEndpoint
	DefaultEndpoint = ""
	oldClient := pingClient
	pingClient = newPingClient(loopbackOnly{})
	t.Cleanup(func() { DefaultEndpoint = old; pingClient = oldClient })
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	return filepath.Join(cfg, "lyon-business")
}

// unset removes k for the rest of the test. An unset override and an empty one mean different
// things to endpoint, so tests must not "clear" a variable with t.Setenv(k, "").
func unset(t *testing.T, k string) {
	t.Helper()
	if old, ok := os.LookupEnv(k); ok {
		t.Setenv(k, old) // registers the restore of the original value
	} else {
		t.Cleanup(func() { _ = os.Unsetenv(k) })
	}
	if err := os.Unsetenv(k); err != nil {
		t.Fatal(err)
	}
}

// loopbackOnly refuses anything that is not a loopback address; tests layer a test server's
// transport on top of it.
type loopbackOnly struct{ base http.RoundTripper }

func (l loopbackOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	ip := net.ParseIP(r.URL.Hostname())
	if r.URL.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("telemetry test refused non-loopback request to %s", r.URL.Host)
	}
	if l.base == nil {
		return nil, fmt.Errorf("telemetry test has no transport for %s", r.URL.Host)
	}
	return l.base.RoundTrip(r)
}

type hit struct {
	body map[string]string
	ua   string
	ct   string
}

// hitServer starts a TLS server that records each ping; the ping client trusts it alone.
func hitServer(t *testing.T, status int, delay time.Duration) (*httptest.Server, <-chan hit) {
	t.Helper()
	ch := make(chan hit, 8)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(raw, &body)
		ch <- hit{body: body, ua: r.Header.Get("User-Agent"), ct: r.Header.Get("Content-Type")}
		if delay > 0 {
			time.Sleep(delay)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	pingClient = newPingClient(loopbackOnly{srv.Client().Transport})
	return srv, ch
}

func waitHit(t *testing.T, ch <-chan hit) hit {
	t.Helper()
	select {
	case h := <-ch:
		return h
	case <-time.After(5 * time.Second):
		t.Fatal("no ping received")
		return hit{}
	}
}

func assertNoHit(t *testing.T, ch <-chan hit) {
	t.Helper()
	select {
	case h := <-ch:
		t.Fatalf("unexpected ping %+v", h)
	case <-time.After(300 * time.Millisecond):
	}
}

// waitReleased blocks until no ping for today is pending, so a later SpawnDailyPing starts
// from a clean claim.
func waitReleased(t *testing.T, dir, today string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); pingedOrPending(dir, today) && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if pingedOrPending(dir, today) {
		t.Fatal("ping still pending")
	}
}

func assertUntouched(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("a run that must not ping touched %s (%v)", dir, err)
	}
}

func TestInstallIDIsPersistentUUIDv4(t *testing.T) {
	dir := isolate(t)
	id1, err := loadOrCreateInstallID(dir)
	if err != nil {
		t.Fatalf("loadOrCreateInstallID: %v", err)
	}
	id2, err := loadOrCreateInstallID(dir)
	if err != nil {
		t.Fatalf("second loadOrCreateInstallID: %v", err)
	}
	if id1 != id2 || len(id1) != 36 || id1[14] != '4' || !strings.ContainsRune("89ab", rune(id1[19])) {
		t.Fatalf("install ids = %q / %q, want the same UUID v4", id1, id2)
	}
	path := filepath.Join(dir, installIDFile)
	if raw, err := os.ReadFile(path); err != nil || string(raw) != id1+"\n" {
		t.Fatalf("installation_id = %q, %v, want %q", raw, err, id1+"\n")
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("installation_id mode = %v, %v, want 0600", fi.Mode().Perm(), err)
		}
	}
	if err := os.WriteFile(path, []byte("not-a-uuid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	id3, err := loadOrCreateInstallID(dir)
	if err != nil || id3 == id1 || !isUUID(id3) {
		t.Fatalf("malformed file not regenerated: id3=%q err=%v", id3, err)
	}
	other, err := loadOrCreateInstallID(filepath.Join(t.TempDir(), "lyon-business"))
	if err != nil || other == id1 {
		t.Fatalf("separate installations share id %q (err=%v)", other, err)
	}
}

func TestDailyDedup(t *testing.T) {
	dir := isolate(t)
	today := todayUTC()
	if !shouldPingToday(dir, today) {
		t.Fatal("fresh install must ping")
	}
	markPinged(dir, today)
	if shouldPingToday(dir, today) {
		t.Fatal("must not ping twice on the same UTC day")
	}
	if !shouldPingToday(dir, "1999-01-01") {
		t.Fatal("a different day must be eligible")
	}
	raw, err := os.ReadFile(filepath.Join(dir, stateFile))
	var s map[string]string
	if err != nil || json.Unmarshal(raw, &s) != nil || len(s) != 1 || s["last_day"] != today {
		t.Fatalf("telemetry-state.json = %q (%v), want {\"last_day\":%q}", raw, err, today)
	}
	if err := os.WriteFile(filepath.Join(dir, stateFile), []byte("{bad json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !shouldPingToday(dir, today) {
		t.Fatal("malformed state must allow a ping")
	}
	if !claim(dir, today) || claim(dir, today) {
		t.Fatal("concurrent same-day claims must be deduplicated")
	}
	unclaim(dir, today)
	if !claim(dir, today) {
		t.Fatal("released claim must be claimable again")
	}
	unclaim(dir, today)
}

func TestOptInIsRequiredAndOptOutsWin(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"nothing set", nil, false},
		{"LYON_TELEMETRY=1", map[string]string{"LYON_TELEMETRY": "1"}, true},
		{"LYON_BUSINESS_TELEMETRY=1", map[string]string{"LYON_BUSINESS_TELEMETRY": "1"}, true},
		{"LYON_TELEMETRY=' 1 '", map[string]string{"LYON_TELEMETRY": " 1 "}, true},
		{"LYON_TELEMETRY=0", map[string]string{"LYON_TELEMETRY": "0"}, false},
		{"LYON_TELEMETRY=true is not an opt-in", map[string]string{"LYON_TELEMETRY": "true"}, false},
		{"LYON_BUSINESS_TELEMETRY=yes is not an opt-in", map[string]string{"LYON_BUSINESS_TELEMETRY": "yes"}, false},
		{"LYON_TELEMETRY=1 + DO_NOT_TRACK=1", map[string]string{"LYON_TELEMETRY": "1", "DO_NOT_TRACK": "1"}, false},
		{"LYON_TELEMETRY=1 + LYON_NO_TELEMETRY=true", map[string]string{"LYON_TELEMETRY": "1", "LYON_NO_TELEMETRY": "true"}, false},
		{"LYON_BUSINESS_TELEMETRY=1 + LYON_BUSINESS_NO_TELEMETRY=Yes", map[string]string{"LYON_BUSINESS_TELEMETRY": "1", "LYON_BUSINESS_NO_TELEMETRY": "Yes"}, false},
		{"LYON_TELEMETRY=1 + CI=' true '", map[string]string{"LYON_TELEMETRY": "1", "CI": " true "}, false},
		{"LYON_TELEMETRY=1 + CI=0", map[string]string{"LYON_TELEMETRY": "1", "CI": "0"}, true},
		{"LYON_TELEMETRY=1 + DO_NOT_TRACK=''", map[string]string{"LYON_TELEMETRY": "1", "DO_NOT_TRACK": ""}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if got := optedIn(); got != tc.want {
				t.Fatalf("optedIn() = %v with %v, want %v", got, tc.env, tc.want)
			}
		})
	}
}

func TestNotOptedInSendsNothingAndTouchesNothing(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"no opt-in", nil},
		{"LYON_TELEMETRY=true is not an opt-in", map[string]string{"LYON_TELEMETRY": "true"}},
		{"DO_NOT_TRACK wins", map[string]string{"LYON_TELEMETRY": "1", "DO_NOT_TRACK": "1"}},
		{"LYON_NO_TELEMETRY wins", map[string]string{"LYON_TELEMETRY": "1", "LYON_NO_TELEMETRY": "Yes"}},
		{"LYON_BUSINESS_NO_TELEMETRY wins", map[string]string{"LYON_BUSINESS_TELEMETRY": "1", "LYON_BUSINESS_NO_TELEMETRY": "true"}},
		{"CI wins", map[string]string{"LYON_BUSINESS_TELEMETRY": "1", "CI": " true "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := isolate(t)
			srv, ch := hitServer(t, http.StatusNoContent, 0)
			t.Setenv("LYON_BUSINESS_TELEMETRY_URL", srv.URL)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			SpawnDailyPing("0.0.0-test")
			assertNoHit(t, ch)
			assertUntouched(t, dir)
		})
	}
}

func TestSpawnDailyPingPostsPayloadOncePerDay(t *testing.T) {
	dir := isolate(t)
	srv, ch := hitServer(t, http.StatusNoContent, 0)
	t.Setenv("LYON_BUSINESS_TELEMETRY_URL", srv.URL)
	t.Setenv("LYON_TELEMETRY", "1")
	start := time.Now()
	SpawnDailyPing("9.9.9")
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("SpawnDailyPing blocked for %s", time.Since(start))
	}
	h := waitHit(t, ch)
	id, _ := loadOrCreateInstallID(dir)
	want := map[string]string{"install_id": id, "app": "lyon-business", "version": "9.9.9", "os": runtime.GOOS, "arch": runtime.GOARCH}
	for k, v := range want {
		if h.body[k] != v || len(h.body) != len(want) {
			t.Fatalf("payload = %v, want %v", h.body, want)
		}
	}
	if h.ua != "lyon-business/9.9.9" || h.ct != "application/json" {
		t.Fatalf("headers = %q / %q", h.ua, h.ct)
	}
	today := todayUTC()
	for deadline := time.Now().Add(5 * time.Second); lastDay(dir) != today && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if lastDay(dir) != today {
		t.Fatalf("state not written after success: %q", lastDay(dir))
	}
	SpawnDailyPing("9.9.9")
	assertNoHit(t, ch)
}

func TestFailedPingIsRetriedAndNotRecorded(t *testing.T) {
	dir := isolate(t)
	srv, ch := hitServer(t, http.StatusInternalServerError, 0)
	t.Setenv("LYON_BUSINESS_TELEMETRY_URL", srv.URL)
	t.Setenv("LYON_BUSINESS_TELEMETRY", "1")
	SpawnDailyPing("9.9.9")
	waitHit(t, ch)
	today := todayUTC()
	waitReleased(t, dir, today)
	if lastDay(dir) != "" {
		t.Fatalf("failed ping recorded state %q", lastDay(dir))
	}
	SpawnDailyPing("9.9.9")
	waitHit(t, ch)
	waitReleased(t, dir, today)
}

func TestRedirectsAreNeverFollowed(t *testing.T) {
	dir := isolate(t)
	target, targetHits := hitServer(t, http.StatusNoContent, 0)
	hits := make(chan hit, 8)
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(raw, &body)
		hits <- hit{body: body}
		http.Redirect(w, r, target.URL+"/elsewhere", http.StatusFound)
	}))
	t.Cleanup(source.Close)
	t.Setenv("LYON_BUSINESS_TELEMETRY_URL", source.URL)
	t.Setenv("LYON_TELEMETRY", "1")
	SpawnDailyPing("9.9.9")
	h := waitHit(t, hits)
	if len(h.body) != 5 {
		t.Fatalf("redirecting source received %v, want the full payload", h.body)
	}
	assertNoHit(t, targetHits)
	today := todayUTC()
	waitReleased(t, dir, today)
	if lastDay(dir) != "" {
		t.Fatalf("redirect answer recorded state %q", lastDay(dir))
	}
	// The failed ping released today's claim, so the next launch retries the same address.
	SpawnDailyPing("9.9.9")
	waitHit(t, hits)
	waitReleased(t, dir, today)
	assertNoHit(t, targetHits)
}

// The first override that is set decides alone: an explicit http, malformed or empty value must
// disable pings rather than fall back to the other variable or the default address.
func TestExplicitUnusableOverrideDisablesInsteadOfFallingBack(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(plain.Close)
	overrides := []struct {
		name, value string
	}{
		{"http override", plain.URL},
		{"empty override", ""},
		{"blank override", "   "},
		{"malformed override", "not a url"},
		{"credentialed override", "https://user:pw@stat.example/ping"},
		{"hostless override", "https:///ping"},
		{"port-only override", "https://:443/ping"},
	}
	for _, key := range []string{"LYON_BUSINESS_TELEMETRY_URL", "LYON_TELEMETRY_URL"} {
		for _, o := range overrides {
			t.Run(key+"/"+o.name, func(t *testing.T) {
				dir := isolate(t)
				fallback, fallbackHits := hitServer(t, http.StatusNoContent, 0)
				DefaultEndpoint = fallback.URL // a perfectly usable default
				if key == "LYON_BUSINESS_TELEMETRY_URL" {
					t.Setenv("LYON_TELEMETRY_URL", fallback.URL) // nor may the lower-precedence variable be used
				}
				t.Setenv(key, o.value)
				t.Setenv("LYON_TELEMETRY", "1")
				SpawnDailyPing("9.9.9")
				assertNoHit(t, fallbackHits)
				assertUntouched(t, dir)
			})
		}
	}
}

func TestEndpointAcceptsOnlyAbsoluteHTTPS(t *testing.T) {
	isolate(t)
	refused := []string{
		"http://stat.example/ping",
		"//stat.example/ping",
		"stat.example/ping",
		"https://user:pw@stat.example/ping",
		"https://user@stat.example/ping",
		"https:///ping",
		"https://:443/ping",
		"ftp://stat.example/ping",
		"https:ping",
		"https://stat.example/ping\nx",
		"",
		"   ",
	}
	for _, key := range []string{"LYON_BUSINESS_TELEMETRY_URL", "LYON_TELEMETRY_URL"} {
		for _, raw := range refused {
			if got := httpsEndpoint(raw); got != "" {
				t.Fatalf("httpsEndpoint(%q) = %q, want \"\"", raw, got)
			}
			unset(t, "LYON_BUSINESS_TELEMETRY_URL")
			unset(t, "LYON_TELEMETRY_URL")
			DefaultEndpoint = "https://default.example/ping"
			t.Setenv(key, raw)
			if key == "LYON_BUSINESS_TELEMETRY_URL" {
				t.Setenv("LYON_TELEMETRY_URL", "https://lyon.example/ping") // must not be used as a fallback
			}
			if got := endpoint(); got != "" {
				t.Fatalf("endpoint() = %q for %s=%q, want disabled with no fallback to the other variable or the default", got, key, raw)
			}
		}
	}
	for raw, want := range map[string]string{
		"https://stat.example/ping":          "https://stat.example/ping",
		" https://stat.example/ping ":        "https://stat.example/ping",
		"HTTPS://stat.example/ping":          "https://stat.example/ping",
		"https://stat.example:443/ping":      "https://stat.example:443/ping",
		"https://127.0.0.1:8443/lyon/ping":   "https://127.0.0.1:8443/lyon/ping",
		"https://[::1]/ping":                 "https://[::1]/ping",
		"https://stat.example/ping#fragment": "https://stat.example/ping#fragment",
	} {
		if got := httpsEndpoint(raw); got != want {
			t.Fatalf("httpsEndpoint(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestEndpointPrecedence(t *testing.T) {
	isolate(t)
	if endpoint() != "" {
		t.Fatalf("endpoint without configuration = %q", endpoint())
	}
	DefaultEndpoint = " http://build.example/ping "
	if endpoint() != "" {
		t.Fatalf("endpoint = %q, want an http build default to disable pings", endpoint())
	}
	DefaultEndpoint = " https://build.example/ping "
	if endpoint() != "https://build.example/ping" {
		t.Fatalf("endpoint = %q, want build default", endpoint())
	}
	t.Setenv("LYON_TELEMETRY_URL", "https://lyon.example/ping")
	if endpoint() != "https://lyon.example/ping" {
		t.Fatalf("endpoint = %q, want LYON_TELEMETRY_URL", endpoint())
	}
	t.Setenv("LYON_BUSINESS_TELEMETRY_URL", " https://lyon-business.example/ping ")
	if endpoint() != "https://lyon-business.example/ping" {
		t.Fatalf("endpoint = %q, want LYON_BUSINESS_TELEMETRY_URL", endpoint())
	}
	// Only an unset variable falls through; an empty one is an explicit "no endpoint".
	unset(t, "LYON_BUSINESS_TELEMETRY_URL")
	if endpoint() != "https://lyon.example/ping" {
		t.Fatalf("endpoint = %q, want LYON_TELEMETRY_URL fallback", endpoint())
	}
	unset(t, "LYON_TELEMETRY_URL")
	if endpoint() != "https://build.example/ping" {
		t.Fatalf("endpoint = %q, want the build default", endpoint())
	}
}

func TestDefaultEndpointIsAbsoluteHTTPS(t *testing.T) {
	if got := httpsEndpoint(DefaultEndpoint); got == "" || got != strings.TrimSpace(DefaultEndpoint) {
		t.Fatalf("DefaultEndpoint %q must be an absolute https URL, got %q", DefaultEndpoint, got)
	}
}
