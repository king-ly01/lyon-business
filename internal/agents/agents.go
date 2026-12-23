package agents

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/plugins"
)

const (
	ScopeProject = "project"
	ScopeGlobal  = "global"
)

// DirSpec pairs an agents directory with its scope ("project" or "global").
type DirSpec struct {
	Dir   string
	Scope string
}

type AgentPermCap = permissions.DelegateCap

// AgentDef describes a custom agent loaded from a markdown definition file.
type AgentDef struct {
	TimeoutSecs     int
	MaxVerifyRounds *int
	Permissions     *AgentPermCap
	invalidLimits   bool
	Name            string
	Description     string
	Model           string
	Mode            string // "readonly" (default), "worktree", or "auto"
	Effort          string // "", "none", "low", "medium", or "high"
	Tools           []string
	MaxSteps        int
	SystemPrompt    string
	Path            string
	Scope           string
}

// Discover loads project agents before global agents so project names take precedence.
func Discover(workspace string) ([]AgentDef, error) {
	var dirs []DirSpec
	if workspace = strings.TrimSpace(workspace); workspace != "" {
		dirs = append(dirs,
			DirSpec{Dir: config.WorkspacePath(workspace, "agents"), Scope: ScopeProject},
			DirSpec{Dir: filepath.Join(workspace, ".lyon", "agents"), Scope: ScopeProject},
		)
	}
	if dir, err := config.ConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		cleanDir := filepath.Clean(strings.TrimSpace(dir))
		dirs = append(dirs, DirSpec{Dir: filepath.Join(cleanDir, "agents"), Scope: ScopeGlobal})
		if parent := filepath.Dir(cleanDir); parent != "" && parent != cleanDir {
			dirs = append(dirs, DirSpec{Dir: filepath.Join(parent, "lyon", "agents"), Scope: ScopeGlobal})
		}
	}
	for _, pd := range plugins.InstalledAgentDirs(plugins.PluginsRoot()) {
		dirs = append(dirs, DirSpec{Dir: pd, Scope: ScopeGlobal})
	}
	return LoadFromDirs(dirs)
}

// LoadFromDirs keeps the first readable definition of each name in directory and filename order.
func LoadFromDirs(dirs []DirSpec) ([]AgentDef, error) {
	var list []AgentDef
	seen := make(map[string]struct{})
	for _, spec := range dirs {
		root := strings.TrimSpace(spec.Dir)
		if root == "" {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			ext := filepath.Ext(entry.Name())
			if !strings.EqualFold(ext, ".md") {
				continue
			}
			path := filepath.Join(root, entry.Name())
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			fallback := strings.TrimSuffix(entry.Name(), ext)
			agent := parseAgentFile(string(data), fallback)
			if agent.invalidLimits {
				return list, &os.PathError{Op: "invalid agent limits", Path: path, Err: os.ErrInvalid}
			}
			agent.Name = strings.TrimSpace(agent.Name)
			if agent.Name == "" {
				continue
			}
			key := strings.ToLower(agent.Name)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			agent.Path = path
			agent.Scope = spec.Scope
			list = append(list, agent)
		}
	}
	return list, nil
}

// Find looks up an agent by name, ignoring case.
func Find(list []AgentDef, name string) (AgentDef, bool) {
	target := strings.TrimSpace(name)
	if target == "" {
		return AgentDef{}, false
	}
	for _, agent := range list {
		if strings.EqualFold(strings.TrimSpace(agent.Name), target) {
			return agent, true
		}
	}
	return AgentDef{}, false
}

func parseAgentFile(content, fallback string) AgentDef {
	content = strings.TrimPrefix(content, "\ufeff")
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.ReplaceAll(content, "\r", "\n")
	agent := AgentDef{Name: strings.TrimSpace(fallback), Mode: "readonly", SystemPrompt: strings.TrimSpace(content)}
	firstLine, rest, ok := strings.Cut(content, "\n")
	if !ok || strings.TrimRight(firstLine, " \t") != "---" {
		return agent
	}
	lines := strings.Split(rest, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == "---" {
			parseFrontmatter(&agent, lines[:i])
			agent.SystemPrompt = strings.TrimSpace(strings.Join(lines[i+1:], "\n"))
			break
		}
	}
	return agent
}

