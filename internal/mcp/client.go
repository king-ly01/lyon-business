package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/king-ly01/lyon-business/internal/osport"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"

	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/tools"
)

const (
	defaultInputSchema = `{"type":"object","properties":{}}`
	maxStderrBytes     = 16 * 1024
	closeGracePeriod   = 250 * time.Millisecond
	killWaitTimeout    = 5 * time.Second
)

type MCPToolInfo struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type boundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func newBoundedBuffer(max int) *boundedBuffer {
	return &boundedBuffer{max: max}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len()+len(p) > b.max {
		existing := b.buf.Bytes()
		combined := make([]byte, 0, len(existing)+len(p))
		combined = append(combined, existing...)
		combined = append(combined, p...)
		if len(combined) > b.max {
			combined = combined[len(combined)-b.max:]
		}
		b.buf.Reset()
		_, _ = b.buf.Write(combined)
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("mcp error %d: %s", e.Code, e.Message)
}

type rpcResult struct {
	result json.RawMessage
	err    error
}

// rpcRequest is the wire form of an outgoing message. ID 0 means notification,
// so omitempty drops the id member for notifications.
type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

func marshalRPC(id int64, method string, params any) ([]byte, error) {
	data, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return nil, fmt.Errorf("marshal rpc %s: %w", method, err)
	}
	return data, nil
}

type mcpTransport interface {
	request(ctx context.Context, method string, params any) (json.RawMessage, error)
	notify(ctx context.Context, method string, params any) error
	close() error
}

// Client speaks MCP over one transport.
type Client struct {
	toolTimeoutSecs int
	name            string
	transport       mcpTransport

	closeOnce sync.Once
	closeErr  error
}

func transportKind(cfg config.MCPServerConfig) string {
	hasCmd := strings.TrimSpace(cfg.Command) != ""
	hasURL := strings.TrimSpace(cfg.URL) != ""
	switch {
	case hasURL && !hasCmd:
		return "http"
	case hasCmd && !hasURL:
		return "stdio"
	default:
		return ""
	}
}

// ErrUntrustedProjectMCP is returned when refusing to start a project-scoped MCP server
// in an untrusted workspace.
var ErrUntrustedProjectMCP = errors.New("refusing to start project MCP server in untrusted workspace")

// StartOptions configures scope and trust enforcement when starting an MCP client.
type StartOptions struct {
	Scope          string
	ProjectTrusted bool
}

func (opts StartOptions) checkTrust() error {
	if strings.EqualFold(strings.TrimSpace(opts.Scope), "project") && !opts.ProjectTrusted {
		return ErrUntrustedProjectMCP
	}
	return nil
}

// StartClient starts an MCP client for direct/non-project callers.
func StartClient(ctx context.Context, name string, cfg config.MCPServerConfig) (*Client, error) {
	return StartClientWithOptions(ctx, name, cfg, StartOptions{})
}

// StartClientWithOptions starts an MCP client while enforcing project trust options.
func StartClientWithOptions(ctx context.Context, name string, cfg config.MCPServerConfig, opts StartOptions) (*Client, error) {
	if err := opts.checkTrust(); err != nil {
		return nil, fmt.Errorf("mcp server %q: %w", name, err)
	}
	if cfg.ToolTimeoutSecs < 0 || cfg.ToolTimeoutSecs > 3600 {
		return nil, errors.New("tool_timeout_secs must be 1..3600")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var transport mcpTransport
	var err error
	hasCmd := strings.TrimSpace(cfg.Command) != ""
	hasURL := strings.TrimSpace(cfg.URL) != ""
	switch {
	case hasCmd && hasURL:
		return nil, fmt.Errorf("mcp server %q: command and url are mutually exclusive", name)
	case !hasCmd && !hasURL:
		return nil, fmt.Errorf("mcp server %q: command or url is required", name)
	case hasURL:
		transport, err = newHTTPTransportWithOptions(cfg, opts)
	default:
		transport, err = newStdioTransportWithOptions(cfg, opts)
	}
	if err != nil {
		return nil, fmt.Errorf("mcp server %q: %w", name, err)
	}

	c := &Client{name: name, transport: transport, toolTimeoutSecs: cfg.ToolTimeoutSecs}

	_, err = transport.request(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "lyon-business",
			"version": "0.22.0",
		},
	})
	if err != nil {
		_ = c.Close()
		return nil, c.withStderr("initialize", err)
	}

	if err := transport.notify(ctx, "notifications/initialized", nil); err != nil {
		_ = c.Close()
		return nil, c.withStderr("initialized notification", err)
	}

	return c, nil
}

