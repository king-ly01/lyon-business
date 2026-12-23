package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

const (
	testTokenEnv    = "TEST_MCP_TOKEN"
	testToken       = "runtime-only-value"
	testHeaderName  = "X-Test-Header"
	testHeaderValue = "lyon-business-test-header-value"
)

var (
	// bigText is longer than bufio.Scanner's 64 KiB default line limit.
	bigText        = strings.Repeat("b", 70*1024)
	richBlob       = []byte("blob-bytes")
	richBlobBase64 = base64.StdEncoding.EncodeToString(richBlob)
)

type httpFake struct {
	ts      *httptest.Server
	release chan struct{} // closed at cleanup; ends held-open SSE streams

	session bool                                              // issue Mcp-Session-Id on initialize and require it on every later request
	ack     int                                               // status returned for notifications and responses
	mode    string                                            // reply framing: "json", "batch" or "sse"
	noise   bool                                              // send unrelated messages before each reply
	hold    bool                                              // keep SSE streams open after the reply
	reply   func(w http.ResponseWriter, msg *rpcMessage) bool // answers a request itself when it returns true

	sessionID string
	mu        sync.Mutex
	requests  []httpReq
}

type httpReq struct {
	method  string
	path    string
	session string
	msg     rpcMessage
}

func startHTTPFake(t *testing.T, f *httpFake) *httpFake {
	t.Helper()
	f.sessionID = "test-session"
	f.release = make(chan struct{})
	if f.ack == 0 {
		f.ack = http.StatusAccepted
	}
	f.ts = httptest.NewServer(f)
	t.Cleanup(f.ts.Close)
	t.Cleanup(func() { close(f.release) })
	return f
}

func (f *httpFake) config() config.MCPServerConfig {
	return config.MCPServerConfig{
		URL:       f.ts.URL + "/mcp",
		BearerEnv: testTokenEnv,
		Headers: map[string]string{
			testHeaderName: testHeaderValue, " ": "ignored",
			"aCCept": "invalid", "content-TYPE": "invalid",
			"mcp-session-id": "invalid", "authorization": "invalid",
		},
	}
}

func (f *httpFake) snapshot() []httpReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]httpReq(nil), f.requests...)
}

