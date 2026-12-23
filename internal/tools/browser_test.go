package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/permissions"
)

func TestBrowserToolRegistration(t *testing.T) {
	reg := NewDefaultRegistry()
	tool, ok := reg.Get("browser")
	if !ok {
		t.Fatal("expected browser tool to be registered in NewDefaultRegistry()")
	}
	if tool.Name() != "browser" {
		t.Fatalf("unexpected tool name: %q", tool.Name())
	}
	if tool.Capability() != permissions.CapWeb {
		t.Fatalf("expected CapWeb capability, got %v", tool.Capability())
	}
}

func TestValidateBrowserURL(t *testing.T) {
	ctx := context.Background()
	t.Setenv("LYON_BUSINESS_BROWSER_ALLOW_LOCALHOST", "")

	blocked := []string{
		"",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"ftp://example.com/file",
		"http://",
		"http://localhost:8080",
		"http://127.0.0.1:8080",
		"https://[::1]/",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/admin",
		"http://192.168.1.1/",
	}
	for _, raw := range blocked {
		if _, err := validateBrowserURL(ctx, raw); err == nil {
			t.Errorf("expected URL %q to be rejected, but it passed", raw)
		}
	}

	allowed := []string{
		"https://1.1.1.1/",
		"http://93.184.216.34/",
	}
	for _, raw := range allowed {
		if _, err := validateBrowserURL(ctx, raw); err != nil {
			t.Errorf("expected public URL %q to pass, got error: %v", raw, err)
		}
	}

	t.Setenv("LYON_BUSINESS_BROWSER_ALLOW_LOCALHOST", "1")
	if _, err := validateBrowserURL(ctx, "http://127.0.0.1:8080/test"); err != nil {
		t.Errorf("expected localhost URL to pass with LYON_BUSINESS_BROWSER_ALLOW_LOCALHOST=1, got: %v", err)
	}
	if _, err := validateBrowserURL(ctx, "file:///etc/passwd"); err == nil {
		t.Error("file:// scheme must remain blocked even with LYON_BUSINESS_BROWSER_ALLOW_LOCALHOST=1")
	}
}

func TestRFC6455AcceptAndFraming(t *testing.T) {
	// Official RFC 6455 Section 1.3 test vector.
	const key = "dGhlIHNhbXBsZSBub25jZQ=="
	const wantAccept = "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="
	if got := computeWSAccept(key); got != wantAccept {
		t.Fatalf("computeWSAccept(%q) = %q, want %q", key, got, wantAccept)
	}

	sizes := []int{0, 5, 125, 126, 1024, 65535, 70000}
	for _, size := range sizes {
		payload := bytes.Repeat([]byte("A"), size)
		for _, masked := range []bool{false, true} {
			frame := encodeWSFrame(wsOpText, payload, masked, [4]byte{0x12, 0x34, 0x56, 0x78})
			c1, c2 := net.Pipe()
			ws := &cdpWSConn{conn: c1, br: bufio.NewReader(c1)}
			go func() {
				_, _ = c2.Write(frame)
				_ = c2.Close()
			}()
			op, got, err := ws.readMessage()
			_ = c1.Close()
			if err != nil {
				t.Fatalf("size=%d masked=%v readMessage error: %v", size, masked, err)
			}
			if op != wsOpText {
				t.Fatalf("size=%d masked=%v opcode = %d, want %d", size, masked, op, wsOpText)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("size=%d masked=%v payload mismatch (got len %d)", size, masked, len(got))
			}
		}
	}

	// Test fragmented message + interleaved ping auto-pong.
	c1, c2 := net.Pipe()
	ws := &cdpWSConn{conn: c1, br: bufio.NewReader(c1)}
	pongCh := make(chan []byte, 1)
	go func() {
		// Fragment 1: FIN=0, opcode=text, "hel"
		frag1 := []byte{0x01, 0x03, 'h', 'e', 'l'}
		// Interleaved Ping: FIN=1, opcode=ping, "hi"
		ping := encodeWSFrame(wsOpPing, []byte("hi"), false, [4]byte{})
		// Fragment 2: FIN=1, opcode=continuation, "lo"
		frag2 := []byte{0x80 | wsOpContinuation, 0x02, 'l', 'o'}
		_, _ = c2.Write(frag1)
		_, _ = c2.Write(ping)
		// Read pong reply from client before sending frag2
		serverWS := &cdpWSConn{conn: c2, br: bufio.NewReader(c2)}
		_, _, pongPayload, err := serverWS.readFrame()
		if err == nil {
			pongCh <- pongPayload
		}
		_, _ = c2.Write(frag2)
		_ = c2.Close()
	}()
	op, msg, err := ws.readMessage()
	_ = c1.Close()
	if err != nil {
		t.Fatalf("fragmented readMessage error: %v", err)
	}
	if op != wsOpText || string(msg) != "hello" {
		t.Fatalf("got op=%d msg=%q, want text \"hello\"", op, string(msg))
	}
	if pong := <-pongCh; string(pong) != "hi" {
		t.Fatalf("expected pong payload \"hi\", got %q", string(pong))
	}

	// Test Close frame yields io.EOF.
	cc1, cc2 := net.Pipe()
	wsClose := &cdpWSConn{conn: cc1, br: bufio.NewReader(cc1)}
	go func() {
		_, _ = cc2.Write(encodeWSFrame(wsOpClose, nil, false, [4]byte{}))
		_ = cc2.Close()
	}()
	_, _, err = wsClose.readMessage()
	_ = cc1.Close()
	if err != io.EOF {
		t.Fatalf("expected io.EOF on close frame, got %v", err)
	}
}

