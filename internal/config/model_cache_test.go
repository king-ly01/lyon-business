package config

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/osport"
)

func TestCanonicalModelEndpoint(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: "", want: ""},
		{name: "whitespace", raw: "   \t\n  ", want: ""},
		{name: "already_canonical", raw: "https://api.openai.com/v1", want: "https://api.openai.com/v1"},
		{name: "trim_and_lowercase_scheme_host", raw: "  HTTPS://API.OPENAI.COM/v1/  ", want: "https://api.openai.com/v1"},
		{name: "multiple_trailing_slashes", raw: "https://api.openai.com/v1///", want: "https://api.openai.com/v1"},
		{name: "strip_chat_completions", raw: "https://api.openai.com/v1/chat/completions", want: "https://api.openai.com/v1"},
		{name: "strip_chat_completions_mixed_case_slash", raw: "https://api.openai.com/v1/Chat/Completions/", want: "https://api.openai.com/v1"},
		{name: "strip_responses", raw: "https://api.openai.com/v1/RESPONSES/", want: "https://api.openai.com/v1"},
		{name: "strip_models", raw: "https://api.openai.com/v1/Models", want: "https://api.openai.com/v1"},
		{name: "strip_models_on_bare_host", raw: "https://api.openai.com/models/", want: "https://api.openai.com"},
		{name: "bare_host_trailing_slash", raw: "HTTPS://API.OPENAI.COM/", want: "https://api.openai.com"},
		{name: "preserve_non_suffix_path_case", raw: "https://Example.COM/CustomPath/V1/chat/completions/", want: "https://example.com/CustomPath/V1"},
		{name: "do_not_strip_partial_suffix_word", raw: "https://example.com/v1/my-models", want: "https://example.com/v1/my-models"},
		{name: "do_not_strip_non_trailing_suffix", raw: "https://example.com/v1/models/extra", want: "https://example.com/v1/models/extra"},
		{name: "ipv6_with_port", raw: "HTTP://[2001:DB8::1]:8080/v1/Models/", want: "http://[2001:db8::1]:8080/v1"},
		{name: "strip_userinfo_query_fragment", raw: "https://user:secret@api.example.invalid/v1/models?token=abc#frag", want: "https://api.example.invalid/v1"},
		{name: "no_scheme_host_port", raw: "LOCALHOST:11434/v1/models/", want: "localhost:11434/v1"},
		{name: "malformed_missing_host", raw: "https://", want: ""},
		{name: "malformed_scheme", raw: "://bad", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CanonicalModelEndpoint(tc.raw); got != tc.want {
				t.Errorf("CanonicalModelEndpoint(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestLoadModelCacheMissingAndMalformed(t *testing.T) {
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)

	cache, err := LoadModelCache()
	if err != nil {
		t.Fatalf("LoadModelCache missing file: %v", err)
	}
	if cache == nil || cache.Endpoints == nil || len(cache.Endpoints) != 0 {
		t.Fatalf("expected non-nil empty ModelCache, got %+v", cache)
	}

	cfgDir, err := ConfigDir()
	if err != nil {
		t.Fatalf("ConfigDir: %v", err)
	}
	lockPath := filepath.Join(cfgDir, ".model-cache.lock")
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("expected lockfile %s to exist: %v", lockPath, err)
	}

	cachePath := filepath.Join(cfgDir, "model-cache.json")
	if err := WriteFileSecure(cachePath, []byte("null\n")); err != nil {
		t.Fatalf("WriteFileSecure null: %v", err)
	}
	cache, err = LoadModelCache()
	if err != nil {
		t.Fatalf("LoadModelCache null JSON: %v", err)
	}
	if cache.Endpoints == nil || len(cache.Endpoints) != 0 {
		t.Fatalf("expected initialized map for null JSON, got %+v", cache)
	}

	malformed := []byte("{broken json")
	if err := WriteFileSecure(cachePath, malformed); err != nil {
		t.Fatalf("WriteFileSecure malformed: %v", err)
	}
	if _, err := LoadModelCache(); err == nil {
		t.Fatalf("expected error loading malformed model-cache.json")
	}
	if _, err := MergeEndpointModels("https://api.example.invalid/v1", "openai", "main", []CachedModelInfo{{ID: "gpt-4o"}}); err == nil {
		t.Fatalf("expected MergeEndpointModels to fail rather than overwrite malformed cache")
	}
	after, err := os.ReadFile(cachePath)
	if err != nil || string(after) != string(malformed) {
		t.Fatalf("malformed cache was modified on error: err=%v content=%q", err, string(after))
	}
}

