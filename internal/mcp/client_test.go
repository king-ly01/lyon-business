package mcp

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

const testPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAusB9Wl2ZQAAAABJRU5ErkJggg=="

func TestHelperMCPServer(t *testing.T) {
	if os.Getenv("GO_LYON_BUSINESS_TEST_MCP_SERVER") != "1" {
		return
	}
	if marker := os.Getenv("GO_LYON_BUSINESS_TEST_MCP_MARKER"); marker != "" {
		if err := os.WriteFile(marker, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}

	framed := os.Getenv("GO_LYON_BUSINESS_TEST_MCP_FRAMING") == "lsp"
	writer := bufio.NewWriter(os.Stdout)
	writeMessage := func(v any) {
		data, err := json.Marshal(v)
		if err != nil {
			os.Exit(2)
		}
		if framed {
			fmt.Fprintf(writer, "Content-Length: %d\r\n\r\n", len(data))
			_, _ = writer.Write(data)
		} else {
			_, _ = writer.Write(data)
			_ = writer.WriteByte('\n')
		}
		_ = writer.Flush()
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		if req.Method == "" || len(req.ID) == 0 {
			continue
		}

		switch req.Method {
		case "initialize":
			if os.Getenv("GO_LYON_BUSINESS_TEST_MCP_INIT_FAIL") == "1" {
				fmt.Fprintln(os.Stderr, "helper init failed on request")
				writeMessage(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error": map[string]any{
						"code":    -1,
						"message": "helper initialize refused",
					},
				})
				continue
			}
			if os.Getenv("GO_LYON_BUSINESS_TEST_MCP_SEND_PING") == "1" {
				writeMessage(map[string]any{
					"jsonrpc": "2.0",
					"id":      "server-ping-1",
					"method":  "ping",
				})
			}
			writeMessage(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2024-11-05",
					"capabilities":    map[string]any{},
					"serverInfo": map[string]any{
						"name":    "lyon-business-test",
						"version": "0.1.0",
					},
				},
			})
		case "tools/list":
			var params struct {
				Cursor string `json:"cursor"`
			}
			_ = json.Unmarshal(req.Params, &params)
			var page []map[string]any
			next := ""
			if params.Cursor == "" {
				page = []map[string]any{
					{
						"name":        "echo",
						"description": "Echo text and attach an image",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"message":  map[string]any{"type": "string"},
								"sleep_ms": map[string]any{"type": "integer"},
							},
						},
					},
				}
				next = "page-2"
			} else {
				page = []map[string]any{
					{
						"name":        "fail",
						"description": "Return an MCP error result",
						"inputSchema": map[string]any{
							"type":       "object",
							"properties": map[string]any{},
						},
					},
					{
						"name":        "noargs",
						"description": "Tool without an input schema",
					},
				}
			}
			result := map[string]any{"tools": page}
			if next != "" {
				result["nextCursor"] = next
			}
			writeMessage(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		case "tools/call":
			var params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &params)
			switch params.Name {
			case "echo":
				var args struct {
					Message string `json:"message"`
					SleepMS int    `json:"sleep_ms"`
				}
				_ = json.Unmarshal(params.Arguments, &args)
				if args.SleepMS > 0 {
					time.Sleep(time.Duration(args.SleepMS) * time.Millisecond)
				}
				writeMessage(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": "echo: " + args.Message},
							{"type": "image", "mimeType": "image/png", "data": testPNGBase64},
						},
						"isError": false,
					},
				})
			case "fail":
				writeMessage(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": "boom"},
						},
						"isError": true,
					},
				})
			default:
				writeMessage(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": "ok"},
						},
						"isError": false,
					},
				})
			}
		}
	}

	if os.Getenv("GO_LYON_BUSINESS_TEST_MCP_HANG") == "1" {
		for {
			time.Sleep(time.Hour)
		}
	}
}

func helperServerConfig(t *testing.T, extraEnv map[string]string) config.MCPServerConfig {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	env := map[string]string{
		"GO_LYON_BUSINESS_TEST_MCP_SERVER": "1",
	}
	for k, v := range extraEnv {
		env[k] = v
	}
	return config.MCPServerConfig{
		Command: exe,
		Args:    []string{"-test.run=^TestHelperMCPServer$"},
		Env:     env,
	}
}

