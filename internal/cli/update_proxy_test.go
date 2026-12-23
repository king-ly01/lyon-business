package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func installFakeGSettings(t *testing.T, scriptBody string) string {
	t.Helper()
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "gsettings")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\n"+scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return binPath
}

func clearProxyEnvVars(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"HTTPS_PROXY", "https_proxy",
		"HTTP_PROXY", "http_proxy",
		"ALL_PROXY", "all_proxy",
		"NO_PROXY", "no_proxy",
	} {
		t.Setenv(key, "")
	}
}

func TestUpdateProxyEnvTakesPrecedenceOverGNOME(t *testing.T) {
	clearProxyEnvVars(t)
	calledFile := filepath.Join(t.TempDir(), "gsettings-called")
	installFakeGSettings(t, `touch "`+calledFile+`"
echo "'manual'"
`)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9999")

	proxyFn := updateProxyFunc()
	req, _ := http.NewRequest(http.MethodGet, "https://example.com/release", nil)
	got, err := proxyFn(req)
	if err != nil {
		t.Fatalf("proxyFn error: %v", err)
	}
	if got == nil || got.String() != "http://127.0.0.1:9999" {
		t.Fatalf("proxy = %v, want http://127.0.0.1:9999", got)
	}
	if _, err := os.Stat(calledFile); !os.IsNotExist(err) {
		t.Fatalf("gsettings should not run when env proxy is set, err=%v", err)
	}
}

func TestUpdateProxyGNOMEManualResolutionAndIgnoreHosts(t *testing.T) {
	clearProxyEnvVars(t)
	installFakeGSettings(t, `
case "$2:$3" in
  org.gnome.system.proxy:mode) echo "'manual'" ;;
  org.gnome.system.proxy:ignore-hosts) echo "['localhost', '127.0.0.0/8', '*.internal']" ;;
  org.gnome.system.proxy.https:host) echo "'proxy.example.com'" ;;
  org.gnome.system.proxy.https:port) echo "8443" ;;
  org.gnome.system.proxy.http:host) echo "'proxy.example.com'" ;;
  org.gnome.system.proxy.http:port) echo "8080" ;;
  org.gnome.system.proxy.socks:host) echo "'socks.example.com'" ;;
  org.gnome.system.proxy.socks:port) echo "1080" ;;
  *) echo "''" ;;
esac
`)

	proxyFn := updateProxyFunc()

	cases := []struct {
		url  string
		want string
	}{
		{"https://api.github.com/repos/king-ly01/lyon-business/releases/latest", "http://proxy.example.com:8443"},
		{"http://example.com/archive", "http://proxy.example.com:8080"},
		{"https://files.internal/pkg", ""},
		{"https://localhost:8443/local", ""},
		{"http://127.0.0.1:8080/health", ""},
	}
	for _, tc := range cases {
		req, err := http.NewRequest(http.MethodGet, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := proxyFn(req)
		if err != nil {
			t.Fatalf("%s: proxyFn error: %v", tc.url, err)
		}
		gotStr := ""
		if got != nil {
			gotStr = got.String()
		}
		if gotStr != tc.want {
			t.Errorf("%s: proxy = %q, want %q", tc.url, gotStr, tc.want)
		}
	}
}

func TestUpdateProxyGNOMESOCKSFallbackAndModeNone(t *testing.T) {
	clearProxyEnvVars(t)
	installFakeGSettings(t, `
case "$2:$3" in
  org.gnome.system.proxy:mode) echo "'manual'" ;;
  org.gnome.system.proxy:ignore-hosts) echo "@as []" ;;
  org.gnome.system.proxy.https:host) echo "''" ;;
  org.gnome.system.proxy.https:port) echo "0" ;;
  org.gnome.system.proxy.http:host) echo "''" ;;
  org.gnome.system.proxy.http:port) echo "0" ;;
  org.gnome.system.proxy.socks:host) echo "'127.0.0.1'" ;;
  org.gnome.system.proxy.socks:port) echo "1081" ;;
  *) echo "''" ;;
esac
`)
	proxyFn := updateProxyFunc()
	req, _ := http.NewRequest(http.MethodGet, "https://example.com/bin", nil)
	got, err := proxyFn(req)
	if err != nil || got == nil || got.String() != "socks5://127.0.0.1:1081" {
		t.Fatalf("socks fallback = (%v, %v), want socks5://127.0.0.1:1081", got, err)
	}

	installFakeGSettings(t, `echo "'none'"`)
	proxyFn = updateProxyFunc()
	got, err = proxyFn(req)
	if err != nil || got != nil {
		t.Fatalf("mode none = (%v, %v), want (nil, nil)", got, err)
	}
}

func TestUpdateUsesGNOMESystemProxyE2E(t *testing.T) {
	ws, _ := v040SetupEnv(t)
	clearProxyEnvVars(t)

	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v` + Version + `"}`))
	}))
	defer proxySrv.Close()

	hostPort := strings.TrimPrefix(proxySrv.URL, "http://")
	parts := strings.Split(hostPort, ":")
	installFakeGSettings(t, `
case "$2:$3" in
  org.gnome.system.proxy:mode) echo "'manual'" ;;
  org.gnome.system.proxy:ignore-hosts) echo "['localhost']" ;;
  org.gnome.system.proxy.http:host) echo "'`+parts[0]+`'" ;;
  org.gnome.system.proxy.http:port) echo "`+parts[1]+`" ;;
  *) echo "''" ;;
esac
`)

	oldURL := releaseAPIURL
	t.Cleanup(func() { releaseAPIURL = oldURL })
	// Non-loopback host that would fail DNS if the GNOME proxy were not used.
	releaseAPIURL = "http://release.invalid/repos/king-ly01/lyon-business/releases/latest"

	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/update apply\r/exit\r")
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q\n%s", code, stderr, out)
	}
	if proxyHits.Load() != 1 || !strings.Contains(out, "Lyon Business is up to date.") {
		t.Fatalf("expected request routed via GNOME system proxy: hits=%d out=%q", proxyHits.Load(), out)
	}
}
