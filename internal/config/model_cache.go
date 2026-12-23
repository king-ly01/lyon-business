package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/king-ly01/lyon-business/internal/model"
)

// CachedModelInfo represents a model entry stored in the supplier model cache.
type CachedModelInfo struct {
	ID      string `json:"id"`
	OwnedBy string `json:"owned_by,omitempty"`
}

// UnmarshalJSON accepts either an object {"id": "...", "owned_by": "..."} or
// a plain model ID string from legacy caches.
func (m *CachedModelInfo) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errors.New("empty cached model JSON")
	}
	if bytes.Equal(trimmed, []byte("null")) {
		*m = CachedModelInfo{}
		return nil
	}
	if trimmed[0] == '"' {
		var id string
		if err := json.Unmarshal(trimmed, &id); err != nil {
			return err
		}
		*m = CachedModelInfo{ID: strings.TrimSpace(id)}
		return nil
	}
	type rawCachedModelInfo CachedModelInfo
	var raw rawCachedModelInfo
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	raw.ID = strings.TrimSpace(raw.ID)
	raw.OwnedBy = strings.TrimSpace(raw.OwnedBy)
	*m = CachedModelInfo(raw)
	return nil
}

// EndpointModelCache stores cached models and metadata for a canonical endpoint.
type EndpointModelCache struct {
	Endpoint  string            `json:"endpoint"`
	V1        bool              `json:"v1,omitempty"`
	Provider  string            `json:"provider,omitempty"`
	Profile   string            `json:"profile,omitempty"`
	Models    []CachedModelInfo `json:"models"`
	UpdatedAt time.Time         `json:"updated_at"`
}

// UnmarshalJSON accepts either an EndpointModelCache object (with object,
// string, or mixed model entries) or a legacy model array.
func (e *EndpointModelCache) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errors.New("empty endpoint model cache JSON")
	}
	if bytes.Equal(trimmed, []byte("null")) {
		*e = EndpointModelCache{}
		return nil
	}
	if trimmed[0] == '[' {
		var models []CachedModelInfo
		if err := json.Unmarshal(trimmed, &models); err != nil {
			return err
		}
		*e = EndpointModelCache{Models: filterCachedModels(models)}
		return nil
	}
	var raw struct {
		Endpoint  string            `json:"endpoint"`
		V1        bool              `json:"v1,omitempty"`
		Provider  string            `json:"provider,omitempty"`
		Profile   string            `json:"profile,omitempty"`
		Models    []CachedModelInfo `json:"models"`
		UpdatedAt json.RawMessage   `json:"updated_at"`
	}
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	updatedAt, err := parseFlexibleTime(raw.UpdatedAt)
	if err != nil {
		return err
	}
	*e = EndpointModelCache{
		Endpoint:  strings.TrimSpace(raw.Endpoint),
		V1:        raw.V1,
		Provider:  strings.TrimSpace(raw.Provider),
		Profile:   strings.TrimSpace(raw.Profile),
		Models:    filterCachedModels(raw.Models),
		UpdatedAt: updatedAt,
	}
	return nil
}

// ModelCache stores cached supplier models keyed by canonical endpoint URL.
type ModelCache struct {
	Endpoints map[string]EndpointModelCache `json:"endpoints"`
}

