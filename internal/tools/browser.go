package tools

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/king-ly01/lyon-business/internal/osport"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"time"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/permissions"
)

const (
	browserMaxTextBytes      = 32 * 1024
	browserNavigateTimeout   = 15 * time.Second
	browserStartTimeout      = 15 * time.Second
	browserMaxWSMessageBytes = 64 * 1024 * 1024
	wsGUID                   = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
)

var reDevToolsWS = regexp.MustCompile(`DevTools listening on (ws://127\.0\.0\.1:(\d+)/[^\s]+)`)

// BrowserTool is a stateful headless Chromium CDP tool.
// Chromium is launched lazily on first use and cleaned up on Close() or process exit.
type BrowserTool struct {
	lastLaunchMS int64
	mu           sync.Mutex
	cmd          *exec.Cmd
	userDataDir  string
	ws           *cdpWSConn
	nextID       atomic.Int64

	pendingMu sync.Mutex
	pending   map[int64]chan cdpResponse
	eventSubs map[string][]chan json.RawMessage
	closed    bool
}

func (t *BrowserTool) Name() string                       { return "browser" }
func (t *BrowserTool) Capability() permissions.Capability { return permissions.CapWeb }
func (t *BrowserTool) Description() string {
	return "Control a headless Chromium browser over CDP. Actions: navigate, text, click, type, eval, assets (loaded production resource URLs), screenshot (save PNG, then use view_image)."
}
func (t *BrowserTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"action": {
				"type": "string",
				"enum": ["navigate", "text", "click", "type", "eval", "assets", "screenshot"],
				"description": "Browser action to perform."
			},
			"url": {"type": "string", "description": "HTTP or HTTPS URL for navigate."},
			"selector": {"type": "string", "description": "CSS selector for text, click, or type."},
			"text": {"type": "string", "description": "Text value to enter for type."},
			"js": {"type": "string", "description": "JavaScript expression to evaluate for eval."},
			"path": {"type": "string", "description": "Workspace-relative PNG output path for screenshot (default screenshot.png)."}
		},
		"required": ["action"]
	}`)
}

func (t *BrowserTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		Action   string `json:"action"`
		URL      string `json:"url"`
		Selector string `json:"selector"`
		Text     string `json:"text"`
		JS       string `json:"js"`
		Path     string `json:"path"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action == "" {
		return "", errors.New("action is required")
	}

	// Validate inputs before launching Chromium.
	var navURL *url.URL
	var screenshotPath string
	switch action {
	case "navigate":
		var err error
		navURL, err = validateBrowserURL(ctx, args.URL)
		if err != nil {
			return "", err
		}
	case "text", "assets":
		// selector is optional
	case "click":
		if strings.TrimSpace(args.Selector) == "" {
			return "", errors.New("selector is required for click")
		}
	case "type":
		if strings.TrimSpace(args.Selector) == "" {
			return "", errors.New("selector is required for type")
		}
	case "eval":
		if strings.TrimSpace(args.JS) == "" {
			return "", errors.New("js is required for eval")
		}
	case "screenshot":
		if env == nil || strings.TrimSpace(env.Workspace) == "" {
			return "", errors.New("workspace is required for screenshot")
		}
		target := strings.TrimSpace(args.Path)
		if target == "" {
			target = "screenshot.png"
		}
		var err error
		screenshotPath, err = resolveWritePath(env.Workspace, target)
		if err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("unsupported browser action %q", args.Action)
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.lastLaunchMS = 0
	if err := t.ensureStartedLocked(ctx); err != nil {
		if action == "navigate" {
			return "", fmt.Errorf("launch_ms=%d, navigate_ms=0: %w", t.lastLaunchMS, err)
		}
		return "", err
	}

	switch action {
	case "navigate":
		return t.execNavigateLocked(ctx, navURL.String())
	case "text":
		return t.execTextLocked(ctx, args.Selector)
	case "click":
		return t.execClickLocked(ctx, args.Selector)
	case "type":
		return t.execTypeLocked(ctx, args.Selector, args.Text)
	case "eval":
		return t.execEvalLocked(ctx, args.JS)
	case "assets":
		// Only observed, successfully loaded resources. Omit query strings.
		return t.execEvalLocked(ctx, `performance.getEntriesByType('resource')
			.filter(r => r.responseStatus >= 200 && r.responseStatus < 300 && r.decodedBodySize > 0 && /^https?:/.test(r.name))
			.map(r => new URL(r.name).pathname).slice(-200)`)
	case "screenshot":
		return t.execScreenshotLocked(ctx, env, screenshotPath)
	default:
		return "", fmt.Errorf("unsupported browser action %q", args.Action)
	}
}

