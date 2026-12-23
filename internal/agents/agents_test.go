package agents

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAgentFrontmatter(t *testing.T) {
	tools := []string{"read_file", "grep_search"}
	tests := []struct {
		name    string
		content string
		want    AgentDef
	}{
		{
			name:    "comma tools and metadata",
			content: "---\nname: 'Reviewer'\ndescription: \"Review: code\"\nmodel: gpt-4o\nmode: WorkTree\ntools: read_file, grep_search\nmax_steps: 12\n---\n\n Review changes. \n",
			want: AgentDef{
				Name: "Reviewer", Description: "Review: code", Model: "gpt-4o", Mode: "worktree",
				Tools: tools, MaxSteps: 12, SystemPrompt: "Review changes.",
			},
		},
		{
			name:    "quoted comma tools and filename fallback",
			content: "---\ntools: \"read_file, grep_search\"\nmode: AUTO\nmax_steps: invalid\n---\nBody",
			want:    AgentDef{Name: "fallback", Mode: "auto", Tools: tools, SystemPrompt: "Body"},
		},
		{
			name:    "inline tools and unknown mode",
			content: "---\ntools: ['read_file', \"grep_search\"]\nmode: unknown\nmax_steps: -1\n---",
			want:    AgentDef{Name: "fallback", Mode: "readonly", Tools: tools},
		},
		{
			name:    "bullet tools with BOM and CRLF",
			content: "\ufeff---  \r\ntools:\r\n  - read_file\r\n  - 'grep_search'\r\nmax_steps: 7\r\nmode: auto\r\n---\r\nOne\r\n---\r\nTwo\r\n",
			want:    AgentDef{Name: "fallback", Mode: "auto", Tools: tools, MaxSteps: 7, SystemPrompt: "One\n---\nTwo"},
		},
		{
			name:    "empty inline tools and quoted fallback escape",
			content: "---\ndescription: \"match \\w+\"\ntools: []\n---\nBody",
			want:    AgentDef{Name: "fallback", Description: `match \w+`, Mode: "readonly", SystemPrompt: "Body"},
		},
		{
			name:    "plain markdown",
			content: "\n# Heading\n\nBody\n",
			want:    AgentDef{Name: "fallback", Mode: "readonly", SystemPrompt: "# Heading\n\nBody"},
		},
		{
			name:    "unterminated frontmatter",
			content: "---\nname: broken\nmode: auto\nBody\n",
			want:    AgentDef{Name: "fallback", Mode: "readonly", SystemPrompt: "---\nname: broken\nmode: auto\nBody"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tt.want.Path = filepath.Join(dir, "fallback.md")
			tt.want.Scope = ScopeProject
			writeFile(t, tt.want.Path, tt.content)
			got, err := LoadFromDirs([]DirSpec{{Dir: dir, Scope: ScopeProject}})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, []AgentDef{tt.want}) {
				t.Errorf("got %+v, want [%+v]", got, tt.want)
			}
		})
	}
}

