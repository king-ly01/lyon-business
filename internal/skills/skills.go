package skills

import (
	"fmt"
	"github.com/king-ly01/lyon-business/internal/osport"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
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
	ScopeBuiltin = "builtin"

	maxPromptBodyBytes  = 2000
	maxSkillFileBytes   = 1 << 20
	maxGlobalIndexBytes = 2048

	// defaultGlobalDir is reported when neither the config directory nor a home
	// directory can be resolved. It is informational and not expected to exist.
	defaultGlobalDir = "~/.config/lyon-business/skills"
)

func externalSkillsFlagPath() string {
	if cfgDir, err := config.ConfigDir(); err == nil {
		if cfgDir = strings.TrimSpace(cfgDir); cfgDir != "" {
			return filepath.Join(cfgDir, "external-skills")
		}
	}
	return ""
}

// ExternalSkillsEnabled reports whether third-party tool skill directories
// (.codex/.claude/.cursor/.gemini/.opencode/.agents) are included in discovery.
// Defaults to false so Lyon shows only its own skills unless opted in.
func ExternalSkillsEnabled() bool {
	if raw, ok := os.LookupEnv("LYON_EXTERNAL_SKILLS"); ok {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "1", "true", "on", "yes":
			return true
		case "0", "false", "off", "no":
			return false
		}
	}
	flagPath := externalSkillsFlagPath()
	if flagPath == "" {
		return false
	}
	data, err := os.ReadFile(flagPath)
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(string(data))) {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}

// SetExternalSkills persists whether third-party tool skill directories are discovered.
func SetExternalSkills(on bool) error {
	flagPath := externalSkillsFlagPath()
	if flagPath == "" {
		return fmt.Errorf("cannot resolve Lyon Business config directory")
	}
	if err := os.MkdirAll(filepath.Dir(flagPath), 0o700); err != nil {
		return err
	}
	val := "off\n"
	if on {
		val = "on\n"
	}
	return os.WriteFile(flagPath, []byte(val), 0o600)
}

// ExternalVendor returns the third-party tool name if this skill lives under an
// external vendor directory, or "" for Lyon-owned skills.
func (s Skill) ExternalVendor() string {
	loc := strings.ToLower(filepath.ToSlash(s.Path))
	switch {
	case strings.Contains(loc, "/.codex/") || strings.HasPrefix(loc, ".codex/"):
		return "Codex"
	case strings.Contains(loc, "/.claude/") || strings.HasPrefix(loc, ".claude/"):
		return "Claude"
	case strings.Contains(loc, "/.cursor/") || strings.HasPrefix(loc, ".cursor/"):
		return "Cursor"
	case strings.Contains(loc, "/.gemini/") || strings.HasPrefix(loc, ".gemini/"):
		return "Gemini"
	case strings.Contains(loc, "/.opencode/") || strings.HasPrefix(loc, ".opencode/"):
		return "OpenCode"
	case strings.Contains(loc, "/.agents/") || strings.HasPrefix(loc, ".agents/"):
		return "Agents"
	default:
		return ""
	}
}

// IsBuiltin reports whether the skill is a native Lyon built-in skill.
func (s Skill) IsBuiltin() bool {
	return s.Scope == ScopeBuiltin || strings.HasPrefix(s.Path, "builtin/")
}

// SortRank orders Lyon-owned skills ahead of external ones:
// 0 = Project, 1 = Lyon Global, 2 = Lyon Builtin, 3 = External.
func (s Skill) SortRank() int {
	if s.ExternalVendor() != "" {
		return 3
	}
	if s.IsBuiltin() {
		return 2
	}
	if s.Scope == ScopeGlobal {
		return 1
	}
	return 0
}

// SourceBadge returns a short human-readable origin badge for /skills UI.
func (s Skill) SourceBadge() string {
	if vendor := s.ExternalVendor(); vendor != "" {
		return "外部·" + vendor
	}
	if s.IsBuiltin() {
		return "Lyon 内置"
	}
	if s.Scope == ScopeGlobal {
		return "Lyon"
	}
	return "项目"
}

