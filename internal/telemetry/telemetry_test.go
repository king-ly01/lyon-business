package telemetry

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// isolate points the config dir at a temp dir and clears every telemetry env knob.
func isolate(t *testing.T) string {
	t.Helper()
	for _, k := range []string{"LYONEX_NO_TELEMETRY", "LYON_NO_TELEMETRY", "DO_NOT_TRACK", "CI", "LYONEX_TELEMETRY_URL", "LYON_TELEMETRY_URL"} {
		t.Setenv(k, "")
	}
	old := DefaultEndpoint
	DefaultEndpoint = ""
	t.Cleanup(func() { DefaultEndpoint = old })
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	return filepath.Join(cfg, "lyonex")
}

type hit struct {
	body map[string]string
	ua   string
	ct   string
}

func hitServer(t *testing.T, status int, delay time.Duration) (*httptest.Server, <-chan hit) {
	t.Helper()
	ch := make(chan hit, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	other, err := loadOrCreateInstallID(filepath.Join(t.TempDir(), "lyonex"))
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
}

func TestOptOutSkipsPing(t *testing.T) {
	for _, kv := range [][2]string{{"DO_NOT_TRACK", "1"}, {"LYONEX_NO_TELEMETRY", "true"}, {"LYON_NO_TELEMETRY", "Yes"}, {"CI", " true "}} {
		t.Run(kv[0]+"="+kv[1], func(t *testing.T) {
			dir := isolate(t)
			srv, ch := hitServer(t, http.StatusNoContent, 0)
			t.Setenv("LYONEX_TELEMETRY_URL", srv.URL)
			t.Setenv(kv[0], kv[1])
			SpawnDailyPing("0.0.0-test")
			assertNoHit(t, ch)
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("opted-out run touched %s", dir)
			}
		})
	}
}

func TestSpawnDailyPingPostsPayloadOncePerDay(t *testing.T) {
	dir := isolate(t)
	srv, ch := hitServer(t, http.StatusNoContent, 0)
	t.Setenv("LYONEX_TELEMETRY_URL", srv.URL)
	start := time.Now()
	SpawnDailyPing("9.9.9")
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("SpawnDailyPing blocked for %s", time.Since(start))
	}
	h := waitHit(t, ch)
	id, _ := loadOrCreateInstallID(dir)
	want := map[string]string{"install_id": id, "app": "lyonex", "version": "9.9.9", "os": runtime.GOOS, "arch": runtime.GOARCH}
	for k, v := range want {
		if h.body[k] != v || len(h.body) != len(want) {
			t.Fatalf("payload = %v, want %v", h.body, want)
		}
	}
	if h.ua != "lyonex/9.9.9" || h.ct != "application/json" {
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
	t.Setenv("LYONEX_TELEMETRY_URL", srv.URL)
	SpawnDailyPing("9.9.9")
	waitHit(t, ch)
	today := todayUTC()
	for deadline := time.Now().Add(5 * time.Second); pingedOrPending(dir, today) && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if lastDay(dir) != "" {
		t.Fatalf("failed ping recorded state %q", lastDay(dir))
	}
	SpawnDailyPing("9.9.9")
	waitHit(t, ch)
}

func TestEndpointPrecedence(t *testing.T) {
	isolate(t)
	if endpoint() != "" {
		t.Fatalf("endpoint without configuration = %q", endpoint())
	}
	DefaultEndpoint = " https://build.example/ping "
	if endpoint() != "https://build.example/ping" {
		t.Fatalf("endpoint = %q, want build default", endpoint())
	}
	t.Setenv("LYON_TELEMETRY_URL", "https://lyon.example/ping")
	t.Setenv("LYONEX_TELEMETRY_URL", " https://lyonex.example/ping ")
	if endpoint() != "https://lyonex.example/ping" {
		t.Fatalf("endpoint = %q, want LYONEX_TELEMETRY_URL", endpoint())
	}
	t.Setenv("LYONEX_TELEMETRY_URL", "   ")
	if endpoint() != "https://lyon.example/ping" {
		t.Fatalf("endpoint = %q, want LYON_TELEMETRY_URL fallback", endpoint())
	}
}
