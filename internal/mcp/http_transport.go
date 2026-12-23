package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
)

const maxHTTPResponse = 16 << 20

type httpTransport struct {
	client  http.Client
	url     string
	headers http.Header

	mu      sync.Mutex
	nextID  int64
	session string
	sse     bool
	closed  bool
}

func validateMCPURL(u *url.URL) error {
	host := strings.TrimSuffix(u.Hostname(), ".")
	if host == "" {
		return errors.New("MCP URL requires a hostname")
	}
	ip := net.ParseIP(host)
	loopback := strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback())
	if u.Scheme == "https" || (u.Scheme == "http" && loopback) {
		return nil
	}
	return errors.New("MCP URL must use HTTPS or loopback HTTP")
}

func newHTTPTransport(cfg config.MCPServerConfig) (*httpTransport, error) {
	return newHTTPTransportWithOptions(cfg, StartOptions{})
}

func newHTTPTransportWithOptions(cfg config.MCPServerConfig, opts StartOptions) (*httpTransport, error) {
	if err := opts.checkTrust(); err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}
	u, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil {
		return nil, errors.New("invalid MCP URL")
	}
	if err := validateMCPURL(u); err != nil {
		return nil, err
	}
	var rt http.RoundTripper
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		rt = dt.Clone()
	}
	h := &httpTransport{
		client:  http.Client{Transport: rt},
		url:     u.String(),
		headers: make(http.Header),
	}
	h.client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many MCP redirects")
		}
		if err := validateMCPURL(req.URL); err != nil {
			return err
		}
		if req.URL.Scheme != u.Scheme || !strings.EqualFold(req.URL.Host, u.Host) {
			for key := range h.headers {
				req.Header.Del(key)
			}
			req.Header.Del("Mcp-Session-Id")
		}
		return nil
	}
	for k, v := range cfg.Headers {
		key := http.CanonicalHeaderKey(strings.TrimSpace(k))
		switch key {
		case "", "Content-Type", "Accept", "Mcp-Session-Id":
			continue
		}
		h.headers.Set(key, v)
	}
	if name := strings.TrimSpace(cfg.BearerEnv); name != "" {
		token := strings.TrimSpace(os.Getenv(name))
		if token == "" {
			return nil, fmt.Errorf("bearer_env variable %q is unset or empty", name)
		}
		h.headers.Set("Authorization", "Bearer "+token)
	}
	return h, nil
}

func (h *httpTransport) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return h.post(ctx, method, params, true)
}

func (h *httpTransport) notify(ctx context.Context, method string, params any) error {
	_, err := h.post(ctx, method, params, false)
	return err
}

func (h *httpTransport) post(ctx context.Context, method string, params any, expectReply bool) (json.RawMessage, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, errors.New("mcp client closed")
	}
	var id int64
	if expectReply {
		h.nextID++
		id = h.nextID
	}
	session := h.session
	h.mu.Unlock()

	data, err := marshalRPC(id, method, params)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header = h.headers.Clone()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("MCP %s: %w", method, err)
	}
	defer resp.Body.Close()
	if err := checkHTTPStatus(method, resp.StatusCode); err != nil {
		return nil, err
	}
	mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	if strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream") {
		h.mu.Lock()
		h.sse = true
		h.mu.Unlock()
	}
	if session := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); session != "" {
		h.mu.Lock()
		h.session = session
		h.mu.Unlock()
	}
	if !expectReply {
		return nil, nil
	}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil, fmt.Errorf("MCP %s: HTTP %d without a JSON-RPC response", method, resp.StatusCode)
	}
	result, err := readHTTPResponse(resp, id)
	var rpcErr *rpcError
	if errors.As(err, &rpcErr) {
		if auth := h.headers.Get("Authorization"); auth != "" {
			rpcErr.Message = strings.ReplaceAll(rpcErr.Message, auth, "[redacted]")
			if token := strings.TrimPrefix(auth, "Bearer "); token != "" && token != auth {
				rpcErr.Message = strings.ReplaceAll(rpcErr.Message, token, "[redacted]")
			}
		}
	}
	return result, err
}

func checkHTTPStatus(method string, code int) error {
	if code < 200 || code >= 300 {
		return fmt.Errorf("MCP %s: HTTP %d %s", method, code, http.StatusText(code))
	}
	return nil
}