func TestMergeEndpointModelsAppendOnlyAndSecurity(t *testing.T) {
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)

	if _, err := MergeEndpointModels("   ", "openai", "main", []CachedModelInfo{{ID: "gpt-4o"}}); err == nil {
		t.Fatalf("expected error for empty endpoint")
	}

	cfgDir, err := ConfigDir()
	if err != nil {
		t.Fatalf("ConfigDir: %v", err)
	}
	cachePath := filepath.Join(cfgDir, "model-cache.json")
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("expected no cache file after rejected merge, got err=%v", err)
	}

	// Initial merge: unsorted, duplicate IDs, blank ID ignored, credential/query stripped from URL.
	first, err := MergeEndpointModels(
		"  HTTPS://user:supersecret@API.Example.INVALID/v1/chat/completions/?api_key=leak  ",
		"openai",
		"default",
		[]CachedModelInfo{
			{ID: "  zeta-model  ", OwnedBy: "org-a"},
			{ID: "alpha-model", OwnedBy: ""},
			{ID: "   ", OwnedBy: "ignored"},
			{ID: "alpha-model", OwnedBy: "org-alpha"},
		},
	)
	if err != nil {
		t.Fatalf("MergeEndpointModels initial: %v", err)
	}
	if first.Endpoint != "https://api.example.invalid/v1" {
		t.Fatalf("Endpoint = %q, want https://api.example.invalid/v1", first.Endpoint)
	}
	if first.Provider != "openai" || first.Profile != "default" {
		t.Fatalf("unexpected metadata: provider=%q profile=%q", first.Provider, first.Profile)
	}
	if first.UpdatedAt.IsZero() || first.UpdatedAt.Location() != time.UTC {
		t.Fatalf("expected UTC UpdatedAt, got %v", first.UpdatedAt)
	}
	wantFirst := []CachedModelInfo{
		{ID: "alpha-model", OwnedBy: "org-alpha"},
		{ID: "zeta-model", OwnedBy: "org-a"},
	}
	if !reflect.DeepEqual(first.Models, wantFirst) {
		t.Fatalf("first.Models = %+v, want %+v", first.Models, wantFirst)
	}

	// Verify 0700 directory, 0600 file permissions, lockfile present, and no secret in JSON.
	dirInfo, err := os.Stat(cfgDir)
	if err != nil {
		t.Fatalf("stat cfgDir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("cfgDir mode = %o, want 700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("stat model-cache.json: %v", err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Errorf("model-cache.json mode = %o, want 600", fileInfo.Mode().Perm())
	}
	lockPath := filepath.Join(cfgDir, ".model-cache.lock")
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("expected lockfile %s to remain present: %v", lockPath, err)
	}
	rawBytes, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("read model-cache.json: %v", err)
	}
	if strings.Contains(string(rawBytes), "supersecret") || strings.Contains(string(rawBytes), "leak") {
		t.Fatalf("secret leaked into model-cache.json: %s", string(rawBytes))
	}

	// Second merge (partial refresh with different URL suffix & casing):
	// must retain zeta-model, preserve alpha-model OwnedBy when new OwnedBy is empty,
	// update beta-model, and preserve Provider/Profile when passed empty strings.
	second, err := MergeEndpointModels(
		"https://api.example.invalid/v1/MODELS/",
		"",
		"",
		[]CachedModelInfo{
			{ID: "alpha-model", OwnedBy: ""},
			{ID: "beta-model", OwnedBy: "org-beta"},
		},
	)
	if err != nil {
		t.Fatalf("MergeEndpointModels partial refresh: %v", err)
	}
	if second.Provider != "openai" || second.Profile != "default" {
		t.Fatalf("metadata overwritten by empty strings: provider=%q profile=%q", second.Provider, second.Profile)
	}
	wantSecond := []CachedModelInfo{
		{ID: "alpha-model", OwnedBy: "org-alpha"},
		{ID: "beta-model", OwnedBy: "org-beta"},
		{ID: "zeta-model", OwnedBy: "org-a"},
	}
	if !reflect.DeepEqual(second.Models, wantSecond) {
		t.Fatalf("second.Models = %+v, want %+v", second.Models, wantSecond)
	}

	// Third merge (empty refresh + metadata updates):
	// must retain all 3 prior models and update non-empty provider/profile/timestamp.
	third, err := MergeEndpointModels(
		"https://api.example.invalid/v1/responses",
		"custom",
		"work-profile",
		nil,
	)
	if err != nil {
		t.Fatalf("MergeEndpointModels empty refresh: %v", err)
	}
	if third.Provider != "custom" || third.Profile != "work-profile" {
		t.Fatalf("metadata not updated: provider=%q profile=%q", third.Provider, third.Profile)
	}
	if !reflect.DeepEqual(third.Models, wantSecond) {
		t.Fatalf("empty refresh dropped prior models: got %+v, want %+v", third.Models, wantSecond)
	}
	if third.UpdatedAt.Before(first.UpdatedAt) {
		t.Fatalf("UpdatedAt regressed: %v < %v", third.UpdatedAt, first.UpdatedAt)
	}

	// Verify defensive copies on returned slice and ModelsForEndpoint.
	third.Models[0].ID = "mutated"
	loaded, err := LoadModelCache()
	if err != nil {
		t.Fatalf("LoadModelCache: %v", err)
	}
	gotModels := loaded.ModelsForEndpoint("HTTPS://API.EXAMPLE.INVALID/v1/chat/completions")
	if !reflect.DeepEqual(gotModels, wantSecond) {
		t.Fatalf("ModelsForEndpoint = %+v, want %+v", gotModels, wantSecond)
	}
	gotModels[0].ID = "mutated-again"
	if again := loaded.ModelsForEndpoint("https://api.example.invalid/v1"); !reflect.DeepEqual(again, wantSecond) {
		t.Fatalf("ModelsForEndpoint mutated internal state: %+v", again)
	}
	if missing := loaded.ModelsForEndpoint("https://unknown.example.invalid/v1"); len(missing) != 0 {
		t.Fatalf("expected empty slice for missing endpoint, got %+v", missing)
	}
}

