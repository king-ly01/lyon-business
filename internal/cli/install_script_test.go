package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// repoFile reads a file at the repository root, two levels above this package.
func repoFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// tlsBootstrap precedes every documented Windows bootstrap: the request that
// fetches the installer is itself the first one, so TLS 1.2 is on before it.
const tlsBootstrap = "[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; irm "

func TestReadmeBootstrapEnablesTLS12BeforeIRM(t *testing.T) {
	for _, name := range []string{"README.md", "docs/README.en.md"} {
		for i, line := range strings.Split(repoFile(t, name), "\n") {
			if strings.Contains(line, "irm ") && strings.Contains(line, "| iex") && !strings.HasPrefix(line, tlsBootstrap) {
				t.Errorf("%s:%d: bootstrap without TLS 1.2 first: %q", name, i+1, line)
			}
		}
	}
	for _, name := range []string{"README.md", "docs/README.en.md"} {
		if text := repoFile(t, name); strings.Contains(text, "LYON_BUSINESS_MIRROR") || strings.Contains(text, "`LYON_BUSINESS_BASE_URL` 优先") {
			t.Errorf("%s: still documents model endpoint variables as installer sources", name)
		}
	}
}

// The installers take the release source from LYON_BUSINESS_RELEASE_BASE alone. The
// variables that name the model endpoint the CLI talks to never decide where a
// program comes from, whatever a user's environment has in them.
func TestInstallersReadOnlyTheReleaseBase(t *testing.T) {
	for _, script := range []struct{ name, text string }{
		{"install.sh", repoFile(t, "install.sh")},
		{"install.ps1", repoFile(t, "install.ps1")},
	} {
		if !strings.Contains(script.text, "LYON_BUSINESS_RELEASE_BASE") || !strings.Contains(script.text, "https://github.com/king-ly01/lyon-business") {
			t.Errorf("%s: no LYON_BUSINESS_RELEASE_BASE defaulting to GitHub", script.name)
		}
		for _, token := range []string{"$LYON_BUSINESS_BASE_URL", "${LYON_BUSINESS_BASE_URL", "$LYON_BUSINESS_MIRROR", "${LYON_BUSINESS_MIRROR", "$env:LYON_BUSINESS_BASE_URL", "$env:LYON_BUSINESS_MIRROR"} {
			if strings.Contains(script.text, token) {
				t.Errorf("%s: installer reads %s", script.name, token)
			}
		}
	}
}

// Every download is HTTPS at TLS 1.2 or better with each redirect back on
// HTTPS. Plain HTTP is for an explicit localhost or 127.0.0.1 base only, and
// the PowerShell installer checks every hop of a redirect against the rule the
// base met, user information included, while a CDN's signed query is allowed.
func TestInstallersTransportRules(t *testing.T) {
	sh := repoFile(t, "install.sh")
	var download string
	for _, line := range strings.Split(sh, "\n") {
		if strings.HasPrefix(line, "    curl ") {
			download = line
		}
	}
	for _, flag := range []string{`--proto "$proto"`, "--tlsv1.2", `--proto-redir '=https'`, "--max-redirs "} {
		if !strings.Contains(download, flag) {
			t.Errorf("install.sh download lacks %s: %q", flag, download)
		}
	}
	// Plain HTTP is enabled only behind the localhost and 127.0.0.1 check, which
	// refuses every other host, and an HTTPS base stays HTTPS.
	localOnly := strings.Index(sh, "localhost|127.0.0.1) ;; *) die 'Use HTTPS for remote downloads' ;; esac")
	if plain := strings.Index(sh, "proto='=https,http'"); localOnly < 0 || plain < localOnly {
		t.Error("install.sh allows plain HTTP somewhere other than a localhost or 127.0.0.1 base")
	}
	if !strings.Contains(sh, "https://?*) proto='=https' ;;") || !strings.Contains(sh, "*) die 'Expected an HTTPS repository URL' ;;") {
		t.Error("install.sh does not restrict an HTTPS base to HTTPS")
	}

	ps1 := repoFile(t, "install.ps1")
	if first := strings.SplitN(ps1, "\n", 2)[0]; !strings.Contains(first, tlsBootstrap) {
		t.Errorf("install.ps1 header lacks the TLS 1.2 bootstrap: %q", first)
	}
	for _, part := range []string{
		"function Test-SafeUri([uri]$candidate)",
		"!$candidate.UserInfo",
		"-and $candidate.Host -in 'localhost', '127.0.0.1'",
		"!(Test-SafeUri $uri)",
		"if ($i -ge 5 -or !(Test-SafeUri $source)) { throw 'Invalid download redirect' }",
	} {
		if !strings.Contains(ps1, part) {
			t.Errorf("install.ps1 lacks %q", part)
		}
	}
	if strings.Contains(ps1, "-or $source.Scheme -ne 'https') { throw") {
		t.Error("install.ps1 still judges a redirect by scheme alone")
	}
}