// BuiltinSkills returns Lyon Business's built-in native skill catalog.
func BuiltinSkills() []Skill {
	defs := []struct {
		name string
		desc string
		body string
	}{
		{"code-review", "系统化代码审查：正确性、边界条件、安全与性能回归核查", "# Code Review\n1. 先阅读改动上下文与调用方，逐项检查正确性、并发安全、错误处理、边界条件与资源泄漏。\n2. 优先标出阻断级/高危缺陷，给出最小修复建议与对应测试。\n3. 避免无关风格吹毛求疵，先给清晰结论与证据文件路径。"},
		{"systematic-debugging", "系统化排错：复现、二分定位根因、最小修复与回归测试", "# Systematic Debugging\n1. 先收集真实报错/日志/状态并构造最小复现，禁止盲猜乱改。\n2. 沿数据流逐层验证假设，锁定根因后再一次性做最小闭环修改。\n3. 补写回归测试并重新验证原复现路径与关联测试全通过。"},
		{"plan", "复杂任务架构设计：先调研影响面、列可执行方案与验收标准，再分步落地", "# Plan\n1. 先只读调研受影响模块、数据流与现有测试，明确约束与风险。\n2. 拆解为清晰有序的最小可验证步骤，标注待用户确认的关键决策。\n3. 获批后按步骤逐项落地并同步更新任务进度与回归验证结果。"},
		{"refactor", "安全重构：保持外部行为零回归的前提下消除重复、降低复杂度", "# Refactor\n1. 先确认现有测试覆盖率，对关键路径补齐保护性测试。\n2. 每次小步提取或化简后立即跑测试与静态检查，确保零警告、零行为漂移。\n3. 清理死代码与冗余依赖，输出清晰变更摘要。"},
		{"test-suite", "补齐高价值单元测试、边界/并发竞态测试与真实端到端回归测试", "# Test Suite\n1. 覆盖核心正常路径、边界空值、错误恢复与并发安全。\n2. 优先用隔离临时目录与本地回环服务，不污染用户真实环境。\n3. 跑通全部新增与既有测试，确认 100% 稳定通过。"},
		{"office-documents", "原生零脚本 DOCX / XLSX（含实时公式）/ PPTX 制作与排版验真", "# Office Documents\n1. 优先用原生工具或标准库生成结构清晰、无公式错误、样式统一的办公文档。\n2. 完成后执行版面与数据复核，确认无乱码、无截断、数值准确。"},
		{"visual-qa-check", "渲染截图、图表与界面视觉像素级巡检，核对排版与截断缺陷", "# Visual QA Check\n1. 实际渲染并查看视觉输出，逐项核查重叠、裁切、换行错位与对比度。\n2. 修复缺陷后重新渲染对比，直到无肉眼可见排版瑕疵。"},
		{"cad-3d-modeling", "参数化 3D 建模（STL / OBJ / 3MF）、几何校验与多视图预览", "# CAD 3D Modeling\n1. 明确尺寸单位、公差与装配约束，生成可复现的参数化模型。\n2. 校验流形完整性、边界盒与多角度渲染预览。"},
		{"multi-agent-swarm", "多子智能体并行协作、任务拆解、上下文隔离与结果汇总", "# Multi-Agent Swarm\n1. 按独立文件/模块拆分无冲突子任务，并行派发并明确验收标准。\n2. 汇总各子任务结果后统一执行集成构建与端到端回归验证。"},
	}
	out := make([]Skill, 0, len(defs))
	for _, d := range defs {
		out = append(out, Skill{
			Name:        d.name,
			Description: d.desc,
			Path:        "builtin/" + d.name + "/SKILL.md",
			Body:        d.body,
			Scope:       ScopeBuiltin,
		})
	}
	return out
}

// Catalog returns discovered skills combined with Lyon's built-in skills,
// deduplicated by name and sorted Project -> Lyon Global -> Lyon Builtin -> External.
func Catalog(workspace string) []Skill {
	found, _ := Discover(workspace)
	seen := make(map[string]struct{}, len(found)+12)
	out := make([]Skill, 0, len(found)+12)
	for _, s := range found {
		seen[s.Name] = struct{}{}
		out = append(out, s)
	}
	for _, b := range BuiltinSkills() {
		if _, ok := seen[b.Name]; !ok {
			seen[b.Name] = struct{}{}
			out = append(out, b)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].SortRank() < out[j].SortRank()
	})
	return out
}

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

var lyonVendors = [...]string{".lyon"}
var externalVendors = [...]string{".agents", ".codex", ".claude"}

// CompatGlobalDirs lists native, plugin and (when opted in) external shared skills
// in priority order. Unresolvable entries (the literal "~" fallback, empty paths)
// and duplicates are omitted, so the earliest occurrence of a directory wins.
func CompatGlobalDirs() []string {
	candidates := []string{GlobalDir()}
	candidates = append(candidates, plugins.InstalledSkillDirs(plugins.PluginsRoot())...)
	if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
		candidates = append(candidates, filepath.Join(appData, "lyon-rust", "skills"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		if home = strings.TrimSpace(home); home != "" {
			for _, vendor := range lyonVendors {
				candidates = append(candidates, filepath.Join(home, vendor, "skills"))
			}
			candidates = append(candidates,
				filepath.Join(home, ".config", "lyon-rust", "skills"),
				filepath.Join(home, ".config", "lyon", "skills"),
			)
			if ExternalSkillsEnabled() {
				for _, vendor := range externalVendors {
					candidates = append(candidates, filepath.Join(home, vendor, "skills"))
				}
				for _, extra := range []string{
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
		for _, vendor := range lyonVendors {
			specs = append(specs, DirSpec{Dir: filepath.Join(workspace, vendor, "skills"), Scope: ScopeProject})
		}
		if ExternalSkillsEnabled() {
			for _, vendor := range externalVendors {
				specs = append(specs, DirSpec{Dir: filepath.Join(workspace, vendor, "skills"), Scope: ScopeProject})
			}
		}
	}
	for _, dir := range CompatGlobalDirs() {
		specs = append(specs, DirSpec{Dir: dir, Scope: ScopeGlobal})
	}
	found, err := LoadFromDirs(specs)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(found, func(i, j int) bool {
		return found[i].SortRank() < found[j].SortRank()
	})
	return found, nil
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