func readHTTPResponse(resp *http.Response, id int64) (json.RawMessage, error) {
	body := &io.LimitedReader{R: resp.Body, N: maxHTTPResponse + 1}
	mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	if strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream") {
		return readSSE(body, id)
	}
	data, err := io.ReadAll(body)
	if body.N == 0 {
		return nil, errResponseTooLarge
	}
	if err != nil {
		return nil, err
	}
	result, matched, err := matchResponse(data, id)
	if err != nil {
		return nil, err
	}
	if !matched {
		return nil, fmt.Errorf("missing JSON-RPC response for id %d", id)
	}
	return result, nil
}

var errResponseTooLarge = errors.New("MCP response exceeds 16 MiB")

func scanSSELines() bufio.SplitFunc {
	// Scanner retains the unfinished line across reads, even when its buffer grows.
	offset := 0
	return func(data []byte, atEOF bool) (int, []byte, error) {
		i := bytes.IndexAny(data[offset:], "\r\n")
		if i < 0 {
			if atEOF && len(data) > 0 {
				offset = 0
				return len(data), data, nil
			}
			offset = len(data)
			return 0, nil, nil
		}
		i += offset
		n := i + 1
		if data[i] == '\r' {
			if n == len(data) && !atEOF {
				offset = i // Recheck the CR in case the next read starts with LF.
				return 0, nil, nil
			}
			if n < len(data) && data[n] == '\n' {
				n++
			}
		}
		offset = 0
		return n, data[:i], nil
	}
}

func readSSE(body *io.LimitedReader, id int64) (json.RawMessage, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), maxHTTPResponse+1)
	scanner.Split(scanSSELines())
	var data bytes.Buffer
	var eventType string
	var hasData bool
	for {
		ok := scanner.Scan()
		if body.N == 0 {
			return nil, errResponseTooLarge
		}
		if err := scanner.Err(); err != nil {
			return nil, err
		}
		if line := strings.TrimPrefix(scanner.Text(), "\ufeff"); ok && line != "" {
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				eventType = value
			case "data":
				data.WriteString(value)
				data.WriteByte('\n')
				hasData = true
			}
			continue
		}
		if hasData && (eventType == "" || eventType == "message") {
			frame := bytes.TrimSpace(data.Bytes())
			if len(frame) != 0 && !bytes.Equal(frame, []byte("[DONE]")) {
				if result, matched, err := matchResponse(frame, id); matched || err != nil {
					return result, err
				}
			}
		}
		if !ok {
			return nil, fmt.Errorf("SSE ended without a JSON-RPC response for id %d", id)
		}
		data.Reset()
		eventType = ""
		hasData = false
	}
}

func matchResponse(data []byte, id int64) (json.RawMessage, bool, error) {
	data = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(data), []byte("\ufeff")))
	if len(data) == 0 {
		return nil, false, errors.New("empty JSON-RPC response")
	}
	if data[0] != '[' {
		var msg rpcMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, false, err
		}
		return msg.responseFor(id)
	}
	if !json.Valid(data) {
		return nil, false, errors.New("invalid JSON-RPC batch")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	_, _ = dec.Token()
	for dec.More() {
		var item rpcMessage
		if err := dec.Decode(&item); err != nil {
			return nil, false, err
		}
		if result, matched, err := item.responseFor(id); matched || err != nil {
			return result, matched, err
		}
	}
	return nil, false, nil
}

func (msg *rpcMessage) responseFor(id int64) (json.RawMessage, bool, error) {
	if got, ok := parseRPCID(msg.ID); !ok || got != id || msg.Method != "" {
		return nil, false, nil
	}
	if msg.Error != nil {
		return nil, true, msg.Error
	}
	return msg.Result, true, nil
}

func (h *httpTransport) close() error {
	defer h.client.CloseIdleConnections()
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	session := h.session
	h.mu.Unlock()
	if session == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, h.url, nil)
	if err != nil {
		return err
	}
	req.Header = h.headers.Clone()
	req.Header.Set("Mcp-Session-Id", session)
	resp, err := h.client.Do(req)
	if err != nil {
		return nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return nil
	default:
		return checkHTTPStatus("DELETE", resp.StatusCode)
	}
}