// installEnv returns env with each KEY=VALUE in set replacing any entry of the
// same name, so the child sees exactly the values given.
func installEnv(env []string, set ...string) []string {
	name := func(kv string) string { k, _, _ := strings.Cut(kv, "="); return k }
	out := make([]string, 0, len(env)+len(set))
	for _, kv := range env {
		keep := true
		for _, s := range set {
			if name(s) == name(kv) {
				keep = false
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return append(out, set...)
}

// The shell installer fetches from LYON_BUSINESS_RELEASE_BASE and nowhere else, checks
// the program against the checksum table before installing it, and refuses a
// remote plain HTTP source. A local HTTP server stands in for the release host.
func TestInstallScriptFetchesFromTheReleaseBaseOnly(t *testing.T) {
	asset := map[string]string{"amd64": "amd64", "arm64": "arm64"}[runtime.GOARCH]
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("the installer supports Linux and macOS")
	}
	if asset == "" {
		t.Skip("no release asset for " + runtime.GOARCH)
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(sh, "-n", script).CombinedOutput(); err != nil {
		t.Fatalf("sh -n install.sh: %v %s", err, out)
	}
	asset = "lyon-business-" + runtime.GOOS + "-" + asset
	program := "#!/bin/sh\necho lyon-business v0.0.0-test\n"
	digest := sha256.Sum256([]byte(program))
	var mu sync.Mutex
	sums := hex.EncodeToString(digest[:]) + "  " + asset + "\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/"+asset):
			_, _ = io.WriteString(w, program)
		case strings.HasSuffix(r.URL.Path, "/SHA256SUMS"):
			_, _ = io.WriteString(w, sums)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	// A port nothing listens on: a release source there fails to connect.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := probe.Addr().(*net.TCPAddr).Port
	probe.Close()

	home := t.TempDir()
	dir := filepath.Join(home, "bin")
	run := func(set ...string) (string, error) {
		t.Helper()
		cmd := exec.Command(sh, script)
		cmd.Dir = home
		cmd.Env = installEnv(os.Environ(), append([]string{"HOME=" + home, "LYON_BUSINESS_INSTALL_DIR=" + dir}, set...)...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	installed := func() bool {
		_, err := os.Stat(filepath.Join(dir, "lyon-business"))
		return err == nil
	}

	t.Run("the release base installs; the model endpoint is ignored", func(t *testing.T) {
		out, err := run("LYON_BUSINESS_RELEASE_BASE="+srv.URL, "LYON_BUSINESS_BASE_URL="+srv.URL, "LYON_BUSINESS_MIRROR="+srv.URL)
		if err != nil || !installed() || !strings.Contains(out, "lyon-business v0.0.0-test") {
			t.Fatalf("install: %v\n%s", err, out)
		}
		if !strings.Contains(out, "Installed "+filepath.Join(dir, "lyon-business")) {
			t.Fatalf("no install line: %s", out)
		}
	})
	t.Run("only the model endpoint set does not fetch from it", func(t *testing.T) {
		os.Remove(filepath.Join(dir, "lyon-business"))
		out, err := run("LYON_BUSINESS_BASE_URL="+srv.URL, "LYON_BUSINESS_MIRROR="+srv.URL, "LYON_BUSINESS_RELEASE_BASE=https://127.0.0.1:"+strconv.Itoa(closedPort))
		if err == nil || installed() {
			t.Fatalf("installer used the model endpoint: %v\n%s", err, out)
		}
	})
	t.Run("a remote plain HTTP source is refused before any download", func(t *testing.T) {
		out, err := run("LYON_BUSINESS_RELEASE_BASE=http://example.com")
		if err == nil || !strings.Contains(out, "Use HTTPS for remote downloads") || installed() {
			t.Fatalf("remote HTTP: %v\n%s", err, out)
		}
	})
	t.Run("a checksum mismatch installs nothing", func(t *testing.T) {
		other := sha256.Sum256([]byte("something else"))
		mu.Lock()
		sums = hex.EncodeToString(other[:]) + "  " + asset + "\n"
		mu.Unlock()
		out, err := run("LYON_BUSINESS_RELEASE_BASE=" + srv.URL)
		if err == nil || !strings.Contains(out, "SHA-256 mismatch") || installed() {
			t.Fatalf("mismatch: %v\n%s", err, out)
		}
	})
	t.Run("a missing checksum entry installs nothing", func(t *testing.T) {
		mu.Lock()
		sums = ""
		mu.Unlock()
		out, err := run("LYON_BUSINESS_RELEASE_BASE=" + srv.URL)
		if err == nil || !strings.Contains(out, "Missing or ambiguous SHA-256") || installed() {
			t.Fatalf("missing checksum: %v\n%s", err, out)
		}
	})
}
