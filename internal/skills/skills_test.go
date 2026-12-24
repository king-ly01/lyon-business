package skills

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func findSkill(skills []Skill, name string) (Skill, bool) {
	for _, s := range skills {
		if s.Name == name {
			return s, true
		}
	}
	return Skill{}, false
}

func TestParseSkillFile(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		dirName  string
		wantName string
		wantDesc string
		wantBody string
	}{
		{
			name:     "unquoted frontmatter",
			dirName:  "dir-name",
			content:  "---\nname: my-skill\ndescription: Does a useful thing\n---\n# Body\n\nContent here.\n",
			wantName: "my-skill",
			wantDesc: "Does a useful thing",
			wantBody: "# Body\n\nContent here.",
		},
		{
			name:     "double quoted values with crlf",
			dirName:  "dir-name",
			content:  "---\r\nname: \"quoted-skill\"\r\ndescription: \"Quoted: description\"\r\n---\r\nLine one\r\nLine two\r\n",
			wantName: "quoted-skill",
			wantDesc: "Quoted: description",
			wantBody: "Line one\nLine two",
		},
		{
			name:     "single quoted values",
			dirName:  "dir-name",
			content:  "---\nname: 'single-skill'\ndescription: 'It''s single quoted'\n---\nBody.\n",
			wantName: "single-skill",
			wantDesc: "It's single quoted",
			wantBody: "Body.",
		},
		{
			name:     "missing name falls back to directory name",
			dirName:  "fallback-name",
			content:  "---\ndescription: No name here\n---\nBody text.\n",
			wantName: "fallback-name",
			wantDesc: "No name here",
			wantBody: "Body text.",
		},
		{
			name:     "no frontmatter",
			dirName:  "plain-dir",
			content:  "# Plain Skill\n\nDo the thing.\n",
			wantName: "plain-dir",
			wantDesc: "",
			wantBody: "# Plain Skill\n\nDo the thing.",
		},
		{
			name:     "unterminated frontmatter treated as body",
			dirName:  "unterminated",
			content:  "---\nname: broken\nBody text.\n",
			wantName: "unterminated",
			wantDesc: "",
			wantBody: "---\nname: broken\nBody text.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, desc, body := parseSkillFile(tt.content, tt.dirName)
			if name != tt.wantName {
				t.Errorf("name = %q, want %q", name, tt.wantName)
			}
			if desc != tt.wantDesc {
				t.Errorf("description = %q, want %q", desc, tt.wantDesc)
			}
			if body != tt.wantBody {
				t.Errorf("body = %q, want %q", body, tt.wantBody)
			}
		})
	}
}

func TestDiscoverProjectOverridesGlobal(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	xdg := filepath.Join(root, "xdg")
	workspace := filepath.Join(root, "workspace")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("LYON_EXTERNAL_SKILLS", "1")

	// Project skill in .lyon-business/skills overrides global config skill.
	writeFile(t, filepath.Join(workspace, ".lyon-business", "skills", "shared", "SKILL.md"),
		"---\nname: shared\ndescription: project version\n---\nproject body\n")
	// Project .agents skill is also discovered.
	writeFile(t, filepath.Join(workspace, ".agents", "skills", "agents-only", "SKILL.md"),
		"---\nname: agents-only\ndescription: from agents\n---\nagents body\n")
	// Global config skill with same name as project skill loses.
	writeFile(t, filepath.Join(xdg, "lyon-business", "skills", "shared", "SKILL.md"),
		"---\nname: shared\ndescription: global version\n---\nglobal body\n")
	writeFile(t, filepath.Join(xdg, "lyon-business", "skills", "global-only", "SKILL.md"),
		"---\nname: global-only\ndescription: global unique\n---\nglobal unique body\n")
	// Global home .agents skill is discovered too.
	writeFile(t, filepath.Join(home, ".agents", "skills", "home-skill", "SKILL.md"),
		"---\nname: home-skill\ndescription: home skill\n---\nhome body\n")

	skills, err := Discover(workspace)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(skills) != 4 {
		t.Fatalf("len(skills) = %d, want 4: %+v", len(skills), skills)
	}

	shared, ok := findSkill(skills, "shared")
	if !ok {
		t.Fatal("shared skill not found")
	}
	if shared.Scope != ScopeProject {
		t.Errorf("shared scope = %q, want project", shared.Scope)
	}
	if shared.Description != "project version" || shared.Body != "project body" {
		t.Errorf("shared = %+v, want project version", shared)
	}
	if !strings.HasPrefix(shared.Path, workspace) {
		t.Errorf("shared path = %q, want under workspace", shared.Path)
	}

	agents, ok := findSkill(skills, "agents-only")
	if !ok {
		t.Fatal("agents-only skill not found")
	}
	if agents.Scope != ScopeProject {
		t.Errorf("agents-only scope = %q, want project", agents.Scope)
	}

	global, ok := findSkill(skills, "global-only")
	if !ok {
		t.Fatal("global-only skill not found")
	}
	if global.Scope != ScopeGlobal {
		t.Errorf("global-only scope = %q, want global", global.Scope)
	}

	homeSkill, ok := findSkill(skills, "home-skill")
	if !ok {
		t.Fatal("home-skill not found")
	}
	if homeSkill.Scope != ScopeGlobal {
		t.Errorf("home-skill scope = %q, want global", homeSkill.Scope)
	}
}

