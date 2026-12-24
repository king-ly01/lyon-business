package skills

import (
	"fmt"
	"github.com/king-ly01/lyon-business/internal/osport"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/plugins"
)

// Skill is a discovered agent skill loaded from a SKILL.md file.
type Skill struct {
	Name        string
	Description string
	Path        string
	Body        string
	Scope       string
	rootDir     string
	dirName     string
}

// DirSpec pairs a skills container directory with its scope ("project" or "global").
type DirSpec struct {
	Dir   string
	Scope string
}

const (
	ScopeProject = "project"
	ScopeGlobal  = "global"

	maxPromptBodyBytes  = 2000
	maxSkillFileBytes   = 1 << 20
	maxGlobalIndexBytes = 2048

	// defaultGlobalDir is reported when neither the config directory nor a home
	// directory can be resolved. It is informational and not expected to exist.
	defaultGlobalDir = "~/.config/lyon-business/skills"
)

// GlobalDir returns Lyon Business's global skills directory: "skills" under the config
// directory ($XDG_CONFIG_HOME/lyon-business or ~/.config/lyon-business). If the config
// directory cannot be resolved it falls back to ~/.config/lyon-business/skills under
// the user's home directory, or to that literal path when no home is available.
func GlobalDir() string {
	if cfgDir, err := config.ConfigDir(); err == nil {
		if cfgDir = strings.TrimSpace(cfgDir); cfgDir != "" {
			return filepath.Join(cfgDir, "skills")
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		if home = strings.TrimSpace(home); home != "" {
			return filepath.Join(home, ".config", "lyon-business", "skills")
		}
	}
	return defaultGlobalDir
}

// ProjectDir returns the project skills directory inside workspace
// (<workspace>/.lyon-business/skills), or the relative .lyon-business/skills when workspace is
// empty or blank.
func ProjectDir(workspace string) string {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return filepath.Join(".lyon-business", "skills")
	}
	return config.WorkspacePath(workspace, "skills")
}

var sharedVendors = [...]string{".lyon", ".agents", ".codex", ".claude"}

// CompatGlobalDirs lists native, plugin and shared skills in priority order.
// Unresolvable entries
// (the literal "~" fallback, empty paths) and duplicates are omitted, so the
// earliest occurrence of a directory wins.
func CompatGlobalDirs() []string {
	candidates := []string{GlobalDir()}
	candidates = append(candidates, plugins.InstalledSkillDirs(plugins.PluginsRoot())...)
	if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
		candidates = append(candidates, filepath.Join(appData, "lyon-rust", "skills"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		if home = strings.TrimSpace(home); home != "" {
			for _, vendor := range sharedVendors {
				candidates = append(candidates, filepath.Join(home, vendor, "skills"))
			}
			for _, extra := range []string{
				filepath.Join(".config", "lyon-rust", "skills"),
				filepath.Join(".gemini", "skills"),
				filepath.Join(".gemini", "antigravity", "skills"),
				filepath.Join(".gemini", "antigravity-cli", "builtin", "skills"),
				filepath.Join(".cursor", "skills"),
				filepath.Join(".opencode", "skills"),
			} {
				candidates = append(candidates, filepath.Join(home, extra))
			}
		}
	}
	var dirs []string
	seen := make(map[string]struct{}, len(candidates))
	for _, dir := range candidates {
		dir = strings.TrimSpace(dir)
		if dir == "" || strings.HasPrefix(dir, "~") {
			continue
		}
		dir = filepath.Clean(dir)
		if _, dup := seen[dir]; dup {
			continue
		}
		seen[dir] = struct{}{}
		dirs = append(dirs, dir)
	}
	return dirs
}

// Discover loads project and global skills for a workspace. Project skills take
// precedence over global skills with the same name. An empty workspace means no
// workspace is active, so only global directories are scanned (never the cwd).
func Discover(workspace string) ([]Skill, error) {
	var specs []DirSpec
	workspace = strings.TrimSpace(workspace)
	if workspace != "" {
		specs = append(specs, DirSpec{Dir: ProjectDir(workspace), Scope: ScopeProject})
		for _, vendor := range sharedVendors {
			specs = append(specs, DirSpec{Dir: filepath.Join(workspace, vendor, "skills"), Scope: ScopeProject})
		}
	}
	for _, dir := range CompatGlobalDirs() {
		specs = append(specs, DirSpec{Dir: dir, Scope: ScopeGlobal})
	}
	return LoadFromDirs(specs)
}

// LoadFromDirs loads skills from each spec.Dir/*/SKILL.md. Missing or unreadable
// directories, dot-prefixed entries and invalid entries are skipped. Duplicate
// skill names keep the entry from the earliest directory.
func LoadFromDirs(dirs []DirSpec) ([]Skill, error) {
	var skills []Skill
	seen := make(map[string]struct{})

	for _, spec := range dirs {
		root := strings.TrimSpace(spec.Dir)
		if root == "" {
			continue
		}
		dirRoot, err := openSkillsRoot(root)
		if err != nil {
			continue
		}
		entries, err := fs.ReadDir(dirRoot.FS(), ".")
		if err != nil {
			dirRoot.Close()
			continue
		}
		for _, entry := range entries {
			if entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			data, err := readSkillFile(dirRoot, entry.Name())
			if err != nil {
				continue
			}
			name, description, body := parseSkillFile(string(data), entry.Name())
			if name == "" {
				continue
			}
			if _, exists := seen[name]; exists {
				continue
			}
			seen[name] = struct{}{}
			skills = append(skills, Skill{
				Name:        name,
				Description: description,
				Path:        filepath.Join(root, entry.Name(), "SKILL.md"),
				Body:        body,
				Scope:       spec.Scope,
				rootDir:     dirRoot.Name(),
				dirName:     entry.Name(),
			})
		}
		dirRoot.Close()
	}
	return skills, nil
}

func openSkillsRoot(path string) (*os.Root, error) {
	absRoot, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, err
	}
	return os.OpenRoot(realRoot)
}