func (c *Client) withStderr(stage string, err error) error {
	tail := ""
	if t, ok := c.transport.(*stdioTransport); ok {
		tail = strings.TrimSpace(t.stderr.String())
	}
	if tail != "" {
		return fmt.Errorf("mcp server %q %s: %w (stderr: %s)", c.name, stage, err, tail)
	}
	return fmt.Errorf("mcp server %q %s: %w", c.name, stage, err)
}

// stdioTransport runs one MCP server as a child process and exchanges
// newline-delimited (or LSP-framed) JSON-RPC over its stdin and stdout.
type stdioTransport struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr *boundedBuffer

	writeMu sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan rpcResult
	closed  bool

	readerDone chan struct{}
	waitDone   chan struct{}
}

func newStdioTransport(cfg config.MCPServerConfig) (*stdioTransport, error) {
	return newStdioTransportWithOptions(cfg, StartOptions{})
}

func newStdioTransportWithOptions(cfg config.MCPServerConfig, opts StartOptions) (*stdioTransport, error) {
	if err := opts.checkTrust(); err != nil {
		return nil, fmt.Errorf("stdio: %w", err)
	}
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Env = mergeEnv(config.WithoutProviderCredentials(os.Environ()), cfg.Env)
	osport.Group(cmd)

	stderrBuf := newBoundedBuffer(maxStderrBytes)
	cmd.Stderr = stderrBuf

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start: %w", err)
	}

	t := &stdioTransport{
		cmd:        cmd,
		stdin:      stdin,
		stdout:     stdout,
		stderr:     stderrBuf,
		pending:    make(map[int64]chan rpcResult),
		readerDone: make(chan struct{}),
		waitDone:   make(chan struct{}),
	}

	go t.readLoop(bufio.NewReader(stdout))
	go func() {
		<-t.readerDone
		_ = cmd.Wait()
		close(t.waitDone)
	}()

	return t, nil
}

// mergeEnv joins a filtered inheritance with explicit per-server overrides;
// only the overrides may re-add a provider credential deliberately.
func mergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		key, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, exists := overrides[key]; exists {
				continue
			}
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

// maxStdioMessage caps one message from a stdio server, framed or line-delimited:
// a server that announces or emits more than this is not read into memory whole;
// the connection is failed instead.
const maxStdioMessage = 16 << 20

var errStdioMessageTooLarge = fmt.Errorf("mcp message exceeds %d bytes", maxStdioMessage)

// readBoundedLine reads one line as ReadString does, data before the error included,
// but refuses more than maxStdioMessage bytes plus the newline that ends the line,
// instead of collecting a line that never ends.
func readBoundedLine(r *bufio.Reader) (string, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxStdioMessage+1 {
			return "", errStdioMessageTooLarge
		}
		if err == nil {
			return string(line), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return string(line), err
	}
}

func (t *stdioTransport) readLoop(r *bufio.Reader) {
	defer close(t.readerDone)
	for {
		line, err := readBoundedLine(r)
		if len(line) > 0 {
			if perr := t.processLine(r, line); perr != nil {
				t.failPending(perr)
				return
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				t.failPending(errors.New("mcp server closed stdout"))
			} else {
				t.failPending(fmt.Errorf("read mcp stdout: %w", err))
			}
			return
		}
	}
}

func (t *stdioTransport) processLine(r *bufio.Reader, line string) error {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return nil
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "content-length:") || strings.HasPrefix(lower, "content-type:") {
		contentLength := -1
		if n, ok := parseContentLength(trimmed); ok {
			contentLength = n
		}
		for {
			hdr, err := readBoundedLine(r)
			if len(hdr) > 0 {
				ht := strings.TrimSpace(hdr)
				if ht == "" {
					break
				}
				if n, ok := parseContentLength(ht); ok {
					contentLength = n
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					return fmt.Errorf("incomplete lsp header: %w", err)
				}
				return fmt.Errorf("read lsp header: %w", err)
			}
		}
		if contentLength < 0 {
			return nil
		}
		// The announced length is checked before anything is allocated for it.
		if contentLength > maxStdioMessage {
			return fmt.Errorf("content-length %d: %w", contentLength, errStdioMessageTooLarge)
		}
		body := make([]byte, contentLength)
		if _, err := io.ReadFull(r, body); err != nil {
			return fmt.Errorf("read lsp body: %w", err)
		}
		t.handlePayload(body)
		return nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		t.handlePayload([]byte(trimmed))
	}
	return nil
}