// Close terminates the headless Chromium process and removes its temporary profile directory.
func (t *BrowserTool) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cleanupLocked()
	return nil
}

func (t *BrowserTool) cleanupLocked() {
	if t.ws != nil {
		_ = t.ws.Close()
		t.ws = nil
	}
	if t.cmd != nil && t.cmd.Process != nil {
		if t.cmd.Process.Pid > 0 {
			_ = osport.Kill(t.cmd.Process.Pid)
		}
		_ = t.cmd.Process.Kill()
		_ = t.cmd.Wait()
		t.cmd = nil
	}
	if t.userDataDir != "" {
		_ = os.RemoveAll(t.userDataDir)
		t.userDataDir = ""
	}
	t.failAllPending(errors.New("browser session closed"))
}

func (t *BrowserTool) ensureStartedLocked(ctx context.Context) error {
	if t.ws != nil && !t.isClosed() {
		return nil
	}
	launchStart := time.Now()
	defer func() { t.lastLaunchMS = time.Since(launchStart).Milliseconds() }()
	t.cleanupLocked()

	bin, err := discoverChromeBinary()
	if err != nil {
		return err
	}
	userDataDir, err := os.MkdirTemp("", "lyon-business-browser-*")
	if err != nil {
		return fmt.Errorf("create browser profile dir: %w", err)
	}

	args := []string{
		"--headless",
		"--disable-gpu",
		"--remote-debugging-port=0",
		"--user-data-dir=" + userDataDir,
	}
	if os.Getenv("LYON_BUSINESS_BROWSER_NO_SANDBOX") == "1" || os.Getenv("LYON_BROWSER_NO_SANDBOX") == "1" {
		args = append(args, "--no-sandbox")
	}
	args = append(args, "about:blank")
	cmd := exec.Command(bin, args...)
	osport.Group(cmd)
	osport.BrowserLifetime(cmd)
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = os.RemoveAll(userDataDir)
		return fmt.Errorf("browser stderr pipe: %w", err)
	}
	cmd.Stdout = io.Discard

	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(userDataDir)
		return fmt.Errorf("start browser %s: %w", bin, err)
	}

	t.cmd = cmd
	t.userDataDir = userDataDir

	portCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stderrPipe)
		scanner.Buffer(make([]byte, 0, 16*1024), 256*1024)
		sandboxFailure := false
		found := false
		for scanner.Scan() {
			line := scanner.Text()
			if strings.Contains(line, "No usable sandbox") {
				sandboxFailure = true
			}
			if !found {
				if m := reDevToolsWS.FindStringSubmatch(line); len(m) >= 3 {
					found = true
					portCh <- m[2]
				}
			}
		}
		if !found {
			if sandboxFailure {
				errCh <- errors.New("no usable browser sandbox: select a supported browser with LYON_BUSINESS_CHROME_BIN")
			} else if err := scanner.Err(); err != nil {
				errCh <- fmt.Errorf("read browser stderr: %w", err)
			} else {
				errCh <- errors.New("browser exited before DevTools port was ready")
			}
		}
	}()

	startCtx, cancel := context.WithTimeout(ctx, browserStartTimeout)
	defer cancel()

	var port string
	select {
	case port = <-portCh:
	case err := <-errCh:
		t.cleanupLocked()
		return err
	case <-startCtx.Done():
		t.cleanupLocked()
		return fmt.Errorf("timed out waiting for browser DevTools: %w", startCtx.Err())
	}

	wsURL, err := discoverPageTargetWS(startCtx, port)
	if err != nil {
		t.cleanupLocked()
		return err
	}

	ws, err := dialWebSocket(startCtx, wsURL)
	if err != nil {
		t.cleanupLocked()
		return fmt.Errorf("connect CDP WebSocket: %w", err)
	}

	t.ws = ws
	t.pendingMu.Lock()
	t.pending = make(map[int64]chan cdpResponse)
	t.eventSubs = make(map[string][]chan json.RawMessage)
	t.closed = false
	t.pendingMu.Unlock()

	go t.readLoop(ws)
	return nil
}

