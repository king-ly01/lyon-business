package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/king-ly01/lyon-business/internal/permissions"
)

type SearchResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet,omitempty"`
}

type WebSearchTool struct {
	TavilyEndpoint      string
	BraveEndpoint       string
	SearxngEndpoint     string
	DuckDuckGoEndpoint  string
	WikipediaEndpoint   string
	SourceTimeout       time.Duration
	AllowPrivateForTest bool
}

func (t *WebSearchTool) Name() string                       { return "web_search" }
func (t *WebSearchTool) Capability() permissions.Capability { return permissions.CapWeb }
func (t *WebSearchTool) Description() string {
	return "Search the web with automatic multi-source fallback and return structured titles, URLs, and snippets."
}
func (t *WebSearchTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"query": {"type": "string", "description": "Search query keywords."},
			"max_results": {"type": "integer", "description": "Maximum results to return (default 5, max 10)."}
		},
		"required": ["query"]
	}`)
}

func (t *WebSearchTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		Query      string `json:"query"`
		MaxResults int    `json:"max_results"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return "", errors.New("query cannot be empty")
	}
	limit := args.MaxResults
	if limit <= 0 {
		limit = 5
	}
	if limit > 10 {
		limit = 10
	}
	perSourceTimeout := t.SourceTimeout
	if perSourceTimeout <= 0 {
		perSourceTimeout = 4 * time.Second
	}

	type source struct {
		name string
		fn   func(context.Context, string, int) ([]SearchResult, error)
	}
	var sources []source
	ctx, stop := context.WithTimeout(ctx, 8*time.Second)
	defer stop()
	site := ""
	if fields := strings.Fields(query); strings.HasPrefix(fields[0], "site:") {
		site = strings.ToLower(strings.TrimPrefix(fields[0], "site:"))
		if !regexp.MustCompile("^[a-z0-9][a-z0-9.-]*[.][a-z]{2,}$").MatchString(site) {
			return "", errors.New("invalid site domain")
		}
		sources = append(sources, source{name: "site", fn: func(c context.Context, q string, n int) ([]SearchResult, error) {
			return t.siteLinks(c, site, fields[1:], n)
		}})
	}

	if key := strings.TrimSpace(os.Getenv("TAVILY_API_KEY")); key != "" {
		sources = append(sources, source{
			name: "tavily",
			fn: func(sctx context.Context, q string, n int) ([]SearchResult, error) {
				return t.searchTavily(sctx, key, q, n)
			},
		})
	}
	if key := strings.TrimSpace(os.Getenv("BRAVE_API_KEY")); key != "" {
		sources = append(sources, source{
			name: "brave",
			fn: func(sctx context.Context, q string, n int) ([]SearchResult, error) {
				return t.searchBrave(sctx, key, q, n)
			},
		})
	}
	if sx := firstNonEmpty(t.SearxngEndpoint, os.Getenv("SEARXNG_URL")); sx != "" {
		sources = append(sources, source{
			name: "searxng",
			fn: func(sctx context.Context, q string, n int) ([]SearchResult, error) {
				return t.searchSearxng(sctx, sx, q, n)
			},
		})
	}
	sources = append(sources,
		source{
			name: "duckduckgo",
			fn:   t.searchDuckDuckGo,
		},
		source{
			name: "wikipedia",
			fn:   t.searchWikipedia,
		},
	)

	var errs []string
	for _, src := range sources {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		sctx, cancel := context.WithTimeout(ctx, perSourceTimeout)
		results, err := src.fn(sctx, query, limit)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", src.name, err))
			continue
		}
		if site != "" {
			filtered := results[:0]
			for _, r := range results {
				if u, e := url.Parse(r.URL); e == nil && u.Scheme == "https" && strings.EqualFold(u.Host, site) && u.User == nil {
					filtered = append(filtered, r)
				}
			}
			results = filtered
		}
		if len(results) == 0 {
			errs = append(errs, fmt.Sprintf("%s: no results", src.name))
			continue
		}
		if len(results) > limit {
			results = results[:limit]
		}
		return formatSearchResults(src.name, query, results), nil
	}

	return "", fmt.Errorf("all web search sources failed (%s)", strings.Join(errs, "; "))
}