func (f *httpFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, httpReq{method: r.Method, path: r.URL.Path, session: r.Header.Get("Mcp-Session-Id")})
	index := len(f.requests) - 1
	f.mu.Unlock()

	if r.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, "missing or wrong bearer token", http.StatusUnauthorized)
		return
	}
	if r.Header.Get(testHeaderName) != testHeaderValue {
		http.Error(w, "missing "+testHeaderName, http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodDelete {
		if f.session && r.Header.Get("Mcp-Session-Id") != f.sessionID {
			http.Error(w, "unknown session", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "want application/json", http.StatusUnsupportedMediaType)
		return
	}
	if accept := r.Header.Get("Accept"); !strings.Contains(accept, "application/json") || !strings.Contains(accept, "text/event-stream") {
		http.Error(w, "Accept must list application/json and text/event-stream", http.StatusNotAcceptable)
		return
	}

	var msg rpcMessage
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		http.Error(w, "bad JSON body", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.requests[index].msg = msg
	f.mu.Unlock()

	if err := f.checkSession(r.Header.Get("Mcp-Session-Id"), &msg); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if msg.Method == "notifications/initialized" && len(msg.ID) != 0 {
		http.Error(w, "notification has an id", http.StatusBadRequest)
		return
	}
	if !hasID(&msg) {
		w.WriteHeader(f.ack)
		return
	}
	if f.reply != nil && f.reply(w, &msg) {
		return
	}
	if f.session && msg.Method == "initialize" {
		w.Header().Set("Mcp-Session-Id", f.sessionID)
	}
	f.writeReply(w, &msg)
}

func (f *httpFake) checkSession(got string, msg *rpcMessage) error {
	if !f.session {
		if got != "" {
			return errors.New("no session was issued")
		}
		return nil
	}
	if msg.Method == "initialize" {
		if got != "" {
			return errors.New("initialize must not carry a session")
		}
		return nil
	}
	if got != f.sessionID {
		return errors.New("missing or unknown session")
	}
	return nil
}

func (f *httpFake) writeReply(w http.ResponseWriter, req *rpcMessage) {
	body := envelope(req.ID, requestResult(req.Method, req.Params))
	var msgs []string
	if f.noise {
		msgs = noiseMessages()
	}
	msgs = append(msgs, body)

	if f.mode != "sse" {
		w.Header().Set("Content-Type", "application/json")
		if f.mode == "batch" {
			fmt.Fprintf(w, "[%s]", strings.Join(msgs, ","))
			return
		}
		_, _ = w.Write([]byte(body))
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, ": keep-alive\n\nevent: endpoint\ndata: /mcp/messages?sessionId=ignored\n\nevent: ping\ndata: heartbeat\n\nretry: 1500\n\ndata: [DONE]\n\n")
	w.(http.Flusher).Flush()
	for _, m := range msgs {
		writeSSEEvent(w, m)
		w.(http.Flusher).Flush()
	}
	if f.hold {
		<-f.release
	}
}

func writeSSEEvent(w io.Writer, msg string) {
	data := strings.Replace(msg, ",", ",\ndata: ", 1)
	fmt.Fprintf(w, "id: unrelated\nevent: message\n: comment\ndata: %s\n\n", data)
}

func noiseMessages() []string {
	return []string{
		`{"jsonrpc":"2.0","id":9999,"result":{}}`,
		`{"jsonrpc":"2.0","id":"server-side-id","result":{"ok":true}}`,
		`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"not a reply to anything"}}`,
		`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":1,"progress":50}}`,
		`{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"hello"}}`,
		`{"jsonrpc":"2.0","id":"server-ping-1","method":"ping"}`,
		`{"jsonrpc":"2.0","id":"server-roots-1","method":"roots/list"}`,
	}
}

func hasID(msg *rpcMessage) bool {
	return len(msg.ID) > 0 && !bytes.Equal(bytes.TrimSpace(msg.ID), []byte("null"))
}

func envelope(id json.RawMessage, result any) string {
	data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	return string(data)
}

func requestResult(method string, params json.RawMessage) any {
	switch method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-03-26"
		}
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{},
			"serverInfo":      map[string]any{"name": "lyon-business-test", "version": "0.0.0"},
		}
	case "tools/list":
		return map[string]any{"tools": richToolList()}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		_ = json.Unmarshal(params, &p)
		return toolResult(p.Name, p.Arguments)
	}
	return map[string]any{}
}

func richToolList() []map[string]any {
	return []map[string]any{
		{"name": "rich", "description": "Return text, an image and resources", "inputSchema": map[string]any{
			"type":       "object",
			"properties": map[string]any{"message": map[string]any{"type": "string"}},
		}},
		{"name": "big", "description": "Return a text block longer than 64 KiB"},
		{"name": "fail", "description": "Return an MCP error result"},
	}
}

func toolResult(name string, args json.RawMessage) map[string]any {
	var a struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(args, &a)
	switch name {
	case "big":
		return map[string]any{"content": []map[string]any{{"type": "text", "text": bigText}}}
	case "fail":
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": "boom"}},
			"isError": true,
		}
	}
	return map[string]any{"content": []map[string]any{
		{"type": "text", "text": "hello " + a.Message},
		{"type": "image", "mimeType": "image/png", "data": testPNGBase64},
		{"type": "resource", "resource": map[string]any{"uri": "file:///notes.txt", "mimeType": "text/plain", "text": "resource body"}},
		{"type": "resource", "resource": map[string]any{"uri": "file:///data.bin", "mimeType": "application/octet-stream", "blob": richBlobBase64}},
	}}
}

