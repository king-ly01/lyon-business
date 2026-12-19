// Package telemetry implements the privacy-first anonymous daily usage heartbeat:
// a random UUID v4 installation id plus at most one non-blocking ping per UTC day
// carrying {install_id, app, version, os, arch}. Prompts, paths and keys are never sent.
// Users opt out with LYONEX_NO_TELEMETRY=1, LYON_NO_TELEMETRY=1, DO_NOT_TRACK=1 or CI=1.
package telemetry

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/king-ly01/lyonex/internal/config"
)

// DefaultEndpoint is the optional build-time heartbeat URL, for example
// -ldflags "-X github.com/king-ly01/lyonex/internal/telemetry.DefaultEndpoint=https://…".
// LYONEX_TELEMETRY_URL and LYON_TELEMETRY_URL override it at runtime; empty disables pings.
var DefaultEndpoint = "http://stat.ai-union.club/lyon-telemetry/v1/ping"

const (
	appName       = "lyonex"
	installIDFile = "installation_id"
	stateFile     = "telemetry-state.json"
	pingTimeout   = 2 * time.Second
)

var (
	pingClient = &http.Client{Timeout: pingTimeout}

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

// SpawnDailyPing sends an anonymous heartbeat for version from a background goroutine
// when an endpoint is configured, the user has not opted out, and no ping has succeeded
// today (UTC). It never blocks, logs, or returns an error.
func SpawnDailyPing(version string) {
	if optedOut() {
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

func optedOut() bool {
	for _, key := range []string{"LYONEX_NO_TELEMETRY", "LYON_NO_TELEMETRY", "DO_NOT_TRACK", "CI"} {
		switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
		case "1", "true", "yes":
			return true
		}
	}
	return false
}

func endpoint() string {
	for _, key := range []string{"LYONEX_TELEMETRY_URL", "LYON_TELEMETRY_URL"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return strings.TrimSpace(DefaultEndpoint)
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
