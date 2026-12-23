package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"unicode/utf8"
)

// identity is the resolved provider identity of one request: everything a
// route and its replay binding are built from.
type identity struct {
	api     API
	root    endpointRoot
	model   string
	version string
	region  string
	auth    string
	key     string
	profile string
}

// source is the replay binding: a hash of the identity without the
// credential itself.
func (id *identity) source() string {
	return replaySource(id.api, id.root.lower(), id.model, id.version, id.region, id.auth, id.key, id.profile)
}

// Native reports whether api is a provider's own protocol rather than an
// OpenAI-compatible wire. Those routes share the strict projection, the
// source-bound replay and the native model-cache scope.
func (a API) Native() bool {
	switch a {
	case APIAnthropic, APIGemini, APIOllama, APIBedrock:
		return true
	}
	return false
}

// nativeScopePrefix marks a model-cache and probe scope bound to a native
// listing; the legacy auth- scopes stay with the OpenAI-compatible wires.
const nativeScopePrefix = "native-"

// NativeScope is the model-cache and probe scope of a native listing: the
// fields the replay binds minus the model, so profiles that differ only in
// model share one inventory while a change of endpoint, version, region,
// auth mode or credential starts another. The root is hashed as the route
// would see it and nothing of the credential is kept.
func NativeScope(api API, baseURL string, o Options, credential string) string {
	root := strings.TrimSpace(baseURL)
	if u, err := parseEndpointURL(root); err == nil {
		root = splitRoot(u).lower()
	}
	h := sha256.New()
	for i, field := range []string{string(api), root, strings.TrimSpace(o.APIVersion), strings.ToLower(strings.TrimSpace(o.AWSRegion)), o.AuthMode, credentialScope(credential)} {
		if i > 0 {
			h.Write([]byte{0})
		}
		h.Write([]byte(field))
	}
	return nativeScopePrefix + hex.EncodeToString(h.Sum(nil))
}

// nativeAdapter is what one native protocol contributes: its route, its
// body encoder, its stream decoder and its model listing.
type nativeAdapter struct {
	route  func(c *Client, req ChatRequest) (Route, *identity, error)
	encode func(c *Client, id *identity, h *history, req ChatRequest) ([]byte, error)
	decode func(st *nativeStream, resp *http.Response, emit func(StreamEvent)) (*ChatResponse, error)
	list   func(c *Client, ctx context.Context) ([]ModelInfo, error)
}

var nativeAdapters = map[API]*nativeAdapter{
	APIAnthropic: anthropicAdapter,
	APIGemini:    geminiAdapter,
	APIOllama:    ollamaAdapter,
	APIBedrock:   bedrockAdapter,
}

// errMissingCredential is the fixed text for a native route configured
// without the key it requires.
var errMissingCredential = errors.New("this API protocol requires an API key")

// streamNative prepares one request for a native protocol and sends it
// through the shared retry pipeline. The route, body and history are built
// once; every attempt posts the same bytes and decodes with fresh state.
func (c *Client) streamNative(ctx context.Context, req ChatRequest, api API, onEvent func(StreamEvent), progress func(StreamProgress)) (*ChatResponse, error) {
	ad := nativeAdapters[api]
	if ad == nil {
		return nil, errNoNativeRoute
	}
	route, id, err := ad.route(c, req)
	if err != nil {
		return nil, err
	}
	source := id.source()
	if err := c.rejectReflected(id.model, route.URL); err != nil {
		return nil, err
	}
	h, err := buildHistory(req.Messages, source, api)
	if err != nil {
		return nil, err
	}
	body, err := ad.encode(c, id, h, req)
	if err != nil {
		return nil, err
	}
	prepared := Prepared{Route: route, Body: body}
	reasoning := c.ReasoningSource(req.Model)
	return c.doStreamWithRetry(ctx, func() (*http.Request, error) {
		return prepared.newAttempt(ctx)
	}, func(resp *http.Response, emit func(StreamEvent)) (*ChatResponse, error) {
		st := c.newNativeStream(api, source, progress)
		st.probe = req.probeTokens
		st.msgs = req.Messages
		defer st.progress.advance(ProgressEnd)
		if err := framingOK(resp, route.Framing, route.AllowJSON); err != nil {
			return nil, err
		}
		resp.Body = &limitedReadCloser{Reader: limitedBody(resp.Body), Closer: resp.Body}
		res, err := ad.decode(st, resp, emit)
		if err != nil {
			return nil, err
		}
		if err := st.finalize(res); err != nil {
			return nil, err
		}
		st.flush(emit)
		st.emitUsage(emit, res.Usage)
		res.Native = st.native
		return res, nil
	}, onEvent, reasoning)
}

// limitedReadCloser reads a response body through the decoded-size cap and
// still closes the body underneath.
type limitedReadCloser struct {
	io.Reader
	io.Closer
}