func TestModelCacheStaleness(t *testing.T) {
	var nilCache *ModelCache
	if !nilCache.IsStale("https://api.openai.com/v1", time.Hour) {
		t.Errorf("nil cache should be stale for valid endpoint")
	}
	if nilCache.HasAnyStale(nil, time.Hour) {
		t.Errorf("nil cache with empty endpoints list should not report stale")
	}
	if !nilCache.HasAnyStale([]string{"https://api.openai.com/v1"}, time.Hour) {
		t.Errorf("nil cache with valid endpoint should report stale")
	}

	now := time.Now().UTC()
	cache := &ModelCache{
		Endpoints: map[string]EndpointModelCache{
			"https://fresh.example.invalid/v1": {
				Endpoint:  "https://fresh.example.invalid/v1",
				UpdatedAt: now.Add(-5 * time.Minute),
			},
			"https://expired.example.invalid/v1": {
				Endpoint:  "https://expired.example.invalid/v1",
				UpdatedAt: now.Add(-2 * time.Hour),
			},
			"https://zero-time.example.invalid/v1": {
				Endpoint: "https://zero-time.example.invalid/v1",
			},
		},
	}

	if cache.IsStale("HTTPS://FRESH.EXAMPLE.INVALID/v1/models/", time.Hour) {
		t.Errorf("fresh endpoint reported stale")
	}
	if !cache.IsStale("https://fresh.example.invalid/v1", 0) {
		t.Errorf("zero TTL should be stale")
	}
	if !cache.IsStale("https://fresh.example.invalid/v1", -time.Second) {
		t.Errorf("negative TTL should be stale")
	}
	if !cache.IsStale("https://expired.example.invalid/v1", time.Hour) {
		t.Errorf("expired endpoint reported fresh")
	}
	if !cache.IsStale("https://zero-time.example.invalid/v1", time.Hour) {
		t.Errorf("zero UpdatedAt endpoint reported fresh")
	}
	if !cache.IsStale("https://missing.example.invalid/v1", time.Hour) {
		t.Errorf("missing endpoint reported fresh")
	}

	if cache.HasAnyStale(nil, time.Hour) {
		t.Errorf("empty endpoints slice should return false")
	}
	if cache.HasAnyStale([]string{"", "   ", "https://fresh.example.invalid/v1/chat/completions"}, time.Hour) {
		t.Errorf("HasAnyStale with only fresh + blank endpoints should return false")
	}
	if !cache.HasAnyStale([]string{"https://fresh.example.invalid/v1", "https://expired.example.invalid/v1"}, time.Hour) {
		t.Errorf("HasAnyStale with an expired endpoint should return true")
	}
	if !cache.HasAnyStale([]string{"https://fresh.example.invalid/v1", "https://missing.example.invalid/v1"}, time.Hour) {
		t.Errorf("HasAnyStale with a missing endpoint should return true")
	}
}

