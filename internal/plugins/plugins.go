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
	Commit      string `json:"commit,omitempty"`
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

func LoadLockfileStrict(root string) (Lockfile, error) {
	lf := Lockfile{SchemaVersion: 1, Plugins: map[string]LockEntry{}}
	path := filepath.Join(root, "plugins.lock.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return lf, nil
		}
		return lf, err
	}
	if err := json.Unmarshal(raw, &lf); err != nil {
		return Lockfile{}, fmt.Errorf("corrupt plugins.lock.json (refusing to overwrite): %w", err)
	}
	if lf.SchemaVersion == 0 {
		lf.SchemaVersion = 1
	}
	if lf.Plugins == nil {
		lf.Plugins = map[string]LockEntry{}
	}
	return lf, nil
}

func LoadLockfile(root string) Lockfile {
	lf, err := LoadLockfileStrict(root)
	if err != nil {
		return Lockfile{SchemaVersion: 1, Plugins: map[string]LockEntry{}}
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

func validatePluginName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" || name == "." || name == ".." ||
		strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
		return "", fmt.Errorf("invalid plugin name: %q", raw)
	}
	for _, r := range name {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return "", fmt.Errorf("invalid plugin name: %q", raw)
		}
	}
	return name, nil
}

func derivePluginName(raw string) (string, error) {
	s := strings.TrimSpace(strings.TrimSuffix(raw, ".git"))
	s = strings.ReplaceAll(s, "\\", "/")
	parts := strings.Split(s, "/")
	return validatePluginName(parts[len(parts)-1])
}

func gitHeadCommit(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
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
	lf, err := LoadLockfileStrict(root)
	if err != nil {
		return LockEntry{}, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return LockEntry{}, err
	}
	srcDir := source
	var commit string
	if isGitSource(source) {
		staging := filepath.Join(root, fmt.Sprintf(".staging-%d", time.Now().UnixNano()))
		cmd := exec.Command("git", "clone", "--depth", "1", source, staging)
		if out, err := cmd.CombinedOutput(); err != nil {
			_ = os.RemoveAll(staging)
			return LockEntry{}, fmt.Errorf("git clone failed: %s", strings.TrimSpace(string(out)))
		}
		defer os.RemoveAll(staging)
		commit = gitHeadCommit(staging)
		srcDir = staging
	} else {
		st, err := os.Stat(srcDir)
		if err != nil || !st.IsDir() {
			return LockEntry{}, fmt.Errorf("plugin source directory not found: %s", source)
		}
		commit = gitHeadCommit(srcDir)
	}

	var m manifest
	if raw, err := os.ReadFile(filepath.Join(srcDir, "plugin.json")); err == nil {
		_ = json.Unmarshal(raw, &m)
	}
	var name string
	if strings.TrimSpace(m.Name) != "" {
		name, err = validatePluginName(m.Name)
	} else {
		name, err = derivePluginName(source)
	}
	if err != nil {
		return LockEntry{}, err
	}
	version := strings.TrimSpace(m.Version)
	if version == "" {
		version = "0.1.0"
	}

	nextDir := filepath.Join(root, fmt.Sprintf(".next-%s-%d", name, time.Now().UnixNano()))
	if err := copyDir(srcDir, nextDir); err != nil {
		_ = os.RemoveAll(nextDir)
		return LockEntry{}, err
	}
	sum, err := HashDir(nextDir)
	if err != nil {
		_ = os.RemoveAll(nextDir)
		return LockEntry{}, err
	}
	skills, mcp, hooks, agents := countComponents(nextDir)

	dest := filepath.Join(root, name)
	backup := filepath.Join(root, fmt.Sprintf(".backup-%s-%d", name, time.Now().UnixNano()))
	_, statErr := os.Stat(dest)
	hadDest := statErr == nil
	if hadDest {
		if err := os.Rename(dest, backup); err != nil {
			_ = os.RemoveAll(nextDir)
			return LockEntry{}, err
		}
	}
	if err := os.Rename(nextDir, dest); err != nil {
		if hadDest {
			_ = os.Rename(backup, dest)
		}
		_ = os.RemoveAll(nextDir)
		return LockEntry{}, err
	}

	entry := LockEntry{
		Name:        name,
		Version:     version,
		Source:      source,
		Commit:      commit,
		SHA256:      sum,
		InstalledMS: time.Now().UnixMilli(),
		Enabled:     true,
		Skills:      skills,
		MCP:         mcp,
		Hooks:       hooks,
		Agents:      agents,
	}
	lf.Plugins[name] = entry
	if err := SaveLockfile(root, lf); err != nil {
		_ = os.RemoveAll(dest)
		if hadDest {
			_ = os.Rename(backup, dest)
		}
		return LockEntry{}, err
	}
	if hadDest {
		_ = os.RemoveAll(backup)
	}
	return entry, nil
}