func TestDiscoverEmptyWorkspace(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))

	writeFile(t, filepath.Join(root, "home", ".lyon", "skills", "lyon-home", "SKILL.md"),
		"---\nname: lyon-home\ndescription: works without workspace\n---\nbody\n")
	writeFile(t, filepath.Join(root, "home", ".agents", "skills", "home-only", "SKILL.md"),
		"---\nname: home-only\ndescription: external vendor skill\n---\nbody\n")

	// Default (external skills off): only Lyon-owned skill is discovered.
	skills, err := Discover("")
	if err != nil {
		t.Fatalf("Discover empty workspace: %v", err)
	}
	if len(skills) != 1 || skills[0].Name != "lyon-home" {
		t.Fatalf("default skills = %+v, want only lyon-home (external excluded)", skills)
	}

	// Opt-in external skills: external skill is also discovered, sorted after Lyon skill.
	t.Setenv("LYON_EXTERNAL_SKILLS", "1")
	skills, err = Discover("")
	if err != nil {
		t.Fatalf("Discover empty workspace (external=1): %v", err)
	}
	if len(skills) != 2 || skills[0].Name != "lyon-home" || skills[1].Name != "home-only" {
		t.Fatalf("external=1 skills = %+v, want [lyon-home, home-only]", skills)
	}
}