func TestDiscoverProjectOverridesGlobal(t *testing.T) {
	workspace := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	project := filepath.Join(workspace, ".lyon-business", "agents", "local.md")
	global := filepath.Join(xdg, "lyon-business", "agents")
	writeFile(t, project, "---\nname: Reviewer\n---\nproject")
	writeFile(t, filepath.Join(global, "reviewer.md"), "global")
	writeFile(t, filepath.Join(global, "writer.md"), "write")

	got, err := Discover(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "Reviewer" || got[0].Path != project || got[0].Scope != ScopeProject ||
		got[0].SystemPrompt != "project" || got[1].Name != "writer" || got[1].Scope != ScopeGlobal {
		t.Fatalf("expected project Reviewer and global writer, got %+v", got)
	}
	got, err = Discover("")
	if err != nil || len(got) != 2 || got[0].Scope != ScopeGlobal || got[0].SystemPrompt != "global" {
		t.Fatalf("expected global agents only, got %+v, %v", got, err)
	}
}

func TestDiscoverDefaultHomeConfigDir(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)

	globalFile := filepath.Join(home, ".config", "lyon-business", "agents", "auditor.md")
	writeFile(t, globalFile, "---\nmode: readonly\n---\naudit")

	got, err := Discover(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "auditor" || got[0].Scope != ScopeGlobal || got[0].Path != globalFile {
		t.Fatalf("expected default home global agent, got %+v", got)
	}
}

func TestLoadFromDirsToleranceAndSymlinks(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "agents")
	source := filepath.Join(root, "source.txt")
	writeFile(t, source, "linked")
	writeFile(t, filepath.Join(dir, "ignored.txt"), "ignored")
	writeFile(t, filepath.Join(dir, "sub.md", "nested.md"), "nested")
	writeFile(t, filepath.Join(dir, "z.md"), "---\nname: ALPHA\n---\nlate")
	writeFile(t, filepath.Join(dir, "b.md"), "---\nname: alpha\n---\nfirst")
	for name, target := range map[string]string{
		"a.md":      source,
		"dir.md":    filepath.Join(dir, "sub.md"),
		"broken.md": filepath.Join(root, "missing"),
	} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := LoadFromDirs([]DirSpec{
		{}, {Dir: filepath.Join(root, "missing")}, {Dir: source}, {Dir: dir, Scope: ScopeProject},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "a" || got[0].SystemPrompt != "linked" ||
		got[1].Name != "alpha" || got[1].SystemPrompt != "first" {
		t.Fatalf("expected linked agent then first alpha, got %+v", got)
	}
}

func TestFind(t *testing.T) {
	list := []AgentDef{{Name: ""}, {Name: "Writer"}, {Name: "Reviewer", SystemPrompt: "review"}}
	if got, ok := Find(list, " rEvIeWeR "); !ok || got.SystemPrompt != "review" {
		t.Errorf("Find returned %+v, %v", got, ok)
	}
	if _, ok := Find(list, ""); ok {
		t.Error("Find matched an empty query")
	}
	if _, ok := Find(list, "missing"); ok {
		t.Error("Find matched a missing agent")
	}
}

func TestAgentFrontmatterEffort(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{name: "omitted", content: "---\nname: a\n---\nbody", want: ""},
		{name: "none", content: "---\neffort: none\n---\nbody", want: "none"},
		{name: "off_to_none", content: "---\neffort: off\n---\nbody", want: "none"},
		{name: "default_to_none", content: "---\neffort: DEFAULT\n---\nbody", want: "none"},
		{name: "low", content: "---\neffort:  Low \n---\nbody", want: "low"},
		{name: "medium", content: "---\neffort: medium\n---\nbody", want: "medium"},
		{name: "med_to_medium", content: "---\neffort: \"Med\"\n---\nbody", want: "medium"},
		{name: "high", content: "---\neffort: HIGH\n---\nbody", want: "high"},
		{name: "unknown_ignored", content: "---\neffort: extreme\n---\nbody", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "worker.md"), tc.content)
			got, err := LoadFromDirs([]DirSpec{{Dir: dir, Scope: ScopeProject}})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].Effort != tc.want {
				t.Fatalf("Effort = %q (agents=%+v), want %q", got[0].Effort, got, tc.want)
			}
		})
	}
}