// nativeRoot parses the configured endpoint under the native rules and
// checks that credentials only travel over TLS or to loopback. The copied
// terminal suffixes of the protocol are stripped from the path.
func (c *Client) nativeRoot(suffixes ...string) (endpointRoot, error) {
	u, err := parseEndpointURL(c.rawBase())
	if err != nil {
		return endpointRoot{}, err
	}
	if err := requireSecureURL(u); err != nil {
		return endpointRoot{}, err
	}
	root := splitRoot(u)
	root.path = stripSuffixes(root.path, suffixes...)
	return root, nil
}

// requireKey fails a route that has no credential to send.
func (c *Client) requireKey() (string, error) {
	key := strings.TrimSpace(c.APIKey)
	if key == "" {
		return "", errMissingCredential
	}
	return key, nil
}

// listPage reads one page of a provider's model listing: the IDs it
// carries, the cursor for the next page and whether one follows.
type listPage func(page map[string]any) ([]ModelInfo, string, bool, error)

// listPaged walks a paginated listing built only from the local root and an
// escaped cursor: at most maxDiscoveryPages pages, maxDiscoveryIDs unique
// safe IDs and maxDiscoveryBody bytes in total, every page through the
// shared retry pipeline with the route's headers, signed per send when the
// protocol signs its requests. A malformed page, a cursor that repeats or
// goes missing while more pages follow, or an ID carrying a credential fails
// the whole listing, so the caller keeps its stale cache instead of caching
// a partial inventory.
func (c *Client) listPaged(ctx context.Context, endpoint *url.URL, headers [][2]string, cursorParam string, sign func(*http.Request) error, parse listPage) ([]ModelInfo, error) {
	var out []ModelInfo
	seen := map[string]bool{}
	total := 0
	cursor := ""
	for page := 0; ; page++ {
		u := *endpoint
		q := u.Query()
		if cursor != "" {
			q.Set(cursorParam, cursor)
		}
		u.RawQuery = q.Encode()
		doc, size, err := c.fetchListDocument(ctx, u.String(), headers, sign, maxDiscoveryBody-total)
		if err != nil {
			return nil, err
		}
		total += size
		ids, next, more, err := parse(doc)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			clean, ok := safeListID(id.ID)
			if !ok {
				continue
			}
			if c.rejectReflected(clean) != nil {
				return nil, errReflectedSecret
			}
			if !seen[clean] {
				seen[clean] = true
				out = append(out, ModelInfo{ID: clean})
			}
		}
		if !more {
			break
		}
		if next == "" || next == cursor || page+1 >= maxDiscoveryPages || len(out) >= maxDiscoveryIDs || total >= maxDiscoveryBody {
			return nil, fmt.Errorf("%w: model listing cursor did not advance within the limits", errStreamMalformed)
		}
		cursor = next
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > maxDiscoveryIDs {
		out = out[:maxDiscoveryIDs]
	}
	return out, nil
}

// fetchListDocument GETs one listing page and decodes exactly one JSON
// object of at most limit bytes. A signing protocol passes sign so every
// attempt carries a fresh signature over the page's own URL.
func (c *Client) fetchListDocument(ctx context.Context, endpoint string, headers [][2]string, sign func(*http.Request) error, limit int) (map[string]any, int, error) {
	var doc map[string]any
	size := 0
	err := c.doAttemptWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		for _, h := range headers {
			req.Header.Set(h[0], h[1])
		}
		if sign != nil {
			if err := sign(req); err != nil {
				return nil, err
			}
		}
		return req, nil
	}, func(resp *http.Response) (bool, Usage, error) {
		if mediaType(resp) != "application/json" {
			return false, Usage{}, fmt.Errorf("%w: model listing is not JSON", errStreamMalformed)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
		if err != nil {
			return false, Usage{}, err
		}
		if len(body) > limit {
			return false, Usage{}, errStreamRecordTooLarge
		}
		size = len(body)
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		if err := dec.Decode(&doc); err != nil || doc == nil {
			return false, Usage{}, fmt.Errorf("%w: malformed model listing", errStreamMalformed)
		}
		if dec.More() {
			return false, Usage{}, fmt.Errorf("%w: trailing data after model listing", errStreamMalformed)
		}
		return false, Usage{}, nil
	})
	if err != nil {
		return nil, 0, err
	}
	return doc, size, nil
}

// safeListID keeps the model IDs a provider list can carry: nonempty after
// trimming, within the ID limit, valid UTF-8 and free of control characters
// anywhere, including at the ends. It returns the trimmed ID to store.
func safeListID(id string) (string, bool) {
	if !utf8.ValidString(id) {
		return "", false
	}
	id = strings.TrimSpace(id)
	if id == "" || len(id) > maxModelIDLen || strings.ContainsFunc(id, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", false
	}
	return id, true
}