func TestGlobalDir(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	xdg := filepath.Join(root, "xdg")

	tests := []struct {
		name string
		home string
		xdg  string
		want string
	}{
		{
			name: "default under HOME when XDG_CONFIG_HOME is empty",
			home: home,
			xdg:  "",
			want: filepath.Join(home, ".config", "lyon-business", "skills"),
		},
		{
			name: "default under HOME when XDG_CONFIG_HOME is blank",
			home: home,
			xdg:  "  \t",
			want: filepath.Join(home, ".config", "lyon-business", "skills"),
		},
		{
			name: "custom XDG_CONFIG_HOME wins over HOME",
			home: home,
			xdg:  xdg,
			want: filepath.Join(xdg, "lyon-business", "skills"),
		},
		{
			name: "literal fallback when neither config nor home resolves",
			home: "",
			xdg:  "",
			want: "~/.config/lyon-business/skills",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", tt.home)
			t.Setenv("XDG_CONFIG_HOME", tt.xdg)
			if got := GlobalDir(); got != tt.want {
				t.Errorf("GlobalDir() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestProjectDir(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "workspace")

	tests := []struct {
		name      string
		workspace string
		want      string
	}{
		{name: "workspace", workspace: ws, want: filepath.Join(ws, ".lyon-business", "skills")},
		{name: "blank padded workspace", workspace: "  " + ws + "\n", want: filepath.Join(ws, ".lyon-business", "skills")},
		{name: "empty workspace", workspace: "", want: ".lyon-business/skills"},
		{name: "whitespace only workspace", workspace: " \t ", want: ".lyon-business/skills"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ProjectDir(tt.workspace); got != tt.want {
				t.Errorf("ProjectDir(%q) = %q, want %q", tt.workspace, got, tt.want)
			}
		})
	}
}

// The system prompt advertises GlobalDir and ProjectDir as the places to install
// skills, so Discover must scan exactly those directories.
func TestDiscoverScansGlobalDirAndProjectDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := filepath.Join(t.TempDir(), "workspace")

	writeFile(t, filepath.Join(ProjectDir(ws), "from-project", "SKILL.md"),
		"---\nname: from-project\ndescription: project\n---\nbody\n")
	writeFile(t, filepath.Join(GlobalDir(), "from-global", "SKILL.md"),
		"---\nname: from-global\ndescription: global\n---\nbody\n")

	got, err := Discover(ws)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(skills) = %d, want 2: %+v", len(got), got)
	}
	if s, ok := findSkill(got, "from-project"); !ok || s.Scope != ScopeProject {
		t.Errorf("from-project = %+v (found %v), want project scope", s, ok)
	}
	if s, ok := findSkill(got, "from-global"); !ok || s.Scope != ScopeGlobal {
		t.Errorf("from-global = %+v (found %v), want global scope", s, ok)
	}
}

func TestCompatGlobalDirs(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	xdg := filepath.Join(t.TempDir(), "xdg")

	tests := []struct {
		name     string
		home     string
		xdg      string
		external string
		want     []string
	}{
		{
			name: "default Lyon-only global dirs under HOME (no external vendors)",
			home: home,
			want: []string{
				filepath.Join(home, ".config", "lyon-business", "skills"),
				filepath.Join(home, ".lyon", "skills"),
				filepath.Join(home, ".config", "lyon-rust", "skills"),
				filepath.Join(home, ".config", "lyon", "skills"),
			},
		},
		{
			name:     "external=1 includes third-party vendor dirs after Lyon dirs",
			home:     home,
			external: "1",
			want: []string{
				filepath.Join(home, ".config", "lyon-business", "skills"),
				filepath.Join(home, ".lyon", "skills"),
				filepath.Join(home, ".config", "lyon-rust", "skills"),
				filepath.Join(home, ".config", "lyon", "skills"),
				filepath.Join(home, ".agents", "skills"),
				filepath.Join(home, ".codex", "skills"),
				filepath.Join(home, ".claude", "skills"),
				filepath.Join(home, ".gemini", "skills"),
				filepath.Join(home, ".gemini", "antigravity", "skills"),
				filepath.Join(home, ".gemini", "antigravity-cli", "builtin", "skills"),
				filepath.Join(home, ".cursor", "skills"),
				filepath.Join(home, ".opencode", "skills"),
			},
		},
		{
			name:     "XDG_CONFIG_HOME wins over HOME for the global dir (external=1)",
			home:     home,
			xdg:      xdg,
			external: "1",
			want: []string{
				filepath.Join(xdg, "lyon-business", "skills"),
				filepath.Join(home, ".lyon", "skills"),
				filepath.Join(home, ".config", "lyon-rust", "skills"),
				filepath.Join(home, ".config", "lyon", "skills"),
				filepath.Join(home, ".agents", "skills"),
				filepath.Join(home, ".codex", "skills"),
				filepath.Join(home, ".claude", "skills"),
				filepath.Join(home, ".gemini", "skills"),
				filepath.Join(home, ".gemini", "antigravity", "skills"),
				filepath.Join(home, ".gemini", "antigravity-cli", "builtin", "skills"),
				filepath.Join(home, ".cursor", "skills"),
				filepath.Join(home, ".opencode", "skills"),
			},
		},
		{
			name: "no HOME keeps only the XDG global dir, never the literal ~ fallback",
			home: "",
			xdg:  xdg,
			want: []string{filepath.Join(xdg, "lyon-business", "skills")},
		},
		{
			name: "neither HOME nor XDG_CONFIG_HOME yields no directories",
			home: "",
			xdg:  "",
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", tt.home)
			t.Setenv("XDG_CONFIG_HOME", tt.xdg)
			t.Setenv("LYON_EXTERNAL_SKILLS", tt.external)
			got := CompatGlobalDirs()
			if !slices.Equal(got, tt.want) {
				t.Errorf("CompatGlobalDirs() = %q, want %q", got, tt.want)
			}
			for _, dir := range got {
				if !filepath.IsAbs(dir) || strings.HasPrefix(dir, "~") {
					t.Errorf("CompatGlobalDirs() returned unresolved path %q", dir)
				}
			}
		})
	}
}