func (t *BrowserTool) isClosed() bool {
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	return t.closed
}

func (t *BrowserTool) failAllPending(err error) {
	t.pendingMu.Lock()
	t.closed = true
	for id, ch := range t.pending {
		select {
		case ch <- cdpResponse{err: err}:
		default:
		}
		delete(t.pending, id)
	}
	for method, subs := range t.eventSubs {
		for _, ch := range subs {
			close(ch)
		}
		delete(t.eventSubs, method)
	}
	t.pendingMu.Unlock()
}

type cdpResponse struct {
	result json.RawMessage
	err    error
}

type cdpEnvelope struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (t *BrowserTool) readLoop(ws *cdpWSConn) {
	for {
		opcode, payload, err := ws.readMessage()
		if err != nil {
			t.failAllPending(err)
			return
		}
		if opcode != wsOpText && opcode != wsOpBinary {
			continue
		}
		var env cdpEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			continue
		}
		if env.ID > 0 {
			t.pendingMu.Lock()
			ch, ok := t.pending[env.ID]
			if ok {
				delete(t.pending, env.ID)
			}
			t.pendingMu.Unlock()
			if ok {
				if env.Error != nil {
					ch <- cdpResponse{err: fmt.Errorf("CDP error %d: %s", env.Error.Code, env.Error.Message)}
				} else {
					ch <- cdpResponse{result: env.Result}
				}
			}
			continue
		}
		if env.Method != "" {
			t.pendingMu.Lock()
			subs := append([]chan json.RawMessage(nil), t.eventSubs[env.Method]...)
			t.pendingMu.Unlock()
			for _, ch := range subs {
				select {
				case ch <- env.Params:
				default:
				}
			}
		}
	}
}

func (t *BrowserTool) subscribeEvent(method string) (chan json.RawMessage, func()) {
	ch := make(chan json.RawMessage, 4)
	t.pendingMu.Lock()
	if t.eventSubs == nil {
		t.eventSubs = make(map[string][]chan json.RawMessage)
	}
	t.eventSubs[method] = append(t.eventSubs[method], ch)
	t.pendingMu.Unlock()

	unsub := func() {
		t.pendingMu.Lock()
		defer t.pendingMu.Unlock()
		subs := t.eventSubs[method]
		for i, s := range subs {
			if s == ch {
				t.eventSubs[method] = append(subs[:i], subs[i+1:]...)
				break
			}
		}
	}
	return ch, unsub
}

func (t *BrowserTool) cdpCall(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if t.ws == nil || t.isClosed() {
		return nil, errors.New("browser WebSocket is not connected")
	}
	id := t.nextID.Add(1)
	ch := make(chan cdpResponse, 1)

	t.pendingMu.Lock()
	if t.closed {
		t.pendingMu.Unlock()
		return nil, errors.New("browser session closed")
	}
	t.pending[id] = ch
	t.pendingMu.Unlock()

	reqObj := map[string]any{
		"id":     id,
		"method": method,
	}
	if params != nil {
		reqObj["params"] = params
	}
	encoded, err := json.Marshal(reqObj)
	if err != nil {
		t.pendingMu.Lock()
		delete(t.pending, id)
		t.pendingMu.Unlock()
		return nil, err
	}
	if err := t.ws.writeText(encoded); err != nil {
		t.pendingMu.Lock()
		delete(t.pending, id)
		t.pendingMu.Unlock()
		return nil, err
	}

	select {
	case resp := <-ch:
		return resp.result, resp.err
	case <-ctx.Done():
		t.pendingMu.Lock()
		delete(t.pending, id)
		t.pendingMu.Unlock()
		return nil, ctx.Err()
	}
}

type navigationFrame struct {
	FrameID   string
	LoaderID  string
	ErrorText string
}

func (nav navigationFrame) matches(tree json.RawMessage) bool {
	var page struct {
		FrameTree struct{ Frame struct{ ID, LoaderID string } }
	}
	if json.Unmarshal(tree, &page) != nil || nav.FrameID == "" || nav.LoaderID == "" {
		return false
	}
	frame := page.FrameTree.Frame
	return frame.ID == nav.FrameID && frame.LoaderID == nav.LoaderID
}

