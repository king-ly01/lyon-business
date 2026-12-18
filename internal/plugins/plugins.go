package plugins

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type LockEntry struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Source      string `json:"source"`
	SHA256      string `json:"sha256"`
	InstalledMS int64  `json:"installed_ms"`
	Enabled     bool   `json:"enabled"`
	Skills      int    `json:"skills"`
	MCP         bool   `json:"mcp"`
	Hooks       bool   `json:"hooks"`
	Agents      int    `json:"agents"`
}

type Lockfile struct {
	SchemaVersion int                  `json:"schema_version"`
	Plugins       map[string]LockEntry `json:"plugins"`
}

type manifest struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func PluginsRoot() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "lyonex", "plugins")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "lyonex", "plugins")
	}
	return filepath.Join(".lyonex", "plugins")
}

func LoadLockfile(root string) Lockfile {
	lf := Lockfile{SchemaVersion: 1, Plugins: map[string]LockEntry{}}
	raw, err := os.ReadFile(filepath.Join(root, "plugins.lock.json"))
	if err != nil {
		return lf
	}
	if err := json.Unmarshal(raw, &lf); err != nil {
		return Lockfile{SchemaVersion: 1, Plugins: map[string]LockEntry{}}
	}
	if lf.SchemaVersion == 0 {
		lf.SchemaVersion = 1
	}
	if lf.Plugins == nil {
		lf.Plugins = map[string]LockEntry{}
	}
	return lf
}

func SaveLockfile(root string, lf Lockfile) error {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	if lf.SchemaVersion == 0 {
		lf.SchemaVersion = 1
	}
	data, err := json.MarshalIndent(lf, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(root, "plugins.lock.json.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(root, "plugins.lock.json"))
}

func isGitSource(src string) bool {
	return strings.HasPrefix(src, "https://") ||
		strings.HasPrefix(src, "http://") ||
		strings.HasPrefix(src, "git@") ||
		strings.HasPrefix(src, "ssh://") ||
		strings.HasSuffix(src, ".git")
}

func sanitizeName(raw string) (string, error) {
	s := strings.TrimSpace(strings.TrimSuffix(raw, ".git"))
	s = strings.ReplaceAll(s, "\\", "/")
	parts := strings.Split(s, "/")
	name := strings.TrimSpace(parts[len(parts)-1])
	if name == "" || name == "." || name == ".." {
		return "", fmt.Errorf("invalid plugin name: %q", raw)
	}
	for _, r := range name {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return "", fmt.Errorf("invalid plugin name: %q", raw)
		}
	}
	return name, nil
}

func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		_, cpErr := io.Copy(out, in)
		closeErr := out.Close()
		if cpErr != nil {
			return cpErr
		}
		return closeErr
	})
}

