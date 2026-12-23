// Package telemetry implements the opt-in anonymous daily usage heartbeat:
// a random UUID v4 installation id plus at most one non-blocking ping per UTC day
// carrying {install_id, app, version, os, arch}. Prompts, paths and keys are never sent.
//
// Nothing is generated, written or sent unless LYON_TELEMETRY=1 (or LYON_BUSINESS_TELEMETRY=1) opts in;
// LYON_BUSINESS_NO_TELEMETRY=1, LYON_NO_TELEMETRY=1, DO_NOT_TRACK=1 or CI=1 always win over the opt-in.
// Pings go only to an absolute https endpoint and never follow redirects.
package telemetry

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
)

// DefaultEndpoint is the optional build-time heartbeat URL, for example
// -ldflags "-X github.com/king-ly01/lyon-business/internal/telemetry.DefaultEndpoint=https://…".
// It is used only while neither LYON_BUSINESS_TELEMETRY_URL nor LYON_TELEMETRY_URL is set, and only
// when it is an absolute https URL; anything else disables pings.
var DefaultEndpoint = "https://stat.ai-union.club/lyon-telemetry/v1/ping"

const (
	appName       = "lyon-business"
	installIDFile = "installation_id"
	stateFile     = "telemetry-state.json"
	pingTimeout   = 2 * time.Second
)

// newPingClient returns the only client pings use: a 2s budget and no redirect following,
// so a 3xx answer is a failed ping rather than a request to an address nobody approved.
func newPingClient(transport http.RoundTripper) *http.Client {
	return &http.Client{
		Transport: transport,
		Timeout:   pingTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

var (
	pingClient = newPingClient(nil)

	mu       sync.Mutex
	inFlight = map[string]string{} // config dir -> UTC day claimed by a pending ping
)

type ping struct {
	InstallID string `json:"install_id"`
	App       string `json:"app"`
	Version   string `json:"version"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
}

type state struct {
	LastDay string `json:"last_day"`
}

// SpawnDailyPing sends an anonymous heartbeat for version from a background goroutine, but only
// when the user opted in, no opt-out or CI variable is set, and an https endpoint is configured.
// Otherwise it returns without creating an installation id, touching the config dir or sending
// anything. It never blocks, logs, or returns an error.
func SpawnDailyPing(version string) {
	if !optedIn() {
		return
	}
	url := endpoint()
	if url == "" {
		return
	}
	dir, err := config.ConfigDir()
	if err != nil {
		return
	}
	today := todayUTC()
	if !claim(dir, today) {
		return
	}
	id, err := loadOrCreateInstallID(dir)
	if err != nil {
		unclaim(dir, today)
		return
	}
	go send(url, ping{InstallID: id, App: appName, Version: version, OS: runtime.GOOS, Arch: runtime.GOARCH}, dir, today)
}

// optedIn reports whether the user explicitly enabled telemetry with LYON_TELEMETRY=1 or
// LYON_BUSINESS_TELEMETRY=1 (only the exact value 1). Opt-outs and CI are checked first and always win.
func optedIn() bool {
	for _, key := range []string{"LYON_BUSINESS_NO_TELEMETRY", "LYON_NO_TELEMETRY", "DO_NOT_TRACK", "CI"} {
		if isTruthy(os.Getenv(key)) {
			return false
		}
	}
	for _, key := range []string{"LYON_TELEMETRY", "LYON_BUSINESS_TELEMETRY"} {
		if strings.TrimSpace(os.Getenv(key)) == "1" {
			return true
		}
	}
	return false
}

func isTruthy(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// endpoint returns the address to ping, or "" when pings are disabled. LYON_BUSINESS_TELEMETRY_URL,
// then LYON_TELEMETRY_URL, then DefaultEndpoint: the first one that is set decides alone, and an
// explicit override that is empty, malformed, http or carries credentials disables pings instead
// of falling back to the default address.
func endpoint() string {
	for _, key := range []string{"LYON_BUSINESS_TELEMETRY_URL", "LYON_TELEMETRY_URL"} {
		if raw, ok := os.LookupEnv(key); ok {
			return httpsEndpoint(raw)
		}
	}
	return httpsEndpoint(DefaultEndpoint)
}

// httpsEndpoint returns raw normalized, or "" unless raw is an absolute https URL with a host
// and without a username or password.
func httpsEndpoint(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return u.String()
}

func todayUTC() string { return time.Now().UTC().Format("2006-01-02") }

func send(url string, p ping, dir, today string) {
	if !post(url, p) {
		unclaim(dir, today)
		return
	}
	markPinged(dir, today)
}

func post(url string, p ping) bool {
	body, err := json.Marshal(p)
	if err != nil {
		return false
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", appName+"/"+p.Version)
	resp, err := pingClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// claim reserves today's ping for dir; it fails once a ping succeeded today or another
// goroutine in this process is still sending it.
func claim(dir, today string) bool {
	mu.Lock()
	defer mu.Unlock()
	if blocked(dir, today) {
		return false
	}
	inFlight[dir] = today
	return true
}

func unclaim(dir, today string) {
	mu.Lock()
	defer mu.Unlock()
	if inFlight[dir] == today {
		delete(inFlight, dir)
	}
}

// markPinged records today as the last day a ping succeeded.
func markPinged(dir, today string) {
	mu.Lock()
	defer mu.Unlock()
	delete(inFlight, dir)
	raw, err := json.Marshal(state{LastDay: today})
	if err != nil {
		return
	}
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, stateFile), raw, 0o600)
}

func shouldPingToday(dir, today string) bool {
	mu.Lock()
	defer mu.Unlock()
	return !blocked(dir, today)
}

func blocked(dir, today string) bool { return inFlight[dir] == today || lastDay(dir) == today }

// pingedOrPending reports whether a ping already succeeded today or is still in flight.
func pingedOrPending(dir, today string) bool {
	mu.Lock()
	defer mu.Unlock()
	return blocked(dir, today)
}

func lastDay(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, stateFile))
	if err != nil {
		return ""
	}
	var s state
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s.LastDay
}

// loadOrCreateInstallID returns the UUID v4 persisted in <dir>/installation_id, generating
// and storing a new one (mode 0600) when the file is missing or malformed.
func loadOrCreateInstallID(dir string) (string, error) {
	mu.Lock()
	defer mu.Unlock()
	path := filepath.Join(dir, installIDFile)
	if raw, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(raw)); isUUID(id) {
			return id, nil
		}
	}
	id, err := uuidV4()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(id+"\n"), 0o600); err != nil {
		return "", err
	}
	_ = os.Chmod(path, 0o600)
	return id, nil
}

func uuidV4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if s[i] != '-' {
				return false
			}
		case !isHex(s[i]):
			return false
		}
	}
	return true
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}