// skillRoots lists every directory Discover scans when external skills are enabled, highest priority first.
func skillRoots(workspace, home, xdg string) []string {
	return []string{
		filepath.Join(workspace, ".lyon-business", "skills"),
		filepath.Join(workspace, ".lyon", "skills"),
		filepath.Join(workspace, ".agents", "skills"),
		filepath.Join(workspace, ".codex", "skills"),
		filepath.Join(workspace, ".claude", "skills"),
		filepath.Join(xdg, "lyon-business", "skills"),
		filepath.Join(home, ".lyon", "skills"),
		filepath.Join(home, ".config", "lyon-rust", "skills"),
		filepath.Join(home, ".config", "lyon", "skills"),
		filepath.Join(home, ".agents", "skills"),
		filepath.Join(home, ".codex", "skills"),
		filepath.Join(home, ".claude", "skills"),
		filepath.Join(home, ".gemini", "skills"),
		filepath.Join(home, ".gemini", "antigravity", "skills"),
		filepath.Join(home, ".gemini", "antigravity-cli", "builtin", "skills"),
		filepath.Join(home, ".cursor", "skills"),
		filepath.Join(home, ".opencode", "skills"),
	}
}

// The same skill name in every root resolves to the earliest root, and removing
// that winner promotes the next root in order, which proves the full priority.
func TestDiscoverPriorityAcrossAllDirs(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	xdg := filepath.Join(root, "xdg")
	ws := filepath.Join(root, "workspace")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("LYON_EXTERNAL_SKILLS", "1")
	roots := skillRoots(ws, home, xdg)

	for i, dir := range roots {
		writeFile(t, filepath.Join(dir, "shared", "SKILL.md"),
			fmt.Sprintf("---\nname: shared\ndescription: root %d\n---\nroot %d body\n", i, i))
		writeFile(t, filepath.Join(dir, fmt.Sprintf("only-%d", i), "SKILL.md"),
			fmt.Sprintf("---\nname: only-%d\ndescription: unique to root %d\n---\nbody\n", i, i))
	}

	for winner, dir := range roots {
		skills, err := Discover(ws)
		if err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if len(skills) != len(roots)+1 {
			t.Fatalf("len(skills) = %d, want one shared skill plus %d unique ones: %+v", len(skills), len(roots), skills)
		}
		shared, ok := findSkill(skills, "shared")
		if !ok {
			t.Fatal("shared skill not found")
		}
		wantScope := ScopeGlobal
		if winner < 5 {
			wantScope = ScopeProject
		}
		if shared.Path != filepath.Join(dir, "shared", "SKILL.md") || shared.Description != fmt.Sprintf("root %d", winner) {
			t.Errorf("shared = %+v, want the copy in root %d (%s)", shared, winner, dir)
		}
		if shared.Scope != wantScope {
			t.Errorf("shared scope = %q, want %q", shared.Scope, wantScope)
		}
		for i, unique := range roots {
			uniqueScope := ScopeGlobal
			if i < 5 {
				uniqueScope = ScopeProject
			}
			s, ok := findSkill(skills, fmt.Sprintf("only-%d", i))
			if !ok || s.Path != filepath.Join(unique, fmt.Sprintf("only-%d", i), "SKILL.md") {
				t.Errorf("only-%d = %+v (found %v), want the copy in %s", i, s, ok, unique)
			} else if s.Scope != uniqueScope {
				t.Errorf("only-%d scope = %q, want %q", i, s.Scope, uniqueScope)
			}
		}
		if err := os.RemoveAll(filepath.Join(dir, "shared")); err != nil {
			t.Fatalf("remove shared from %s: %v", dir, err)
		}
	}

	skills, err := Discover(ws)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if _, ok := findSkill(skills, "shared"); ok || len(skills) != len(roots) {
		t.Errorf("after removing every shared copy, skills = %+v", skills)
	}
}