func HashDir(dir string) (string, error) {
	var files []string
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.Mode().IsRegular() {
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(files)
	h := sha256.New()
	for _, rel := range files {
		h.Write([]byte(rel))
		h.Write([]byte{0})
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		h.Write(data)
		h.Write([]byte{0xff})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func countComponents(dir string) (skills int, mcp bool, hooks bool, agents int) {
	if ents, err := os.ReadDir(filepath.Join(dir, "skills")); err == nil {
		for _, e := range ents {
			if st, err := os.Stat(filepath.Join(dir, "skills", e.Name(), "SKILL.md")); err == nil && !st.IsDir() {
				skills++
			}
		}
	}
	if st, err := os.Stat(filepath.Join(dir, "mcp.json")); err == nil && !st.IsDir() {
		mcp = true
	}
	if st, err := os.Stat(filepath.Join(dir, "hooks.json")); err == nil && !st.IsDir() {
		hooks = true
	}
	if ents, err := os.ReadDir(filepath.Join(dir, "agents")); err == nil {
		for _, e := range ents {
			ext := strings.ToLower(filepath.Ext(e.Name()))
			if ext == ".md" || ext == ".toml" {
				agents++
			}
		}
	}
	return
}

func InstallFromSource(root, source string) (LockEntry, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return LockEntry{}, errors.New("plugin source cannot be empty")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return LockEntry{}, err
	}
	srcDir := source
	var staging string
	if isGitSource(source) {
		staging = filepath.Join(root, fmt.Sprintf(".staging-%d", time.Now().UnixNano()))
		cmd := exec.Command("git", "clone", "--depth", "1", source, staging)
		if out, err := cmd.CombinedOutput(); err != nil {
			_ = os.RemoveAll(staging)
			return LockEntry{}, fmt.Errorf("git clone failed: %s", strings.TrimSpace(string(out)))
		}
		defer os.RemoveAll(staging)
		srcDir = staging
	} else {
		st, err := os.Stat(srcDir)
		if err != nil || !st.IsDir() {
			return LockEntry{}, fmt.Errorf("plugin source directory not found: %s", source)
		}
	}

	var m manifest
	if raw, err := os.ReadFile(filepath.Join(srcDir, "plugin.json")); err == nil {
		_ = json.Unmarshal(raw, &m)
	}
	rawName := strings.TrimSpace(m.Name)
	if rawName == "" {
		rawName = source
	}
	name, err := sanitizeName(rawName)
	if err != nil {
		return LockEntry{}, err
	}
	version := strings.TrimSpace(m.Version)
	if version == "" {
		version = "0.1.0"
	}

	dest := filepath.Join(root, name)
	_ = os.RemoveAll(dest)
	if err := copyDir(srcDir, dest); err != nil {
		return LockEntry{}, err
	}
	sum, err := HashDir(dest)
	if err != nil {
		return LockEntry{}, err
	}
	skills, mcp, hooks, agents := countComponents(dest)
	entry := LockEntry{
		Name:        name,
		Version:     version,
		Source:      source,
		SHA256:      sum,
		InstalledMS: time.Now().UnixMilli(),
		Enabled:     true,
		Skills:      skills,
		MCP:         mcp,
		Hooks:       hooks,
		Agents:      agents,
	}
	lf := LoadLockfile(root)
	lf.Plugins[name] = entry
	if err := SaveLockfile(root, lf); err != nil {
		return LockEntry{}, err
	}
	return entry, nil
}

func UpdatePlugin(root, name string) (LockEntry, error) {
	lf := LoadLockfile(root)
	existing, ok := lf.Plugins[strings.TrimSpace(name)]
	if !ok {
		return LockEntry{}, fmt.Errorf("plugin not installed: %s", name)
	}
	return InstallFromSource(root, existing.Source)
}

func RemovePlugin(root, name string) (bool, error) {
	name = strings.TrimSpace(name)
	lf := LoadLockfile(root)
	_, existed := lf.Plugins[name]
	delete(lf.Plugins, name)
	_ = os.RemoveAll(filepath.Join(root, name))
	if existed {
		if err := SaveLockfile(root, lf); err != nil {
			return false, err
		}
	}
	return existed, nil
}

type VerifyResult struct {
	Name    string
	OK      bool
	Message string
}

func VerifyLockfile(root string) ([]VerifyResult, error) {
	lf := LoadLockfile(root)
	names := make([]string, 0, len(lf.Plugins))
	for k := range lf.Plugins {
		names = append(names, k)
	}
	sort.Strings(names)
	var out []VerifyResult
	for _, name := range names {
		e := lf.Plugins[name]
		dir := filepath.Join(root, name)
		st, err := os.Stat(dir)
		if err != nil || !st.IsDir() {
			out = append(out, VerifyResult{Name: name, OK: false, Message: "directory missing"})
			continue
		}
		actual, err := HashDir(dir)
		if err != nil {
			return nil, err
		}
		short := func(s string) string {
			if len(s) > 12 {
				return s[:12]
			}
			return s
		}
		if actual == e.SHA256 {
			out = append(out, VerifyResult{Name: name, OK: true, Message: fmt.Sprintf("ok (%s)", short(actual))})
		} else {
			out = append(out, VerifyResult{Name: name, OK: false, Message: fmt.Sprintf("sha256 mismatch (expected %s, got %s)", short(e.SHA256), short(actual))})
		}
	}
	return out, nil
}

func FormatList(root string) string {
	lf := LoadLockfile(root)
	if len(lf.Plugins) == 0 {
		return ""
	}
	names := make([]string, 0, len(lf.Plugins))
	for k := range lf.Plugins {
		names = append(names, k)
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "Installed plugins (%d · SHA-256 locked):\n", len(names))
	for _, name := range names {
		e := lf.Plugins[name]
		short := e.SHA256
		if len(short) > 12 {
			short = short[:12]
		}
		fmt.Fprintf(&b, "  - %s v%s [sha256:%s] skills:%d mcp:%v hooks:%v agents:%d\n",
			e.Name, e.Version, short, e.Skills, e.MCP, e.Hooks, e.Agents)
	}
	return strings.TrimRight(b.String(), "\n")
}
