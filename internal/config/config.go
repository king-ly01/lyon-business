package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/king-ly01/lyonex/internal/osport"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/king-ly01/lyonex/internal/i18n"
	"github.com/king-ly01/lyonex/internal/model"
)

const (
	DirMode  = 0o700
	FileMode = 0o600
)

type MCPServerConfig struct {
	ToolTimeoutSecs int               `json:"tool_timeout_secs,omitempty"`
	Command         string            `json:"command,omitempty"`
	Args            []string          `json:"args,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	URL             string            `json:"url,omitempty"`
	BearerEnv       string            `json:"bearer_env,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	Disabled        bool              `json:"disabled,omitempty"`
}

func (c *MCPServerConfig) UnmarshalJSON(data []byte) error {
	type server MCPServerConfig
	var v struct {
		server
		Timeout json.RawMessage `json:"tool_timeout_secs"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	if v.Timeout != nil {
		if err := json.Unmarshal(v.Timeout, &v.ToolTimeoutSecs); err != nil || v.ToolTimeoutSecs < 1 || v.ToolTimeoutSecs > 3600 {
			return errors.New("tool_timeout_secs must be 1..3600")
		}
	}
	*c = MCPServerConfig(v.server)
	return nil
}

type MCPConfig struct {
	MCPServers map[string]MCPServerConfig `json:"mcpServers"`
}

type ProviderPreset struct {
	ID            string
	DisplayName   string
	DefaultURL    string
	DefaultModel  string
	DefaultAPI    string // "chat" or "responses"
	DefaultKeyEnv string
	KeyOptional   bool
}

// BuiltinProviders returns the standard public provider presets.
func BuiltinProviders() []ProviderPreset {
	return []ProviderPreset{
		{
			ID:            "openai",
			DisplayName:   "OpenAI",
			DefaultURL:    "https://api.openai.com/v1",
			DefaultModel:  "gpt-4o",
			DefaultAPI:    "chat",
			DefaultKeyEnv: "OPENAI_API_KEY",
		},
		{
			ID:            "deepseek",
			DisplayName:   "DeepSeek",
			DefaultURL:    "https://api.deepseek.com/v1",
			DefaultModel:  "deepseek-chat",
			DefaultAPI:    "chat",
			DefaultKeyEnv: "DEEPSEEK_API_KEY",
		},
		{
			ID:            "openrouter",
			DisplayName:   "OpenRouter",
			DefaultURL:    "https://openrouter.ai/api/v1",
			DefaultModel:  "openai/gpt-4o-mini",
			DefaultAPI:    "chat",
			DefaultKeyEnv: "OPENROUTER_API_KEY",
		},
		{
			ID:            "ollama",
			DisplayName:   "Ollama (Local)",
			DefaultURL:    "http://localhost:11434/v1",
			DefaultModel:  "qwen2.5-coder:7b",
			DefaultAPI:    "chat",
			DefaultKeyEnv: "OLLAMA_API_KEY",
			KeyOptional:   true,
		},
		{
			ID:            "custom",
			DisplayName:   "Custom OpenAI-Compatible",
			DefaultURL:    "https://api.openai.com/v1",
			DefaultModel:  "gpt-4o-mini",
			DefaultAPI:    "chat",
			DefaultKeyEnv: "OPENAI_API_KEY",
		},
	}
}

type Profile struct {
	AutoAPI   bool              `json:"-"`
	Env       map[string]string `json:"env,omitempty"`
	TmpDir    string            `json:"tmpdir,omitempty"`
	Fallback  []string          `json:"fallback,omitempty"`
	Name      string            `json:"name"`
	Provider  string            `json:"provider"`
	BaseURL   string            `json:"base_url"`
	Model     string            `json:"model"`
	API       string            `json:"api,omitempty"` // "chat" | "responses"
	APIKeyEnv string            `json:"api_key_env,omitempty"`
}

type ProfilesFile struct {
	Env         map[string]string `json:"env,omitempty"`
	TmpDir      string            `json:"tmpdir,omitempty"`
	Active      string            `json:"active"`
	LastProfile string            `json:"last_profile,omitempty"`
	LastModel   string            `json:"last_model,omitempty"`
	Profiles    []Profile         `json:"profiles"`
}

// ConfigDir returns $XDG_CONFIG_HOME/lyonex or ~/.config/lyonex.
func ConfigDir() (string, error) {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "lyonex"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "lyonex"), nil
}

// DataDir returns $XDG_DATA_HOME/lyonex or ~/.local/share/lyonex.
func DataDir() (string, error) {
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "lyonex"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "lyonex"), nil
}

// EnsureDir creates a directory with 0700 permissions.
func EnsureDir(dir string) error {
	if err := os.MkdirAll(dir, DirMode); err != nil {
		return err
	}
	return os.Chmod(dir, DirMode)
}

var (
	fileLocksMu sync.Mutex
	fileLocks   = make(map[string]*sync.Mutex)
)

func fileLockMutex(lockPath string) *sync.Mutex {
	key := filepath.Clean(lockPath)
	if canon, err := canonicalTargetPath(lockPath); err == nil {
		key = canon
	} else if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}
	fileLocksMu.Lock()
	defer fileLocksMu.Unlock()
	mu := fileLocks[key]
	if mu == nil {
		mu = &sync.Mutex{}
		fileLocks[key] = mu
	}
	return mu
}

// WithFileLock acquires an in-process mutex for lockPath and a cross-process
// exclusive advisory flock before running fn.
func WithFileLock(lockPath string, fn func() error) error {
	if strings.TrimSpace(lockPath) == "" {
		return errors.New("lock path cannot be empty")
	}
	mu := fileLockMutex(lockPath)
	mu.Lock()
	defer mu.Unlock()

	if err := EnsureDir(filepath.Dir(lockPath)); err != nil {
		return err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, FileMode)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		err := osport.Lock(int(f.Fd()), osport.Exclusive)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
	defer func() {
		_ = osport.Lock(int(f.Fd()), osport.Unlock)
	}()
	if fn == nil {
		return nil
	}
	return fn()
}

func canonicalTargetPath(targetPath string) (string, error) {
	if strings.TrimSpace(targetPath) == "" {
		return "", errors.New("target path cannot be empty")
	}
	abs, err := filepath.Abs(targetPath)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)

	// Walk upward until an existing ancestor resolves cleanly so symlinked
	// parents map to the same lock path even before target creation.
	cur := abs
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func lockDir() string {
	if cfgDir, err := ConfigDir(); err == nil && strings.TrimSpace(cfgDir) != "" {
		return filepath.Join(cfgDir, ".locks")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("lyonex-locks-%d", os.Getuid()))
}

func lockPathForTarget(targetPath string) (string, error) {
	canonical, err := canonicalTargetPath(targetPath)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(canonical))
	return filepath.Join(lockDir(), hex.EncodeToString(sum[:])+".lock"), nil
}

// WithTargetLock acquires an exclusive advisory lock associated with targetPath
// before running fn. Callers inside fn should write with WriteFileSecureUnlocked
// to avoid self-deadlock.
func WithTargetLock(targetPath string, fn func() error) error {
	lockPath, err := lockPathForTarget(targetPath)
	if err != nil {
		return err
	}
	return WithFileLock(lockPath, fn)
}

// TempFileCreator creates the empty temporary file a secure write fills before it
// replaces its target. It has the contract of os.CreateTemp and must leave no file behind
// when it fails. It is for systems where the 0600 mode alone does not keep a file private,
// so the file can be created private through the very handle the content is then written
// with, before anything is written and before it replaces the target.
type TempFileCreator func(dir, pattern string) (*os.File, error)

func writeFileSecureUnlocked(path string, data []byte) error {
	return writeFileSecureUnlockedWith(path, data, nil)
}

func writeFileSecureUnlockedWith(path string, data []byte, createTemp TempFileCreator) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("target path cannot be empty")
	}
	dir := filepath.Dir(path)
	if err := EnsureDir(dir); err != nil {
		return err
	}
	create := createTemp
	if create == nil {
		create = os.CreateTemp
	}
	tmp, err := create(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(FileMode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return os.Chmod(path, FileMode)
}

// WriteFileSecureUnlocked atomically writes data to path with 0600 permissions
// without acquiring the target lock. Callers must already hold WithTargetLock(path, ...).
func WriteFileSecureUnlocked(path string, data []byte) error {
	return writeFileSecureUnlocked(path, data)
}

// WriteFileSecureUnlockedWith is WriteFileSecureUnlocked with createTemp creating the
// temporary file in place of os.CreateTemp. An error from createTemp, or from any later
// step, leaves path as it was and removes the temporary file.
func WriteFileSecureUnlockedWith(path string, data []byte, createTemp TempFileCreator) error {
	return writeFileSecureUnlockedWith(path, data, createTemp)
}

// WriteFileSecure atomically writes data to path with 0600 permissions under a
// cross-process advisory file lock for path.
func WriteFileSecure(path string, data []byte) error {
	return WithTargetLock(path, func() error {
		return writeFileSecureUnlocked(path, data)
	})
}

func sanitizeKeyName(name string) (string, error) {
	n := strings.TrimSpace(name)
	if n == "" {
		return "", errors.New("profile name cannot be empty")
	}
	for _, r := range n {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return "", fmt.Errorf("invalid character %q in profile name", r)
	}
	if strings.Contains(n, "..") {
		return "", errors.New("invalid profile name")
	}
	return n, nil
}

func profilesPath() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "profiles.json"), nil
}

func loadProfilesFromPath(path string) (*ProfilesFile, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &ProfilesFile{}, nil
	}
	if err != nil {
		return nil, err
	}
	var pf ProfilesFile
	if err := json.Unmarshal(data, &pf); err != nil {
		return nil, err
	}
	return &pf, nil
}

func marshalProfiles(pf *ProfilesFile) ([]byte, error) {
	data, err := json.MarshalIndent(pf, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// LoadProfiles reads profiles.json from ConfigDir. Returns an empty ProfilesFile if not found.
func LoadProfiles() (*ProfilesFile, error) {
	path, err := profilesPath()
	if err != nil {
		return nil, err
	}
	return loadProfilesFromPath(path)
}

// SaveProfiles writes profiles.json with 0600 permissions.
func SaveProfiles(pf *ProfilesFile) error {
	path, err := profilesPath()
	if err != nil {
		return err
	}
	data, err := marshalProfiles(pf)
	if err != nil {
		return err
	}
	return WriteFileSecure(path, data)
}

// UpdateProfiles atomically loads profiles.json, runs fn under target lock, and
// writes the updated file back with 0600 permissions.
func UpdateProfiles(fn func(*ProfilesFile) error) error {
	if fn == nil {
		return nil
	}
	path, err := profilesPath()
	if err != nil {
		return err
	}
	return WithTargetLock(path, func() error {
		pf, err := loadProfilesFromPath(path)
		if err != nil {
			return err
		}
		if err := fn(pf); err != nil {
			return err
		}
		data, err := marshalProfiles(pf)
		if err != nil {
			return err
		}
		return WriteFileSecureUnlocked(path, data)
	})
}

func (pf *ProfilesFile) profileByName(name string) *Profile {
	if name == "" {
		return nil
	}
	for i := range pf.Profiles {
		if pf.Profiles[i].Name == name {
			return &pf.Profiles[i]
		}
	}
	return nil
}

// RememberModel updates only the last selection. Preserve unknown profile fields
// and never create a profile for an ad-hoc --base-url connection.
func RememberModel(p Profile) error {
	path, err := profilesPath()
	if err != nil {
		return err
	}
	return WithTargetLock(path, func() error {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		var pf ProfilesFile
		if err = json.Unmarshal(data, &pf); err != nil {
			return err
		}
		saved := pf.profileByName(p.Name)
		if saved == nil || CanonicalModelEndpoint(saved.BaseURL) != CanonicalModelEndpoint(p.BaseURL) || (pf.LastProfile == p.Name && pf.LastModel == p.Model) {
			return nil
		}
		var raw map[string]json.RawMessage
		if err = json.Unmarshal(data, &raw); err != nil {
			return err
		}
		raw["last_profile"], _ = json.Marshal(p.Name)
		raw["last_model"], _ = json.Marshal(p.Model)
		data, err = json.MarshalIndent(raw, "", "  ")
		if err != nil {
			return err
		}
		return WriteFileSecureUnlocked(path, append(data, '\n'))
	})
}

// RecordLastSelection remembers the selection and updates a matching profile.
func (pf *ProfilesFile) RecordLastSelection(profileName, modelID string) {
	if pf == nil {
		return
	}
	pf.LastProfile = strings.TrimSpace(profileName)
	pf.LastModel = strings.TrimSpace(modelID)
	if p := pf.profileByName(pf.LastProfile); p != nil {
		pf.Active = p.Name
		if pf.LastModel != "" {
			p.Model = pf.LastModel
		}
	}
}

// ActiveProfile returns a copy of the selected profile with its effective model.
func (pf *ProfilesFile) ActiveProfile() (*Profile, bool) {
	if pf == nil || len(pf.Profiles) == 0 {
		return nil, false
	}
	lastProfile := strings.TrimSpace(pf.LastProfile)
	p := pf.profileByName(lastProfile)
	if p == nil {
		p = pf.profileByName(pf.Active)
	}
	if p == nil {
		p = &pf.Profiles[0]
	}
	prof := *p
	if model := strings.TrimSpace(pf.LastModel); model != "" && (lastProfile == "" || lastProfile == prof.Name) {
		prof.Model = model
	}
	return &prof, true
}

// UpsertProfile adds or updates a profile and sets it active.
func (pf *ProfilesFile) UpsertProfile(p Profile) {
	if pf == nil {
		return
	}
	if p.AutoAPI {
		p.API = ""
	}
	pf.Active = p.Name
	pf.LastProfile = p.Name
	pf.LastModel = p.Model
	for i := range pf.Profiles {
		if pf.Profiles[i].Name == p.Name {
			pf.Profiles[i] = p
			return
		}
	}
	pf.Profiles = append(pf.Profiles, p)
}

// SaveAPIKey stores an API key in keys/<name>.key with 0600 permissions.
func SaveAPIKey(profileName, key string) error {
	safe, err := sanitizeKeyName(profileName)
	if err != nil {
		return err
	}
	dir, err := ConfigDir()
	if err != nil {
		return err
	}
	keyPath := filepath.Join(dir, "keys", safe+".key")
	return WriteFileSecure(keyPath, []byte(strings.TrimSpace(key)+"\n"))
}

// ResolveAPIKey resolves the API key from the profile's env var first, then keys/<name>.key.
func ResolveAPIKey(p Profile) string {
	if p.APIKeyEnv != "" {
		if v := strings.TrimSpace(os.Getenv(p.APIKeyEnv)); v != "" {
			return v
		}
	}
	safe, err := sanitizeKeyName(p.Name)
	if err != nil {
		return ""
	}
	dir, err := ConfigDir()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(dir, "keys", safe+".key"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// LoadLanguage reads the persisted language code from ConfigDir/language.
func LoadLanguage() string {
	dir, err := ConfigDir()
	if err != nil {
		return i18n.DefaultLang
	}
	data, err := os.ReadFile(filepath.Join(dir, "language"))
	if err != nil {
		return i18n.DefaultLang
	}
	return i18n.NormalizeLang(string(data))
}

// LangEnvVar names the environment variable that overrides the persisted
// language for a single run.
const LangEnvVar = "LYONEX_LANG"

// StartupLanguage is the language the process starts in: $LYONEX_LANG when it
// is set to a non-blank value (normalized to a supported code), otherwise the
// persisted preference from LoadLanguage. The override never touches
// ConfigDir/language, so /language still switches and persists as usual.
func StartupLanguage() string {
	return envLanguage(os.Getenv(LangEnvVar), LoadLanguage())
}

// envLanguage resolves the startup language from the raw $LYONEX_LANG value
// and the persisted `saved` code; an unset or blank value keeps `saved`.
func envLanguage(env, saved string) string {
	if strings.TrimSpace(env) == "" {
		return saved
	}
	return i18n.NormalizeLang(env)
}

// SaveLanguage writes the normalized language code to ConfigDir/language (0600).
func SaveLanguage(lang string) error {
	dir, err := ConfigDir()
	if err != nil {
		return err
	}
	norm := i18n.NormalizeLang(lang)
	return WriteFileSecure(filepath.Join(dir, "language"), []byte(norm+"\n"))
}

// LoadGlobalMCPConfigs loads MCP server definitions from $XDG_CONFIG_HOME/lyonex/mcp.json only.
func LoadGlobalMCPConfigs() (map[string]MCPServerConfig, error) {
	dir, err := ConfigDir()
	if err != nil {
		return nil, err
	}
	dst := make(map[string]MCPServerConfig)
	if err := loadMCPFileInto(filepath.Join(dir, "mcp.json"), dst); err != nil {
		return nil, err
	}
	return dst, nil
}

// LoadProjectMCPConfigs loads MCP server definitions from <workspace>/.lyonex/mcp.json only.
func LoadProjectMCPConfigs(workspace string) (map[string]MCPServerConfig, error) {
	dst := make(map[string]MCPServerConfig)
	if strings.TrimSpace(workspace) == "" {
		return dst, nil
	}
	if err := loadMCPFileInto(filepath.Join(workspace, ".lyonex", "mcp.json"), dst); err != nil {
		return nil, err
	}
	return dst, nil
}

// HasProjectMCPConfig reports whether <workspace>/.lyonex/mcp.json exists as a non-directory file.
func HasProjectMCPConfig(workspace string) bool {
	if strings.TrimSpace(workspace) == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(workspace, ".lyonex", "mcp.json"))
	return err == nil && !info.IsDir()
}

func loadMCPFileInto(path string, dst map[string]MCPServerConfig) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var cfg MCPConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	for name, srv := range cfg.MCPServers {
		if strings.TrimSpace(name) == "" {
			continue
		}
		dst[name] = srv
	}
	return nil
}

// LoadMCPConfigs loads and merges global ($XDG_CONFIG_HOME/lyonex/mcp.json)
// and project (<workspace>/.lyonex/mcp.json) MCP server definitions.
func LoadMCPConfigs(workspace string) (map[string]MCPServerConfig, error) {
	merged := make(map[string]MCPServerConfig)
	if dir, err := ConfigDir(); err == nil {
		if err := loadMCPFileInto(filepath.Join(dir, "mcp.json"), merged); err != nil {
			return nil, err
		}
	}
	if workspace != "" {
		if err := loadMCPFileInto(filepath.Join(workspace, ".lyonex", "mcp.json"), merged); err != nil {
			return nil, err
		}
	}
	return merged, nil
}

// RuntimeProfile resolves overrides without looking up keys or inferring a
// provider from secret environment variables. Do not print the profile itself.
func RuntimeProfile(baseURL, model, api string) Profile {
	return SelectedRuntimeProfile("", baseURL, model, api)
}

func SelectedRuntimeProfile(name, baseURL, model, api string) Profile {
	return resolveProfile(name, baseURL, model, api, false)
}

// RuntimeModel reports the selected model and protocol without looking up keys.
func RuntimeModel(baseURL, model, api string) (string, string) {
	p := RuntimeProfile(baseURL, model, api)
	return p.Model, p.API
}

func resolveProfile(name, overrideBaseURL, overrideModel, overrideAPI string, inferFromKeys bool) Profile {
	var p Profile
	if pf, err := LoadProfiles(); err == nil {
		if name != "" {
			if saved := pf.profileByName(name); saved != nil {
				p = *saved
			}
		} else if act, ok := pf.ActiveProfile(); ok {
			p = *act
		}
	}

	if p.BaseURL == "" && strings.TrimSpace(overrideBaseURL) == "" {
		if v := strings.TrimSpace(os.Getenv("LYONEX_BASE_URL")); v != "" {
			p.BaseURL = v
			if p.Provider == "" {
				p.Provider = "custom"
			}
		} else if v := strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")); v != "" {
			p.BaseURL = v
			p.Provider = "openai"
			if p.APIKeyEnv == "" {
				p.APIKeyEnv = "OPENAI_API_KEY"
			}
		} else if inferFromKeys && strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) != "" {
			p.Provider = "openai"
			p.BaseURL = "https://api.openai.com/v1"
			p.Model = "gpt-4o"
			p.APIKeyEnv = "OPENAI_API_KEY"
		} else if inferFromKeys && strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")) != "" {
			p.Provider = "deepseek"
			p.BaseURL = "https://api.deepseek.com/v1"
			p.Model = "deepseek-chat"
			p.APIKeyEnv = "DEEPSEEK_API_KEY"
		} else if inferFromKeys && strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")) != "" {
			p.Provider = "openrouter"
			p.BaseURL = "https://openrouter.ai/api/v1"
			p.Model = "openai/gpt-4o-mini"
			p.APIKeyEnv = "OPENROUTER_API_KEY"
		}
	}

	if p.Model == "" {
		if v := strings.TrimSpace(os.Getenv("LYONEX_MODEL")); v != "" {
			p.Model = v
		}
	}
	if p.API == "" {
		if v := strings.TrimSpace(os.Getenv("LYONEX_API")); v != "" {
			p.API = v
		}
	}

	if strings.TrimSpace(overrideBaseURL) != "" {
		p.BaseURL = strings.TrimSpace(overrideBaseURL)
		if p.Provider == "" {
			p.Provider = "custom"
		}
	}
	if strings.TrimSpace(overrideModel) != "" {
		p.Model = strings.TrimSpace(overrideModel)
	}
	if strings.TrimSpace(overrideAPI) != "" {
		p.API = strings.ToLower(strings.TrimSpace(overrideAPI))
	}
	p.AutoAPI = p.API == "" || p.API == "auto"
	p.API = model.Protocol(p.API, p.Model)
	if p.Name == "" && p.Provider != "" {
		p.Name = p.Provider
	}

	return p
}

// ResolveActiveConnection resolves the effective profile and API key from profiles.json,
// environment fallbacks, and explicit CLI flag overrides.
func ResolveActiveConnection(overrideBaseURL, overrideModel, overrideAPI string) (Profile, string, bool) {
	return SelectedConnection("", overrideBaseURL, overrideModel, overrideAPI)
}

func SameOrigin(a, b string) bool {
	origin := func(raw string) string {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return ""
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
		}
		return u.Scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
	}
	left := origin(a)
	return left != "" && left == origin(b)
}

// ModelCredential distinguishes anonymous endpoints from unavailable credentials.
// LastProfile is a routing preference, never authorization to use the default key.
func (p Profile) ModelCredential() (string, bool) {
	pf, err := LoadProfiles()
	if err != nil {
		return "", false
	}
	saved := pf.profileByName(p.Name)
	// An inferred provider name must not pick up an orphaned keys/<name>.key.
	key := strings.TrimSpace(os.Getenv(p.APIKeyEnv))
	if saved != nil && key == "" {
		key = ResolveAPIKey(p)
	}
	if key != "" {
		if saved != nil && !SameOrigin(saved.BaseURL, p.BaseURL) {
			return "", false
		}
		return key, true
	}
	if p.APIKeyEnv != "" {
		return "", false
	}
	key = strings.TrimSpace(os.Getenv("LYONEX_API_KEY"))
	if key == "" {
		return "", true
	}
	if base := strings.TrimSpace(os.Getenv("LYONEX_BASE_URL")); base != "" && !SameOrigin(base, p.BaseURL) {
		return "", false
	}
	if len(pf.Profiles) != 0 {
		owner := pf.profileByName(pf.Active)
		if owner == nil {
			owner = &pf.Profiles[0]
		}
		if owner.Name != p.Name || !SameOrigin(owner.BaseURL, p.BaseURL) {
			return "", false
		}
	}
	return key, true
}

func (p Profile) ModelKey() string {
	key, _ := p.ModelCredential()
	return key
}

func SelectedConnection(name, overrideBaseURL, overrideModel, overrideAPI string) (Profile, string, bool) {
	p := resolveProfile(name, overrideBaseURL, overrideModel, overrideAPI, true)
	key, available := p.ModelCredential()

	configured := strings.TrimSpace(p.BaseURL) != "" && strings.TrimSpace(p.Model) != ""
	return p, key, configured && available
}

type PinnedFile struct {
	Items []string `json:"items"`
}

// LoadPinned returns persisted pinned entries from ConfigDir/pinned.json.
func LoadPinned() ([]string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, "pinned.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var pf PinnedFile
	if err := json.Unmarshal(data, &pf); err != nil {
		return nil, err
	}
	return pf.Items, nil
}

// SavePinned writes pinned entries to ConfigDir/pinned.json with 0600 permissions.
func SavePinned(items []string) error {
	dir, err := ConfigDir()
	if err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(items))
	clean := make([]string, 0, len(items))
	for _, it := range items {
		it = strings.TrimSpace(it)
		if it == "" {
			continue
		}
		if _, dup := seen[it]; dup {
			continue
		}
		seen[it] = struct{}{}
		clean = append(clean, it)
	}
	data, err := json.MarshalIndent(PinnedFile{Items: clean}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return WriteFileSecure(filepath.Join(dir, "pinned.json"), data)
}