func TestLoadFromDirsSkipsDotPrefixedEntries(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{".system", ".git", ".DS_Store", ".hidden-skill"} {
		writeFile(t, filepath.Join(root, name, "SKILL.md"), "---\nname: "+strings.TrimPrefix(name, ".")+"\n---\nbody\n")
	}
	writeFile(t, filepath.Join(root, "visible", "SKILL.md"), "---\nname: visible\n---\nbody\n")

	skills, err := LoadFromDirs([]DirSpec{{Dir: root, Scope: ScopeProject}})
	if err != nil {
		t.Fatalf("LoadFromDirs: %v", err)
	}
	if len(skills) != 1 || skills[0].Name != "visible" {
		t.Fatalf("skills = %+v, want only the visible skill", skills)
	}
}

func TestSkillFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frontmatter-only", "SKILL.md")
	writeFile(t, path, "---\nname: frontmatter-only\n---\n")

	tests := []struct {
		name  string
		skill Skill
		want  string
	}{
		{
			name:  "header and body",
			skill: Skill{Name: "demo", Description: "Does things", Path: "/skills/demo/SKILL.md", Body: "Step one.", Scope: ScopeProject},
			want:  "Skill: demo (project)\nPath: /skills/demo/SKILL.md\nDescription: Does things\n\nStep one.",
		},
		{
			name:  "description and scope are optional",
			skill: Skill{Name: "demo", Path: "/skills/demo/SKILL.md", Body: "Step one."},
			want:  "Skill: demo\nPath: /skills/demo/SKILL.md\n\nStep one.",
		},
		{
			name:  "empty body falls back to the raw file",
			skill: Skill{Name: "frontmatter-only", Path: path, Scope: ScopeGlobal},
			want:  "Skill: frontmatter-only (global)\nPath: " + path + "\n\n---\nname: frontmatter-only\n---\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.skill.Format()
			if err != nil || got != tt.want {
				t.Errorf("Format() = (%q, %v), want (%q, nil)", got, err, tt.want)
			}
		})
	}

	if _, err := (Skill{Name: "gone", Path: filepath.Join(t.TempDir(), "missing", "SKILL.md")}).Format(); err == nil {
		t.Errorf("Format() with an unreadable path and empty body succeeded, want an error")
	}
}

