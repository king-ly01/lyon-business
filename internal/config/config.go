package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/king-ly01/lyon-business/internal/osport"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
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
	DefaultAPI    string // one of the model.APILabels, or chat for the compatible wires
	DefaultKeyEnv string
	// AltKeyEnv is consulted only when DefaultKeyEnv names an unset variable.
	AltKeyEnv   string
	KeyOptional bool
	// URLRequired and ModelRequired mark presets a user must describe:
	// the resource URL of an Azure deployment has no default.
	URLRequired   bool
	ModelRequired bool
	// RegionRequired marks the preset whose root is derived, not typed:
	// the Bedrock runtime is regional, so the region names the endpoint.
	RegionRequired bool
}

// PresetRoots are the endpoints an explicitly selected native protocol
// falls back to in direct mode, when no base URL was given. Bedrock is not
// listed: its runtime root is regional, so resolveProfile derives it from
// the ambient region instead.
var PresetRoots = map[string]string{
	"anthropic": "https://api.anthropic.com/v1",
	"gemini":    "https://generativelanguage.googleapis.com/v1beta",
	"ollama":    "http://127.0.0.1:11434",
}

// BuiltinProviders returns the standard public provider presets. The
// legacy OpenAI-compatible Ollama picker keeps its place as ollama-openai;
// ollama itself is the native protocol for new connections.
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
			ID:           "ollama-openai",
			DisplayName:  "Ollama (OpenAI-compatible /v1)",
			DefaultURL:   "http://localhost:11434/v1",
			DefaultModel: "qwen2.5-coder:7b",
			DefaultAPI:   "chat",
			KeyOptional:  true,
		},
		{
			ID:            "anthropic",
			DisplayName:   "Anthropic Messages",
			DefaultURL:    "https://api.anthropic.com/v1",
			DefaultModel:  "claude-sonnet-4-5",
			DefaultAPI:    "anthropic",
			DefaultKeyEnv: "ANTHROPIC_API_KEY",
		},
		{
			ID:            "gemini",
			DisplayName:   "Google Gemini",
			DefaultURL:    "https://generativelanguage.googleapis.com/v1beta",
			DefaultModel:  "gemini-2.5-flash",
			DefaultAPI:    "gemini",
			DefaultKeyEnv: "GEMINI_API_KEY",
			AltKeyEnv:     "GOOGLE_API_KEY",
		},
		{
			ID:            "azure",
			DisplayName:   "Azure OpenAI Chat",
			DefaultAPI:    "azure",
			DefaultKeyEnv: "AZURE_OPENAI_API_KEY",
			URLRequired:   true,
			ModelRequired: true,
		},
		{
			ID:            "azure-responses",
			DisplayName:   "Azure OpenAI Responses",
			DefaultAPI:    "azure-responses",
			DefaultKeyEnv: "AZURE_OPENAI_API_KEY",
			URLRequired:   true,
			ModelRequired: true,
		},
		{
			ID:           "ollama",
			DisplayName:  "Ollama (Native)",
			DefaultURL:   "http://127.0.0.1:11434",
			DefaultModel: "qwen2.5-coder:7b",
			DefaultAPI:   "ollama",
			KeyOptional:  true,
		},
		{
			// No default URL: the runtime root follows the region the
			// user gives. No key binding: SigV4 reads the AWS pair itself
			// and a Bedrock API key is the optional AWS_BEARER_TOKEN_BEDROCK,
			// so the picker never prompts for a secret it cannot keep.
			ID:             "bedrock",
			DisplayName:    "Amazon Bedrock",
			DefaultAPI:     "bedrock",
			KeyOptional:    true,
			ModelRequired:  true,
			RegionRequired: true,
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
	AutoAPI      bool              `json:"-"`
	Env          map[string]string `json:"env,omitempty"`
	TmpDir       string            `json:"tmpdir,omitempty"`
	Fallback     []string          `json:"fallback,omitempty"`
	Name         string            `json:"name"`
	Provider     string            `json:"provider"`
	BaseURL      string            `json:"base_url"`
	Model        string            `json:"model"`
	API          string            `json:"api,omitempty"` // a model.APILabels value; empty means auto
	APIKeyEnv    string            `json:"api_key_env,omitempty"`
	Effort       string            `json:"effort,omitempty"`
	ModelEfforts map[string]string `json:"model_efforts,omitempty"`
	// Provider tuning. Each field is read only by the protocols that
	// define it and never sent generically; the pointers mark the ones
	// whose absence means "provider default".
	APIVersion  string `json:"api_version,omitempty"` // azure, azure-responses
	Auth        string `json:"auth,omitempty"`        // api-key | bearer | sigv4
	Region      string `json:"region,omitempty"`      // bedrock
	MaxTokens   *int   `json:"max_tokens,omitempty"`  // anthropic, gemini, bedrock
	PromptCache bool   `json:"prompt_cache,omitempty"`
	NumCtx      *int   `json:"num_ctx,omitempty"` // ollama
	KeepAlive   string `json:"keep_alive,omitempty"`
}