func parseContentLength(line string) (int, bool) {
	colon := strings.IndexByte(line, ':')
	if colon < 0 {
		return 0, false
	}
	if !strings.EqualFold(strings.TrimSpace(line[:colon]), "content-length") {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[colon+1:]))
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func (t *stdioTransport) handlePayload(data []byte) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return
	}
	if trimmed[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			return
		}
		for _, item := range batch {
			t.handleMessage(item)
		}
		return
	}
	t.handleMessage(trimmed)
}

func (t *stdioTransport) handleMessage(data []byte) {
	var msg rpcMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}
	if msg.Method != "" {
		if len(msg.ID) > 0 && !isNullRaw(msg.ID) {
			t.respondServerRequest(&msg)
		}
		return
	}
	id, ok := parseRPCID(msg.ID)
	if !ok {
		return
	}
	res := rpcResult{result: msg.Result}
	if msg.Error != nil {
		res.err = msg.Error
	}
	t.mu.Lock()
	ch, exists := t.pending[id]
	if exists {
		delete(t.pending, id)
	}
	t.mu.Unlock()
	if exists {
		ch <- res
	}
}

func (t *stdioTransport) respondServerRequest(msg *rpcMessage) {
	var payload any
	if msg.Method == "ping" {
		payload = map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"result":  map[string]any{},
		}
	} else {
		payload = map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"error": map[string]any{
				"code":    -32601,
				"message": "Method not found",
			},
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_ = t.writeLine(data)
}

func isNullRaw(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func parseRPCID(raw json.RawMessage) (int64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false
	}
	var num json.Number
	if err := json.Unmarshal(trimmed, &num); err == nil {
		if id, err := strconv.ParseInt(num.String(), 10, 64); err == nil {
			return id, true
		}
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		if id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			return id, true
		}
	}
	return 0, false
}

func (t *stdioTransport) writeLine(data []byte) error {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	return t.writeLocked(data)
}
func (t *stdioTransport) writeLocked(data []byte) error {
	buf := make([]byte, 0, len(data)+1)
	buf = append(buf, data...)
	buf = append(buf, '\n')
	_, err := t.stdin.Write(buf)
	return err
}

func (t *stdioTransport) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, errors.New("mcp client closed")
	}
	t.nextID++
	id := t.nextID
	ch := make(chan rpcResult, 1)
	t.pending[id] = ch
	t.mu.Unlock()

	data, err := marshalRPC(id, method, params)
	if err != nil {
		t.removePending(id)
		return nil, err
	}
	if err := t.writeContext(ctx, data); err != nil {
		t.removePending(id)
		return nil, fmt.Errorf("write mcp request %s: %w", method, err)
	}

	select {
	case <-ctx.Done():
		t.removePending(id)
		return nil, ctx.Err()
	case res := <-ch:
		if res.err != nil {
			return nil, res.err
		}
		return res.result, nil
	}
}

func (t *stdioTransport) notify(ctx context.Context, method string, params any) error {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return errors.New("mcp client closed")
	}
	data, err := marshalRPC(0, method, params)
	if err != nil {
		return err
	}
	if err := t.writeContext(ctx, data); err != nil {
		return fmt.Errorf("write mcp notification %s: %w", method, err)
	}
	return nil
}

func (t *stdioTransport) removePending(id int64) {
	t.mu.Lock()
	delete(t.pending, id)
	t.mu.Unlock()
}

func (t *stdioTransport) failPending(err error) {
	t.mu.Lock()
	t.closed = true
	pending := t.pending
	t.pending = make(map[int64]chan rpcResult)
	t.mu.Unlock()
	for _, ch := range pending {
		ch <- rpcResult{err: err}
	}
}