func TestUntrustedMCPStart(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	marker := filepath.Join(t.TempDir(), "started")
	cfg := helperServerConfig(t, map[string]string{"GO_LYON_BUSINESS_TEST_MCP_MARKER": marker})
	opts := StartOptions{Scope: "project"}
	if c, err := StartClientWithOptions(t.Context(), "blocked", cfg, opts); c != nil || !errors.Is(err, ErrUntrustedProjectMCP) {
		t.Fatalf("client = %v, err = %v", c, err)
	}
	remote := startHTTPFake(t, &httpFake{})
	if c, err := StartClientWithOptions(t.Context(), "blocked-http", remote.config(), opts); c != nil || !errors.Is(err, ErrUntrustedProjectMCP) {
		t.Fatalf("http client = %v, err = %v", c, err)
	}
	opts.Scope = " ProJect "
	if _, err := newStdioTransportWithOptions(cfg, opts); !errors.Is(err, ErrUntrustedProjectMCP) {
		t.Fatalf("stdio: %v", err)
	}
	if _, err := newHTTPTransportWithOptions(config.MCPServerConfig{URL: ":"}, opts); !errors.Is(err, ErrUntrustedProjectMCP) {
		t.Fatalf("HTTP guard must precede URL parsing: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) || len(remote.snapshot()) != 0 {
		t.Fatalf("unexpected untrusted start: marker %v, requests %d", err, len(remote.snapshot()))
	}
}

func TestStartAllWithTrust(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(testTokenEnv, testToken)
	remote := startHTTPFake(t, &httpFake{})
	marker := filepath.Join(t.TempDir(), "started")
	local := helperServerConfig(t, nil)
	global := map[string]config.MCPServerConfig{"shared": local, "global": local}
	project := map[string]config.MCPServerConfig{
		"shared": remote.config(),
		"remote": remote.config(),
		"local":  helperServerConfig(t, map[string]string{"GO_LYON_BUSINESS_TEST_MCP_MARKER": marker}),
		"off":    {Disabled: true},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	m, errs := StartAllWithTrust(ctx, global, project, false)
	if len(errs) != 3 {
		_ = m.Close()
		t.Fatalf("expected three refusals: %v", errs)
	}
	for _, err := range errs {
		if !errors.Is(err, ErrUntrustedProjectMCP) {
			_ = m.Close()
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) || len(remote.snapshot()) != 0 {
		_ = m.Close()
		t.Fatalf("untrusted project started: marker %v, requests %d", err, len(remote.snapshot()))
	}
	for _, name := range []string{"global", "shared"} {
		if s := m.statuses[name]; !s.Connected || s.Transport != "stdio" || s.Error != "" {
			_ = m.Close()
			t.Fatalf("global server: %+v", s)
		}
	}
	for _, name := range []string{"local", "remote"} {
		cfg := project[name]
		want := ServerStatus{Name: name, Command: cfg.Command, URL: cfg.URL, Transport: transportKind(cfg), Disabled: true, Error: ErrUntrustedProjectMCP.Error()}
		if got := m.statuses[name]; got != want {
			_ = m.Close()
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}
	if off := m.statuses["off"]; !off.Disabled || off.Connected || off.Error != "" {
		_ = m.Close()
		t.Fatalf("disabled project entry status = %+v", off)
	}
	untrustedReg := tools.NewRegistry()
	if n := m.RegisterTools(untrustedReg); n != 6 {
		_ = m.Close()
		t.Fatalf("untrusted RegisterTools = %d, want 6", n)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("untrusted manager Close: %v", err)
	}

	trusted, errs := StartAllWithTrust(ctx, global, project, true)
	defer func() {
		if err := trusted.Close(); err != nil {
			t.Errorf("trusted manager Close: %v", err)
		}
	}()
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	for name, kind := range map[string]string{"global": "stdio", "shared": "http", "remote": "http", "local": "stdio"} {
		if s := trusted.statuses[name]; !s.Connected || s.Transport != kind {
			t.Fatalf("trusted server %s: %+v", name, s)
		}
	}
	trustedReg := tools.NewRegistry()
	if n := trusted.RegisterTools(trustedReg); n != 12 {
		t.Fatalf("trusted RegisterTools = %d, want 12", n)
	}
	if _, err := os.Stat(marker); err != nil || len(remote.snapshot()) == 0 {
		t.Fatalf("missing trusted project activity: %v", err)
	}
}

func TestClientListToolsAndCallTool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := StartClient(ctx, "helper", helperServerConfig(t, nil))
	if err != nil {
		t.Fatalf("StartClient: %v", err)
	}
	defer func() { _ = c.Close() }()

	list, err := c.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("ListTools returned %d tools, want 3: %+v", len(list), list)
	}
	byName := make(map[string]MCPToolInfo, len(list))
	for _, info := range list {
		byName[info.Name] = info
	}
	for _, name := range []string{"echo", "fail", "noargs"} {
		if _, ok := byName[name]; !ok {
			t.Fatalf("ListTools missing %q", name)
		}
	}
	if got := strings.TrimSpace(string(byName["noargs"].InputSchema)); got != `{"type":"object","properties":{}}` {
		t.Fatalf("default InputSchema = %s", got)
	}

	decodedPNG, err := base64.StdEncoding.DecodeString(testPNGBase64)
	if err != nil {
		t.Fatalf("decode test PNG: %v", err)
	}

	out, isErr, err := c.CallTool(ctx, "echo", json.RawMessage(`{"message":"hello"}`))
	if err != nil {
		t.Fatalf("CallTool echo: %v", err)
	}
	if isErr {
		t.Fatalf("CallTool echo returned isError=true: %+v", out)
	}
	wantText := "echo: hello\n[image: image/png, " + strconv.Itoa(len(decodedPNG)) + " bytes]"
	if out.Text != wantText {
		t.Fatalf("echo Text = %q, want %q", out.Text, wantText)
	}
	if len(out.Images) != 1 {
		t.Fatalf("echo Images len = %d, want 1", len(out.Images))
	}
	if out.Images[0].MIMEType != "image/png" {
		t.Fatalf("image MIMEType = %q", out.Images[0].MIMEType)
	}
	if out.Images[0].Base64Data != testPNGBase64 {
		t.Fatalf("image Base64Data mismatch")
	}
	if _, err := base64.StdEncoding.DecodeString(out.Images[0].Base64Data); err != nil {
		t.Fatalf("image Base64Data invalid: %v", err)
	}

	errOut, isErr, err := c.CallTool(ctx, "fail", nil)
	if err != nil {
		t.Fatalf("CallTool fail transport error: %v", err)
	}
	if !isErr {
		t.Fatalf("CallTool fail isError = false, want true")
	}
	if errOut.Text != "boom" {
		t.Fatalf("fail Text = %q, want boom", errOut.Text)
	}
}

func TestClientLSPFraming(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := StartClient(ctx, "lsp", helperServerConfig(t, map[string]string{
		"GO_LYON_BUSINESS_TEST_MCP_FRAMING": "lsp",
	}))
	if err != nil {
		t.Fatalf("StartClient: %v", err)
	}
	defer func() { _ = c.Close() }()

	list, err := c.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("ListTools returned %d tools, want 3", len(list))
	}

	out, isErr, err := c.CallTool(ctx, "echo", json.RawMessage(`{"message":"framed"}`))
	if err != nil {
		t.Fatalf("CallTool echo: %v", err)
	}
	if isErr {
		t.Fatalf("CallTool echo isError=true")
	}
	if !strings.Contains(out.Text, "echo: framed") || !strings.Contains(out.Text, "[image: image/png,") {
		t.Fatalf("unexpected framed response Text: %q", out.Text)
	}
	if len(out.Images) != 1 {
		t.Fatalf("framed Images len = %d, want 1", len(out.Images))
	}
}

func TestClientPingFromServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := StartClient(ctx, "ping", helperServerConfig(t, map[string]string{
		"GO_LYON_BUSINESS_TEST_MCP_SEND_PING": "1",
	}))
	if err != nil {
		t.Fatalf("StartClient with server ping: %v", err)
	}
	defer func() { _ = c.Close() }()

	if _, err := c.ListTools(ctx); err != nil {
		t.Fatalf("ListTools after ping: %v", err)
	}
}

func TestManagerStartAllAndRegisterTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	servers := map[string]config.MCPServerConfig{
		"good":     helperServerConfig(t, nil),
		"disabled": {Command: "/nonexistent/disabled", Disabled: true},
		"bad":      {Command: "/nonexistent/lyon-business-mcp-missing"},
	}

	m, errs := StartAll(ctx, servers)
	if len(errs) != 1 {
		t.Fatalf("StartAll errs len = %d, want 1: %v", len(errs), errs)
	}
	defer func() { _ = m.Close() }()

	statuses := m.ServerStatuses()
	if len(statuses) != 3 {
		t.Fatalf("ServerStatuses len = %d, want 3", len(statuses))
	}
	if statuses[0].Name != "bad" || statuses[1].Name != "disabled" || statuses[2].Name != "good" {
		t.Fatalf("ServerStatuses not sorted: %+v", statuses)
	}
	if statuses[0].Connected || statuses[0].Disabled || statuses[0].Error == "" {
		t.Fatalf("bad status wrong: %+v", statuses[0])
	}
	if !statuses[1].Disabled || statuses[1].Connected || statuses[1].Error != "" {
		t.Fatalf("disabled status wrong: %+v", statuses[1])
	}
	if !statuses[2].Connected || statuses[2].ToolCount != 3 || statuses[2].Error != "" {
		t.Fatalf("good status wrong: %+v", statuses[2])
	}

	reg := tools.NewRegistry()
	if n := m.RegisterTools(reg); n != 3 {
		t.Fatalf("RegisterTools = %d, want 3", n)
	}

	tool, ok := reg.Get("mcp__good__echo")
	if !ok {
		t.Fatalf("registered tool mcp__good__echo not found: %v", reg.Names())
	}
	if tool.Capability() != permissions.CapMCP {
		t.Fatalf("Capability = %q, want %q", tool.Capability(), permissions.CapMCP)
	}
	rich, ok := tool.(tools.RichTool)
	if !ok {
		t.Fatalf("registered tool does not implement tools.RichTool")
	}

	richOut, err := rich.ExecuteRich(ctx, json.RawMessage(`{"message":"via manager"}`), nil)
	if err != nil {
		t.Fatalf("ExecuteRich: %v", err)
	}
	if !strings.Contains(richOut.Text, "echo: via manager") {
		t.Fatalf("ExecuteRich Text = %q", richOut.Text)
	}
	if len(richOut.Images) != 1 {
		t.Fatalf("ExecuteRich Images len = %d, want 1", len(richOut.Images))
	}

	text, err := tool.Execute(ctx, json.RawMessage(`{"message":"via manager"}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if text != richOut.Text {
		t.Fatalf("Execute text = %q, want %q", text, richOut.Text)
	}

	failTool, ok := reg.Get("mcp__good__fail")
	if !ok {
		t.Fatalf("registered tool mcp__good__fail not found")
	}
	failRich, ok := failTool.(tools.RichTool)
	if !ok {
		t.Fatalf("fail tool does not implement tools.RichTool")
	}
	failOut, err := failRich.ExecuteRich(ctx, nil, nil)
	if err == nil {
		t.Fatalf("fail ExecuteRich returned nil error")
	}
	if err.Error() != "boom" {
		t.Fatalf("fail ExecuteRich error = %q, want boom", err.Error())
	}
	if failOut.Text != "boom" {
		t.Fatalf("fail ExecuteRich Text = %q, want boom", failOut.Text)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Manager.Close: %v", err)
	}
}

func TestCloseKillsProcessGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := StartClient(ctx, "hang", helperServerConfig(t, map[string]string{
		"GO_LYON_BUSINESS_TEST_MCP_HANG": "1",
	}))
	if err != nil {
		t.Fatalf("StartClient: %v", err)
	}
	tr := c.transport.(*stdioTransport)
	// waitDone closes once cmd.Wait has reaped the helper, so it must still be
	// open now and ProcessState must be set after Close. This replaces the
	// Unix-only syscall.Kill(pid, 0) probes so the test builds on Windows too.
	pid := tr.cmd.Process.Pid
	select {
	case <-tr.waitDone:
		t.Fatalf("helper process %d already exited after start", pid)
	default:
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if tr.cmd.ProcessState == nil {
		t.Fatalf("helper process %d still exists after Close", pid)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestStartClientInitializeErrorIncludesStderrTail(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := StartClient(ctx, "noisy", helperServerConfig(t, map[string]string{
		"GO_LYON_BUSINESS_TEST_MCP_INIT_FAIL": "1",
	}))
	want := `mcp server "noisy" initialize: mcp error -1: helper initialize refused (stderr: helper init failed on request)`
	if err == nil || err.Error() != want {
		t.Fatalf("StartClient error = %v, want %q", err, want)
	}
}

func TestClientHTTPResponseLimit(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, media := range []string{"application/json", "text/event-stream"} {
		t.Run(media, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", media)
				chunk := strings.Repeat(" ", 64<<10)
				for range (16 << 20) / len(chunk) {
					if _, err := fmt.Fprint(w, chunk); err != nil {
						return
					}
				}
				fmt.Fprint(w, "\n")
			}))
			defer srv.Close()
			_, err := StartClient(t.Context(), "large", config.MCPServerConfig{URL: srv.URL})
			if err == nil || !strings.Contains(err.Error(), "16 MiB") {
				t.Fatalf("expected response size error, got %v", err)
			}
		})
	}
}

func TestClientConcurrentHTTPStreams(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const calls = 8
	ids := make(chan string, calls)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session := r.Header.Get("Mcp-Session-Id")
		if r.Method == http.MethodDelete {
			if session != "updated" {
				t.Errorf("DELETE session = %q", session)
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req rpcMessage
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "initial")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{}}`, req.ID)
		case "notifications/initialized":
			w.Header().Set("Mcp-Session-Id", "ready")
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if session != "ready" && session != "updated" {
				t.Errorf("tools/list session = %q", session)
			}
			ids <- string(req.ID)
			w.Header().Set("Mcp-Session-Id", "updated")
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, `data: {"jsonrpc":"2.0","id":%s,"result":{"tools":[]}}`+"\n\n", req.ID)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	defer srv.Close()
	c, err := StartClient(ctx, "streams", config.MCPServerConfig{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, calls)
	for range calls {
		go func() {
			_, err := c.ListTools(ctx)
			done <- err
		}()
	}
	for range calls {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for len(ids) > 0 {
		seen[<-ids] = true
	}
	if len(seen) != calls {
		t.Errorf("unexpected request IDs: %v", seen)
	}
}

func TestToolTimeoutPrecedence(t *testing.T) {
	t.Setenv("LYON_MCP_TOOL_TIMEOUT", "")
	c := &Client{}
	for _, name := range []string{"make_IMAGE", "video", "audio", "render", "generate"} {
		if c.toolTimeout(name) != 300*time.Second {
			t.Error(name)
		}
	}
	if c.toolTimeout("lookup") != 120*time.Second {
		t.Fatal("default")
	}
	c.toolTimeoutSecs = 7
	if c.toolTimeout("video") != 7*time.Second {
		t.Fatal("server")
	}
	t.Setenv("LYON_MCP_TOOL_TIMEOUT", "11")
	if c.toolTimeout("video") != 11*time.Second {
		t.Fatal("global")
	}
}

func TestMergeEnvStripsProviderCredentialsUnlessOverridden(t *testing.T) {
	base := config.WithoutProviderCredentials([]string{"PATH=/bin", "OPENAI_API_KEY=sk-leak", "ANTHROPIC_API_KEY=sk-ant"})
	got := mergeEnv(base, map[string]string{"MCP_TOKEN": "x", "OPENAI_API_KEY": "sk-explicit"})
	want := []string{"PATH=/bin", "MCP_TOKEN=x", "OPENAI_API_KEY=sk-explicit"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("env = %v", got)
	}
	for _, kv := range got {
		if strings.HasPrefix(kv, "OPENAI_API_KEY=") && kv != "OPENAI_API_KEY=sk-explicit" {
			t.Fatalf("inherited credential survived: %s", kv)
		}
	}
}