// Options is the provider tuning of the profile in the model package's
// shape, for Client.Configure. The optional integers are copied so the
// client never shares them with the saved profile.
func (p Profile) Options() model.Options {
	return model.Options{
		APIVersion:  p.APIVersion,
		AuthMode:    p.Auth,
		AWSRegion:   p.Region,
		MaxTokens:   copyOptionalInt(p.MaxTokens),
		PromptCache: p.PromptCache,
		NumCtx:      copyOptionalInt(p.NumCtx),
		KeepAlive:   p.KeepAlive,
		Profile:     p.Name,
	}
}

func copyOptionalInt(v *int) *int {
	if v == nil {
		return nil
	}
	n := *v
	return &n
}

// Validate reports a saved tuning field that is malformed, an API label no
// route knows, or a tuning field the protocol the profile was saved with
// cannot honor. The text never quotes the saved value.
func (p Profile) Validate() error {
	o := p.Options()
	if err := o.Validate(); err != nil {
		return err
	}
	if p.AutoAPI {
		return nil
	}
	sel := strings.ToLower(strings.TrimSpace(p.API))
	if sel == "" || sel == "auto" {
		return nil
	}
	api, err := model.ParseAPI(sel)
	if err != nil {
		return err
	}
	if o.APIVersion != "" && api != model.APIAzure && api != model.APIAzureResponses {
		return fmt.Errorf("%w: api_version requires azure or azure-responses", model.ErrInvalidOptions)
	}
	return model.CheckOptions(api, o)
}

type ProfilesFile struct {
	Env         map[string]string `json:"env,omitempty"`
	TmpDir      string            `json:"tmpdir,omitempty"`
	Active      string            `json:"active"`
	LastProfile string            `json:"last_profile,omitempty"`
	LastModel   string            `json:"last_model,omitempty"`
	Profiles    []Profile         `json:"profiles"`
}

// ConfigDir returns $XDG_CONFIG_HOME/lyon-business or ~/.config/lyon-business.
// A pre-rename lyonex directory is still used while lyon-business does not exist.
func ConfigDir() (string, error) {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return legacyRoot(filepath.Join(xdg, "lyon-business"), filepath.Join(xdg, "lyonex")), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return legacyRoot(filepath.Join(home, ".config", "lyon-business"), filepath.Join(home, ".config", "lyonex")), nil
}

// DataDir returns $XDG_DATA_HOME/lyon-business or ~/.local/share/lyon-business.
func DataDir() (string, error) {
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return legacyRoot(filepath.Join(xdg, "lyon-business"), filepath.Join(xdg, "lyonex")), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return legacyRoot(filepath.Join(home, ".local", "share", "lyon-business"), filepath.Join(home, ".local", "share", "lyonex")), nil
}

// legacyRoot keeps reading the pre-rename directory until the new one exists.
func legacyRoot(current, legacy string) string {
	if _, err := os.Stat(current); err == nil {
		return current
	}
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return current
}

