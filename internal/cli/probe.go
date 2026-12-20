package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/king-ly01/lyonex/internal/config"
	"github.com/king-ly01/lyonex/internal/model"
)

type probeResult struct {
	Scope   string    `json:"scope,omitempty"`
	Status  string    `json:"status,omitempty"`
	Checked time.Time `json:"checked_at"`
}

type listedModel struct {
	API     string `json:"api"`
	Current bool   `json:"current"`
	Default bool   `json:"default"`
	Display string `json:"display"`
	Key     string `json:"key"`
	Profile string `json:"profile"`
	Model   string `json:"model"`
	BaseURL string `json:"base_url"`
	Status  string `json:"status,omitempty"`
	Vision  string `json:"vision,omitempty"`
	Cached  bool   `json:"cached,omitempty"`
	profile config.Profile
	scope   string
}

func (m listedModel) probeAPI() string {
	if m.profile.AutoAPI {
		return model.Protocol("", m.Model)
	}
	if m.profile.API != "" {
		return m.profile.API
	}
	return cmp.Or(strings.TrimSpace(os.Getenv("LYONEX_API")), model.Protocol("", m.Model))
}

func (m listedModel) key() string {
	return strings.Join([]string{m.Profile, m.BaseURL, m.probeAPI(), m.Model}, "\x00")
}

func configuredModels(profiles []config.Profile) []listedModel {
	cache, _ := config.LoadModelCache()
	rows := []listedModel{}
	for _, p := range profiles {
		ids := append([]string{p.Model}, p.Fallback...)
		for _, entry := range cache.ModelsForEndpoint(p.ModelScope()) {
			ids = append(ids, entry.ID)
		}
		seen := map[string]bool{}
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			rows = append(rows, listedModel{Profile: p.Name, Model: id, BaseURL: config.CanonicalModelEndpoint(p.BaseURL), profile: p})
		}
	}
	return rows
}

func printModels(opts cliOptions, out, stderr io.Writer) int {
	cfg, err := config.LoadProfiles()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	active, ok := cfg.ActiveProfile()
	if ok && active.Model != "" {
		for i, p := range cfg.Profiles {
			if p.Name == active.Name && p.Model != active.Model {
				cfg.Profiles[i].Fallback = append(p.Fallback, active.Model)
			}
		}
	}
	rows := configuredModels(cfg.Profiles)
	for i := range rows {
		row := &rows[i]
		row.API = row.probeAPI()
		row.Current = ok && active.Name == row.Profile && active.Model == row.Model
		row.Default = cfg.Active == row.Profile && row.Model == row.profile.Model
		row.Display = row.Model
		row.Key = "@" + row.Profile + "/" + row.Model
	}
	if opts.Probe {
		probeModels(rows, opts.Vision, stderr)
	}
	if opts.JSONOutput || opts.OutputFormat == "json" || opts.OutputFormat == "stream-json" {
		for i := range rows {
			u, err := url.Parse(rows[i].BaseURL)
			rows[i].BaseURL = ""
			if err == nil && u.Host != "" {
				rows[i].BaseURL = u.Scheme + "://" + u.Host
			}
		}
		if opts.OutputFormat == "stream-json" {
			enc := json.NewEncoder(out)
			for _, row := range rows {
				if err := enc.Encode(row); err != nil {
					fmt.Fprintln(stderr, err)
					return 1
				}
			}
			return 0
		}
		if err := json.NewEncoder(out).Encode(rows); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "(no configured profiles; run /connect to add a provider)")
	}
	for _, m := range rows {
		name := m.Profile
		if m.Model != m.profile.Model {
			name += "/" + m.Model
		}
		fmt.Fprintf(out, "%s\t(%s)\t%s", m.Model, name, m.BaseURL)
		if opts.Probe {
			if opts.Vision {
				fmt.Fprintf(out, "\tvision=%s", m.Vision)
			} else {
				fmt.Fprintf(out, "\t%s", m.Status)
			}
			if m.Cached {
				fmt.Fprint(out, " (cached)")
			}
		}
		fmt.Fprintln(out)
	}
	return 0
}