func TestDiscoverChromeBinary(t *testing.T) {
	tmp := t.TempDir()
	touch := func(rel string) string {
		p := filepath.Join(tmp, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. Explicit LYON_BUSINESS_CHROME_BIN wins.
	custom := touch("custom-chrome")
	got, err := discoverChromeBinaryWithEnv(custom, tmp, nil)
	if err != nil || got != custom {
		t.Fatalf("env override: got (%q, %v), want (%q, nil)", got, err, custom)
	}

	// Invalid LYON_BUSINESS_CHROME_BIN returns error.
	if _, err := discoverChromeBinaryWithEnv(filepath.Join(tmp, "missing"), tmp, nil); err == nil {
		t.Fatal("expected error for missing LYON_BUSINESS_CHROME_BIN")
	}

	// 2. Playwright headless shell preferred over full chromium, newest version wins.
	_ = touch(".cache/ms-playwright/chromium-1255/chrome-linux64/chrome")
	_ = touch(".cache/ms-playwright/chromium_headless_shell-1255/chrome-headless-shell-linux64/chrome-headless-shell")
	newestShell := touch(".cache/ms-playwright/chromium_headless_shell-1259/chrome-headless-shell-linux64/chrome-headless-shell")
	got, err = discoverChromeBinaryWithEnv("", tmp, nil)
	if err != nil || got != newestShell {
		t.Fatalf("playwright headless shell: got (%q, %v), want (%q, nil)", got, err, newestShell)
	}

	// 3. Fallback to Playwright chromium when headless shell absent.
	tmp2 := t.TempDir()
	fullChrome := filepath.Join(tmp2, ".cache/ms-playwright/chromium-1259/chrome-linux64/chrome")
	if err := os.MkdirAll(filepath.Dir(fullChrome), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullChrome, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err = discoverChromeBinaryWithEnv("", tmp2, nil)
	if err != nil || got != fullChrome {
		t.Fatalf("playwright chromium fallback: got (%q, %v), want (%q, nil)", got, err, fullChrome)
	}

	// 4. Fallback to LookPath.
	got, err = discoverChromeBinaryWithEnv("", t.TempDir(), func(name string) (string, error) {
		if name == "google-chrome" {
			return "/usr/bin/google-chrome", nil
		}
		return "", os.ErrNotExist
	})
	if err != nil || got != "/usr/bin/google-chrome" {
		t.Fatalf("lookPath fallback: got (%q, %v), want /usr/bin/google-chrome", got, err)
	}

	// 5. None found -> error.
	if _, err := discoverChromeBinaryWithEnv("", t.TempDir(), func(string) (string, error) {
		return "", os.ErrNotExist
	}); err == nil {
		t.Fatal("expected error when no browser binary exists")
	}
}

func TestBrowserToolEndToEndLocalServer(t *testing.T) {
	if _, err := discoverChromeBinary(); err != nil {
		t.Skipf("no Chromium binary available: %v", err)
	}
	t.Setenv("LYON_BUSINESS_BROWSER_ALLOW_LOCALHOST", "1")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sprite.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg" width="4" height="4"><rect width="4" height="4"/></svg>`)
			return
		case "/choices.png":
			http.Error(w, "multiple choices", http.StatusMultipleChoices)
			return
		case "/empty.png":
			w.WriteHeader(http.StatusOK)
			return
		case "/":
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html>
<html>
<head><title>Lyon Business CDP Test</title></head>
<body>
  <h1 id="heading">Hello Lyon Business</h1>
  <input id="box" type="text" value="" />
  <img src="/sprite.svg?v=1"><img src="/empty.png"><img src="/missing.png"><img src="/choices.png">
  <button id="hidden" style="display:none">Hidden</button>
  <button id="disabled" disabled>Disabled</button>
  <button id="transparent" style="opacity:0">Transparent</button>
  <div style="position:relative"><button id="covered">Covered</button><div style="position:absolute;inset:0"></div></div>
  <div style="height:200vh"></div>
  <button id="btn" onclick="document.getElementById('status').textContent = event.isTrusted + ':' + document.getElementById('box').value"><span>Go</span></button>
  <div id="status">idle</div>
</body>
</html>`)
	}))
	defer srv.Close()

	ws := t.TempDir()
	env := &Env{Workspace: ws}
	bt := &BrowserTool{}
	defer bt.Close()

	run := func(args map[string]any) string {
		t.Helper()
		raw, _ := json.Marshal(args)
		out, err := bt.Execute(context.Background(), raw, env)
		if err != nil {
			if strings.Contains(err.Error(), "no usable browser sandbox:") && os.Getenv("CI") == "" {
				t.Skipf("CDP prerequisite unavailable: %v", err)
			}
			t.Fatalf("action %v failed: %v", args["action"], err)
		}
		return out
	}

	navOut := run(map[string]any{"action": "navigate", "url": srv.URL})
	if !strings.Contains(navOut, "Lyon Business CDP Test") {
		t.Fatalf("expected page title in navigate output, got: %q", navOut)
	}

	textOut := run(map[string]any{"action": "text", "selector": "#heading"})
	if textOut != "Hello Lyon Business" {
		t.Fatalf("expected heading text 'Hello Lyon Business', got: %q", textOut)
	}

	typeOut := run(map[string]any{"action": "type", "selector": "#box", "text": "wave4"})
	if !strings.Contains(typeOut, "found=true") {
		t.Fatalf("expected type found=true, got: %q", typeOut)
	}

	if assets := run(map[string]any{"action": "assets"}); assets != `["/sprite.svg"]` {
		t.Fatalf("unexpected loaded assets: %s", assets)
	}
	for _, sel := range []string{"#missing", "#hidden", "#disabled", "#transparent", "#covered"} {
		if got := run(map[string]any{"action": "click", "selector": sel}); got != "click "+sel+": found=false" {
			t.Errorf("expected rejected click on %s, got %q", sel, got)
		}
	}
	clickOut := run(map[string]any{"action": "click", "selector": "#btn"})
	if clickOut != "click #btn: found=true" {
		t.Fatalf("expected click found=true, got: %q", clickOut)
	}

	evalOut := run(map[string]any{"action": "eval", "js": "document.getElementById('status').textContent"})
	if evalOut != `"true:wave4"` {
		t.Fatalf("expected trusted click with typed value, got: %q", evalOut)
	}

	shotOut := run(map[string]any{"action": "screenshot", "path": "out/page.png"})
	if !strings.Contains(shotOut, "bytes") {
		t.Fatalf("unexpected screenshot output: %q", shotOut)
	}
	pngData, err := os.ReadFile(filepath.Join(ws, "out/page.png"))
	if err != nil {
		t.Fatalf("read screenshot: %v", err)
	}
	pngMagic := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	if len(pngData) < len(pngMagic) || !bytes.Equal(pngData[:len(pngMagic)], pngMagic) {
		t.Fatalf("screenshot is not a valid PNG (len=%d)", len(pngData))
	}

	// Path traversal in screenshot must be rejected.
	rawEscape, _ := json.Marshal(map[string]any{"action": "screenshot", "path": "../escape.png"})
	if _, err := bt.Execute(context.Background(), rawEscape, env); err == nil {
		t.Fatal("expected path traversal screenshot to be rejected")
	}
}

func TestNavigationRejectsStaleFrame(t *testing.T) {
	nav := navigationFrame{FrameID: "f", LoaderID: "new"}
	if !nav.matches([]byte(`{"frameTree":{"frame":{"id":"f","loaderId":"new"}}}`)) {
		t.Fatal("current loader rejected")
	}
	if nav.matches([]byte(`{"frameTree":{"frame":{"id":"f","loaderId":"old"}}}`)) {
		t.Fatal("accepted previous document")
	}
}