// WorkspacePath joins workspace-relative project settings, falling back to the
// pre-rename .lyonex location when the file only exists there.
func WorkspacePath(workspace string, elems ...string) string {
	current := filepath.Join(append([]string{workspace, ".lyon-business"}, elems...)...)
	if _, err := os.Stat(current); err == nil {
		return current
	}
	legacy := filepath.Join(append([]string{workspace, ".lyonex"}, elems...)...)
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return current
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
	return filepath.Join(os.TempDir(), fmt.Sprintf("lyon-business-locks-%d", os.Getuid()))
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
	return writeSecure(path, createTemp, func(f *os.File) error { _, err := f.Write(data); return err })
}

// WriteSecureStream commits a streamed replacement under the same lock as WriteFileSecure.
func WriteSecureStream(path string, write func(*os.File) error) error {
	return WithTargetLock(path, func() error { return writeSecure(path, nil, write) })
}

func writeSecure(path string, createTemp TempFileCreator, write func(*os.File) error) error {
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
	if err := write(tmp); err != nil {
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
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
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

// EffectiveEffort returns the saved effort for modelID (per-model override > profile default).
func (p Profile) EffectiveEffort(modelID string) string {
	if mid := strings.TrimSpace(modelID); mid != "" && len(p.ModelEfforts) > 0 {
		if eff := strings.TrimSpace(p.ModelEfforts[mid]); eff != "" {
			return eff
		}
	}
	return strings.TrimSpace(p.Effort)
}

// SaveModelEffort persists effort for (profileName, modelID) into profiles.json atomically.
func SaveModelEffort(profileName, modelID, effort string) error {
	profileName = strings.TrimSpace(profileName)
	effort = strings.TrimSpace(effort)
	if profileName == "" || effort == "" {
		return nil
	}
	return UpdateProfiles(func(pf *ProfilesFile) error {
		p := pf.profileByName(profileName)
		if p == nil {
			return nil
		}
		p.Effort = effort
		if mid := strings.TrimSpace(modelID); mid != "" {
			if p.ModelEfforts == nil {
				p.ModelEfforts = map[string]string{}
			}
			p.ModelEfforts[mid] = effort
		}
		return nil
	})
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
		data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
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
		if v := strings.TrimSpace(osport.NamedEnv(p.APIKeyEnv)); v != "" {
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
const LangEnvVar = "LYON_BUSINESS_LANG"

// StartupLanguage is the language the process starts in: $LYON_BUSINESS_LANG when it
// is set to a non-blank value (normalized to a supported code), otherwise the
// persisted preference from LoadLanguage. The override never touches
// ConfigDir/language, so /language still switches and persists as usual.
func StartupLanguage() string {
	return envLanguage(os.Getenv(LangEnvVar), LoadLanguage())
}

// envLanguage resolves the startup language from the raw $LYON_BUSINESS_LANG value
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

// LoadGlobalMCPConfigs loads MCP server definitions from $XDG_CONFIG_HOME/lyon-business/mcp.json only.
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

// LoadProjectMCPConfigs loads MCP server definitions from <workspace>/.lyon-business/mcp.json only.
func LoadProjectMCPConfigs(workspace string) (map[string]MCPServerConfig, error) {
	dst := make(map[string]MCPServerConfig)
	if strings.TrimSpace(workspace) == "" {
		return dst, nil
	}
	if err := loadMCPFileInto(WorkspacePath(workspace, "mcp.json"), dst); err != nil {
		return nil, err
	}
	return dst, nil
}

// HasProjectMCPConfig reports whether <workspace>/.lyon-business/mcp.json exists as a non-directory file.
func HasProjectMCPConfig(workspace string) bool {
	if strings.TrimSpace(workspace) == "" {
		return false
	}
	info, err := os.Stat(WorkspacePath(workspace, "mcp.json"))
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
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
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

// LoadMCPConfigs loads and merges global ($XDG_CONFIG_HOME/lyon-business/mcp.json)
// and project (<workspace>/.lyon-business/mcp.json) MCP server definitions.
func LoadMCPConfigs(workspace string) (map[string]MCPServerConfig, error) {
	merged := make(map[string]MCPServerConfig)
	if dir, err := ConfigDir(); err == nil {
		if err := loadMCPFileInto(filepath.Join(dir, "mcp.json"), merged); err != nil {
			return nil, err
		}
	}
	if workspace != "" {
		if err := loadMCPFileInto(WorkspacePath(workspace, "mcp.json"), merged); err != nil {
			return nil, err
		}
	}
	return merged, nil
}

// RuntimeProfile resolves overrides without looking up keys or inferring a
// provider from secret environment variables. Do not print the profile itself.
func RuntimeProfile(baseURL, model, api string) Profile {
	p, _ := ResolveRuntimeProfile("", baseURL, model, api)
	return p
}

func SelectedRuntimeProfile(name, baseURL, model, api string) Profile {
	p, _ := ResolveRuntimeProfile(name, baseURL, model, api)
	return p
}

// ResolveRuntimeProfile is the checked runtime selection: no key lookup and
// no provider inferred from secret environment variables. The error names a
// selector no route knows, a native selection that lacks the endpoint or
// model it needs, or a saved tuning field that is malformed or incompatible
// with the protocol the profile was saved with.
func ResolveRuntimeProfile(name, baseURL, model, api string) (Profile, error) {
	return resolveProfile(name, baseURL, model, api, "", false)
}

// RuntimeModel reports the selected model and protocol without looking up keys.
func RuntimeModel(baseURL, model, api string) (string, string) {
	p := RuntimeProfile(baseURL, model, api)
	return p.Model, p.API
}

// EnvAPIVersion and the region variables are the ambient tuning a protocol
// family reads when the profile saves none: never persisted, and ignored by
// every protocol that does not define the field.
const (
	EnvAPIVersion = "LYON_BUSINESS_API_VERSION"
	EnvAWSRegion  = "LYON_BUSINESS_AWS_REGION"
)

func ambientRegion() string {
	for _, name := range []string{EnvAWSRegion, "AWS_REGION", "AWS_DEFAULT_REGION"} {
		if v := strings.TrimSpace(osport.NamedEnv(name)); v != "" {
			return v
		}
	}
	return ""
}

// AmbientRegion is the region the environment names for Bedrock, from
// LYON_BUSINESS_AWS_REGION, AWS_REGION or AWS_DEFAULT_REGION: the default a
// picker offers before the user types one. Empty when none is set.
func AmbientRegion() string { return ambientRegion() }

// ErrModelRequired, ErrResourceURLRequired and ErrRegionRequired are the
// fixed texts for an explicit native selection that cannot be completed
// from presets.
var (
	ErrModelRequired       = errors.New("a model ID is required for this API protocol")
	ErrResourceURLRequired = errors.New("this API protocol requires the resource base URL")
	ErrRegionRequired      = errors.New("this API protocol requires an AWS region: pass --aws-region, set LYON_BUSINESS_AWS_REGION or AWS_REGION, or give the base URL")
)

// resolveProfile applies the selection order: the saved or active profile,
// the explicit API selector (--api over the saved api over LYON_BUSINESS_API; an
// explicit auto bypasses both), the base URL with its existing direct
// fallbacks (never the OpenAI inference for a native family, which takes its
// preset root instead), the model, then the tuning the ambient environment
// offers the resolved family. Auto resolves against the final URL and model,
// so a native host selects its native protocol while the profile keeps
// recording the selection as automatic. overrideRegion is the transient
// --aws-region: ahead of the ambient region when a Bedrock selection has
// no base URL and must derive its runtime root.
func resolveProfile(name, overrideBaseURL, overrideModel, overrideAPI, overrideRegion string, inferFromKeys bool) (Profile, error) {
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
	return resolveProfileFrom(p, overrideBaseURL, overrideModel, overrideAPI, overrideRegion, inferFromKeys)
}

// ResolveProfileFrom is the checked selection over one known profile: the
// profile a switch or a fresh connection landed on, saved or transient. It
// applies the same selector order and auto rules as ResolveRuntimeProfile
// without looking the profile up by name, and never infers a provider from
// secret environment variables.
func ResolveProfileFrom(p Profile, overrideBaseURL, overrideModel, overrideAPI string) (Profile, error) {
	return resolveProfileFrom(p, overrideBaseURL, overrideModel, overrideAPI, "", false)
}

func resolveProfileFrom(p Profile, overrideBaseURL, overrideModel, overrideAPI, overrideRegion string, inferFromKeys bool) (Profile, error) {
	// The saved tuning must be well-formed whatever the selection; whether
	// the protocol it was saved with can honor it only matters when that
	// protocol is the one selected.
	if err := p.Options().Validate(); err != nil {
		return p, err
	}
	savedSel := strings.ToLower(strings.TrimSpace(p.API))

	selector := savedSel
	if selector == "" {
		if v := strings.ToLower(strings.TrimSpace(osport.Getenv("API"))); v != "" {
			selector = v
		}
	}
	if strings.TrimSpace(overrideAPI) != "" {
		selector = strings.ToLower(strings.TrimSpace(overrideAPI))
	}
	// A failed selection still reports the selector it was resolving, so
	// the legacy wrappers see the API as the user gave it.
	fail := func(err error) (Profile, error) {
		p.API, p.AutoAPI = selector, selector == "" || selector == "auto"
		return p, err
	}
	explicit, selectorErr := model.ParseAPI(selector)
	if selector != "" && selector != "auto" && selectorErr != nil {
		return fail(selectorErr)
	}
	if selector == savedSel {
		if err := p.Validate(); err != nil {
			return fail(err)
		}
	}

	if strings.TrimSpace(overrideBaseURL) == "" {
		// LYON_BUSINESS_BASE_URL is the ambient root of every explicitly selected
		// protocol, native ones included: it is read before a preset root is
		// applied, so an operator can point an Anthropic or Gemini selection
		// at a gateway without editing the profile. A root saved by another
		// protocol family does not follow the selection either.
		envBase := strings.TrimSpace(osport.Getenv("BASE_URL"))
		nativeSelected := selectorErr == nil && explicit != model.APIChat && explicit != model.APIResponses
		if nativeSelected && p.BaseURL != "" && envBase != "" && !SameFamily(p.API, string(explicit)) {
			p.BaseURL = ""
		}
		if p.BaseURL == "" {
			if nativeSelected {
				// A selected provider family is never given the OpenAI
				// inference's base or key; it takes its own preset root.
				switch explicit {
				case model.APIAzure, model.APIAzureResponses:
					if envBase == "" {
						return fail(fmt.Errorf("%w: %s", ErrResourceURLRequired, explicit))
					}
				case model.APIBedrock:
					// The runtime is regional and has no regionless default:
					// the transient flag, else the ambient region, names the
					// root, and the profile keeps it.
					region := strings.ToLower(strings.TrimSpace(overrideRegion))
					if region == "" {
						region = ambientRegion()
					}
					if region == "" && envBase == "" {
						return fail(fmt.Errorf("%w: %s", ErrRegionRequired, explicit))
					}
					if envBase == "" {
						if err := (model.Options{AWSRegion: region}).Validate(); err != nil {
							return fail(err)
						}
						p.BaseURL = model.BedrockRuntimeRoot(region)
						if p.Provider == "" {
							p.Provider = string(explicit)
						}
					}
				}
				if p.BaseURL == "" {
					if envBase != "" {
						p.BaseURL = envBase
						if p.Provider == "" {
							p.Provider = "custom"
						}
					} else if root := PresetRoots[string(explicit)]; root != "" {
						p.BaseURL = root
						if p.Provider == "" {
							p.Provider = string(explicit)
						}
					} else {
						return fail(fmt.Errorf("%w: %s", ErrResourceURLRequired, explicit))
					}
				}
			} else if envBase != "" {
				p.BaseURL = envBase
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
	}

	if p.Model == "" {
		if v := strings.TrimSpace(osport.Getenv("MODEL")); v != "" {
			p.Model = v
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

	p.AutoAPI = selector == "" || selector == "auto"
	api, apiErr := model.ResolveAPI(selector, p.BaseURL, p.Model)
	if apiErr != nil {
		return fail(apiErr)
	}
	if explicit.Native() && strings.TrimSpace(p.Model) == "" {
		return fail(ErrModelRequired)
	}
	// Ambient tuning feeds only the family that defines the field: the
	// environment is ahead of the saved value (the CLI flag is layered over
	// both by the caller), and the transient region flag is ahead of the
	// ambient region.
	if api == model.APIAzure || api == model.APIAzureResponses {
		if v := strings.TrimSpace(os.Getenv(EnvAPIVersion)); v != "" {
			p.APIVersion = v
		}
	}
	if p.Region == "" && api == model.APIBedrock {
		p.Region = strings.ToLower(strings.TrimSpace(overrideRegion))
		if p.Region == "" {
			p.Region = ambientRegion()
		}
	}
	p.API = string(api)
	if p.Name == "" && p.Provider != "" {
		p.Name = p.Provider
	}

	return p, nil
}

// ResolveActiveConnection resolves the effective profile and API key from profiles.json,
// environment fallbacks, and explicit CLI flag overrides.
func ResolveActiveConnection(overrideBaseURL, overrideModel, overrideAPI string) (Profile, string, bool) {
	return SelectedConnection("", overrideBaseURL, overrideModel, overrideAPI)
}

// ResolveConnection is the checked connection selection; the error is the
// resolver's, and the key lookup is skipped when it fails.
func ResolveConnection(name, overrideBaseURL, overrideModel, overrideAPI string) (Profile, string, bool, error) {
	return ResolveConnectionWithRegion(name, overrideBaseURL, overrideModel, overrideAPI, "")
}

// ResolveConnectionMetadata is ResolveConnectionWithRegion for read-only
// inspection: the key is never read from disk and the returned key is empty.
func ResolveConnectionMetadata(name, overrideBaseURL, overrideModel, overrideAPI, overrideRegion string) (Profile, bool, error) {
	p, err := resolveProfile(name, overrideBaseURL, overrideModel, overrideAPI, overrideRegion, true)
	if err != nil {
		return p, false, err
	}
	_, available := p.ModelCredentialMetadata()
	configured := strings.TrimSpace(p.BaseURL) != "" && strings.TrimSpace(p.Model) != ""
	return p, configured && available, nil
}

// ResolveConnectionWithRegion is ResolveConnection under a transient
// --aws-region: the flag is the region a Bedrock selection without a base
// URL derives its runtime root from, ahead of LYON_BUSINESS_AWS_REGION and
// AWS_REGION; elsewhere the client applies it as signing tuning.
func ResolveConnectionWithRegion(name, overrideBaseURL, overrideModel, overrideAPI, overrideRegion string) (Profile, string, bool, error) {
	p, err := resolveProfile(name, overrideBaseURL, overrideModel, overrideAPI, overrideRegion, true)
	if err != nil {
		return p, "", false, err
	}
	key, available := p.ModelCredential()
	configured := strings.TrimSpace(p.BaseURL) != "" && strings.TrimSpace(p.Model) != ""
	return p, key, configured && available, nil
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
	return p.modelCredential(ResolveAPIKey)
}

// ModelCredentialMetadata is ModelCredential for callers that only need to
// know whether a credential exists (--runtime-info, --doctor): the saved
// key file is checked by stat, never read into memory.
func (p Profile) ModelCredentialMetadata() (string, bool) {
	_, ok := p.modelCredential(func(p Profile) string {
		if savedKeyPresent(p) {
			return savedKeyPlaceholder
		}
		return ""
	})
	return "", ok
}

// savedKeyPlaceholder stands in for a key file that exists but was not read.
const savedKeyPlaceholder = "\x00saved-key"

func (p Profile) modelCredential(savedKey func(Profile) string) (string, bool) {
	pf, err := LoadProfiles()
	if err != nil {
		return "", false
	}
	saved := pf.profileByName(p.Name)
	// An inferred provider name must not pick up an orphaned keys/<name>.key.
	key := strings.TrimSpace(os.Getenv(p.APIKeyEnv))
	if saved != nil && key == "" {
		key = savedKey(p)
	}
	if key != "" {
		// A saved credential belongs to the protocol family it was saved
		// with: the same origin does not make an Anthropic key an OpenAI
		// key. Chat/Responses and the two Azure variants share a family.
		// An unpinned (auto) profile follows the endpoint: it resolves to one
		// family here and is bound to it. Two unpinned selectors share the
		// legacy origin-only rule.
		savedAPI := ""
		if saved != nil {
			savedAPI = saved.API
			if savedAPI == "" || savedAPI == "auto" {
				savedAPI = p.API
			}
		}
		familyOK := savedAPI == "" || p.API == "" || SameFamily(savedAPI, p.API)
		if saved != nil && (!SameOrigin(saved.BaseURL, p.BaseURL) || !familyOK) {
			// The user may still opt a key in for the selected family by its
			// own conventional variable; it is never the saved family's key.
			if v := familyKeyEnv(p.API); v != "" {
				if opted := strings.TrimSpace(os.Getenv(v)); opted != "" {
					return opted, true
				}
			}
			return "", false
		}
		return key, true
	}
	if p.APIKeyEnv != "" {
		return "", false
	}
	key = strings.TrimSpace(osport.Getenv("API_KEY"))
	if key == "" {
		return "", true
	}
	if base := strings.TrimSpace(osport.Getenv("BASE_URL")); base != "" && !SameOrigin(base, p.BaseURL) {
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

// familyKeyEnv names the conventional credential variable of a native
// protocol family. The OpenAI-compatible wires return "": their key is the
// profile's, never inferred.
func familyKeyEnv(api string) string {
	switch model.API(api) {
	case model.APIAnthropic:
		return "ANTHROPIC_API_KEY"
	case model.APIGemini:
		return "GEMINI_API_KEY"
	case model.APIAzure, model.APIAzureResponses:
		return "AZURE_OPENAI_API_KEY"
	}
	return ""
}

// SameFamily reports whether two protocol selectors may share one saved
// credential: the OpenAI-compatible wires (chat, responses) and the two
// Azure variants are each one family, every native protocol is its own. An
// empty selector (auto) has no family and never matches another.
func SameFamily(a, b string) bool {
	family := func(s string) string {
		switch model.API(strings.ToLower(strings.TrimSpace(s))) {
		case model.APIChat, model.APIResponses:
			return "openai"
		case model.APIAzure, model.APIAzureResponses:
			return "azure"
		}
		return strings.ToLower(strings.TrimSpace(s))
	}
	fa, fb := family(a), family(b)
	return fa != "" && fa != "auto" && fa == fb
}

// savedKeyPresent reports whether the profile's keys/<name>.key exists and
// is a non-empty regular file, without opening it.
func savedKeyPresent(p Profile) bool {
	safe, err := sanitizeKeyName(p.Name)
	if err != nil {
		return false
	}
	dir, err := ConfigDir()
	if err != nil {
		return false
	}
	info, err := os.Stat(filepath.Join(dir, "keys", safe+".key"))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func (p Profile) ModelKey() string {
	key, _ := p.ModelCredential()
	return key
}

func SelectedConnection(name, overrideBaseURL, overrideModel, overrideAPI string) (Profile, string, bool) {
	p, err := resolveProfile(name, overrideBaseURL, overrideModel, overrideAPI, "", true)
	if err != nil {
		// Legacy callers cannot report the failure; they still see the
		// selection as far as it resolved, with the API as selected.
		p.API = model.Protocol(p.API, p.Model)
	}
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
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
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