func formatSearchResults(source, query string, results []SearchResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Search results for %q [source: %s]:\n", query, source)
	for i, r := range results {
		fmt.Fprintf(&b, "%d. %s\n   URL: %s\n", i+1, strings.TrimSpace(r.Title), strings.TrimSpace(r.URL))
		if snip := strings.TrimSpace(r.Snippet); snip != "" {
			fmt.Fprintf(&b, "   Snippet: %s\n", snip)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func (t *WebSearchTool) httpClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if !t.AllowPrivateForTest {
				if req.URL.Scheme != "https" {
					return errors.New("redirect to non-https URL blocked")
				}
				return checkHostSafe(req.Context(), req.URL.Hostname())
			}
			return nil
		},
	}
}

func (t *WebSearchTool) validateEndpoint(ctx context.Context, rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid endpoint URL: %w", err)
	}
	if !t.AllowPrivateForTest {
		if u.Scheme != "https" {
			return errors.New("only https:// endpoints are allowed")
		}
		if err := checkHostSafe(ctx, u.Hostname()); err != nil {
			return err
		}
	}
	return nil
}

func (t *WebSearchTool) searchTavily(ctx context.Context, apiKey, query string, maxResults int) ([]SearchResult, error) {
	endpoint := firstNonEmpty(t.TavilyEndpoint, "https://api.tavily.com/search")
	if err := t.validateEndpoint(ctx, endpoint); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(map[string]any{
		"api_key":     apiKey,
		"query":       query,
		"max_results": maxResults,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Lyon Business/0.19.0")

	resp, err := t.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var out struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&out); err != nil {
		return nil, err
	}
	results := make([]SearchResult, 0, len(out.Results))
	for _, r := range out.Results {
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		results = append(results, SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Content})
	}
	return results, nil
}

func (t *WebSearchTool) searchBrave(ctx context.Context, apiKey, query string, maxResults int) ([]SearchResult, error) {
	base := firstNonEmpty(t.BraveEndpoint, "https://api.search.brave.com/res/v1/web/search")
	if err := t.validateEndpoint(ctx, base); err != nil {
		return nil, err
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("q", query)
	q.Set("count", strconv.Itoa(maxResults))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", apiKey)
	req.Header.Set("User-Agent", "Lyon Business/0.19.0")

	resp, err := t.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var out struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&out); err != nil {
		return nil, err
	}
	results := make([]SearchResult, 0, len(out.Web.Results))
	for _, r := range out.Web.Results {
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		results = append(results, SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Description})
	}
	return results, nil
}

func (t *WebSearchTool) searchSearxng(ctx context.Context, base, query string, maxResults int) ([]SearchResult, error) {
	if err := t.validateEndpoint(ctx, base); err != nil {
		return nil, err
	}
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(base), "/"))
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(u.Path, "/search") {
		u.Path = strings.TrimRight(u.Path, "/") + "/search"
	}
	q := u.Query()
	q.Set("q", query)
	q.Set("format", "json")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Lyon Business/0.19.0")

	resp, err := t.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var out struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&out); err != nil {
		return nil, err
	}
	results := make([]SearchResult, 0, len(out.Results))
	for _, r := range out.Results {
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		results = append(results, SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Content})
		if len(results) >= maxResults {
			break
		}
	}
	return results, nil
}

func (t *WebSearchTool) searchDuckDuckGo(ctx context.Context, query string, maxResults int) ([]SearchResult, error) {
	base := firstNonEmpty(t.DuckDuckGoEndpoint, "https://html.duckduckgo.com/html/")
	if err := t.validateEndpoint(ctx, base); err != nil {
		return nil, err
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("q", query)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) Lyon Business/0.19.0")
	req.Header.Set("Accept", "text/html")

	resp, err := t.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, err
	}
	return parseDuckDuckGoHTML(string(body), maxResults), nil
}

var (
	reDDGLink    = regexp.MustCompile(`(?is)<a[^>]*class="[^"]*result__a[^"]*"[^>]*href="([^"]+)"[^>]*>(.*?)</a>`)
	reDDGSnippet = regexp.MustCompile(`(?is)<a[^>]*class="[^"]*result__snippet[^"]*"[^>]*>(.*?)</a>|<div[^>]*class="[^"]*result__snippet[^"]*"[^>]*>(.*?)</div>`)
)