func (t *BrowserTool) execNavigateLocked(ctx context.Context, targetURL string) (out string, err error) {
	navStart := time.Now()
	defer func() {
		timing := fmt.Sprintf("launch_ms=%d, navigate_ms=%d", t.lastLaunchMS, time.Since(navStart).Milliseconds())
		if err != nil {
			err = fmt.Errorf("%s: %w", timing, err)
		} else {
			out += "\n" + timing
		}
	}()
	navCtx, cancel := context.WithTimeout(ctx, browserNavigateTimeout)
	defer cancel()

	if _, err := t.cdpCall(navCtx, "Page.enable", nil); err != nil {
		return "", fmt.Errorf("Page.enable: %w", err)
	}
	loadCh, unsub := t.subscribeEvent("Page.loadEventFired")
	defer unsub()

	raw, err := t.cdpCall(navCtx, "Page.navigate", map[string]any{"url": targetURL})
	if err != nil {
		return "", fmt.Errorf("Page.navigate: %w", err)
	}
	var navResp navigationFrame
	if err := json.Unmarshal(raw, &navResp); err != nil {
		return "", err
	}
	if navResp.ErrorText != "" {
		return "", fmt.Errorf("navigation failed: %s", navResp.ErrorText)
	}

	// Probe while the navigation context is still live. Never accept the previous document.
	probe := time.NewTimer(browserNavigateTimeout * 4 / 5)
	defer probe.Stop()
waitLoad:
	for {
		select {
		case <-probe.C:
			tree, err := t.cdpCall(navCtx, "Page.getFrameTree", nil)
			if err == nil && navResp.matches(tree) {
				state, err := t.evalValueLocked(navCtx, "document.readyState")
				if err == nil && string(state) == `"complete"` && navCtx.Err() == nil {
					break waitLoad
				}
			}
			probe.Reset(500 * time.Millisecond)
		case _, ok := <-loadCh:
			if !ok {
				return "", errors.New("browser closed while waiting for page load")
			}
			break waitLoad
		case <-navCtx.Done():
			return "", fmt.Errorf("timed out waiting for Page.loadEventFired: %w", navCtx.Err())
		}
	}

	val, err := t.evalValueLocked(navCtx, `({title: document.title || "", url: location.href || ""})`)
	if navCtx.Err() != nil {
		return "", navCtx.Err()
	}
	if err != nil {
		return fmt.Sprintf("Navigated to %s", targetURL), nil
	}
	var info struct {
		Title string `json:"title"`
		URL   string `json:"url"`
	}
	if json.Unmarshal(val, &info) != nil {
		return fmt.Sprintf("Navigated to %s", targetURL), nil
	}
	return fmt.Sprintf("Title: %s\nURL: %s", info.Title, info.URL), nil
}

func (t *BrowserTool) execTextLocked(ctx context.Context, selector string) (string, error) {
	sel := strings.TrimSpace(selector)
	var expr string
	if sel == "" {
		expr = `document.body ? document.body.innerText : ""`
	} else {
		selJSON, _ := json.Marshal(sel)
		expr = fmt.Sprintf(`(() => { const el = document.querySelector(%s); return el ? (el.innerText ?? el.textContent ?? "") : null; })()`, selJSON)
	}
	val, err := t.evalValueLocked(ctx, expr)
	if err != nil {
		return "", err
	}
	if string(val) == "null" {
		return "", fmt.Errorf("element not found: %s", sel)
	}
	var text string
	if err := json.Unmarshal(val, &text); err != nil {
		text = string(val)
	}
	text = strings.TrimSpace(text)
	if len(text) > browserMaxTextBytes {
		cut := browserMaxTextBytes
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "\n... (truncated)"
	}
	return text, nil
}