// UnmarshalJSON accepts modern {"endpoints": ...} caches as well as legacy
// bare endpoint maps, single-endpoint flat objects, and top-level arrays.
func (c *ModelCache) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errors.New("empty model cache JSON")
	}
	endpoints := make(map[string]EndpointModelCache)
	if bytes.Equal(trimmed, []byte("null")) {
		c.Endpoints = endpoints
		return nil
	}
	if trimmed[0] == '[' {
		if err := unmarshalModelCacheArray(trimmed, endpoints); err != nil {
			return err
		}
		c.Endpoints = endpoints
		return nil
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return err
	}
	if rawEndpoints, hasEndpoints := top["endpoints"]; hasEndpoints {
		epTrimmed := bytes.TrimSpace(rawEndpoints)
		if len(epTrimmed) > 0 && !bytes.Equal(epTrimmed, []byte("null")) {
			var parsed map[string]EndpointModelCache
			if err := json.Unmarshal(epTrimmed, &parsed); err != nil {
				return err
			}
			for key, entry := range parsed {
				storeEndpointEntry(endpoints, key, entry, true)
			}
		}
		c.Endpoints = endpoints
		return nil
	}

	if _, hasModels := top["models"]; hasModels {
		var entry EndpointModelCache
		if err := json.Unmarshal(trimmed, &entry); err != nil {
			return err
		}
		storeEndpointEntry(endpoints, entry.Endpoint, entry, false)
		c.Endpoints = endpoints
		return nil
	}

	for key, rawVal := range top {
		if !isLegacyEndpointKey(key) {
			continue
		}
		var entry EndpointModelCache
		if err := json.Unmarshal(rawVal, &entry); err != nil {
			return err
		}
		storeEndpointEntry(endpoints, key, entry, false)
	}
	c.Endpoints = endpoints
	return nil
}

func unmarshalModelCacheArray(trimmed []byte, endpoints map[string]EndpointModelCache) error {
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return err
	}
	for _, item := range items {
		itemTrimmed := bytes.TrimSpace(item)
		if len(itemTrimmed) > 0 && itemTrimmed[0] == '{' {
			var entry EndpointModelCache
			if err := json.Unmarshal(itemTrimmed, &entry); err == nil {
				if canon := CanonicalModelEndpoint(entry.Endpoint); canon != "" {
					storeEndpointEntry(endpoints, canon, entry, false)
					continue
				}
			}
		}
		var info CachedModelInfo
		if err := json.Unmarshal(itemTrimmed, &info); err != nil {
			return err
		}
	}
	return nil
}

func storeEndpointEntry(endpoints map[string]EndpointModelCache, key string, entry EndpointModelCache, allowRawKey bool) {
	canon := CanonicalModelEndpoint(key)
	if canon == "" {
		canon = CanonicalModelEndpoint(entry.Endpoint)
	}
	if canon == "" && allowRawKey {
		canon = strings.TrimSpace(key)
	}
	if canon == "" {
		return
	}
	if entry.Endpoint == "" {
		entry.Endpoint = canon
	}
	if prev, exists := endpoints[canon]; exists {
		endpoints[canon] = mergeEndpointEntries(prev, entry)
		return
	}
	endpoints[canon] = entry
}

func isLegacyEndpointKey(key string) bool {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" || (!strings.Contains(trimmed, "://") && !strings.ContainsAny(trimmed, "/:")) {
		return false
	}
	return CanonicalModelEndpoint(trimmed) != ""
}

func filterCachedModels(models []CachedModelInfo) []CachedModelInfo {
	if len(models) == 0 {
		return nil
	}
	out := make([]CachedModelInfo, 0, len(models))
	for _, m := range models {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		out = append(out, CachedModelInfo{ID: id, OwnedBy: strings.TrimSpace(m.OwnedBy)})
	}
	return out
}

func mergeEndpointEntries(dst, src EndpointModelCache) EndpointModelCache {
	if dst.Endpoint == "" {
		dst.Endpoint = src.Endpoint
	}
	if dst.Provider == "" {
		dst.Provider = src.Provider
	}
	if dst.Profile == "" {
		dst.Profile = src.Profile
	}
	if src.UpdatedAt.After(dst.UpdatedAt) {
		dst.UpdatedAt = src.UpdatedAt
	}
	owners := make(map[string]string, len(dst.Models)+len(src.Models))
	for _, list := range [][]CachedModelInfo{dst.Models, src.Models} {
		for _, m := range list {
			id := strings.TrimSpace(m.ID)
			if id == "" {
				continue
			}
			owner := strings.TrimSpace(m.OwnedBy)
			if _, ok := owners[id]; !ok || owner != "" {
				owners[id] = owner
			}
		}
	}
	dst.Models = make([]CachedModelInfo, 0, len(owners))
	for _, id := range slices.Sorted(maps.Keys(owners)) {
		dst.Models = append(dst.Models, CachedModelInfo{ID: id, OwnedBy: owners[id]})
	}
	return dst
}