func (c *Client) ListTools(ctx context.Context) ([]MCPToolInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var out []MCPToolInfo
	cursor := ""
	seen := make(map[string]bool)
	for page := 0; page < 1000; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.transport.request(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var res struct {
			Tools      []MCPToolInfo `json:"tools"`
			NextCursor string        `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, fmt.Errorf("parse tools/list result: %w", err)
		}
		for _, t := range res.Tools {
			schema := bytes.TrimSpace(t.InputSchema)
			if len(schema) == 0 || bytes.Equal(schema, []byte("null")) {
				t.InputSchema = json.RawMessage(defaultInputSchema)
			}
			out = append(out, t)
		}
		if res.NextCursor == "" || seen[res.NextCursor] {
			break
		}
		seen[res.NextCursor] = true
		cursor = res.NextCursor
	}
	return out, nil
}

func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (tools.RichOutput, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, c.toolTimeout(name))
	defer cancel()
	argsObj := json.RawMessage(`{}`)
	trimmedArgs := bytes.TrimSpace(args)
	if len(trimmedArgs) > 0 && !bytes.Equal(trimmedArgs, []byte("null")) {
		argsObj = trimmedArgs
	}
	raw, err := c.transport.request(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": argsObj,
	})
	if err != nil {
		return tools.RichOutput{}, false, err
	}

	var res struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MimeType string `json:"mimeType"`
			Resource *struct {
				URI      string `json:"uri"`
				MimeType string `json:"mimeType"`
				Text     string `json:"text"`
				Blob     string `json:"blob"`
			} `json:"resource"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return tools.RichOutput{}, false, fmt.Errorf("parse tools/call result: %w", err)
	}

	var parts []string
	var images []tools.ImageAttachment
	for _, item := range res.Content {
		switch item.Type {
		case "text":
			parts = append(parts, item.Text)
		case "image":
			mime := item.MimeType
			if mime == "" {
				mime = "application/octet-stream"
			}
			images = append(images, tools.ImageAttachment{
				MIMEType:   mime,
				Base64Data: item.Data,
			})
			parts = append(parts, fmt.Sprintf("[image: %s, %d bytes]", mime, base64ByteLen(item.Data)))
		case "resource":
			if item.Resource != nil {
				parts = append(parts, formatResource(item.Resource.URI, item.Resource.Text, item.Resource.Blob))
			}
		}
	}

	out := tools.RichOutput{
		Text:   strings.Join(parts, "\n"),
		Images: images,
	}
	return out, res.IsError, nil
}

func formatResource(uri, text, blob string) string {
	if text != "" {
		return fmt.Sprintf("[resource: %s]\n%s", uri, text)
	}
	if blob != "" {
		return fmt.Sprintf("[resource: %s, blob: %d bytes]", uri, base64ByteLen(blob))
	}
	return fmt.Sprintf("[resource: %s]", uri)
}

func base64ByteLen(data string) int {
	if decoded, err := base64.StdEncoding.DecodeString(data); err == nil {
		return len(decoded)
	}
	return base64.StdEncoding.DecodedLen(len(data))
}

func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		if c.transport != nil {
			c.closeErr = c.transport.close()
		}
	})
	return c.closeErr
}

func (t *stdioTransport) close() error {
	_ = t.stdin.Close()
	defer t.stdout.Close()
	defer t.failPending(errors.New("mcp client closed"))
	select {
	case <-t.waitDone:
		return nil
	case <-time.After(closeGracePeriod):
		_ = osport.Kill(t.cmd.Process.Pid)
	}
	select {
	case <-t.waitDone:
		return nil
	case <-time.After(killWaitTimeout):
		return errors.New("timed out waiting for mcp server to exit")
	}
}

func (c *Client) toolTimeout(name string) time.Duration {
	raw := strings.TrimSpace(os.Getenv("LYON_MCP_TOOL_TIMEOUT"))
	if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= 3600 {
		return time.Duration(n) * time.Second
	}
	if d, err := time.ParseDuration(raw); err == nil && d >= time.Second && d <= time.Hour {
		return d
	}
	if c.toolTimeoutSecs > 0 {
		return time.Duration(c.toolTimeoutSecs) * time.Second
	}
	name = strings.ToLower(name)
	for _, word := range []string{"image", "video", "audio", "render", "generate"} {
		if strings.Contains(name, word) {
			return 300 * time.Second
		}
	}
	return 120 * time.Second
}

// A server that stops reading can block the pipe before we start waiting for a reply.
func (t *stdioTransport) writeContext(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		t.writeMu.Lock()
		defer t.writeMu.Unlock()
		if err := ctx.Err(); err != nil {
			done <- err
			return
		}
		done <- t.writeLocked(data)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