func (t *BrowserTool) execClickLocked(ctx context.Context, selector string) (string, error) {
	selJSON, _ := json.Marshal(strings.TrimSpace(selector))
	expr := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		if (!el || el.matches(':disabled, [disabled]') || el.closest('[hidden], [inert], [aria-disabled="true" i]')) return null;
		el.scrollIntoView({behavior: 'instant', block: 'center', inline: 'center'});
		if (!el.checkVisibility({checkOpacity: true, checkVisibilityCSS: true, contentVisibilityAuto: true}) ||
			getComputedStyle(el).pointerEvents === 'none') return null;
		const rect = el.getBoundingClientRect();
		const left = Math.max(0, rect.left), right = Math.min(innerWidth, rect.right);
		const top = Math.max(0, rect.top), bottom = Math.min(innerHeight, rect.bottom);
		if (right <= left || bottom <= top) return null;
		const x = (left + right) / 2, y = (top + bottom) / 2;
		const hit = document.elementFromPoint(x, y);
		return hit && el.contains(hit) ? {x, y} : null;
	})()`, selJSON)
	val, err := t.evalValueLocked(ctx, expr)
	if err != nil {
		return "", err
	}
	var point *struct{ X, Y float64 }
	if err := json.Unmarshal(val, &point); err != nil {
		return "", fmt.Errorf("parse click target: %w", err)
	}
	if point == nil {
		return fmt.Sprintf("click %s: found=false", selector), nil
	}
	for _, kind := range []string{"mousePressed", "mouseReleased"} {
		_, err := t.cdpCall(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": kind, "x": point.X, "y": point.Y, "button": "left", "clickCount": 1,
		})
		if err != nil {
			return "", fmt.Errorf("Input.dispatchMouseEvent %s: %w", kind, err)
		}
	}
	return fmt.Sprintf("click %s: found=true", selector), nil
}

func (t *BrowserTool) execTypeLocked(ctx context.Context, selector, text string) (string, error) {
	selJSON, _ := json.Marshal(strings.TrimSpace(selector))
	textJSON, _ := json.Marshal(text)
	expr := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		if (!el) return false;
		el.focus();
		el.value = %s;
		el.dispatchEvent(new Event("input", {bubbles: true}));
		el.dispatchEvent(new Event("change", {bubbles: true}));
		return true;
	})()`, selJSON, textJSON)
	val, err := t.evalValueLocked(ctx, expr)
	if err != nil {
		return "", err
	}
	var found bool
	_ = json.Unmarshal(val, &found)
	return fmt.Sprintf("type %s: found=%t", selector, found), nil
}

func (t *BrowserTool) execEvalLocked(ctx context.Context, js string) (string, error) {
	val, err := t.evalValueLocked(ctx, js)
	if err != nil {
		return "", err
	}
	return string(val), nil
}