func parseFlexibleTime(raw json.RawMessage) (time.Time, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte(`""`)) {
		return time.Time{}, nil
	}
	if trimmed[0] == '"' {
		var t time.Time
		if err := json.Unmarshal(trimmed, &t); err == nil {
			return t, nil
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return time.Time{}, err
		}
		s = strings.TrimSpace(s)
		if sec, err := strconv.ParseInt(s, 10, 64); err == nil {
			return unixTimestampToTime(sec), nil
		}
		return time.Time{}, nil
	}
	if trimmed[0] == '{' {
		var st struct {
			Secs  *int64 `json:"secs_since_epoch"`
			Nanos *int64 `json:"nanos_since_epoch"`
		}
		if err := json.Unmarshal(trimmed, &st); err != nil {
			return time.Time{}, err
		}
		if st.Secs != nil {
			var nanos int64
			if st.Nanos != nil {
				nanos = *st.Nanos
			}
			return time.Unix(*st.Secs, nanos).UTC(), nil
		}
		return time.Time{}, nil
	}
	var sec float64
	if err := json.Unmarshal(trimmed, &sec); err != nil {
		return time.Time{}, err
	}
	return unixTimestampToTime(int64(sec)), nil
}

func unixTimestampToTime(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	if v >= 1_000_000_000_000 {
		return time.UnixMilli(v).UTC()
	}
	return time.Unix(v, 0).UTC()
}

// CanonicalModelEndpoint normalizes a provider base URL for model cache indexing.
func CanonicalModelEndpoint(rawBaseURL string) string {
	raw := strings.TrimSpace(rawBaseURL)
	if raw == "" {
		return ""
	}
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		raw = raw[:i]
	}
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") && !strings.HasPrefix(raw, "/") {
		raw = "//" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "" && u.Host == "") {
		return ""
	}
	base := strings.ToLower(u.Host)
	if u.Scheme != "" {
		base = strings.ToLower(u.Scheme) + "://" + base
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	for {
		previous := path
		for _, suffix := range []string{"/chat/completions", "/responses", "/models"} {
			if n := len(path) - len(suffix); n >= 0 && strings.EqualFold(path[n:], suffix) {
				path = strings.TrimRight(path[:n], "/")
			}
		}
		if path == previous {
			return base + path
		}
	}
}

// LoadModelCache reads model-cache.json from ConfigDir under lock.
// A missing file returns an empty initialized ModelCache.
func LoadModelCache() (*ModelCache, error) {
	return accessModelCache(nil)
}

