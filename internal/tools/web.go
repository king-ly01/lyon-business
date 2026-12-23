package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/king-ly01/lyon-business/internal/permissions"
)

type WebFetchTool struct {
	AllowInsecureHTTPForTest bool
	AllowPrivateForTest      bool
}

func (t *WebFetchTool) Name() string                       { return "web_fetch" }
func (t *WebFetchTool) Capability() permissions.Capability { return permissions.CapWeb }
func (t *WebFetchTool) Description() string {
	return "Fetch a public HTTPS URL and return extracted plain text (blocks loopback/private/link-local SSRF targets)."
}
func (t *WebFetchTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"url": {"type": "string", "description": "HTTPS URL to fetch."},
			"max_chars": {"type": "integer", "description": "Max characters to return (default 12000)."}
		},
		"required": ["url"]
	}`)
}

func (t *WebFetchTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		URL      string `json:"url"`
		MaxChars int    `json:"max_chars"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	u, err := url.Parse(strings.TrimSpace(args.URL))
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "https" && !(t.AllowInsecureHTTPForTest && u.Scheme == "http") {
		return "", errors.New("only https:// URLs are allowed")
	}
	if u.Hostname() == "" {
		return "", errors.New("URL host is required")
	}
	if !t.AllowPrivateForTest {
		if err := checkHostSafe(ctx, u.Hostname()); err != nil {
			return "", err
		}
	}

	maxChars := args.MaxChars
	if maxChars <= 0 || maxChars > 50000 {
		maxChars = 12000
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if !t.AllowPrivateForTest {
				if err := checkHostSafe(dctx, host); err != nil {
					return nil, err
				}
			}
			return dialer.DialContext(dctx, network, addr)
		},
	}
	client := &http.Client{
		Timeout:   20 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "https" && !(t.AllowInsecureHTTPForTest && req.URL.Scheme == "http") {
				return errors.New("redirect to non-https URL blocked")
			}
			if !t.AllowPrivateForTest {
				return checkHostSafe(req.Context(), req.URL.Hostname())
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Lyon Business/0.19.0")
	req.Header.Set("Accept", "text/html, text/plain, application/json;q=0.9")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, u.Host)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return "", err
	}

	text := string(body)
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "html") || strings.Contains(strings.ToLower(text[:minInt(len(text), 256)]), "<html") {
		text = extractHTMLText(text)
	}
	text = strings.TrimSpace(text)
	runes := []rune(text)
	if len(runes) > maxChars {
		text = string(runes[:maxChars]) + "\n... (truncated)"
	}
	return text, nil
}

func checkHostSafe(ctx context.Context, host string) error {
	lower := strings.ToLower(strings.TrimSpace(host))
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".local") {
		return fmt.Errorf("SSRF blocked: host %q is local", host)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if isBlockedIP(addr) {
			return fmt.Errorf("SSRF blocked: IP %s is private/loopback/reserved", addr)
		}
		return nil
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return fmt.Errorf("resolve host %q: %w", host, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("no IP addresses resolved for %q", host)
	}
	for _, ip := range ips {
		if isBlockedIP(ip) {
			return fmt.Errorf("SSRF blocked: host %q resolved to blocked IP %s", host, ip)
		}
	}
	return nil
}

func isBlockedIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	// Block CGNAT 100.64.0.0/10 and cloud metadata 169.254.169.254
	cgnat := netip.MustParsePrefix("100.64.0.0/10")
	if cgnat.Contains(ip) {
		return true
	}
	return false
}

var (
	reScript = regexp.MustCompile(`(?is)<(script|style|noscript)[^>]*>.*?</(script|style|noscript)>`)
	reTags   = regexp.MustCompile(`(?s)<[^>]+>`)
	reSpaces = regexp.MustCompile(`[ \t\f\v]+`)
	reLines  = regexp.MustCompile(`\n{3,}`)
)

func extractHTMLText(raw string) string {
	s := reScript.ReplaceAllString(raw, " ")
	s = reTags.ReplaceAllString(s, "\n")
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	var cleaned []string
	for _, l := range lines {
		l = strings.TrimSpace(reSpaces.ReplaceAllString(l, " "))
		if l != "" {
			cleaned = append(cleaned, l)
		}
	}
	out := strings.Join(cleaned, "\n")
	return reLines.ReplaceAllString(out, "\n\n")
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