func (t *BrowserTool) evalValueLocked(ctx context.Context, expr string) (json.RawMessage, error) {
	raw, err := t.cdpCall(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return nil, fmt.Errorf("Runtime.evaluate: %w", err)
	}
	var evalResp struct {
		Result struct {
			Type        string          `json:"type"`
			Value       json.RawMessage `json:"value"`
			Description string          `json:"description"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &evalResp); err != nil {
		return nil, fmt.Errorf("parse Runtime.evaluate response: %w", err)
	}
	if evalResp.ExceptionDetails != nil {
		msg := evalResp.ExceptionDetails.Text
		if evalResp.ExceptionDetails.Exception != nil && evalResp.ExceptionDetails.Exception.Description != "" {
			msg = evalResp.ExceptionDetails.Exception.Description
		}
		return nil, fmt.Errorf("JS exception: %s", msg)
	}
	if len(evalResp.Result.Value) == 0 {
		if evalResp.Result.Type == "undefined" {
			return json.RawMessage(`null`), nil
		}
		if evalResp.Result.Description != "" {
			b, _ := json.Marshal(evalResp.Result.Description)
			return b, nil
		}
		return json.RawMessage(`null`), nil
	}
	return evalResp.Result.Value, nil
}

func (t *BrowserTool) execScreenshotLocked(ctx context.Context, env *Env, safePath string) (string, error) {
	raw, err := t.cdpCall(ctx, "Page.captureScreenshot", map[string]any{
		"format": "png",
	})
	if err != nil {
		return "", fmt.Errorf("Page.captureScreenshot: %w", err)
	}
	var resp struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("parse screenshot response: %w", err)
	}
	if resp.Data == "" {
		return "", errors.New("empty screenshot data from Chromium")
	}
	pngBytes, err := base64.StdEncoding.DecodeString(resp.Data)
	if err != nil {
		return "", fmt.Errorf("decode screenshot base64: %w", err)
	}
	// The screenshot lands through the workspace root, so the validated path
	// cannot be swapped for a symlink that redirects the write outside it.
	root, err := OpenWorkspaceRoot(env.Workspace)
	if err != nil {
		return "", fmt.Errorf("write screenshot: %w", err)
	}
	defer root.Close()
	name, err := root.Name(safePath)
	if err != nil {
		return "", fmt.Errorf("write screenshot: %w", err)
	}
	if err := root.WriteFile(name, pngBytes, 0o644); err != nil {
		return "", fmt.Errorf("write screenshot: %w", err)
	}
	return fmt.Sprintf("Saved screenshot to %s (%d bytes) sha256=%x", safePath, len(pngBytes), sha256.Sum256([]byte(resp.Data))), nil
}

// validateBrowserURL enforces http/https scheme and SSRF protection unless
// LYON_BUSINESS_BROWSER_ALLOW_LOCALHOST=1 is set.
func validateBrowserURL(ctx context.Context, rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("only http:// and https:// URLs are allowed")
	}
	if u.Hostname() == "" {
		return nil, errors.New("URL host is required")
	}
	if osport.Getenv("BROWSER_ALLOW_LOCALHOST") != "1" {
		if err := checkHostSafe(ctx, u.Hostname()); err != nil {
			return nil, err
		}
	}
	return u, nil
}

func discoverChromeBinary() (string, error) {
	home, _ := os.UserHomeDir()
	return discoverChromeBinaryWithEnv(osport.Getenv("CHROME_BIN"), home, exec.LookPath)
}

func discoverChromeBinaryWithEnv(envBin, home string, lookPath func(string) (string, error)) (string, error) {
	if p := strings.TrimSpace(envBin); p != "" {
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			return "", fmt.Errorf("LYON_BUSINESS_CHROME_BIN %q is not a valid executable file", p)
		}
		return p, nil
	}
	if runtime.GOOS == "darwin" {
		for _, app := range []string{"Google Chrome", "Chromium", "Microsoft Edge"} {
			path := filepath.Join("/Applications", app+".app", "Contents", "MacOS", app)
			if info, err := os.Stat(path); err == nil && !info.IsDir() {
				return path, nil
			}
		}
	}
	if runtime.GOOS == "windows" {
		for _, root := range []string{"ProgramFiles", "ProgramFiles(x86)", "LOCALAPPDATA"} {
			if base := os.Getenv(root); filepath.IsAbs(base) {
				for _, app := range []string{"Google/Chrome/Application/chrome.exe", "Microsoft/Edge/Application/msedge.exe"} {
					path := filepath.Join(base, app)
					if info, err := os.Stat(path); err == nil && !info.IsDir() {
						return path, nil
					}
				}
			}
		}
	}
	if home != "" {
		patterns := []string{
			filepath.Join(home, ".cache", "ms-playwright", "chromium_headless_shell-*", "chrome-headless-shell-linux64", "chrome-headless-shell"),
			filepath.Join(home, ".cache", "ms-playwright", "chromium-*", "chrome-linux64", "chrome"),
		}
		for _, pat := range patterns {
			matches, _ := filepath.Glob(pat)
			sort.Sort(sort.Reverse(sort.StringSlice(matches)))
			for _, m := range matches {
				if info, err := os.Stat(m); err == nil && !info.IsDir() {
					return m, nil
				}
			}
		}
	}
	if lookPath != nil {
		for _, name := range []string{"chromium", "chromium-browser", "google-chrome"} {
			if p, err := lookPath(name); err == nil && p != "" {
				return p, nil
			}
		}
	}
	return "", errors.New("no Chromium/Chrome binary found (set LYON_BUSINESS_CHROME_BIN or install Playwright/Chromium)")
}

func discoverPageTargetWS(ctx context.Context, port string) (string, error) {
	endpoint := fmt.Sprintf("http://127.0.0.1:%s/json/list", port)
	client := &http.Client{Timeout: 5 * time.Second}
	var lastErr error
	for attempt := 0; attempt < 15; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return "", err
		}
		resp, err := client.Do(req)
		if err == nil {
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
			resp.Body.Close()
			if rerr == nil && resp.StatusCode == http.StatusOK {
				var targets []struct {
					Type                 string `json:"type"`
					WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
				}
				if json.Unmarshal(body, &targets) == nil {
					for _, tgt := range targets {
						if tgt.Type == "page" && tgt.WebSocketDebuggerURL != "" {
							return tgt.WebSocketDebuggerURL, nil
						}
					}
					for _, tgt := range targets {
						if tgt.WebSocketDebuggerURL != "" {
							return tgt.WebSocketDebuggerURL, nil
						}
					}
				}
			}
			lastErr = fmt.Errorf("no page target in /json/list (status %d)", resp.StatusCode)
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("discover CDP page target: %w", lastErr)
}

// --- Minimal Go stdlib RFC 6455 WebSocket client ---

const (
	wsOpContinuation byte = 0x0
	wsOpText         byte = 0x1
	wsOpBinary       byte = 0x2
	wsOpClose        byte = 0x8
	wsOpPing         byte = 0x9
	wsOpPong         byte = 0xA
)

type cdpWSConn struct {
	conn    net.Conn
	br      *bufio.Reader
	writeMu sync.Mutex
}

func computeWSAccept(key string) string {
	sum := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func dialWebSocket(ctx context.Context, rawURL string) (*cdpWSConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "ws" {
		return nil, fmt.Errorf("unsupported WebSocket scheme %q", u.Scheme)
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":80"
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		conn.Close()
		return nil, err
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	reqURI := u.RequestURI()
	if reqURI == "" {
		reqURI = "/"
	}
	handshake := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		reqURI, u.Host, wsKey,
	)
	if _, err := io.WriteString(conn, handshake); err != nil {
		conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("read WebSocket handshake: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, fmt.Errorf("WebSocket handshake failed: HTTP %d", resp.StatusCode)
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != computeWSAccept(wsKey) {
		conn.Close()
		return nil, errors.New("WebSocket Sec-WebSocket-Accept mismatch")
	}
	return &cdpWSConn{conn: conn, br: br}, nil
}

func (c *cdpWSConn) Close() error {
	return c.conn.Close()
}

func (c *cdpWSConn) writeText(payload []byte) error {
	return c.writeFrame(wsOpText, payload)
}

func (c *cdpWSConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var maskKey [4]byte
	if _, err := rand.Read(maskKey[:]); err != nil {
		return err
	}
	frame := encodeWSFrame(opcode, payload, true, maskKey)
	_, err := c.conn.Write(frame)
	return err
}

func encodeWSFrame(opcode byte, payload []byte, masked bool, maskKey [4]byte) []byte {
	n := len(payload)
	headerLen := 2
	switch {
	case n >= 65536:
		headerLen += 8
	case n >= 126:
		headerLen += 2
	}
	if masked {
		headerLen += 4
	}
	buf := make([]byte, headerLen+n)
	buf[0] = 0x80 | (opcode & 0x0F)
	maskBit := byte(0)
	if masked {
		maskBit = 0x80
	}
	off := 2
	switch {
	case n < 126:
		buf[1] = maskBit | byte(n)
	case n < 65536:
		buf[1] = maskBit | 126
		binary.BigEndian.PutUint16(buf[2:4], uint16(n))
		off = 4
	default:
		buf[1] = maskBit | 127
		binary.BigEndian.PutUint64(buf[2:10], uint64(n))
		off = 10
	}
	if masked {
		copy(buf[off:off+4], maskKey[:])
		off += 4
		for i := 0; i < n; i++ {
			buf[off+i] = payload[i] ^ maskKey[i%4]
		}
	} else {
		copy(buf[off:], payload)
	}
	return buf
}

func (c *cdpWSConn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = hdr[0]&0x80 != 0
	opcode = hdr[0] & 0x0F
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > browserMaxWSMessageBytes {
		return false, 0, nil, fmt.Errorf("WebSocket frame too large: %d bytes", length)
	}
	var maskKey [4]byte
	if masked {
		if _, err = io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload = make([]byte, int(length))
	if _, err = io.ReadFull(c.br, payload); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	return fin, opcode, payload, nil
}

func (c *cdpWSConn) readMessage() (byte, []byte, error) {
	var msgOpcode byte
	var acc []byte
	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		switch op {
		case wsOpPing:
			_ = c.writeFrame(wsOpPong, payload)
			continue
		case wsOpPong:
			continue
		case wsOpClose:
			return wsOpClose, payload, io.EOF
		}
		if msgOpcode == 0 {
			msgOpcode = op
		}
		if len(acc)+len(payload) > browserMaxWSMessageBytes {
			return 0, nil, errors.New("WebSocket message exceeds maximum size")
		}
		acc = append(acc, payload...)
		if fin {
			return msgOpcode, acc, nil
		}
	}
}