func TestLoadFromDirsToleranceAndSymlinks(t *testing.T) {
	root := t.TempDir()
	skillsRoot := filepath.Join(root, "skills")
	realSkillDir := filepath.Join(root, "real-sources", "linked-skill")
	writeFile(t, filepath.Join(realSkillDir, "SKILL.md"), "linked body")
	skillsLink := filepath.Join(root, "skills-link")
	const raw = "---\nname: legitimate\n---\n"
	writeFile(t, filepath.Join(skillsRoot, "local", "SKILL.md"), raw)
	writeFile(t, filepath.Join(skillsRoot, `invalid\name`, "SKILL.md"), "invalid")
	writeFile(t, filepath.Join(skillsRoot, "nested", "child", "SKILL.md"), "nested")
	if err := os.Symlink(skillsRoot, skillsLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nested/child", filepath.Join(skillsRoot, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realSkillDir, filepath.Join(skillsRoot, "linked-skill")); err != nil {
		t.Fatalf("symlink skill dir: %v", err)
	}
	for name, target := range map[string]string{
		"external": filepath.Join(realSkillDir, "SKILL.md"),
		"internal": "../nested/child/SKILL.md",
	} {
		dir := filepath.Join(skillsRoot, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "SKILL.md")); err != nil {
			t.Fatal(err)
		}
	}

	// Invalid entries: a directory without SKILL.md, a regular file in place of a
	// skill dir, and a broken symlink.
	if err := os.MkdirAll(filepath.Join(skillsRoot, "empty-dir"), 0o755); err != nil {
		t.Fatalf("mkdir empty-dir: %v", err)
	}
	writeFile(t, filepath.Join(skillsRoot, "not-a-dir"), "stray file")
	if err := os.Symlink(filepath.Join(root, "does-not-exist"), filepath.Join(skillsRoot, "broken-link")); err != nil {
		t.Fatalf("broken symlink: %v", err)
	}

	specs := []DirSpec{
		{Dir: filepath.Join(root, "missing-dir"), Scope: ScopeProject},
		{Dir: "", Scope: ScopeGlobal},
		{Dir: skillsLink, Scope: ScopeProject},
	}

	skills, err := LoadFromDirs(specs)
	if err != nil {
		t.Fatalf("LoadFromDirs: %v", err)
	}
	if len(skills) != 1 {
		t.Fatalf("len(skills) = %d, want 1: %+v", len(skills), skills)
	}
	got := skills[0]
	if got.Name != "legitimate" || got.Path != filepath.Join(skillsLink, "local", "SKILL.md") || got.Body != "" {
		t.Errorf("skill = %+v", got)
	}
	if text, err := got.Format(); err != nil || !strings.HasSuffix(text, raw) {
		t.Errorf("Format() = %q, %v", text, err)
	}
	if got.Scope != ScopeProject {
		t.Errorf("scope = %q, want project", got.Scope)
	}
}

func TestSkillFileAtSizeLimit(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "demo", "SKILL.md")
	body := strings.Repeat("x", 1<<20)
	writeFile(t, path, body)
	got, err := LoadFromDirs([]DirSpec{{Dir: root}})
	if err != nil || len(got) != 1 || got[0].Body != body {
		t.Fatalf("expected one complete 1 MiB skill, got %d skills, err = %v", len(got), err)
	}
	if text, err := (Skill{Path: path}).Format(); err != nil || !strings.HasSuffix(text, body) {
		t.Fatalf("expected complete 1 MiB fallback, err = %v", err)
	}
}

func TestSkillFormatRejectsUnsafeFallback(t *testing.T) {
	// "fifo" needs mkfifo, so it is covered by skills_unix_test.go.
	for _, kind := range []string{"file link", "directory link", "directory", "oversized", "changed filename", "changed directory", "changed root same dir"} {
		t.Run(kind, func(t *testing.T) {
			assertUnsafeFallbackRejected(t, kind, nil)
		})
	}
}

// assertUnsafeFallbackRejected swaps the discovered SKILL.md for the unsafe shape
// named by kind and checks that Format and rediscovery both refuse it. replace
// only serves "fifo".
func assertUnsafeFallbackRejected(t *testing.T, kind string, replace func(path string) error) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "demo", "SKILL.md")
	writeFile(t, path, "---\nname: demo\n---\n")
	specs := []DirSpec{{Dir: root}}
	skills, err := LoadFromDirs(specs)
	if err != nil || len(skills) != 1 {
		t.Fatalf("discovery = %v, %v", skills, err)
	}
	s := skills[0]
	outside := filepath.Join(t.TempDir(), "SKILL.md")
	writeFile(t, outside, "outside")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	switch kind {
	case "file link":
		err = os.Symlink(outside, path)
	case "directory link":
		if err := os.Remove(filepath.Dir(path)); err != nil {
			t.Fatal(err)
		}
		err = os.Symlink(filepath.Dir(outside), filepath.Dir(path))
	case "directory":
		err = os.Mkdir(path, 0o755)
	case "fifo":
		err = replace(path)
	case "oversized":
		writeFile(t, path, strings.Repeat("x", (1<<20)+1))
	case "changed filename":
		s.Path = path + ".other"
		writeFile(t, s.Path, "other")
		writeFile(t, path, "original")
	case "changed directory":
		s.Path = outside
		writeFile(t, path, "original")
	case "changed root same dir":
		otherSkill := filepath.Join(t.TempDir(), "demo", "SKILL.md")
		writeFile(t, otherSkill, "other")
		s.Path = otherSkill
		writeFile(t, path, "original")
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Format(); err == nil {
		t.Error("Format accepted unsafe fallback")
	}
	if s.Path != path {
		return
	}
	if got, err := LoadFromDirs(specs); err != nil || len(got) != 0 {
		t.Errorf("rediscovered %d skills, err = %v", len(got), err)
	}
	// Synthetic skills have no trusted root. O_NOFOLLOW covers the final component.
	if kind != "directory link" {
		if _, err := (Skill{Path: path}).Format(); err == nil {
			t.Error("synthetic skill accepted unsafe fallback")
		}
	}
}