func TestHelperRichMCPServer(t *testing.T) {
	if os.Getenv("GO_LYON_BUSINESS_TEST_MCP_RICH") != "1" {
		return
	}
	noise := os.Getenv("GO_LYON_BUSINESS_TEST_MCP_RICH_NOISE") == "true"
	out := bufio.NewWriter(os.Stdout)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64*1024), 1024*1024)
	for in.Scan() {
		var msg rpcMessage
		if json.Unmarshal(in.Bytes(), &msg) != nil || msg.Method == "" || !hasID(&msg) {
			continue
		}
		if noise {
			for _, m := range noiseMessages() {
				_, _ = fmt.Fprintln(out, m)
			}
		}
		_, _ = fmt.Fprintln(out, envelope(msg.ID, requestResult(msg.Method, msg.Params)))
		_ = out.Flush()
	}
}

func richServerConfig(t *testing.T, noise bool) config.MCPServerConfig {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return config.MCPServerConfig{
		Command: exe,
		Args:    []string{"-test.run=^TestHelperRichMCPServer$"},
		Env: map[string]string{
			"GO_LYON_BUSINESS_TEST_MCP_RICH":       "1",
			"GO_LYON_BUSINESS_TEST_MCP_RICH_NOISE": strconv.FormatBool(noise),
		},
	}
}

func closeClient(t *testing.T, c *Client) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- c.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("Close did not return while the server held an SSE stream open")
	}
}

func checkRichTools(t *testing.T, c *Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	list, err := c.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var names []string
	for _, info := range list {
		names = append(names, info.Name)
	}
	if got := strings.Join(names, ","); got != "rich,big,fail" {
		t.Fatalf("ListTools = %q, want rich,big,fail", got)
	}

	rich, isErr, err := c.CallTool(ctx, "rich", json.RawMessage(`{"message":"world"}`))
	if err != nil || isErr {
		t.Fatalf("CallTool rich: isError=%t err=%v", isErr, err)
	}
	png, err := base64.StdEncoding.DecodeString(testPNGBase64)
	if err != nil {
		t.Fatalf("decode test PNG: %v", err)
	}
	want := strings.Join([]string{
		"hello world",
		fmt.Sprintf("[image: image/png, %d bytes]", len(png)),
		"[resource: file:///notes.txt]\nresource body",
		fmt.Sprintf("[resource: file:///data.bin, blob: %d bytes]", len(richBlob)),
	}, "\n")
	if rich.Text != want {
		t.Errorf("rich Text = %q, want %q", rich.Text, want)
	}
	if len(rich.Images) != 1 || rich.Images[0].MIMEType != "image/png" || rich.Images[0].Base64Data != testPNGBase64 {
		t.Errorf("rich Images = %+v, want the PNG attachment", rich.Images)
	}

	big, isErr, err := c.CallTool(ctx, "big", nil)
	if err != nil || isErr {
		t.Fatalf("CallTool big: isError=%t err=%v", isErr, err)
	}
	if big.Text != bigText {
		t.Errorf("big Text length = %d, want %d", len(big.Text), len(bigText))
	}

	fail, isErr, err := c.CallTool(ctx, "fail", nil)
	if err != nil || !isErr || fail.Text != "boom" {
		t.Errorf("CallTool fail: isError=%t text=%q err=%v, want isError with boom", isErr, fail.Text, err)
	}
}

func TestCallToolRichResultAcrossTransports(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(testTokenEnv, "  "+testToken+"  ")

	for _, tc := range []struct {
		name  string
		mode  string // "stdio" or an httpFake reply mode
		noise bool
		hold  bool
	}{
		{"stdio", "stdio", true, false},
		{"http-json", "json", false, false},
		{"http-batch", "batch", true, false},
		{"http-sse", "sse", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			var cfg config.MCPServerConfig
			if tc.mode == "stdio" {
				cfg = richServerConfig(t, tc.noise)
			} else {
				cfg = startHTTPFake(t, &httpFake{session: true, ack: http.StatusAccepted, mode: tc.mode, noise: tc.noise, hold: tc.hold}).config()
			}
			c, err := StartClient(ctx, tc.name, cfg)
			if err != nil {
				t.Fatalf("StartClient: %v", err)
			}
			defer closeClient(t, c)

			checkRichTools(t, c)
		})
	}
}