func TestMergeEndpointModelsConcurrentAndFlock(t *testing.T) {
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)

	const workers = 12
	const perWorker = 4
	endpoint := "https://concurrent.example.invalid/v1"

	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for w := 0; w < workers; w++ {
		wg.Add(2)
		go func(workerID int) {
			defer wg.Done()
			batch := make([]CachedModelInfo, 0, perWorker)
			for i := 0; i < perWorker; i++ {
				batch = append(batch, CachedModelInfo{
					ID:      fmt.Sprintf("model-%02d-%02d", workerID, i),
					OwnedBy: fmt.Sprintf("owner-%02d", workerID),
				})
			}
			_, err := MergeEndpointModels(endpoint, "custom", "bench", batch)
			if err != nil {
				errs <- err
			}
		}(w)
		go func() {
			defer wg.Done()
			if _, err := LoadModelCache(); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent error: %v", err)
	}

	loaded, err := LoadModelCache()
	if err != nil {
		t.Fatalf("LoadModelCache after concurrent merges: %v", err)
	}
	models := loaded.ModelsForEndpoint(endpoint)
	wantCount := workers * perWorker
	if len(models) != wantCount {
		t.Fatalf("merged model count = %d, want %d", len(models), wantCount)
	}
	for i := 1; i < len(models); i++ {
		if models[i-1].ID >= models[i].ID {
			t.Fatalf("models not strictly sorted/deduped at index %d: %q >= %q", i, models[i-1].ID, models[i].ID)
		}
	}

	// Verify model-cache.json is valid JSON on disk.
	cfgDir, err := ConfigDir()
	if err != nil {
		t.Fatalf("ConfigDir: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(cfgDir, "model-cache.json"))
	if err != nil {
		t.Fatalf("read persisted model-cache.json: %v", err)
	}
	var raw ModelCache
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("invalid persisted JSON: %v", err)
	}

	// Verify the osport lock on .model-cache.lock blocks MergeEndpointModels until unlocked.
	lockPath := filepath.Join(cfgDir, ".model-cache.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, FileMode)
	if err != nil {
		t.Fatalf("open lockfile: %v", err)
	}
	defer lockFile.Close()
	if err := osport.Lock(int(lockFile.Fd()), osport.Exclusive); err != nil {
		t.Fatalf("acquire external LOCK_EX: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := MergeEndpointModels(endpoint, "custom", "bench", []CachedModelInfo{{ID: "model-after-unlock"}})
		done <- err
	}()

	select {
	case err := <-done:
		_ = osport.Lock(int(lockFile.Fd()), osport.Unlock)
		t.Fatalf("MergeEndpointModels completed while external Flock was held (err=%v)", err)
	case <-time.After(30 * time.Millisecond):
	}

	if err := osport.Lock(int(lockFile.Fd()), osport.Unlock); err != nil {
		t.Fatalf("release external LOCK_EX: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("MergeEndpointModels after unlock failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("MergeEndpointModels did not complete after lock release")
	}

	finalCache, err := LoadModelCache()
	if err != nil {
		t.Fatalf("LoadModelCache final: %v", err)
	}
	if got := len(finalCache.ModelsForEndpoint(endpoint)); got != wantCount+1 {
		t.Fatalf("final model count = %d, want %d", got, wantCount+1)
	}
}

func TestGitignoreIgnoresModelCache(t *testing.T) {
	repoRoot := filepath.Clean(filepath.Join("..", ".."))
	gitignorePath := filepath.Join(repoRoot, ".gitignore")
	data, err := os.ReadFile(gitignorePath)
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}

	found := false
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "model-cache.json" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("model-cache.json entry missing from %s", gitignorePath)
	}

	if gitBin, err := exec.LookPath("git"); err == nil {
		cmd := exec.Command(gitBin, "-C", repoRoot, "check-ignore", "-q", "model-cache.json")
		if err := cmd.Run(); err != nil {
			t.Fatalf("git check-ignore failed for model-cache.json: %v", err)
		}
	}
}

func TestLegacyModelCacheCompatibility(t *testing.T) {
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)

	cfgDir, err := ConfigDir()
	if err != nil {
		t.Fatalf("ConfigDir: %v", err)
	}
	cachePath := filepath.Join(cfgDir, "model-cache.json")

	t.Run("string_array_and_mixed_models_inside_endpoint_object", func(t *testing.T) {
		raw := `{
  "endpoints": {
    "https://api.example.invalid/v1/": {
      "endpoint": "https://api.example.invalid/v1",
      "provider": "custom",
      "models": ["gpt-4o", {"id": "deepseek-chat", "owned_by": "deepseek"}, "   "],
      "updated_at": 1700000000
    }
  }
}`
		if err := WriteFileSecure(cachePath, []byte(raw)); err != nil {
			t.Fatalf("WriteFileSecure: %v", err)
		}
		cache, err := LoadModelCache()
		if err != nil {
			t.Fatalf("LoadModelCache: %v", err)
		}
		want := []CachedModelInfo{
			{ID: "gpt-4o"},
			{ID: "deepseek-chat", OwnedBy: "deepseek"},
		}
		got := cache.ModelsForEndpoint("https://api.example.invalid/v1")
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ModelsForEndpoint = %+v, want %+v", got, want)
		}
		entry := cache.Endpoints["https://api.example.invalid/v1"]
		if entry.UpdatedAt.Unix() != 1700000000 {
			t.Fatalf("UpdatedAt = %v, want unix 1700000000", entry.UpdatedAt)
		}
	})

	t.Run("endpoints_map_values_as_string_arrays_and_rust_systemtime", func(t *testing.T) {
		raw := `{
  "endpoints": {
    "https://api.example.invalid/v1/models": ["m1", "m2"],
    "https://other.example.invalid/v1": {
      "models": ["m3"],
      "updated_at": {"secs_since_epoch": 1710000000, "nanos_since_epoch": 500}
    }
  }
}`
		if err := WriteFileSecure(cachePath, []byte(raw)); err != nil {
			t.Fatalf("WriteFileSecure: %v", err)
		}
		cache, err := LoadModelCache()
		if err != nil {
			t.Fatalf("LoadModelCache: %v", err)
		}
		if got := cache.ModelsForEndpoint("https://api.example.invalid/v1"); !reflect.DeepEqual(got, []CachedModelInfo{{ID: "m1"}, {ID: "m2"}}) {
			t.Fatalf("api.example models = %+v", got)
		}
		if got := cache.ModelsForEndpoint("https://other.example.invalid/v1"); !reflect.DeepEqual(got, []CachedModelInfo{{ID: "m3"}}) {
			t.Fatalf("other.example models = %+v", got)
		}
		if got := cache.Endpoints["https://other.example.invalid/v1"].UpdatedAt; got.Unix() != 1710000000 || got.Nanosecond() != 500 {
			t.Fatalf("Rust SystemTime UpdatedAt = %v", got)
		}
	})

	t.Run("bare_endpoint_map_without_endpoints_wrapper_ignores_non_url_keys", func(t *testing.T) {
		raw := `{
  "version": 1,
  "note": "lyon-rust legacy cache",
  "meta": {"schema": "v1"},
  "https://api.example.invalid/v1": ["alpha", "beta"],
  "https://second.example.invalid/v1/chat/completions": {
    "models": ["gamma", {"id": "delta", "owned_by": "org"}],
    "updated_at": ""
  }
}`
		if err := WriteFileSecure(cachePath, []byte(raw)); err != nil {
			t.Fatalf("WriteFileSecure: %v", err)
		}
		cache, err := LoadModelCache()
		if err != nil {
			t.Fatalf("LoadModelCache: %v", err)
		}
		if len(cache.Endpoints) != 2 {
			t.Fatalf("len(Endpoints) = %d, want 2: %+v", len(cache.Endpoints), cache.Endpoints)
		}
		if got := cache.ModelsForEndpoint("https://api.example.invalid/v1"); !reflect.DeepEqual(got, []CachedModelInfo{{ID: "alpha"}, {ID: "beta"}}) {
			t.Fatalf("api.example models = %+v", got)
		}
		if got := cache.ModelsForEndpoint("https://second.example.invalid/v1"); !reflect.DeepEqual(got, []CachedModelInfo{{ID: "gamma"}, {ID: "delta", OwnedBy: "org"}}) {
			t.Fatalf("second.example models = %+v", got)
		}

		// Merging after loading legacy cache retains legacy models and upgrades format.
		merged, err := MergeEndpointModels("https://api.example.invalid/v1", "openai", "main", []CachedModelInfo{{ID: "omega"}})
		if err != nil {
			t.Fatalf("MergeEndpointModels after legacy load: %v", err)
		}
		wantMerged := []CachedModelInfo{{ID: "alpha"}, {ID: "beta"}, {ID: "omega"}}
		if !reflect.DeepEqual(merged.Models, wantMerged) {
			t.Fatalf("merged.Models = %+v, want %+v", merged.Models, wantMerged)
		}
	})

	t.Run("top_level_legacy_arrays_and_flat_objects_load_without_error", func(t *testing.T) {
		cases := []struct {
			name     string
			raw      string
			endpoint string
			want     []CachedModelInfo
		}{
			{
				name: "bare_string_array",
				raw:  `["model-1", "model-2"]`,
			},
			{
				name: "bare_object_array",
				raw:  `[{"id": "model-1"}, {"id": "model-2", "owned_by": "org"}]`,
			},
			{
				name:     "endpoint_object_array",
				raw:      `[{"endpoint": "https://arr.example.invalid/v1", "models": ["m1", "m2"]}]`,
				endpoint: "https://arr.example.invalid/v1",
				want:     []CachedModelInfo{{ID: "m1"}, {ID: "m2"}},
			},
			{
				name: "flat_models_object_without_endpoint",
				raw:  `{"models": ["m1", "m2"]}`,
			},
			{
				name:     "flat_models_object_with_endpoint",
				raw:      `{"endpoint": "https://flat.example.invalid/v1", "models": ["m1", "m2"]}`,
				endpoint: "https://flat.example.invalid/v1",
				want:     []CachedModelInfo{{ID: "m1"}, {ID: "m2"}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := WriteFileSecure(cachePath, []byte(tc.raw)); err != nil {
					t.Fatalf("WriteFileSecure: %v", err)
				}
				cache, err := LoadModelCache()
				if err != nil {
					t.Fatalf("LoadModelCache(%s): %v", tc.name, err)
				}
				if cache == nil || cache.Endpoints == nil {
					t.Fatalf("expected non-nil initialized cache")
				}
				if tc.endpoint != "" {
					if got := cache.ModelsForEndpoint(tc.endpoint); !reflect.DeepEqual(got, tc.want) {
						t.Fatalf("ModelsForEndpoint(%s) = %+v, want %+v", tc.endpoint, got, tc.want)
					}
				}
			})
		}
	})

	t.Run("truly_malformed_json_still_errors", func(t *testing.T) {
		for _, bad := range []string{`{broken json`, `[broken`, `123`, `{"endpoints": {bad}}`} {
			if err := WriteFileSecure(cachePath, []byte(bad)); err != nil {
				t.Fatalf("WriteFileSecure: %v", err)
			}
			if _, err := LoadModelCache(); err == nil {
				t.Errorf("LoadModelCache(%q) succeeded, want error", bad)
			}
		}
	})
}