func TestFormatPromptCatalog(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	if got := FormatPromptCatalog(nil); got != "" {
		t.Fatalf("FormatPromptCatalog(nil) = %q, want empty", got)
	}
	if got := FormatPromptCatalog([]Skill{}); got != "" {
		t.Fatalf("FormatPromptCatalog(empty) = %q, want empty", got)
	}

	small := Skill{
		Name:        "small-skill",
		Description: "Concise instructions",
		Path:        "/fake/path/small/SKILL.md",
		Body:        "Short body content.",
		Scope:       ScopeProject,
	}
	largeBody := strings.Repeat("x", maxPromptBodyBytes+500)
	large := Skill{
		Name:        "large-skill",
		Description: "Large instructions",
		Path:        "/fake/path/large/SKILL.md",
		Body:        largeBody,
		Scope:       ScopeProject,
	}
	// Global skills are shared across workspaces and can be numerous, so only a
	// compact name-only index bounded to maxGlobalIndexBytes may reach the prompt.
	brief := Skill{
		Name:        "brief-skill",
		Description: "  Works   everywhere\n\tfor every task  ",
		Path:        "/fake/path/brief/SKILL.md",
		Body:        strings.Repeat("BRIEF-BODY ", 500),
		Scope:       ScopeGlobal,
	}
	wide := Skill{
		Name:        "wide",
		Description: strings.Repeat("技能", 1000),
		Path:        "/fake/path/wide/SKILL.md",
		Body:        strings.Repeat("WIDE-BODY ", 500),
		Scope:       ScopeGlobal,
	}
	const (
		available = "## Available Skills\n\nSkills are reusable instructions. Follow the relevant skill when its description matches the task.\n"
		index     = "## Global Skills Index (2 available; use `load_skill` or `/skills` to view details)"
	)

	// Project skills keep the full format; globals are indexed after them.
	out := FormatPromptCatalog([]Skill{small, brief, large, wide})
	if !strings.HasPrefix(out, available) {
		t.Errorf("catalog does not start with the full-skill header:\n%s", out)
	}
	for _, want := range []string{
		"### small-skill (project)\nPath: " + small.Path + "\nDescription: " + small.Description + "\n\n" + small.Body + "\n",
		"### large-skill (project)\nPath: " + large.Path + "\nDescription: " + large.Description + "\n",
		"\n...\n[truncated; read the full skill at " + large.Path + "]\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("catalog missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, largeBody) {
		t.Error("catalog contains the full oversized project body, want a bounded preview")
	}

	// Globals follow in input order as compact names only, without descriptions, paths, or bodies.
	heading := strings.Index(out, index)
	last := strings.Index(out, "### large-skill")
	if heading < last {
		t.Errorf("global index missing or before the full skills (index %d, full skills %d):\n%s", heading, last, out)
	}
	globalSection := out[heading:]
	if len(globalSection) > maxGlobalIndexBytes {
		t.Errorf("global index section length = %d, want <= %d", len(globalSection), maxGlobalIndexBytes)
	}
	if want := index + "\n\n`brief-skill`, `wide`\n"; globalSection != want {
		t.Errorf("global index = %q, want %q", globalSection, want)
	}
	for _, text := range []struct{ what, value string }{
		{"brief body", brief.Body},
		{"brief description", "Works everywhere"},
		{"brief path", brief.Path},
		{"wide body", wide.Body},
		{"wide description", "技能"},
		{"wide path", wide.Path},
	} {
		if strings.Contains(out, text.value) {
			t.Errorf("catalog contains the %s, want a compact name-only index", text.what)
		}
	}
	if !utf8.ValidString(out) {
		t.Error("catalog is not valid UTF-8")
	}

	// Global-only input has no full-skill section and preserves order.
	bare := Skill{Name: "bare", Description: " \n\t", Path: "/fake/path/bare/SKILL.md", Body: "BARE-BODY", Scope: ScopeGlobal}
	out = FormatPromptCatalog([]Skill{brief, bare, wide})
	wantGlobalOnly := "## Global Skills Index (3 available; use `load_skill` or `/skills` to view details)\n\n`brief-skill`, `bare`, `wide`\n"
	if out != wantGlobalOnly {
		t.Errorf("global-only catalog = %q, want %q", out, wantGlobalOnly)
	}
	if strings.Contains(out, "## Available Skills") || strings.Contains(out, "BODY") {
		t.Errorf("global-only catalog leaks a full-skill section or a body:\n%s", out)
	}
}