func parseDuckDuckGoHTML(raw string, maxResults int) []SearchResult {
	links := reDDGLink.FindAllStringSubmatchIndex(raw, -1)
	if len(links) == 0 {
		return nil
	}
	results := make([]SearchResult, 0, minInt(len(links), maxResults))
	for i, loc := range links {
		href := html.UnescapeString(raw[loc[2]:loc[3]])
		target := decodeDuckDuckGoURL(href)
		if target == "" {
			continue
		}
		title := collapseInlineHTML(raw[loc[4]:loc[5]])
		if title == "" {
			title = target
		}
		windowEnd := len(raw)
		if i+1 < len(links) {
			windowEnd = links[i+1][0]
		}
		snippet := ""
		if sm := reDDGSnippet.FindStringSubmatch(raw[loc[1]:windowEnd]); len(sm) >= 3 {
			snipRaw := sm[1]
			if snipRaw == "" {
				snipRaw = sm[2]
			}
			snippet = collapseInlineHTML(snipRaw)
		}
		results = append(results, SearchResult{Title: title, URL: target, Snippet: snippet})
		if len(results) >= maxResults {
			break
		}
	}
	return results
}

func decodeDuckDuckGoURL(href string) string {
	href = strings.TrimSpace(href)
	if strings.HasPrefix(href, "//") {
		href = "https:" + href
	}
	u, err := url.Parse(href)
	if err == nil {
		if uddg := u.Query().Get("uddg"); uddg != "" {
			return uddg
		}
	}
	if strings.HasPrefix(href, "http://") || strings.HasPrefix(href, "https://") {
		return href
	}
	return ""
}

func collapseInlineHTML(s string) string {
	s = reTags.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}

func (t *WebSearchTool) searchWikipedia(ctx context.Context, query string, maxResults int) ([]SearchResult, error) {
	base := firstNonEmpty(t.WikipediaEndpoint, "https://en.wikipedia.org/w/api.php")
	if err := t.validateEndpoint(ctx, base); err != nil {
		return nil, err
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("action", "opensearch")
	q.Set("search", query)
	q.Set("limit", strconv.Itoa(maxResults))
	q.Set("namespace", "0")
	q.Set("format", "json")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Lyon Business/0.19.0")

	resp, err := t.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var rawTuple []json.RawMessage
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&rawTuple); err != nil {
		return nil, err
	}
	if len(rawTuple) < 4 {
		return nil, nil
	}
	var titles, snippets, urls []string
	_ = json.Unmarshal(rawTuple[1], &titles)
	_ = json.Unmarshal(rawTuple[2], &snippets)
	_ = json.Unmarshal(rawTuple[3], &urls)

	var results []SearchResult
	for i := 0; i < len(urls) && i < maxResults; i++ {
		if strings.TrimSpace(urls[i]) == "" {
			continue
		}
		title := urls[i]
		if i < len(titles) && strings.TrimSpace(titles[i]) != "" {
			title = titles[i]
		}
		snip := ""
		if i < len(snippets) {
			snip = snippets[i]
		}
		results = append(results, SearchResult{Title: title, URL: urls[i], Snippet: snip})
	}
	return results, nil
}

var siteLink = regexp.MustCompile(`(?is)<a\s+[^>]*?\bhref=["']([^"']+)["'][^>]*>(.*?)</a>`)

func (t *WebSearchTool) siteLinks(ctx context.Context, host string, terms []string, limit int) ([]SearchResult, error) {
	base := &url.URL{Scheme: "https", Host: host, Path: "/"}
	if err := t.validateEndpoint(ctx, base.String()); err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if isBlockedIP(ip) {
			return nil, errors.New("blocked site address")
		}
	}
	if len(ips) == 0 {
		return nil, errors.New("site address unavailable")
	}
	tr := &http.Transport{DialContext: func(c context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(c, network, net.JoinHostPort(ips[0].String(), "443"))
	}}
	defer tr.CloseIdleConnections()
	client := http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, "GET", base.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("site returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return nil, err
	}
	return parseSiteLinks(base, string(body), terms, limit), nil
}

func parseSiteLinks(base *url.URL, page string, terms []string, limit int) []SearchResult {
	var results []SearchResult
	seen := map[string]bool{}
	for _, m := range siteLink.FindAllStringSubmatch(reScript.ReplaceAllString(page, ""), -1) {
		u, err := base.Parse(html.UnescapeString(m[1]))
		if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, base.Host) || u.User != nil || seen[u.String()] {
			continue
		}
		title := collapseInlineHTML(m[2])
		if title == "" {
			continue
		}
		match := true
		for _, term := range terms {
			if !strings.Contains(strings.ToLower(title+" "+u.Path), strings.ToLower(term)) {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		seen[u.String()] = true
		results = append(results, SearchResult{Title: title, URL: u.String()})
		if len(results) >= limit {
			break
		}
	}
	return results
}