func UpdatePlugin(root, name string) (LockEntry, error) {
	safe, err := validatePluginName(name)
	if err != nil {
		return LockEntry{}, err
	}
	lf, err := LoadLockfileStrict(root)
	if err != nil {
		return LockEntry{}, err
	}
	existing, ok := lf.Plugins[safe]
	if !ok {
		return LockEntry{}, fmt.Errorf("plugin not installed: %s", name)
	}
	return InstallFromSource(root, existing.Source)
}

func RemovePlugin(root, name string) (bool, error) {
	safe, err := validatePluginName(name)
	if err != nil {
		return false, err
	}
	lf, err := LoadLockfileStrict(root)
	if err != nil {
		return false, err
	}
	if _, existed := lf.Plugins[safe]; !existed {
		return false, nil
	}
	delete(lf.Plugins, safe)
	dest := filepath.Join(root, safe)
	backup := filepath.Join(root, fmt.Sprintf(".removing-%s-%d", safe, time.Now().UnixNano()))
	_, statErr := os.Stat(dest)
	moved := statErr == nil
	if moved {
		if err := os.Rename(dest, backup); err != nil {
			return false, err
		}
	}
	if err := SaveLockfile(root, lf); err != nil {
		if moved {
			_ = os.Rename(backup, dest)
		}
		return false, err
	}
	if moved {
		if err := os.RemoveAll(backup); err != nil {
			return true, err
		}
	}
	return true, nil
}

type VerifyResult struct {
	Name    string
	OK      bool
	Message string
}

func VerifyLockfile(root string) ([]VerifyResult, error) {
	lf, err := LoadLockfileStrict(root)
	if err != nil {
		return nil, err
	}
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

// VerifiedPluginDirs returns only enabled plugin directories whose SHA-256 matches
// plugins.lock.json. Tampered or missing plugins are refused at load time.
func VerifiedPluginDirs(root string) []string {
	lf, err := LoadLockfileStrict(root)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(lf.Plugins))
	for k := range lf.Plugins {
		names = append(names, k)
	}
	sort.Strings(names)
	var dirs []string
	for _, name := range names {
		e := lf.Plugins[name]
		if !e.Enabled || e.SHA256 == "" {
			continue
		}
		if _, err := validatePluginName(name); err != nil {
			continue
		}
		dir := filepath.Join(root, name)
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue
		}
		if actual, err := HashDir(dir); err == nil && actual == e.SHA256 {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

func InstalledSkillDirs(root string) []string {
	var out []string
	for _, dir := range VerifiedPluginDirs(root) {
		skillsDir := filepath.Join(dir, "skills")
		if st, err := os.Stat(skillsDir); err == nil && st.IsDir() {
			out = append(out, skillsDir)
		}
	}
	return out
}

func InstalledAgentDirs(root string) []string {
	var out []string
	for _, dir := range VerifiedPluginDirs(root) {
		d := filepath.Join(dir, "agents")
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

func InstalledHookFiles(root string) []string {
	var out []string
	for _, dir := range VerifiedPluginDirs(root) {
		f := filepath.Join(dir, "hooks.json")
		if st, err := os.Stat(f); err == nil && !st.IsDir() {
			out = append(out, f)
		}
	}
	return out
}

func InstalledMCPFiles(root string) []string {
	var out []string
	for _, dir := range VerifiedPluginDirs(root) {
		f := filepath.Join(dir, "mcp.json")
		if st, err := os.Stat(f); err == nil && !st.IsDir() {
			out = append(out, f)
		}
	}
	return out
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
		commitPart := ""
		if e.Commit != "" {
			c := e.Commit
			if len(c) > 8 {
				c = c[:8]
			}
			commitPart = " @" + c
		}
		fmt.Fprintf(&b, "  - %s v%s%s [sha256:%s] skills:%d mcp:%v hooks:%v agents:%d\n",
			e.Name, e.Version, commitPart, short, e.Skills, e.MCP, e.Hooks, e.Agents)
	}
	return strings.TrimRight(b.String(), "\n")
}