func TestFormatPromptCatalog99GlobalSkillsCappedAt2KiB(t *testing.T) {
	projectSkill := Skill{
		Name:        "project-workflow",
		Description: "Project-specific workflow instructions that must stay full",
		Path:        "/workspace/.lyon-business/skills/project-workflow/SKILL.md",
		Body:        "Always run unit tests and go vet before replying.",
		Scope:       ScopeProject,
	}
	input := []Skill{projectSkill}
	for i := 1; i <= 99; i++ {
		input = append(input, Skill{
			Name:        fmt.Sprintf("global-enterprise-skill-capability-%02d", i),
			Description: strings.Repeat("Very long global skill description ", 5),
			Path:        fmt.Sprintf("/global/config/skills/global-enterprise-skill-capability-%02d/SKILL.md", i),
			Body:        strings.Repeat("GLOBAL-BODY ", 100),
			Scope:       ScopeGlobal,
		})
	}

	out := FormatPromptCatalog(input)
	if !utf8.ValidString(out) {
		t.Fatal("catalog is not valid UTF-8")
	}
	// Project skill stays full.
	for _, want := range []string{
		"### project-workflow (project)",
		projectSkill.Path,
		projectSkill.Description,
		projectSkill.Body,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("catalog missing project skill detail %q", want)
		}
	}

	const headerPrefix = "## Global Skills Index (99 available; use `load_skill` or `/skills` to view details)"
	idx := strings.Index(out, headerPrefix)
	if idx < 0 {
		t.Fatalf("missing 99-skill global index header in:\n%s", out)
	}
	globalSection := out[idx:]
	if len(globalSection) > maxGlobalIndexBytes {
		t.Fatalf("global index section is %d bytes, want <= %d:\n%s", len(globalSection), maxGlobalIndexBytes, globalSection)
	}
	if !strings.Contains(globalSection, "global-enterprise-skill-capability-01") {
		t.Errorf("expected earliest global skill in index:\n%s", globalSection)
	}
	if !strings.Contains(globalSection, "... (+") || !strings.Contains(globalSection, "more; use `/skills` or `load_skill`)") {
		t.Errorf("expected truncation suffix for overflowing 99 global skills:\n%s", globalSection)
	}
	if strings.Contains(globalSection, "Very long global skill description") || strings.Contains(globalSection, "SKILL.md") || strings.Contains(globalSection, "GLOBAL-BODY") {
		t.Errorf("global index leaked descriptions, paths, or bodies:\n%s", globalSection)
	}
}