func readProbes(path string) map[string]probeResult {
	data, _ := os.ReadFile(path)
	var cache map[string]probeResult
	if json.Unmarshal(data, &cache) != nil || cache == nil {
		return map[string]probeResult{}
	}
	for k, v := range cache {
		if age := time.Since(v.Checked); age < 0 || age >= 24*time.Hour {
			delete(cache, k)
		}
	}
	return cache
}
func probePath(vision bool) string {
	dir, err := config.ConfigDir()
	if err != nil {
		return ""
	}
	if vision {
		return filepath.Join(dir, "model-vision-probes.json")
	}
	return filepath.Join(dir, "model-probes.json")
}

func probeModels(rows []listedModel, vision bool, stderr io.Writer) {
	path := probePath(vision)
	cache := readProbes(path)
	jobs := make(chan *listedModel)
	var wg sync.WaitGroup
	for i := 0; i < min(4, len(rows)); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for row := range jobs {
				row.Status = probeOne(*row, vision)
			}
		}()
	}
	dirty := false
	for i := range rows {
		row := &rows[i]
		row.scope = row.profile.ModelScope()
		if row.scope == "" {
			row.Status = "missing_key"
			continue
		}
		if result, ok := cache[row.key()]; ok && result.Scope == row.scope {
			row.Status = result.Status
			row.Cached = true
			continue
		}
		dirty = true
		jobs <- row
	}
	close(jobs)
	wg.Wait()
	if vision {
		for i := range rows {
			rows[i].Vision = rows[i].Status
		}
	}
	if !dirty || path == "" {
		return
	}
	err := config.WithTargetLock(path, func() error {
		current := readProbes(path)
		for _, row := range rows {
			if !row.Cached && row.scope != "" && row.Status != "missing_key" {
				current[row.key()] = probeResult{Scope: row.scope, Status: row.Status, Checked: time.Now()}
			}
		}
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		return config.WriteFileSecureUnlocked(path, data)
	})
	if err != nil {
		fmt.Fprintf(stderr, "warning: cache model probes: %v\n", err)
	}
}

func probeOne(row listedModel, vision bool) string {
	timeout := 8 * time.Second
	if vision {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	row.profile.API = row.probeAPI()
	client := (&app{lang: "en"}).clientFor(row.profile).CloneWithMaxRetries(0)
	if client == nil || (row.scope != "" && config.ModelScope(client.BaseURL, client.APIKey) != row.scope) {
		return "missing_key"
	}
	var err error
	if vision {
		var matched bool
		matched, err = client.ProbeVision(ctx, row.Model)
		if err == nil && !matched {
			return "mismatch"
		}
	} else {
		err = client.Probe(ctx, row.Model)
	}
	if err == nil {
		return "ok"
	}
	if ctx.Err() != nil {
		return "timeout"
	}
	var api *model.APIError
	var quota *model.QuotaError
	if errors.As(err, &quota) {
		return "quota"
	}
	if errors.As(err, &api) {
		return fmt.Sprintf("http_%d", api.StatusCode)
	}
	return "error"
}
func suggestAlternative(w io.Writer, p config.Profile, fallback []string) {
	p.Fallback = fallback
	cache := readProbes(probePath(false))
	candidate := ""
	for _, row := range configuredModels([]config.Profile{p}) {
		if row.Model == p.Model {
			continue
		}
		if result, ok := cache[row.key()]; ok && result.Scope != "" && result.Scope == p.ModelScope() {
			if result.Status == "ok" {
				candidate = row.Model
				break
			}
			continue
		}
		if candidate == "" {
			candidate = row.Model
		}
	}
	if candidate != "" {
		fmt.Fprintf(w, "Try --model %s. ", candidate)
	}
	fmt.Fprintln(w, "Check quota and authentication, or find another model with lyonex --list-models --probe.")
}