func TestHTTPResponseFraming(t *testing.T) {
	const success = `{"jsonrpc":"2.0","id":1,"result":42,"error":null}`
	const failure = `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"rejected"}}`
	const crEvent = "event: ping\rdata: ignored\r\revent: message\rdata: " + success
	for _, tc := range []struct {
		name, contentType, body string
		wantErr                 bool
	}{
		{"JSON null error", "application/json", success, false},
		{"JSON error", "application/json", failure, true},
		{"JSON BOM", "application/json", "\ufeff" + success, false},
		{"batch BOM", "application/json", "\ufeff[" + success + "]", false},
		{"SSE null error", "text/event-stream", "data: " + success + "\n\n", false},
		{"SSE error", "text/event-stream", "data: " + failure + "\n\n", true},
		{"SSE BOM", "text/event-stream", "\ufeffdata: " + success + "\r\n\r\n", false},
		{"SSE CR", "text/event-stream", crEvent + "\r\r", false},
		{"SSE CR at EOF", "text/event-stream", crEvent, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", tc.contentType)
			w.WriteHeader(http.StatusOK)
			w.WriteString(tc.body)
			got, err := readHTTPResponse(w.Result(), 1)
			if tc.wantErr {
				var rpcErr *rpcError
				if !errors.As(err, &rpcErr) || rpcErr.Code != -32000 || rpcErr.Message != "rejected" {
					t.Fatalf("got %v, want RPC error -32000: rejected", err)
				}
			} else if err != nil || string(got) != "42" {
				t.Fatalf("got %s, %v; want 42, nil", got, err)
			}
		})
	}
}

func TestSSELineChunkBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		want        []string
	}{
		{"mixed endings", "long first line\r\nb\rc\n\r\nlast", []string{"long first line", "b", "c", "", "last"}},
		{"CR at EOF", "first\rsecond\r", []string{"first", "second"}},
		{"empty lines", "\r\r\n\n", []string{"", "", ""}},
		{"unterminated", "no newline", []string{"no newline"}},
		{"empty", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for cut := 0; cut <= len(tc.input); cut++ {
				r := io.MultiReader(strings.NewReader(tc.input[:cut]), strings.NewReader(tc.input[cut:]))
				scanner := bufio.NewScanner(r)
				scanner.Buffer(make([]byte, 4), 64)
				scanner.Split(scanSSELines())
				var got []string
				for scanner.Scan() {
					got = append(got, scanner.Text())
				}
				if err := scanner.Err(); err != nil {
					t.Fatalf("split at %d: %v", cut, err)
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("split at %d: got %q, want %q", cut, got, tc.want)
				}
			}
		})
	}
}

func TestSSESplitCRLF(t *testing.T) {
	r := io.MultiReader(strings.NewReader("data: {\r"), strings.NewReader("\ndata: \"id\":1,\"result\":42}\r\n\r\n"))
	got, err := readSSE(&io.LimitedReader{R: r, N: maxHTTPResponse + 1}, 1)
	if err != nil || string(got) != "42" {
		t.Fatalf("got %s, %v; want 42, nil", got, err)
	}
}