func accessModelCache(update func(*ModelCache)) (*ModelCache, error) {
	dir, err := ConfigDir()
	if err != nil {
		return nil, err
	}
	var cache *ModelCache
	lockPath := filepath.Join(dir, ".model-cache.lock")
	if err := WithFileLock(lockPath, func() error {
		path := filepath.Join(dir, "model-cache.json")
		loaded := &ModelCache{}
		data, err := os.ReadFile(path)
		if err == nil {
			if err := json.Unmarshal(data, loaded); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if loaded.Endpoints == nil {
			loaded.Endpoints = make(map[string]EndpointModelCache)
		}
		if update != nil {
			update(loaded)
			encoded, err := json.MarshalIndent(loaded, "", "  ")
			if err != nil {
				return err
			}
			encoded = append(encoded, '\n')
			if err := WriteFileSecure(path, encoded); err != nil {
				return err
			}
		}
		cache = loaded
		return nil
	}); err != nil {
		return nil, err
	}
	return cache, nil
}

// ModelScope keeps an authenticated model listing bound to its actual credential.
func ModelScope(base, key string) string {
	endpoint := CanonicalModelEndpoint(base)
	if endpoint == "" || key == "" {
		return endpoint
	}
	return fmt.Sprintf("auth-%x", sha256.Sum256([]byte(endpoint+"\x00"+key)))
}

func (p Profile) ModelScope() string {
	key, ok := p.ModelCredential()
	if !ok {
		return ""
	}
	return p.ModelScopeForKey(key)
}

// ModelScopeForKey is ModelScope for a credential the caller has already
// resolved, so a listing is stored under the scope it was read with.
func (p Profile) ModelScopeForKey(key string) string {
	// A native listing is bound to the protocol identity as a whole, so a
	// switch of protocol, version, region or auth mode on the same endpoint
	// starts a new inventory; the legacy key stays with the compatible wires.
	if api, err := model.ResolveAPI(p.API, p.BaseURL, p.Model); err == nil && api.Native() {
		return model.NativeScope(api, p.BaseURL, p.Options(), key)
	}
	return ModelScope(p.BaseURL, key)
}

// MergeEndpointModels supports incremental imports from older cache formats.
func MergeEndpointModels(baseURL, provider, profileName string, discovered []CachedModelInfo) (*EndpointModelCache, error) {
	return storeModels(baseURL, provider, profileName, discovered, false, false)
}

// ReplaceModels commits only a complete, nonempty discovery snapshot.
func ReplaceModels(scope, provider, profileName string, discovered []CachedModelInfo, v1 bool) (*EndpointModelCache, error) {
	discovered = filterCachedModels(discovered)
	if len(discovered) == 0 {
		return nil, errors.New("empty model listing")
	}
	return storeModels(scope, provider, profileName, discovered, true, v1)
}

func storeModels(baseURL, provider, profileName string, discovered []CachedModelInfo, replace, v1 bool) (*EndpointModelCache, error) {
	endpoint := CanonicalModelEndpoint(baseURL)
	if endpoint == "" {
		return nil, errors.New("empty model endpoint")
	}
	cache, err := accessModelCache(func(cache *ModelCache) {
		entry := cache.Endpoints[endpoint]
		if replace {
			entry.Models = nil
			entry.V1 = v1
		}
		entry.Endpoint = endpoint
		if p := strings.TrimSpace(provider); p != "" {
			entry.Provider = p
		}
		if prof := strings.TrimSpace(profileName); prof != "" {
			entry.Profile = prof
		}
		owners := make(map[string]string, len(entry.Models)+len(discovered))
		mergeModel := func(m CachedModelInfo) {
			id := strings.TrimSpace(m.ID)
			if id == "" {
				return
			}
			owner := strings.TrimSpace(m.OwnedBy)
			if _, exists := owners[id]; !exists || owner != "" {
				owners[id] = owner
			}
		}
		for _, model := range entry.Models {
			mergeModel(model)
		}
		for _, model := range discovered {
			mergeModel(model)
		}
		entry.Models = make([]CachedModelInfo, 0, len(owners))
		for _, id := range slices.Sorted(maps.Keys(owners)) {
			entry.Models = append(entry.Models, CachedModelInfo{ID: id, OwnedBy: owners[id]})
		}
		entry.UpdatedAt = time.Now().UTC()
		cache.Endpoints[endpoint] = entry
	})
	if err != nil {
		return nil, err
	}
	entry := cache.Endpoints[endpoint]
	entry.Models = slices.Clone(entry.Models)
	return &entry, nil
}

// ModelsForEndpoint returns a copy of the cached models for baseURL.
func (c *ModelCache) ModelsForEndpoint(baseURL string) []CachedModelInfo {
	if c == nil || c.Endpoints == nil {
		return nil
	}
	return slices.Clone(c.Endpoints[CanonicalModelEndpoint(baseURL)].Models)
}

// IsStale reports whether the cached entry for baseURL is missing, expired, or invalid.
func (c *ModelCache) IsStale(baseURL string, ttl time.Duration) bool {
	if c == nil || c.Endpoints == nil || ttl <= 0 {
		return true
	}
	entry, ok := c.Endpoints[CanonicalModelEndpoint(baseURL)]
	return !ok || entry.UpdatedAt.IsZero() || time.Since(entry.UpdatedAt) >= ttl
}

// HasAnyStale reports whether any non-empty canonical endpoint in endpoints is stale.
func (c *ModelCache) HasAnyStale(endpoints []string, ttl time.Duration) bool {
	for _, endpoint := range endpoints {
		if CanonicalModelEndpoint(endpoint) == "" {
			continue
		}
		if c.IsStale(endpoint, ttl) {
			return true
		}
	}
	return false
}