func parseFrontmatter(agent *AgentDef, lines []string) {
	inTools, inPermissions := false, false
	for _, line := range lines {
		indented := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if inTools {
			if item, ok := cutBulletItem(line); ok {
				if tool := unquoteYAML(item); tool != "" {
					agent.Tools = append(agent.Tools, tool)
				}
				continue
			}
		}
		inTools = false
		key, raw, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value := unquoteYAML(raw)
		key = strings.ToLower(strings.TrimSpace(key))
		if inPermissions && indented {
			if !slices.Contains([]string{"read", "write", "shell", "mode", "sandbox"}, key) {
				agent.invalidLimits = true
				continue
			}
			data, _ := json.Marshal(map[string]string{key: value})
			if json.Unmarshal(data, agent.Permissions) != nil || !agent.Permissions.Valid() {
				agent.invalidLimits = true
			}
			continue
		}
		inPermissions = false
		switch key {
		case "permissions":
			agent.Permissions = &AgentPermCap{}
			inPermissions = value == ""
			if !inPermissions {
				d := json.NewDecoder(strings.NewReader(value))
				d.DisallowUnknownFields()
				if !json.Valid([]byte(value)) || d.Decode(agent.Permissions) != nil || !agent.Permissions.Valid() {
					agent.invalidLimits = true
				}
			}
		case "timeout_secs":
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > 600 {
				agent.invalidLimits = true
			}
			agent.TimeoutSecs = n
		case "max_verify_rounds":
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 || n > 3 {
				agent.invalidLimits = true
			}
			agent.MaxVerifyRounds = &n
		case "name":
			if value != "" {
				agent.Name = value
			}
		case "description":
			agent.Description = value
		case "model":
			agent.Model = value
		case "mode":
			agent.Mode = normalizeMode(value)
		case "effort":
			if eff := normalizeEffort(value); eff != "" {
				agent.Effort = eff
			}
		case "max_steps":
			if steps, err := strconv.Atoi(value); err == nil && steps > 0 {
				agent.MaxSteps = steps
			}
		case "tools":
			agent.Tools = nil
			trimmedRaw := strings.TrimSpace(raw)
			if trimmedRaw == "" {
				inTools = true
				continue
			}
			agent.Tools = parseToolList(value)
		}
	}
}

func normalizeMode(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "worktree":
		return "worktree"
	case "auto":
		return "auto"
	default:
		return "readonly"
	}
}

func normalizeEffort(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "none", "off", "default":
		return "none"
	case "low":
		return "low"
	case "medium", "med":
		return "medium"
	case "high":
		return "high"
	default:
		return ""
	}
}

func cutBulletItem(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, "-")
	if !ok {
		return "", false
	}
	if rest == "" {
		return "", true
	}
	if rest[0] != ' ' && rest[0] != '\t' {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

func parseToolList(value string) []string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		value = value[1 : len(value)-1]
	}
	var out []string
	for _, item := range splitCommaOutsideQuotes(value) {
		if tool := unquoteYAML(item); tool != "" {
			out = append(out, tool)
		}
	}
	return out
}

func splitCommaOutsideQuotes(s string) []string {
	var parts []string
	var quote byte
	escaped := false
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if quote == '"' && c == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == ',' {
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func unquoteYAML(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
		return strings.TrimSpace(strings.ReplaceAll(value[1:len(value)-1], "''", "'"))
	}
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		if s, err := strconv.Unquote(value); err == nil {
			return strings.TrimSpace(s)
		}
		inner := value[1 : len(value)-1]
		inner = strings.ReplaceAll(inner, `\"`, `"`)
		inner = strings.ReplaceAll(inner, `\\`, `\`)
		inner = strings.ReplaceAll(inner, `\n`, "\n")
		inner = strings.ReplaceAll(inner, `\t`, "\t")
		return strings.TrimSpace(inner)
	}
	return value
}