func TestClientHTTPSessionAndHeaders(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(testTokenEnv, "  "+testToken+"  ")

	for _, tc := range []struct {
		name     string
		ack      int
		session  bool
		hostname string // replaces 127.0.0.1 in the URL
	}{
		{"202 with session", http.StatusAccepted, true, ""},
		{"204 with session", http.StatusNoContent, true, ""},
		{"204 without session", http.StatusNoContent, false, ""},
		{"localhost with session", http.StatusAccepted, true, "localhost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			f := startHTTPFake(t, &httpFake{session: tc.session, ack: tc.ack, mode: "json"})
			cfg := f.config()
			if tc.hostname != "" {
				cfg.URL = strings.Replace(cfg.URL, "127.0.0.1", tc.hostname, 1)
			}

			c, err := StartClient(ctx, "remote", cfg)
			if err != nil {
				t.Fatalf("StartClient: %v", err)
			}
			checkRichTools(t, c)

			if err := c.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if err := c.Close(); err != nil {
				t.Fatalf("second Close: %v", err)
			}
			if _, err := c.ListTools(ctx); err == nil {
				t.Fatalf("ListTools after Close returned no error")
			}

			reqs := f.snapshot()
			var methods []string
			for _, r := range reqs {
				if r.msg.Method == "" {
					continue
				}
				methods = append(methods, r.msg.Method)
				if r.method != http.MethodPost || r.path != "/mcp" || r.msg.JSONRPC != "2.0" {
					t.Errorf("request %s: method=%s path=%s jsonrpc=%q", r.msg.Method, r.method, r.path, r.msg.JSONRPC)
				}
				wantSession := ""
				if tc.session && r.msg.Method != "initialize" {
					wantSession = f.sessionID
				}
				if r.session != wantSession {
					t.Errorf("request %s sent session %q, want %q", r.msg.Method, r.session, wantSession)
				}
			}
			if want := []string{"initialize", "notifications/initialized", "tools/list", "tools/call", "tools/call", "tools/call"}; !reflect.DeepEqual(methods, want) {
				t.Errorf("requests = %v, want %v", methods, want)
			}

			wantDelete := ""
			wantDeletes := 0
			if tc.session {
				wantDelete, wantDeletes = f.sessionID, 1
			}
			deletes := 0
			for _, r := range reqs {
				if r.method == http.MethodDelete {
					deletes++
					if r.session != wantDelete {
						t.Errorf("DELETE sent session %q, want %q", r.session, wantDelete)
					}
				}
			}
			if deletes != wantDeletes {
				t.Errorf("DELETE requests = %d, want %d", deletes, wantDeletes)
			}

			var init struct {
				ProtocolVersion string `json:"protocolVersion"`
				ClientInfo      struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"clientInfo"`
			}
			if err := json.Unmarshal(reqs[0].msg.Params, &init); err != nil {
				t.Fatalf("parse initialize params: %v", err)
			}
			if init.ProtocolVersion == "" || init.ClientInfo.Name != "lyon-business" || init.ClientInfo.Version != "0.20.0" {
				t.Errorf("initialize params = %+v, want protocolVersion, lyon-business and version 0.20.0", init)
			}
		})
	}
}

func TestStartClientHTTPValidation(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(testTokenEnv, "  "+testToken+"  ")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t.Run("both", func(t *testing.T) {
		cfg := helperServerConfig(t, nil)
		cfg.URL = "http://example.com/mcp"
		if _, err := StartClient(ctx, "both", cfg); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("StartClient accepted command and url together")
		}
	})
	t.Run("neither", func(t *testing.T) {
		_, err := StartClient(ctx, "neither", config.MCPServerConfig{})
		if err == nil || err.Error() != `mcp server "neither": command or url is required` {
			t.Fatalf("StartClient error = %v, want mcp server \"neither\": command or url is required", err)
		}
	})
	t.Run("invalid url", func(t *testing.T) {
		for _, url := range []string{"not a url", "://nope", "ftp://127.0.0.1/mcp", "http://"} {
			c, err := StartClient(ctx, "invalid", config.MCPServerConfig{URL: url, BearerEnv: testTokenEnv})
			if err == nil || c != nil {
				if c != nil {
					_ = c.Close()
				}
				t.Errorf("URL %q: client=%v err=%v, want an error", url, c, err)
			}
		}
	})
	t.Run("remote http", func(t *testing.T) {
		for _, badURL := range []string{"http://example.com/mcp", "http://0.0.0.0:8080/mcp", "http://192.168.1.10/mcp"} {
			_, err := StartClient(ctx, "remote", config.MCPServerConfig{URL: badURL, BearerEnv: testTokenEnv})
			if err == nil || !strings.Contains(err.Error(), "loopback") {
				t.Fatalf("plain http to non-loopback %q: err = %v, want a rejection before dialing", badURL, err)
			}
		}
		for _, allowedURL := range []string{"https://example.com/mcp", "http://[::1]:8080/mcp", "http://localhost.:8080/mcp"} {
			u, err := url.Parse(allowedURL)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", allowedURL, err)
			}
			if err := validateMCPURL(u); err != nil {
				t.Errorf("validateMCPURL(%q) = %v, want nil", allowedURL, err)
			}
		}
	})
	t.Run("redirect", func(t *testing.T) {
		// A redirect that leaves the configured origin must not carry the token
		// or the static headers to its target.
		var forwarded atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" || r.Header.Get(testHeaderName) != "" || r.Header.Get("Mcp-Session-Id") != "" {
				forwarded.Add(1)
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}))
		defer target.Close()
		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}))
		defer redirector.Close()

		_, err := StartClient(ctx, "redirect", config.MCPServerConfig{URL: redirector.URL + "/mcp", BearerEnv: testTokenEnv, Headers: map[string]string{testHeaderName: testHeaderValue}})
		if err == nil {
			t.Fatalf("StartClient succeeded through a redirect")
		}
		if n := forwarded.Load(); n != 0 {
			t.Errorf("redirect target received credentials on %d request(s)", n)
		}
		checkFailure(t, err, "401")
	})
	t.Run("redirect off loopback", func(t *testing.T) {
		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://example.com"+r.URL.Path, http.StatusTemporaryRedirect)
		}))
		defer redirector.Close()

		_, err := StartClient(ctx, "redirect", config.MCPServerConfig{URL: redirector.URL + "/mcp", BearerEnv: testTokenEnv})
		if err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Fatalf("redirect to plain http on a non-loopback host: err = %v, want a refusal", err)
		}
		if strings.Contains(err.Error(), testToken) {
			t.Errorf("redirect error leaks the token: %v", err)
		}
	})
	t.Run("bearer env", func(t *testing.T) {
		f := startHTTPFake(t, &httpFake{mode: "json"})

		t.Setenv(testTokenEnv, "")
		if c, err := StartClient(ctx, "empty", f.config()); err == nil || c != nil || !strings.Contains(err.Error(), testTokenEnv) {
			if c != nil {
				_ = c.Close()
			}
			t.Errorf("empty token: client=%v err=%v, want an error", c, err)
		}

		const unsetEnv = "LYON_BUSINESS_TEST_MCP_TOKEN_UNSET"
		t.Setenv(unsetEnv, "x")
		_ = os.Unsetenv(unsetEnv)
		cfg := f.config()
		cfg.BearerEnv = unsetEnv
		if c, err := StartClient(ctx, "unset", cfg); err == nil || c != nil || !strings.Contains(err.Error(), unsetEnv) {
			if c != nil {
				_ = c.Close()
			}
			t.Errorf("unset token: client=%v err=%v, want an error", c, err)
		}

		if reqs := f.snapshot(); len(reqs) != 0 {
			t.Errorf("server received %d requests before the token was resolved", len(reqs))
		}
	})
}

func checkFailure(t *testing.T, err error, wantStatus string) {
	t.Helper()
	msg := err.Error()
	if errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %q came from the context deadline; the client should fail on its own", msg)
	}
	if strings.Contains(msg, testToken) || strings.Contains(msg, testHeaderValue) {
		t.Errorf("error leaks credentials: %q", msg)
	}
	if wantStatus != "" && !strings.Contains(msg, wantStatus) {
		t.Errorf("error %q does not mention status %s", msg, wantStatus)
	}
}

func TestStartClientHTTPFailures(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(testTokenEnv, "  "+testToken+"  ")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, tc := range []struct {
		name       string
		reply      func(w http.ResponseWriter) bool
		wantStatus string // text the error must carry
	}{
		{"500", func(w http.ResponseWriter) bool {
			http.Error(w, "upstream refused "+testToken+testHeaderValue, http.StatusInternalServerError)
			return true
		}, "500"},
		{"401", func(w http.ResponseWriter) bool {
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return true
		}, "401"},
		{"202 for a request", func(w http.ResponseWriter) bool {
			w.WriteHeader(http.StatusAccepted)
			return true
		}, ""},
		{"204 for a request", func(w http.ResponseWriter) bool {
			w.WriteHeader(http.StatusNoContent)
			return true
		}, "204"},
		{"200 without a body", func(w http.ResponseWriter) bool {
			w.WriteHeader(http.StatusOK)
			return true
		}, ""},
		{"sse stream without a match", func(w http.ResponseWriter) bool {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ": keep-alive\n\n")
			writeSSEEvent(w, `{"jsonrpc":"2.0","id":9999,"result":{}}`)
			return true
		}, ""},
		{"json-rpc error redacts token", func(w http.ResponseWriter) bool {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"rejected `+testToken+`"}}`)
			return true
		}, "-32000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startHTTPFake(t, &httpFake{mode: "json", reply: func(w http.ResponseWriter, _ *rpcMessage) bool { return tc.reply(w) }})
			c, err := StartClient(ctx, "remote", f.config())
			if err == nil || c != nil {
				if c != nil {
					_ = c.Close()
				}
				t.Fatalf("StartClient client=%v err=%v, want an error", c, err)
			}
			checkFailure(t, err, tc.wantStatus)
		})
	}

	t.Run("500 after initialize", func(t *testing.T) {
		var fail atomic.Bool
		f := startHTTPFake(t, &httpFake{mode: "json", reply: func(w http.ResponseWriter, _ *rpcMessage) bool {
			if !fail.Load() {
				return false
			}
			http.Error(w, "upstream refused "+testToken+testHeaderValue, http.StatusInternalServerError)
			return true
		}})
		c, err := StartClient(ctx, "remote", f.config())
		if err != nil {
			t.Fatalf("StartClient: %v", err)
		}
		defer closeClient(t, c)

		fail.Store(true)
		if _, err := c.ListTools(ctx); err == nil {
			t.Fatalf("ListTools succeeded against a failing server")
		} else {
			checkFailure(t, err, "500")
		}
	})
}