func readSkillFile(dirRoot *os.Root, name string) ([]byte, error) {
	if name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, `/\`) {
		return nil, fs.ErrInvalid
	}
	entryInfo, err := dirRoot.Lstat(name)
	if err != nil {
		return nil, err
	}
	if entryInfo.Mode()&os.ModeSymlink != 0 || !entryInfo.IsDir() {
		return nil, fs.ErrInvalid
	}
	skillRoot, err := dirRoot.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	defer skillRoot.Close()
	dotInfo, err := skillRoot.Stat(".")
	if err != nil {
		return nil, err
	}
	if !dotInfo.IsDir() || !os.SameFile(entryInfo, dotInfo) {
		return nil, fs.ErrInvalid
	}
	fi, err := skillRoot.Lstat("SKILL.md")
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fs.ErrInvalid
	}
	f, err := skillRoot.Open("SKILL.md")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBoundedSkill(f, fi)
}

func readBoundedSkill(f *os.File, expected os.FileInfo) ([]byte, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || (expected != nil && !os.SameFile(expected, info)) {
		return nil, fs.ErrInvalid
	}
	if info.Size() > maxSkillFileBytes {
		return nil, syscall.EFBIG
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSkillFileBytes+1))
	if len(data) > maxSkillFileBytes {
		return nil, syscall.EFBIG
	}
	return data, err
}

// parseSkillFile parses optional YAML frontmatter and returns name, description,
// and body. If no name is present in frontmatter, dirName is used.
func parseSkillFile(content, dirName string) (name, description, body string) {
	content = strings.TrimPrefix(content, "\ufeff")
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.ReplaceAll(content, "\r", "\n")

	name = strings.TrimSpace(dirName)
	body = strings.TrimSpace(content)

	if !strings.HasPrefix(content, "---\n") && content != "---" {
		return name, description, body
	}

	rest := strings.TrimPrefix(content, "---\n")
	if content == "---" {
		rest = ""
	}
	end := -1
	lines := strings.Split(rest, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == "---" {
			end = i
			break
		}
	}
	if end == -1 {
		return name, description, body
	}

	frontmatter := lines[:end]
	bodyLines := lines[end+1:]
	body = strings.TrimSpace(strings.Join(bodyLines, "\n"))

	var parsedName, parsedDescription string
	for _, line := range frontmatter {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, value, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = unquoteYAML(strings.TrimSpace(value))
		switch key {
		case "name":
			parsedName = value
		case "description":
			parsedDescription = value
		}
	}

	if parsedName != "" {
		name = parsedName
	}
	description = parsedDescription
	return name, description, body
}

func unquoteYAML(value string) string {
	if len(value) < 2 {
		return value
	}
	if (value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'') {
		inner := value[1 : len(value)-1]
		if value[0] == '"' {
			inner = strings.ReplaceAll(inner, `\"`, `"`)
			inner = strings.ReplaceAll(inner, `\\`, `\`)
			inner = strings.ReplaceAll(inner, `\n`, "\n")
			inner = strings.ReplaceAll(inner, `\t`, "\t")
		} else {
			inner = strings.ReplaceAll(inner, "''", "'")
		}
		return strings.TrimSpace(inner)
	}
	return value
}

func (s Skill) readFallback() ([]byte, error) {
	if s.rootDir != "" {
		cleanPath := filepath.Clean(s.Path)
		dir, file := filepath.Split(cleanPath)
		dirName := filepath.Base(dir)
		if file != "SKILL.md" || (s.dirName != "" && dirName != s.dirName) {
			return nil, fs.ErrInvalid
		}
		root, err := openSkillsRoot(s.rootDir)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		if filepath.IsAbs(cleanPath) {
			parentRoot, err := openSkillsRoot(filepath.Dir(filepath.Dir(cleanPath)))
			if err != nil {
				return nil, err
			}
			defer parentRoot.Close()
			rootInfo, err := root.Stat(".")
			if err != nil {
				return nil, err
			}
			parentInfo, err := parentRoot.Stat(".")
			if err != nil {
				return nil, err
			}
			if !os.SameFile(rootInfo, parentInfo) {
				return nil, fs.ErrInvalid
			}
		}
		return readSkillFile(root, dirName)
	}
	f, err := osport.Open(s.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBoundedSkill(f, nil)
}

// Format renders a skill the way load_skill returns it: a header naming the
// skill, its scope, path and description, followed by the full body. An empty
// body falls back to the raw SKILL.md at Path.
func (s Skill) Format() (string, error) {
	body := s.Body
	if strings.TrimSpace(body) == "" && strings.TrimSpace(s.Path) != "" {
		data, err := s.readFallback()
		if err != nil {
			return "", fmt.Errorf("read skill %q: %w", s.Name, err)
		}
		body = string(data)
	}

	var b strings.Builder
	b.WriteString("Skill: ")
	b.WriteString(s.Name)
	if scope := strings.TrimSpace(s.Scope); scope != "" {
		b.WriteString(" (")
		b.WriteString(scope)
		b.WriteString(")")
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "Path: %s\n", s.Path)
	if description := strings.TrimSpace(s.Description); description != "" {
		fmt.Fprintf(&b, "Description: %s\n", s.Description)
	}
	b.WriteString("\n")
	b.WriteString(body)
	return b.String(), nil
}

// FormatPromptCatalog renders skills for inclusion in a ReAct system prompt.
// Non-global skills are rendered in full, with large bodies truncated to a
// bounded preview that points back to Path. Global skills are compressed into
// a compact name-only index bounded to maxGlobalIndexBytes, because load_skill
// and /skills return full details on demand.
func FormatPromptCatalog(skills []Skill) string {
	if len(skills) == 0 {
		return ""
	}
	var globals []Skill
	var b strings.Builder
	wroteHeader := false
	for _, skill := range skills {
		if skill.Scope == ScopeGlobal {
			globals = append(globals, skill)
			continue
		}
		if !wroteHeader {
			b.WriteString("## Available Skills\n\n")
			b.WriteString("Skills are reusable instructions. Follow the relevant skill when its description matches the task.\n")
			wroteHeader = true
		}
		b.WriteString("\n### ")
		b.WriteString(skill.Name)
		if skill.Scope != "" {
			b.WriteString(" (")
			b.WriteString(skill.Scope)
			b.WriteString(")")
		}
		b.WriteString("\nPath: ")
		b.WriteString(skill.Path)
		b.WriteString("\n")
		if skill.Description != "" {
			b.WriteString("Description: ")
			b.WriteString(skill.Description)
			b.WriteString("\n")
		}
		body := strings.TrimSpace(skill.Body)
		if body == "" {
			b.WriteString("\n")
			continue
		}
		b.WriteString("\n")
		if len(body) > maxPromptBodyBytes {
			preview := truncateUTF8(body, maxPromptBodyBytes)
			b.WriteString(preview)
			b.WriteString("\n...\n[truncated; read the full skill at ")
			b.WriteString(skill.Path)
			b.WriteString("]\n")
		} else {
			b.WriteString(body)
			b.WriteString("\n")
		}
	}
	if len(globals) == 0 {
		return b.String()
	}
	if wroteHeader {
		b.WriteString("\n")
	}
	b.WriteString(formatGlobalSkillsIndex(globals))
	return b.String()
}

// formatGlobalSkillsIndex renders global skills as a compact name-only index
// bounded to maxGlobalIndexBytes total.
func formatGlobalSkillsIndex(globals []Skill) string {
	if len(globals) == 0 {
		return ""
	}
	header := fmt.Sprintf("## Global Skills Index (%d available; use `load_skill` or `/skills` to view details)\n\n", len(globals))
	names := make([]string, len(globals))
	for i, skill := range globals {
		name := collapseWhitespace(skill.Name)
		if name == "" {
			name = "unnamed"
		}
		names[i] = name
	}

	truncSuffix := func(included int) string {
		rem := len(names) - included
		if included == 0 {
			return fmt.Sprintf("(%d skills available; use `/skills` or `load_skill`)\n", rem)
		}
		return fmt.Sprintf(" ... (+%d more; use `/skills` or `load_skill`)\n", rem)
	}

	var b strings.Builder
	b.Grow(min(maxGlobalIndexBytes, len(header)+len(names)*24))
	b.WriteString(header)

	included := 0
	for i, name := range names {
		token := "`" + name + "`"
		if i > 0 {
			token = ", " + token
		}
		neededAfter := 1 // trailing "\n"
		if i < len(names)-1 {
			neededAfter = len(truncSuffix(i + 1))
		}
		if b.Len()+len(token)+neededAfter > maxGlobalIndexBytes {
			break
		}
		b.WriteString(token)
		included = i + 1
	}

	if included < len(names) {
		suffix := truncSuffix(included)
		if b.Len()+len(suffix) <= maxGlobalIndexBytes {
			b.WriteString(suffix)
		}
	} else {
		b.WriteString("\n")
	}

	out := b.String()
	if len(out) > maxGlobalIndexBytes {
		out = truncateUTF8(out, maxGlobalIndexBytes)
	}
	return out
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