func TestDiscoverLyonAndLyonexPriority(t *testing.T) {
	t.Run("xdg_config_home_priority_order", func(t *testing.T) {
		root := t.TempDir()
		workspace := filepath.Join(root, "ws")
		xdg := filepath.Join(root, "xdg")
		t.Setenv("XDG_CONFIG_HOME", xdg)
		t.Setenv("HOME", filepath.Join(root, "home"))

		// 1. <ws>/.lyon-business/agents (highest priority)
		writeFile(t, filepath.Join(workspace, ".lyon-business", "agents", "shared.md"), "---\nname: Shared\neffort: high\n---\nfrom-project-lyon-business")
		writeFile(t, filepath.Join(workspace, ".lyon-business", "agents", "p1.md"), "only-project-lyon-business")

		// 2. <ws>/.lyon/agents
		writeFile(t, filepath.Join(workspace, ".lyon", "agents", "shared.md"), "---\nname: shared\n---\nfrom-project-lyon")
		writeFile(t, filepath.Join(workspace, ".lyon", "agents", "lyon-override.md"), "---\nname: LyonOverride\neffort: med\n---\nfrom-project-lyon")
		writeFile(t, filepath.Join(workspace, ".lyon", "agents", "p2.md"), "only-project-lyon")

		// 3. <xdg>/lyon-business/agents
		writeFile(t, filepath.Join(xdg, "lyon-business", "agents", "lyon-override.md"), "---\nname: lyonoverride\n---\nfrom-global-lyon-business")
		writeFile(t, filepath.Join(xdg, "lyon-business", "agents", "g-shared.md"), "---\nname: GShared\n---\nfrom-global-lyon-business")
		writeFile(t, filepath.Join(xdg, "lyon-business", "agents", "g1.md"), "only-global-lyon-business")

		// 4. <xdg>/lyon/agents (lowest priority)
		writeFile(t, filepath.Join(xdg, "lyon", "agents", "g-shared.md"), "---\nname: gshared\n---\nfrom-global-lyon")
		writeFile(t, filepath.Join(xdg, "lyon", "agents", "g2.md"), "---\neffort: low\n---\nonly-global-lyon")

		got, err := Discover(workspace)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 7 {
			t.Fatalf("len(got) = %d, want 7: %+v", len(got), got)
		}

		check := func(name, wantPrompt, wantScope, wantEffort string) {
			t.Helper()
			a, ok := Find(got, name)
			if !ok {
				t.Fatalf("missing agent %q in %+v", name, got)
			}
			if a.SystemPrompt != wantPrompt || a.Scope != wantScope || a.Effort != wantEffort {
				t.Errorf("agent %q = %+v, want prompt=%q scope=%q effort=%q", name, a, wantPrompt, wantScope, wantEffort)
			}
		}
		check("shared", "from-project-lyon-business", ScopeProject, "high")
		check("p1", "only-project-lyon-business", ScopeProject, "")
		check("lyonoverride", "from-project-lyon", ScopeProject, "medium")
		check("p2", "only-project-lyon", ScopeProject, "")
		check("gshared", "from-global-lyon-business", ScopeGlobal, "")
		check("g1", "only-global-lyon-business", ScopeGlobal, "")
		check("g2", "only-global-lyon", ScopeGlobal, "low")

		// Empty workspace discovers only global directories (lyon-business/agents > lyon/agents).
		globalOnly, err := Discover("")
		if err != nil {
			t.Fatal(err)
		}
		if len(globalOnly) != 4 {
			t.Fatalf("len(globalOnly) = %d, want 4: %+v", len(globalOnly), globalOnly)
		}
		if a, ok := Find(globalOnly, "lyonoverride"); !ok || a.SystemPrompt != "from-global-lyon-business" || a.Scope != ScopeGlobal {
			t.Errorf("empty workspace lyonoverride = %+v, ok=%v", a, ok)
		}
		if a, ok := Find(globalOnly, "g2"); !ok || a.SystemPrompt != "only-global-lyon" || a.Scope != ScopeGlobal {
			t.Errorf("empty workspace g2 = %+v, ok=%v", a, ok)
		}
	})

	t.Run("default_home_dot_config_lyon_agents", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv("HOME", home)

		globalLyonFile := filepath.Join(home, ".config", "lyon", "agents", "legacy-helper.md")
		writeFile(t, globalLyonFile, "---\neffort: off\n---\nlegacy global helper")

		got, err := Discover("")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Name != "legacy-helper" || got[0].Scope != ScopeGlobal ||
			got[0].Path != globalLyonFile || got[0].Effort != "none" || got[0].SystemPrompt != "legacy global helper" {
			t.Fatalf("unexpected default home .config/lyon/agents result: %+v", got)
		}
	})
}

func TestAgentPermissionCeiling(t *testing.T) {
	a := parseAgentFile("---\nname: qa\ntimeout_secs: 600\nmax_verify_rounds: 0\npermissions:\n  mode: plan\n  read: ask\n  write: deny\n  shell: deny\n  sandbox: read-only\n---\nInspect", "qa")
	if a.invalidLimits || a.TimeoutSecs != 600 || a.MaxVerifyRounds == nil || *a.MaxVerifyRounds != 0 || a.Permissions == nil || a.Permissions.Mode != "plan" || a.Permissions.Read != "ask" || a.Permissions.Write != "deny" || a.Permissions.Shell != "deny" || a.Permissions.Sandbox != "read-only" {
		t.Fatalf("%+v", a)
	}
	for _, field := range []string{"timeout_secs: 0", "timeout_secs: 601", "max_verify_rounds: 4", "max_verify_rounds: -1", "permissions:\n  shell: sometimes", "permissions: {\"web\":\"allow\"}"} {
		if !parseAgentFile("---\n"+field+"\n---\nInspect", "qa").invalidLimits {
			t.Fatal(field)
		}
	}
}