func TestManagerMixedTransports(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(testTokenEnv, "  "+testToken+"  ")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	f := startHTTPFake(t, &httpFake{session: true, ack: http.StatusAccepted, mode: "sse", noise: true})
	m, errs := StartAll(ctx, map[string]config.MCPServerConfig{
		"ambiguous": {Command: "echo", URL: "https://example.com/mcp"},
		"disabled":  {URL: f.ts.URL + "/disabled", BearerEnv: testTokenEnv, Disabled: true},
		"http":      f.config(),
		"offline":   {URL: "http://example.com/mcp", BearerEnv: testTokenEnv},
		"stdio":     helperServerConfig(t, nil),
	})
	if len(errs) != 2 {
		t.Fatalf("StartAll errors = %v, want ambiguous and offline", errs)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Errorf("Manager.Close: %v", err)
		}
	})

	statuses := m.ServerStatuses()
	want := []ServerStatus{
		{Name: "ambiguous", Transport: "", URL: "https://example.com/mcp"},
		{Name: "disabled", Disabled: true, Transport: "http", URL: f.ts.URL + "/disabled"},
		{Name: "http", Connected: true, ToolCount: 3, Transport: "http", URL: f.config().URL},
		{Name: "offline", Transport: "http", URL: "http://example.com/mcp"},
		{Name: "stdio", Connected: true, ToolCount: 3, Transport: "stdio"},
	}
	if len(statuses) != len(want) {
		t.Fatalf("ServerStatuses = %+v, want %d entries", statuses, len(want))
	}
	for i, w := range want {
		got := statuses[i]
		if got.Name != w.Name || got.Disabled != w.Disabled || got.Connected != w.Connected || got.ToolCount != w.ToolCount || got.Transport != w.Transport || got.URL != w.URL {
			t.Errorf("status %d = %+v, want %+v", i, got, w)
		}
	}
	if statuses[0].Error == "" || statuses[1].Error != "" || statuses[2].Error != "" || statuses[4].Error != "" || statuses[4].Command == "" {
		t.Errorf("unexpected errors or missing command in statuses: %+v", statuses)
	}
	if statuses[3].Error == "" || strings.Contains(statuses[3].Error, testToken) {
		t.Errorf("offline status error = %q, want a connection error without the token", statuses[3].Error)
	}

	reg := tools.NewRegistry()
	if n := m.RegisterTools(reg); n != 6 {
		t.Fatalf("RegisterTools = %d, want 6: %v", n, reg.Names())
	}
	for _, name := range []string{"mcp__http__rich", "mcp__http__big", "mcp__http__fail", "mcp__stdio__echo"} {
		if _, ok := reg.Get(name); !ok {
			t.Errorf("tool %s not registered: %v", name, reg.Names())
		}
	}
	for _, name := range []string{"mcp__disabled__rich", "mcp__offline__rich"} {
		if _, ok := reg.Get(name); ok {
			t.Errorf("tool %s registered from a server that never connected", name)
		}
	}
	tool, ok := reg.Get("mcp__http__rich")
	if !ok {
		t.Fatalf("mcp__http__rich not registered: %v", reg.Names())
	}
	rich, ok := tool.(tools.RichTool)
	if !ok {
		t.Fatalf("mcp__http__rich does not implement tools.RichTool")
	}
	if tool.Capability() != permissions.CapMCP {
		t.Errorf("mcp__http__rich Capability = %q, want %q", tool.Capability(), permissions.CapMCP)
	}
	out, err := rich.ExecuteRich(ctx, json.RawMessage(`{"message":"via manager"}`), nil)
	if err != nil {
		t.Fatalf("ExecuteRich: %v", err)
	}
	if !strings.HasPrefix(out.Text, "hello via manager\n[image: image/png, ") || len(out.Images) != 1 {
		t.Errorf("ExecuteRich = %+v", out)
	}

	if err := m.Close(); err != nil {
		t.Fatalf("Manager.Close: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("second Manager.Close: %v", err)
	}
	deletes := 0
	for _, r := range f.snapshot() {
		if r.method == http.MethodDelete {
			deletes++
		}
		if r.path == "/disabled" {
			t.Errorf("disabled server was contacted")
		}
	}
	if deletes != 1 {
		t.Errorf("DELETE requests = %d, want 1", deletes)
	}
}

func TestDoctorTransport(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(testTokenEnv, testToken)
	for _, mode := range []string{"json", "sse"} {
		f := startHTTPFake(t, &httpFake{mode: mode, ack: http.StatusAccepted})
		m, _ := NewLazyManager(map[string]config.MCPServerConfig{"test": f.config()}, nil, false)
		defer m.Close()
		want := "http"
		if mode == "sse" {
			want = mode
		}
		for range 2 {
			s := m.Diagnose(t.Context(), "test")
			if !s.Connected || s.Transport != want || s.ToolCount == 0 {
				t.Fatalf("%s: %+v", mode, s)
			}
		}
	}
}
