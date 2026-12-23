package permissions

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/king-ly01/lyon-business/internal/sandbox"
)

func isolateConfig(t *testing.T) string {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	return cfg
}

func globalPolicyPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "lyon-business", "permissions.json")
}

func writeGlobalPolicy(t *testing.T, body string) {
	t.Helper()
	path := globalPolicyPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeProjectPolicy writes <ws>/.lyon-business/permissions.json directly, which keeps ws untrusted
// unlike SetRule(ScopeProject, ...), which auto-trusts the workspace.
func writeProjectPolicy(t *testing.T, ws, body string) {
	t.Helper()
	path := filepath.Join(ws, ".lyon-business", "permissions.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readTrustedFile(t *testing.T) []string {
	t.Helper()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "lyon-business", "trusted.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read trusted.json: %v", err)
	}
	var tf struct {
		Workspaces []string `json:"workspaces"`
	}
	if err := json.Unmarshal(data, &tf); err != nil {
		t.Fatalf("trusted.json is not {\"workspaces\":[...]}: %v\n%s", err, data)
	}
	return tf.Workspaces
}

func mustCanonical(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestPromptGrantsAreBoundToSessionWorkspaceAndMCPTool(t *testing.T) {
	isolateConfig(t)
	m, err := NewManager(t.TempDir(), CLIOverrides{AcceptEdits: true})
	if err != nil {
		t.Fatal(err)
	}
	if m.EffectiveSummary()[CapWrite] != Allow || m.EffectiveSummary()[CapShell] != Ask {
		t.Fatal("wrong accept-edits scope")
	}
	for tool, want := range map[string]Decision{"write_file": Allow, "edit_file": Allow, "apply_patch": Allow, "remember": Ask, "delegate": Ask, "browser": Ask} {
		if got, _ := m.EvaluateTool(CapWrite, tool); got != want {
			t.Fatalf("%s: got %s want %s", tool, got, want)
		}
	}
	if err := m.SetRule(ScopeGlobal, CapWrite, Deny); err != nil {
		t.Fatal(err)
	}
	if m.EffectiveSummary()[CapWrite] != Deny {
		t.Fatal("accept-edits overrode deny")
	}
	m.GrantSession(CapMCP, "a")
	m.GrantSession(CapShell, "shell")
	check := func(cap Capability, tool string, want Decision) {
		t.Helper()
		if got, _ := m.EvaluateTool(cap, tool); got != want {
			t.Fatalf("%s: got %s want %s", tool, got, want)
		}
	}
	check(CapMCP, "a", Allow)
	check(CapMCP, "b", Ask)
	check(CapShell, "background_run", Allow)
	m.SetSessionID("next")
	check(CapShell, "shell", Ask)
	m.SetSessionID(defaultSessionID)
	if err := m.ReloadWorkspace(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	check(CapShell, "shell", Ask)
	check(CapMCP, "a", Ask)
}

func TestGlobalAutoApprove(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()
	const global = `{"rules":{"web":"deny"}}`
	const project = `{"autoApprove":true,"rules":{"read":"ask","write":"ask","shell":"allow","web":"ask","mcp":"ask"}}`
	writeGlobalPolicy(t, global)
	writeProjectPolicy(t, ws, project)
	load := func() *Manager {
		t.Helper()
		m, err := NewManager(ws, CLIOverrides{})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := load()
	other := load()
	child := other.CloneForDelegate(t.TempDir(), false, false)
	before := m.EffectiveSummary()
	if m.GlobalAutoApprove() || before[CapShell] != Ask || before[CapWrite] != Ask {
		t.Fatal(before)
	}
	if err := m.SetGlobalAutoApprove(true); err != nil {
		t.Fatal(err)
	}
	for _, active := range []*Manager{m, other, child, load(), m.CloneForDelegate(t.TempDir(), false, true)} {
		if active.IsTrusted() || !active.GlobalAutoApprove() {
			t.Fatal("incorrect trust or auto approval")
		}
		for _, cap := range AllCapabilities {
			want := Allow
			if cap == CapWeb {
				want = Deny
			}
			if got, _ := active.EvaluateTool(cap, "test"); got != want {
				t.Errorf("%s: got %s, want %s", cap, got, want)
			}
		}
	}
	if got, plan := m.CloneForDelegate(ws, true, false).Evaluate(CapShell); got != Deny || !plan {
		t.Fatal(got, plan)
	}
	if err := m.SetGlobalAutoApprove(false); err != nil {
		t.Fatal(err)
	}
	for _, active := range []*Manager{m, other, child, load()} {
		if !reflect.DeepEqual(before, active.EffectiveSummary()) {
			t.Fatal(active.EffectiveSummary())
		}
	}
	for path, want := range map[string]string{globalPolicyPath(t): global, filepath.Join(ws, ".lyon-business", "permissions.json"): project} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("policy changed: %s: %s (%v)", path, got, err)
		}
	}
}

func TestGlobalAutoApproveSandboxAndInvalidSetting(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()
	writeProjectPolicy(t, ws, `{"sandbox":"read-only","rules":{"shell":"deny"}}`)
	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetGlobalAutoApprove(true); err != nil {
		t.Fatal(err)
	}
	for _, active := range []*Manager{m, m.CloneForDelegate(t.TempDir(), false, true)} {
		summary := active.EffectiveSummary()
		if active.EffectiveSandbox() != sandbox.ModeReadOnly || summary[CapWrite] != Deny || summary[CapShell] != Deny {
			t.Fatal(summary)
		}
	}
	path := filepath.Join(filepath.Dir(globalPolicyPath(t)), "auto-approve")
	for _, invalid := range []string{"on", "on ", "ON\n", "on\r\n", "on\n\n", "on\n" + strings.Repeat("x", 1<<20)} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if m.GlobalAutoApprove() {
			t.Fatalf("accepted malformed setting (%d bytes)", len(invalid))
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if m.GlobalAutoApprove() {
		t.Fatal("removed setting still active")
	}
	target := filepath.Join(ws, "external")
	if err := os.WriteFile(target, []byte("on\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skip(err)
	}
	if m.GlobalAutoApprove() || m.SetGlobalAutoApprove(false) == nil {
		t.Fatal("accepted symlink")
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "on\n" {
		t.Fatalf("symlink target modified: %q %v", data, err)
	}
}

func TestPrecedenceAndPlanMode(t *testing.T) {
	cfgTmp := t.TempDir()
	wsTmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgTmp)

	// Start with defaults
	m, err := NewManager(wsTmp, CLIOverrides{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if d, _ := m.Evaluate(CapRead); d != Allow {
		t.Fatalf("default read = %s, want allow", d)
	}
	if d, _ := m.Evaluate(CapWrite); d != Ask {
		t.Fatalf("default write = %s, want ask", d)
	}

	// Set global write=allow, shell=deny
	if err := m.SetRule(ScopeGlobal, CapWrite, Allow); err != nil {
		t.Fatalf("SetRule global: %v", err)
	}
	if err := m.SetRule(ScopeGlobal, CapShell, Deny); err != nil {
		t.Fatalf("SetRule global shell: %v", err)
	}

	// Set project write=deny; saving project policy auto-trusts the workspace.
	if err := m.SetRule(ScopeProject, CapWrite, Deny); err != nil {
		t.Fatalf("SetRule project: %v", err)
	}

	// Reload fresh manager with CLI AllowWrite=true (overrides project)
	m2, err := NewManager(wsTmp, CLIOverrides{AllowWrite: true})
	if err != nil {
		t.Fatalf("NewManager reload: %v", err)
	}
	if d, _ := m2.Evaluate(CapWrite); d != Allow {
		t.Errorf("CLI should override project: got %s, want allow", d)
	}
	if d, _ := m2.Evaluate(CapShell); d != Deny {
		t.Errorf("global shell deny should apply: got %s, want deny", d)
	}

	// Reload without CLI override -> trusted project deny wins over global allow
	m3, err := NewManager(wsTmp, CLIOverrides{})
	if err != nil {
		t.Fatalf("NewManager reload 2: %v", err)
	}
	if d, _ := m3.Evaluate(CapWrite); d != Deny {
		t.Errorf("project should override global: got %s, want deny", d)
	}

	// Plan mode blocks writes even if the CLI allowed them.
	m4, err := NewManager(wsTmp, CLIOverrides{Plan: true, AllowWrite: true})
	if err != nil {
		t.Fatalf("NewManager plan: %v", err)
	}
	if d, blocked := m4.Evaluate(CapWrite); d != Deny || !blocked {
		t.Errorf("plan mode write = (%s, %v), want (deny, true)", d, blocked)
	}
	if d, blocked := m4.Evaluate(CapRead); d != Allow || blocked {
		t.Errorf("plan mode read = (%s, %v), want (allow, false)", d, blocked)
	}
}

func TestPlanModeOverridesYolo(t *testing.T) {
	isolateConfig(t)
	m, err := NewManager(t.TempDir(), CLIOverrides{
		Plan:       true,
		AllowWrite: true,
		AllowShell: true,
		AllowWeb:   true,
		AllowMCP:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.EffectiveSandbox(); got != sandbox.ModeWorkspaceWrite {
		t.Errorf("plan sandbox = %s, want workspace-write", got)
	}
	nonRead := []Capability{CapWrite, CapShell, CapMCP, CapWeb}
	summary := m.EffectiveSummary()
	for _, cap := range nonRead {
		if got := m.EffectiveRule(cap); got != Allow {
			t.Errorf("underlying rule for %s = %s, want allow", cap, got)
		}
		if got, blocked := m.Evaluate(cap); got != Deny || !blocked {
			t.Errorf("plan Evaluate(%s) = (%s, %v), want (deny, true)", cap, got, blocked)
		}
		if summary[cap] != Deny {
			t.Errorf("plan summary[%s] = %s, want deny", cap, summary[cap])
		}
	}
	for _, rule := range []Decision{Allow, Ask, Deny} {
		if err := m.SetRule(ScopeSession, CapRead, rule); err != nil {
			t.Fatal(err)
		}
		if got, blocked := m.Evaluate(CapRead); got != rule || blocked {
			t.Errorf("plan Evaluate(read) = (%s, %v), want (%s, false)", got, blocked, rule)
		}
	}

	m.SetSessionMode(ModeAuto)
	if got, blocked := m.Evaluate(CapWrite); got != Deny || !blocked {
		t.Fatal("session auto bypassed explicit --plan")
	}
	m, err = NewManager(t.TempDir(), CLIOverrides{AllowWrite: true, AllowShell: true, AllowWeb: true, AllowMCP: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, cap := range nonRead {
		if got, blocked := m.Evaluate(cap); got != Allow || blocked {
			t.Errorf("auto Evaluate(%s) = (%s, %v), want (allow, false)", cap, got, blocked)
		}
	}
	if err := m.SetSandbox(ScopeSession, sandbox.ModeReadOnly); err != nil {
		t.Fatal(err)
	}
	if got, blocked := m.Evaluate(CapWrite); got != Deny || blocked {
		t.Errorf("read-only sandbox Evaluate(write) = (%s, %v), want (deny, false)", got, blocked)
	}
}

func TestGlobalDenyHoldsForTrustedProjectAndReloadWorkspace(t *testing.T) {
	cfgTmp := t.TempDir()
	ws1 := t.TempDir()
	ws2 := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgTmp)

	m, err := NewManager(ws1, CLIOverrides{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := m.SetRule(ScopeGlobal, CapShell, Deny); err != nil {
		t.Fatalf("SetRule global shell deny: %v", err)
	}
	// Saving project policy auto-trusts ws1, but even a trusted project cannot relax a global deny.
	if err := m.SetRule(ScopeProject, CapShell, Allow); err != nil {
		t.Fatalf("SetRule project shell allow: %v", err)
	}
	if err := m.SetRule(ScopeProject, CapWrite, Allow); err != nil {
		t.Fatalf("SetRule project write allow: %v", err)
	}

	mReloaded, err := NewManager(ws1, CLIOverrides{})
	if err != nil {
		t.Fatalf("NewManager reload: %v", err)
	}
	if !mReloaded.IsTrusted() {
		t.Fatalf("ws1 should be trusted after saving project policy")
	}
	if got := mReloaded.EffectiveRule(CapShell); got != Deny {
		t.Errorf("trusted project must NOT relax global explicit deny: got %s, want deny", got)
	}
	if got := mReloaded.EffectiveRule(CapWrite); got != Allow {
		t.Errorf("trusted project should override default ask: got %s, want allow", got)
	}

	// ws2 has project write=deny; ReloadWorkspace switches project policy immediately.
	mWS2, err := NewManager(ws2, CLIOverrides{})
	if err != nil {
		t.Fatalf("NewManager ws2: %v", err)
	}
	if err := mWS2.SetRule(ScopeProject, CapWrite, Deny); err != nil {
		t.Fatalf("SetRule ws2 write deny: %v", err)
	}
	if err := mReloaded.ReloadWorkspace(ws2); err != nil {
		t.Fatalf("ReloadWorkspace: %v", err)
	}
	if got := mReloaded.EffectiveRule(CapWrite); got != Deny {
		t.Errorf("after ReloadWorkspace(ws2), CapWrite = %s, want deny", got)
	}
	if got := mReloaded.EffectiveRule(CapShell); got != Deny {
		t.Errorf("after ReloadWorkspace(ws2), global CapShell = %s, want deny", got)
	}
}

func TestSandboxStrictnessPrecedence(t *testing.T) {
	cfgTmp := t.TempDir()
	ws := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgTmp)

	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.EffectiveSandbox(); got != sandbox.ModeWorkspaceWrite {
		t.Fatalf("default sandbox = %s, want workspace-write", got)
	}

	// Global read-only cannot be relaxed by project workspace-write or off.
	if err := m.SetSandbox(ScopeGlobal, sandbox.ModeReadOnly); err != nil {
		t.Fatal(err)
	}
	if err := m.SetSandbox(ScopeProject, sandbox.ModeOff); err != nil {
		t.Fatal(err)
	}
	m2, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if got := m2.EffectiveSandbox(); got != sandbox.ModeReadOnly {
		t.Fatalf("project must not relax global read-only sandbox, got %s", got)
	}

	// Global off + project workspace-write -> workspace-write (project tightens).
	if err := m2.SetSandbox(ScopeGlobal, sandbox.ModeOff); err != nil {
		t.Fatal(err)
	}
	if err := m2.SetSandbox(ScopeProject, sandbox.ModeWorkspaceWrite); err != nil {
		t.Fatal(err)
	}
	m3, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if got := m3.EffectiveSandbox(); got != sandbox.ModeWorkspaceWrite {
		t.Fatalf("project tightening global off = %s, want workspace-write", got)
	}

	// CLI & Session override take precedence.
	m4, err := NewManager(ws, CLIOverrides{Sandbox: sandbox.ModeOff})
	if err != nil {
		t.Fatal(err)
	}
	if got := m4.EffectiveSandbox(); got != sandbox.ModeOff {
		t.Fatalf("CLI sandbox override = %s, want off", got)
	}
	if err := m4.SetSandbox(ScopeSession, sandbox.ModeReadOnly); err != nil {
		t.Fatal(err)
	}
	if got := m4.EffectiveSandbox(); got != sandbox.ModeReadOnly {
		t.Fatalf("session sandbox override = %s, want read-only", got)
	}
}

func TestSandboxStaysStricterRegardlessOfTrust(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()
	writeGlobalPolicy(t, `{"sandbox":"read-only"}`)
	writeProjectPolicy(t, ws, `{"sandbox":"off"}`)

	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if m.IsTrusted() {
		t.Fatal("workspace with a hand-written policy must start untrusted")
	}
	if got := m.EffectiveSandbox(); got != sandbox.ModeReadOnly {
		t.Fatalf("untrusted project off over global read-only = %s, want read-only", got)
	}
	if err := TrustWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	if got := m.EffectiveSandbox(); got != sandbox.ModeReadOnly {
		t.Fatalf("trust must not relax the sandbox baseline, got %s, want read-only", got)
	}

	// Without a global setting the baseline is workspace-write for trusted and untrusted alike.
	if err := os.Remove(globalPolicyPath(t)); err != nil {
		t.Fatal(err)
	}
	mTrusted, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if got := mTrusted.EffectiveSandbox(); got != sandbox.ModeWorkspaceWrite {
		t.Fatalf("trusted project off over default baseline = %s, want workspace-write", got)
	}
	if err := RevokeWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	mUntrusted, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if got := mUntrusted.EffectiveSandbox(); got != sandbox.ModeWorkspaceWrite {
		t.Fatalf("untrusted project off over default baseline = %s, want workspace-write", got)
	}
}

func TestUntrustedProjectOnlyTightensRules(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()

	cases := []struct {
		name, global, project string
		cap                   Capability
		want                  Decision
	}{
		{"project allow cannot relax default ask", "", `{"rules":{"write":"allow"}}`, CapWrite, Ask},
		{"project ask tightens default allow", "", `{"rules":{"read":"ask"}}`, CapRead, Ask},
		{"project deny beats default ask", "", `{"rules":{"shell":"deny"}}`, CapShell, Deny},
		{"invalid project value is ignored", "", `{"rules":{"web":"sometimes"}}`, CapWeb, Ask},
		{"project allow matches global allow", `{"rules":{"shell":"allow"}}`, `{"rules":{"shell":"allow"}}`, CapShell, Allow},
		{"project ask tightens global allow", `{"rules":{"shell":"allow"}}`, `{"rules":{"shell":"ask"}}`, CapShell, Ask},
		{"project allow cannot relax global ask", `{"rules":{"write":"ask"}}`, `{"rules":{"write":"allow"}}`, CapWrite, Ask},
		{"project allow cannot relax global deny", `{"rules":{"web":"deny"}}`, `{"rules":{"web":"allow"}}`, CapWeb, Deny},
		{"project missing keeps global deny", `{"rules":{"web":"deny"}}`, `{"mode":"auto"}`, CapWeb, Deny},
		{"invalid global value falls back to default", `{"rules":{"web":"sometimes"}}`, `{"rules":{"web":"allow"}}`, CapWeb, Ask},
		{"invalid global value falls back to default without project rule", `{"rules":{"read":"sometimes"}}`, `{}`, CapRead, Allow},
		{"invalid both sides ignored", `{"rules":{"mcp":"sometimes"}}`, `{"rules":{"mcp":"sometimes"}}`, CapMCP, Ask},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Remove(globalPolicyPath(t)); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if tc.global != "" {
				writeGlobalPolicy(t, tc.global)
			}
			writeProjectPolicy(t, ws, tc.project)

			m, err := NewManager(ws, CLIOverrides{})
			if err != nil {
				t.Fatal(err)
			}
			if m.IsTrusted() {
				t.Fatal("hand-written project policy must leave the workspace untrusted")
			}
			if got := m.EffectiveRule(tc.cap); got != tc.want {
				t.Fatalf("global=%s project=%s: EffectiveRule(%s) = %s, want %s", tc.global, tc.project, tc.cap, got, tc.want)
			}
		})
	}
}

func TestUntrustedProjectModeOnlyTightens(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()

	cases := []struct {
		name, global, project string
		want                  Mode
	}{
		{"project plan tightens default auto", "", `{"mode":"plan"}`, ModePlan},
		{"project auto keeps default auto", "", `{"mode":"auto"}`, ModeAuto},
		{"invalid project mode is ignored", "", `{"mode":"yolo"}`, ModeAuto},
		{"project auto cannot relax global plan", `{"mode":"plan"}`, `{"mode":"auto"}`, ModePlan},
		{"invalid project mode keeps global plan", `{"mode":"plan"}`, `{"mode":"yolo"}`, ModePlan},
		{"invalid global mode falls back to auto", `{"mode":"yolo"}`, `{"mode":"auto"}`, ModeAuto},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Remove(globalPolicyPath(t)); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if tc.global != "" {
				writeGlobalPolicy(t, tc.global)
			}
			writeProjectPolicy(t, ws, tc.project)

			m, err := NewManager(ws, CLIOverrides{})
			if err != nil {
				t.Fatal(err)
			}
			if got := m.EffectiveMode(); got != tc.want {
				t.Fatalf("global=%s project=%s: EffectiveMode = %s, want %s", tc.global, tc.project, got, tc.want)
			}
			wantDecision := Ask
			if tc.want == ModePlan {
				wantDecision = Deny
			}
			if d, blocked := m.Evaluate(CapWrite); d != wantDecision || blocked != (tc.want == ModePlan) {
				t.Fatalf("mode %s: Evaluate(write) = (%s, %v), want (%s, %v)", tc.want, d, blocked, wantDecision, tc.want == ModePlan)
			}
		})
	}
}

func TestTrustedProjectOverridesExceptGlobalDeny(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()
	writeGlobalPolicy(t, `{"mode":"plan","rules":{"shell":"allow","web":"deny"}}`)
	writeProjectPolicy(t, ws, `{"mode":"auto","rules":{"write":"allow","read":"ask","shell":"ask","web":"allow"}}`)

	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	assertRules := func(stage string, want map[Capability]Decision, wantMode Mode) {
		t.Helper()
		for cap, dec := range want {
			if got := m.EffectiveRule(cap); got != dec {
				t.Errorf("%s: %s = %s, want %s", stage, cap, got, dec)
			}
		}
		if got := m.EffectiveMode(); got != wantMode {
			t.Errorf("%s: mode = %s, want %s", stage, got, wantMode)
		}
	}

	assertRules("untrusted", map[Capability]Decision{CapWrite: Ask, CapRead: Ask, CapShell: Ask, CapWeb: Deny}, ModePlan)
	if err := TrustWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	assertRules("trusted", map[Capability]Decision{CapWrite: Allow, CapRead: Ask, CapShell: Ask, CapWeb: Deny}, ModePlan)
	m.SetSessionMode(ModeAcceptEdits)
	if d, blocked := m.EvaluateTool(CapWrite, "write_file"); d != Deny || !blocked {
		t.Fatal("trusted project bypassed global plan")
	}
	if err := RevokeWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	assertRules("revoked", map[Capability]Decision{CapWrite: Ask, CapRead: Ask, CapShell: Ask, CapWeb: Deny}, ModePlan)
}

func TestSessionIsolationAcrossWorkspaceReload(t *testing.T) {
	isolateConfig(t)
	m, err := NewManager(t.TempDir(), CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	check := func(id string, write Decision, mode Mode, sb sandbox.Mode) {
		t.Helper()
		if got := m.SessionID(); got != id {
			t.Fatalf("SessionID = %q, want %q", got, id)
		}
		if got := m.EffectiveRule(CapWrite); got != write {
			t.Errorf("%s: write = %s, want %s", id, got, write)
		}
		if got := m.EffectiveMode(); got != mode {
			t.Errorf("%s: mode = %s, want %s", id, got, mode)
		}
		if got := m.EffectiveSandbox(); got != sb {
			t.Errorf("%s: sandbox = %s, want %s", id, got, sb)
		}
		if m.session.Rules == nil || !reflect.DeepEqual(m.session, m.sessions[id]) {
			t.Fatalf("%s: active policy is out of sync", id)
		}
	}
	check("__default__", Ask, ModeAuto, sandbox.ModeWorkspaceWrite)
	m.SetSessionID("sess-a")
	if err := m.SetRule(ScopeSession, CapWrite, Allow); err != nil {
		t.Fatal(err)
	}
	m.SetSessionMode(ModePlan)
	if err := m.SetSandbox(ScopeSession, sandbox.ModeReadOnly); err != nil {
		t.Fatal(err)
	}
	check("sess-a", Allow, ModePlan, sandbox.ModeReadOnly)
	m.SetSessionID("sess-b")
	check("sess-b", Ask, ModeAuto, sandbox.ModeWorkspaceWrite)
	if err := m.SetRule(ScopeSession, CapWrite, Deny); err != nil {
		t.Fatal(err)
	}
	m.SetSessionID("sess-a")
	check("sess-a", Allow, ModePlan, sandbox.ModeReadOnly)
	if err := m.ReloadWorkspace(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	check("sess-a", Allow, ModePlan, sandbox.ModeReadOnly)
	m.SetSessionID("sess-b")
	check("sess-b", Deny, ModeAuto, sandbox.ModeWorkspaceWrite)
	m.SetSessionID("sess-a")
	check("sess-a", Allow, ModePlan, sandbox.ModeReadOnly)
}

func TestZeroValueManagerDefaultSession(t *testing.T) {
	var m Manager
	if got := m.SessionID(); got != "__default__" {
		t.Fatalf("zero-value SessionID = %q", got)
	}
	if err := m.SetRule(ScopeSession, CapWrite, Allow); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", " \t\n"} {
		m.SetSessionID("other")
		m.SetSessionID(id)
		if m.SessionID() != defaultSessionID || m.EffectiveRule(CapWrite) != Allow {
			t.Fatalf("SetSessionID(%q) did not restore the default session", id)
		}
	}
}

func TestConcurrentSessionAccess(t *testing.T) {
	var m Manager
	m.SetSessionID("sess-a")
	m.SetSessionMode(ModePlan)
	var wg sync.WaitGroup
	for _, id := range []string{"sess-a", "sess-b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 500 {
				m.SetSessionID(id)
				if err := m.SetRule(ScopeSession, CapWrite, Allow); err != nil {
					t.Error(err)
					return
				}
				if d, blocked := m.Evaluate(CapWrite); (d == Deny) != blocked {
					t.Errorf("inconsistent write decision: %s, blocked=%v", d, blocked)
				}
				summary := m.EffectiveSummary()
				if (summary[CapWrite] == Deny) != (summary[CapShell] == Deny) {
					t.Errorf("summary mixed sessions: %v", summary)
				}
			}
		}()
	}
	wg.Wait()
}

func TestSessionAndCLIBeatProjectAndIgnoreInvalidValues(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()
	writeProjectPolicy(t, ws, `{"mode":"plan","rules":{"write":"deny","read":"deny"}}`)

	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetRule(ScopeSession, CapWrite, Decision("sometimes")); err != nil {
		t.Fatal(err)
	}
	m.SetSessionMode(Mode("yolo"))
	if got := m.EffectiveRule(CapWrite); got != Deny {
		t.Fatalf("invalid session rule must be ignored: write = %s, want deny", got)
	}
	if got := m.EffectiveMode(); got != ModePlan {
		t.Fatalf("invalid session mode must be ignored: mode = %s, want plan", got)
	}
	if err := m.SetRule(ScopeSession, CapWrite, Allow); err != nil {
		t.Fatal(err)
	}
	if got := m.EffectiveRule(CapWrite); got != Allow {
		t.Fatalf("valid session rule must beat untrusted project deny: write = %s, want allow", got)
	}
	m.SetSessionMode(ModeAuto)
	if got := m.EffectiveMode(); got != ModePlan {
		t.Fatalf("session auto bypassed project plan: %s", got)
	}

	mCLI, err := NewManager(ws, CLIOverrides{AllowWrite: true, Plan: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := mCLI.EffectiveRule(CapWrite); got != Allow {
		t.Fatalf("CLI rule must beat project deny: write = %s, want allow", got)
	}
	if got := mCLI.EffectiveMode(); got != ModePlan {
		t.Fatalf("CLI mode must beat project auto: mode = %s, want plan", got)
	}
}

func TestProjectSaveAutoTrustsWorkspace(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()

	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if m.IsTrusted() {
		t.Fatal("fresh workspace must not be trusted")
	}
	// Session and global changes say nothing about the workspace, so they must not trust it.
	changes := []func() error{
		func() error { return m.SetRule(ScopeSession, CapWeb, Allow) },
		func() error { return m.SetRule(ScopeGlobal, CapWeb, Allow) },
		func() error { return m.SetSandbox(ScopeSession, sandbox.ModeOff) },
		func() error { return m.SetSandbox(ScopeGlobal, sandbox.ModeOff) },
	}
	for _, change := range changes {
		if err := change(); err != nil {
			t.Fatal(err)
		}
		if m.IsTrusted() {
			t.Fatal("session/global change must not trust the workspace")
		}
	}
	if list, err := TrustedWorkspaces(); err != nil || len(list) != 0 {
		t.Fatalf("trusted list after session/global changes = %v, %v; want empty", list, err)
	}

	// A project rule save trusts the workspace, and the rule then applies without a reload.
	if err := m.SetRule(ScopeProject, CapWrite, Allow); err != nil {
		t.Fatalf("SetRule project: %v", err)
	}
	if !m.IsTrusted() {
		t.Fatal("SetRule(ScopeProject) must auto-trust the workspace")
	}
	if got := m.EffectiveRule(CapWrite); got != Allow {
		t.Fatalf("after auto-trust write = %s, want allow", got)
	}
	if list, err := TrustedWorkspaces(); err != nil || !reflect.DeepEqual(list, []string{mustCanonical(t, ws)}) {
		t.Fatalf("trusted list = %v, %v; want [%s]", list, err, mustCanonical(t, ws))
	}
	if got := readTrustedFile(t); !reflect.DeepEqual(got, []string{mustCanonical(t, ws)}) {
		t.Fatalf("trusted.json workspaces = %v, want [%s]", got, mustCanonical(t, ws))
	}

	// Revoking clamps the same project rule live.
	if err := m.RevokeCurrent(); err != nil {
		t.Fatalf("RevokeCurrent: %v", err)
	}
	if m.IsTrusted() {
		t.Fatal("RevokeCurrent must drop trust")
	}
	if got := m.EffectiveRule(CapWrite); got != Ask {
		t.Fatalf("after revoke untrusted project allow = %s, want ask", got)
	}

	// A project sandbox save trusts the workspace too.
	if err := m.SetSandbox(ScopeProject, sandbox.ModeReadOnly); err != nil {
		t.Fatalf("SetSandbox project: %v", err)
	}
	if !m.IsTrusted() {
		t.Fatal("SetSandbox(ScopeProject) must auto-trust the workspace")
	}
	if got := m.EffectiveRule(CapWrite); got != Allow {
		t.Fatalf("after sandbox auto-trust write = %s, want allow", got)
	}
}

func TestFailedProjectSaveDoesNotTrust(t *testing.T) {
	isolateConfig(t)
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	m, err := NewManager(notADir, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetRule(ScopeProject, CapWrite, Allow); err == nil {
		t.Fatal("SetRule(ScopeProject) on a non-directory must fail")
	}
	if err := m.SetSandbox(ScopeProject, sandbox.ModeOff); err == nil {
		t.Fatal("SetSandbox(ScopeProject) on a non-directory must fail")
	}
	if m.IsTrusted() {
		t.Fatal("a failed project save must not trust the workspace")
	}
	if list, err := TrustedWorkspaces(); err != nil || len(list) != 0 {
		t.Fatalf("trusted list = %v, %v; want empty", list, err)
	}

	mEmpty, err := NewManager("", CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if err := mEmpty.SetRule(ScopeProject, CapWrite, Allow); err == nil {
		t.Fatal("SetRule(ScopeProject) without a workspace must fail")
	}
	if err := mEmpty.SetSandbox(ScopeProject, sandbox.ModeOff); err == nil {
		t.Fatal("SetSandbox(ScopeProject) without a workspace must fail")
	}
	if mEmpty.IsTrusted() {
		t.Fatal("empty workspace must not be trusted")
	}
}

func TestReloadWorkspaceUpdatesTrust(t *testing.T) {
	isolateConfig(t)
	ws1 := t.TempDir()
	ws2 := t.TempDir()
	writeProjectPolicy(t, ws1, `{"rules":{"write":"allow"}}`)
	writeProjectPolicy(t, ws2, `{"rules":{"write":"allow"}}`)
	if err := TrustWorkspace(ws1); err != nil {
		t.Fatal(err)
	}

	m, err := NewManager(ws1, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if !m.IsTrusted() || m.EffectiveRule(CapWrite) != Allow {
		t.Fatalf("ws1: trusted=%v write=%s, want true allow", m.IsTrusted(), m.EffectiveRule(CapWrite))
	}
	if err := m.ReloadWorkspace(ws2); err != nil {
		t.Fatal(err)
	}
	if m.IsTrusted() || m.EffectiveRule(CapWrite) != Ask {
		t.Fatalf("ws2: trusted=%v write=%s, want false ask", m.IsTrusted(), m.EffectiveRule(CapWrite))
	}
	if err := m.TrustCurrent(); err != nil {
		t.Fatalf("TrustCurrent: %v", err)
	}
	if !m.IsTrusted() || m.EffectiveRule(CapWrite) != Allow {
		t.Fatalf("ws2 after TrustCurrent: trusted=%v write=%s, want true allow", m.IsTrusted(), m.EffectiveRule(CapWrite))
	}
	if got, want := readTrustedFile(t), []string{mustCanonical(t, ws1), mustCanonical(t, ws2)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("trusted.json = %v, want %v", got, want)
	}
	if err := m.RevokeCurrent(); err != nil {
		t.Fatalf("RevokeCurrent: %v", err)
	}
	if got, want := readTrustedFile(t), []string{mustCanonical(t, ws1)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("trusted.json after RevokeCurrent = %v, want %v", got, want)
	}
	if m.IsTrusted() {
		t.Fatal("RevokeCurrent must drop trust for the active workspace")
	}
}

// permissiveGlobalPolicy allows everything, so any deny observed beneath it comes from the
// fail-closed path and not from a restrictive baseline.
const permissiveGlobalPolicy = `{"mode":"auto","sandbox":"off","rules":{"read":"allow","write":"allow","shell":"allow","web":"allow","mcp":"allow"}}`

// assertFailClosed checks that every observable permission decision is the most restrictive one.
func assertFailClosed(t *testing.T, m *Manager) {
	t.Helper()
	if got := m.EffectiveMode(); got != ModePlan {
		t.Errorf("EffectiveMode = %s, want plan", got)
	}
	if got := m.EffectiveSandbox(); got != sandbox.ModeReadOnly {
		t.Errorf("EffectiveSandbox = %s, want read-only", got)
	}
	for _, cap := range AllCapabilities {
		if got := m.EffectiveRule(cap); got != Deny {
			t.Errorf("EffectiveRule(%s) = %s, want deny", cap, got)
		}
		if got, _ := m.Evaluate(cap); got != Deny {
			t.Errorf("Evaluate(%s) = %s, want deny", cap, got)
		}
	}
}

func TestNewManagerRejectsUnreadableOrMalformedPolicy(t *testing.T) {
	cases := []struct {
		name       string
		wantIs     error
		skipAsRoot bool
		setup      func(t *testing.T, ws string) string
	}{
		{"corrupt global policy", nil, false, func(t *testing.T, _ string) string {
			writeGlobalPolicy(t, `{bad`)
			return globalPolicyPath(t)
		}},
		{"corrupt project policy", nil, false, func(t *testing.T, ws string) string {
			writeProjectPolicy(t, ws, `{bad`)
			return filepath.Join(ws, ".lyon-business", "permissions.json")
		}},
		{"directory as global policy", syscall.EISDIR, false, func(t *testing.T, _ string) string {
			path := globalPolicyPath(t)
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
			return path
		}},
		{"directory as project policy", syscall.EISDIR, false, func(t *testing.T, ws string) string {
			path := filepath.Join(ws, ".lyon-business", "permissions.json")
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			return path
		}},
		{"unreadable global policy", os.ErrPermission, true, func(t *testing.T, _ string) string {
			writeGlobalPolicy(t, `{"rules":{"write":"allow"}}`)
			path := globalPolicyPath(t)
			makeUnreadable(t, path)
			return path
		}},
		{"unreadable project policy", os.ErrPermission, true, func(t *testing.T, ws string) string {
			writeProjectPolicy(t, ws, `{"rules":{"write":"allow"}}`)
			path := filepath.Join(ws, ".lyon-business", "permissions.json")
			makeUnreadable(t, path)
			return path
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipAsRoot && permissionBypass(t) {
				t.Skip("this process reads through file permissions")
			}
			isolateConfig(t)
			ws := t.TempDir()
			path := tc.setup(t, ws)

			m, err := NewManager(ws, CLIOverrides{})
			if err == nil {
				t.Fatalf("NewManager error = nil, want an error naming %s", path)
			}
			if m != nil {
				t.Error("NewManager must not return a manager together with an error")
			}
			if !strings.Contains(err.Error(), path) {
				t.Errorf("NewManager error = %q, want it to name %s", err, path)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("NewManager error = %q, want errors.Is(_, %v)", err, tc.wantIs)
			}
		})
	}
}

func TestReloadWorkspaceCorruptProjectPolicyFailsClosed(t *testing.T) {
	isolateConfig(t)
	writeGlobalPolicy(t, permissiveGlobalPolicy)
	corruptWS := t.TempDir()
	writeProjectPolicy(t, corruptWS, `{bad`)
	strictWS := t.TempDir()
	writeProjectPolicy(t, strictWS, `{"rules":{"write":"deny"}}`)

	if _, err := NewManager(corruptWS, CLIOverrides{}); err == nil {
		t.Fatal("NewManager with a corrupt project policy must fail")
	}

	m, err := NewManager(strictWS, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.EffectiveMode(); got != ModeAuto {
		t.Fatalf("before reload: mode = %s, want auto", got)
	}
	if got, want := m.EffectiveRule(CapRead), Allow; got != want {
		t.Fatalf("before reload: read = %s, want %s", got, want)
	}
	if got, want := m.EffectiveRule(CapWrite), Deny; got != want {
		t.Fatalf("before reload: write = %s, want %s from the strict project policy", got, want)
	}

	err = m.ReloadWorkspace(corruptWS)
	if err == nil {
		t.Fatal("ReloadWorkspace with a corrupt project policy must fail")
	}
	if want := filepath.Join(corruptWS, ".lyon-business", "permissions.json"); !strings.Contains(err.Error(), want) {
		t.Errorf("ReloadWorkspace error = %q, want it to name %s", err, want)
	}
	assertFailClosed(t, m)

	// Reloading a valid workspace afterwards replaces the fail-closed policy completely.
	if err := m.ReloadWorkspace(strictWS); err != nil {
		t.Fatal(err)
	}
	if got, want := m.EffectiveMode(), ModeAuto; got != want {
		t.Errorf("after valid reload: mode = %s, want %s", got, want)
	}
	if got, want := m.EffectiveSandbox(), sandbox.ModeOff; got != want {
		t.Errorf("after valid reload: sandbox = %s, want %s", got, want)
	}
	if got, want := m.EffectiveRule(CapRead), Allow; got != want {
		t.Errorf("after valid reload: read = %s, want %s", got, want)
	}
	if got, want := m.EffectiveRule(CapWrite), Deny; got != want {
		t.Errorf("after valid reload: write = %s, want %s", got, want)
	}

	// An empty workspace drops the project policy and leaves only the global one.
	if err := m.ReloadWorkspace(""); err != nil {
		t.Fatal(err)
	}
	if got, want := m.EffectiveRule(CapWrite), Allow; got != want {
		t.Errorf("after empty reload: write = %s, want %s", got, want)
	}
	if got, _ := m.Evaluate(CapWrite); got != Allow {
		t.Errorf("after empty reload: Evaluate(write) = %s, want allow", got)
	}
}

func TestTrustStoreRoundTripAndFileMode(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()
	trustPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "lyon-business", "trusted.json")

	if trusted, err := IsWorkspaceTrusted(ws); err != nil || trusted {
		t.Fatalf("fresh workspace: trusted=%v err=%v, want false nil", trusted, err)
	}
	if list, err := TrustedWorkspaces(); err != nil || list == nil || len(list) != 0 {
		t.Fatalf("fresh list = %#v, %v; want empty non-nil", list, err)
	}
	if err := RevokeWorkspace(ws); err != nil {
		t.Fatalf("revoke on a missing store: %v", err)
	}
	if _, err := os.Stat(trustPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("revoke on a missing store must not create trusted.json: %v", err)
	}

	if err := TrustWorkspace(ws); err != nil {
		t.Fatalf("TrustWorkspace: %v", err)
	}
	if trusted, err := IsWorkspaceTrusted(ws); err != nil || !trusted {
		t.Fatalf("after trust: trusted=%v err=%v, want true nil", trusted, err)
	}
	requirePrivateFile(t, trustPath)
	requirePrivateDir(t, filepath.Dir(trustPath))
	if got := readTrustedFile(t); !reflect.DeepEqual(got, []string{mustCanonical(t, ws)}) {
		t.Fatalf("trusted.json = %v, want [%s]", got, mustCanonical(t, ws))
	}
	before, err := os.ReadFile(trustPath)
	if err != nil {
		t.Fatal(err)
	}

	// Trusting again is a no-op.
	if err := TrustWorkspace(ws); err != nil {
		t.Fatalf("TrustWorkspace again: %v", err)
	}
	if after, _ := os.ReadFile(trustPath); string(after) != string(before) {
		t.Fatalf("re-trust rewrote the file:\n%s\n%s", before, after)
	}
	if list, err := TrustedWorkspaces(); err != nil || !reflect.DeepEqual(list, []string{mustCanonical(t, ws)}) {
		t.Fatalf("list after re-trust = %v, %v", list, err)
	}

	if err := RevokeWorkspace(ws); err != nil {
		t.Fatalf("RevokeWorkspace: %v", err)
	}
	if trusted, err := IsWorkspaceTrusted(ws); err != nil || trusted {
		t.Fatalf("after revoke: trusted=%v err=%v, want false nil", trusted, err)
	}
	if got := readTrustedFile(t); got == nil || len(got) != 0 {
		t.Fatalf("trusted.json after revoke = %#v, want empty list", got)
	}
	if err := RevokeWorkspace(ws); err != nil {
		t.Fatalf("RevokeWorkspace again: %v", err)
	}
	if list, err := TrustedWorkspaces(); err != nil || len(list) != 0 {
		t.Fatalf("list after second revoke = %v, %v", list, err)
	}
}

func TestTrustStoreResolvesSymlinks(t *testing.T) {
	isolateConfig(t)
	real := mustCanonical(t, t.TempDir())
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	if err := TrustWorkspace(link); err != nil {
		t.Fatalf("TrustWorkspace via symlink: %v", err)
	}
	if got := readTrustedFile(t); !reflect.DeepEqual(got, []string{real}) {
		t.Fatalf("trusted.json = %v, want the resolved path [%s]", got, real)
	}
	for _, query := range []string{real, link} {
		if trusted, err := IsWorkspaceTrusted(query); err != nil || !trusted {
			t.Errorf("IsWorkspaceTrusted(%s) = %v, %v; want true", query, trusted, err)
		}
	}

	if err := RevokeWorkspace(real); err != nil {
		t.Fatalf("RevokeWorkspace via real path: %v", err)
	}
	for _, query := range []string{real, link} {
		if trusted, err := IsWorkspaceTrusted(query); err != nil || trusted {
			t.Errorf("after revoke IsWorkspaceTrusted(%s) = %v, %v; want false", query, trusted, err)
		}
	}
}

func TestTrustStoreMissingPathFallsBackToAbsolutePath(t *testing.T) {
	isolateConfig(t)
	parent := t.TempDir()
	missing := filepath.Join(parent, "not-created-yet")

	if err := TrustWorkspace(missing); err != nil {
		t.Fatalf("TrustWorkspace on a missing path: %v", err)
	}
	if got := readTrustedFile(t); !reflect.DeepEqual(got, []string{missing}) {
		t.Fatalf("trusted.json = %v, want [%s]", got, missing)
	}
	t.Chdir(parent)
	for _, query := range []string{"not-created-yet", "./not-created-yet/", filepath.Join("..", filepath.Base(parent), "not-created-yet")} {
		if trusted, err := IsWorkspaceTrusted(query); err != nil || !trusted {
			t.Errorf("IsWorkspaceTrusted(%q) = %v, %v; want true", query, trusted, err)
		}
		if err := TrustWorkspace(query); err != nil {
			t.Errorf("TrustWorkspace(%q): %v", query, err)
		}
	}
	if got := readTrustedFile(t); !reflect.DeepEqual(got, []string{missing}) {
		t.Fatalf("alternate spellings must not add entries: %v", got)
	}

	if err := os.Mkdir(missing, 0o755); err != nil {
		t.Fatal(err)
	}
	if trusted, err := IsWorkspaceTrusted(missing); err != nil || !trusted {
		t.Fatalf("after creating the dir: trusted=%v err=%v, want true nil", trusted, err)
	}
}

func TestTrustStoreIsSortedUniqueAndCanonical(t *testing.T) {
	isolateConfig(t)
	root := t.TempDir()
	dirB := filepath.Join(root, "b")
	dirA := filepath.Join(root, "a")
	dirC := filepath.Join(root, "c")
	for _, d := range []string{dirB, dirA, dirC} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	linkC := filepath.Join(root, "c-link")
	if err := os.Symlink(dirC, linkC); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	for _, ws := range []string{dirB, dirA, linkC, dirA + string(filepath.Separator), "b", "./a"} {
		if err := TrustWorkspace(ws); err != nil {
			t.Fatalf("TrustWorkspace(%q): %v", ws, err)
		}
	}
	want := []string{dirA, dirB, dirC}
	if got := readTrustedFile(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("trusted.json = %v, want sorted unique %v", got, want)
	}
	if list, err := TrustedWorkspaces(); err != nil || !reflect.DeepEqual(list, want) {
		t.Fatalf("TrustedWorkspaces = %v, %v; want %v", list, err, want)
	}

	// A hand-edited file is normalized on read: blanks dropped, duplicates merged, sorted.
	// It is marshaled because a raw backslash in a path is not a JSON escape.
	handEdited, err := json.Marshal(trustFile{Workspaces: []string{dirB, "", linkC, "  ", dirA, dirB}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "lyon-business", "trusted.json")
	if err := os.WriteFile(path, handEdited, 0o600); err != nil {
		t.Fatal(err)
	}
	if list, err := TrustedWorkspaces(); err != nil || !reflect.DeepEqual(list, want) {
		t.Fatalf("hand-edited list = %v, %v; want %v", list, err, want)
	}
}

func TestTrustStoreRejectsSymlinkLoops(t *testing.T) {
	isolateConfig(t)
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	if err := os.Symlink(b, a); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(a, b); err != nil {
		t.Fatal(err)
	}

	if err := TrustWorkspace(a); err == nil {
		t.Error("TrustWorkspace on a symlink loop must fail")
	}
	if trusted, err := IsWorkspaceTrusted(a); err == nil || trusted {
		t.Errorf("IsWorkspaceTrusted on a symlink loop = %v, %v; want error and false", trusted, err)
	}
	if err := RevokeWorkspace(a); err == nil {
		t.Error("RevokeWorkspace on a symlink loop must fail")
	}
	if _, err := NewManager(a, CLIOverrides{}); err == nil {
		t.Error("NewManager on a symlink loop must fail instead of falling back to the default policy")
	}
	m := &Manager{workspace: a}
	if m.IsTrusted() {
		t.Error("IsTrusted must fail closed on a symlink loop")
	}
	if err := m.TrustCurrent(); err == nil {
		t.Error("TrustCurrent on a symlink loop must fail")
	}
	if err := m.RevokeCurrent(); err == nil {
		t.Error("RevokeCurrent on a symlink loop must fail")
	}
	if list, err := TrustedWorkspaces(); err != nil || len(list) != 0 {
		t.Fatalf("failed trust calls must not write entries: %v, %v", list, err)
	}
}

func TestTrustStoreRejectsBlankWorkspaces(t *testing.T) {
	isolateConfig(t)
	for _, ws := range []string{"", "   ", "\t\n"} {
		if err := TrustWorkspace(ws); err == nil {
			t.Errorf("TrustWorkspace(%q) must fail", ws)
		}
		if err := RevokeWorkspace(ws); err == nil {
			t.Errorf("RevokeWorkspace(%q) must fail", ws)
		}
		if trusted, err := IsWorkspaceTrusted(ws); err == nil || trusted {
			t.Errorf("IsWorkspaceTrusted(%q) = %v, %v; want error and false", ws, trusted, err)
		}
	}
	m, err := NewManager("", CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if m.IsTrusted() {
		t.Error("IsTrusted on an empty workspace must be false")
	}
	if err := m.TrustCurrent(); err == nil {
		t.Error("TrustCurrent on an empty workspace must fail")
	}
	if err := m.RevokeCurrent(); err == nil {
		t.Error("RevokeCurrent on an empty workspace must fail")
	}
	if list, err := TrustedWorkspaces(); err != nil || len(list) != 0 {
		t.Fatalf("rejected calls must not write entries: %v, %v", list, err)
	}
}

func TestTrustStoreCorruptFileFailsClosed(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "lyon-business", "trusted.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	for _, body := range []string{"", "{not json", `{"workspaces":"nope"}`, `{"workspaces":[1,2]}`} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := TrustedWorkspaces(); err == nil {
			t.Errorf("TrustedWorkspaces with %q must fail", body)
		}
		if trusted, err := IsWorkspaceTrusted(ws); err == nil || trusted {
			t.Errorf("IsWorkspaceTrusted with %q = %v, %v; want error and false", body, trusted, err)
		}
		if err := TrustWorkspace(ws); err == nil {
			t.Errorf("TrustWorkspace with %q must fail", body)
		}
		if err := RevokeWorkspace(ws); err == nil {
			t.Errorf("RevokeWorkspace with %q must fail", body)
		}
		m, err := NewManager(ws, CLIOverrides{})
		if err != nil {
			t.Fatal(err)
		}
		if m.IsTrusted() {
			t.Errorf("IsTrusted with %q must fail closed", body)
		}
		if after, err := os.ReadFile(path); err != nil || string(after) != body {
			t.Errorf("a corrupt store must not be silently replaced: %q, %v", after, err)
		}
	}

	// A valid file with no workspaces, including an unknown key, means nothing is trusted.
	for _, body := range []string{`{}`, `{"workspaces":null}`, `{"workspaces":[]}`, `{"trusted":[]}`} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if list, err := TrustedWorkspaces(); err != nil || len(list) != 0 {
			t.Errorf("TrustedWorkspaces with %q = %v, %v; want empty", body, list, err)
		}
		if trusted, err := IsWorkspaceTrusted(ws); err != nil || trusted {
			t.Errorf("IsWorkspaceTrusted with %q = %v, %v; want false nil", body, trusted, err)
		}
		m, err := NewManager(ws, CLIOverrides{})
		if err != nil {
			t.Fatal(err)
		}
		if m.IsTrusted() {
			t.Errorf("IsTrusted with %q must be false", body)
		}
	}
}

func TestTrustStoreConfigDirErrorFailsClosed(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()
	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}

	// Without XDG_CONFIG_HOME or HOME, config.ConfigDir fails, so nothing can reach a real path.
	// Go reads the home directory from USERPROFILE alone on Windows.
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")

	if err := TrustWorkspace(ws); err == nil {
		t.Error("TrustWorkspace must fail when the config dir is unavailable")
	}
	if err := RevokeWorkspace(ws); err == nil {
		t.Error("RevokeWorkspace must fail when the config dir is unavailable")
	}
	if list, err := TrustedWorkspaces(); err == nil || list != nil {
		t.Errorf("TrustedWorkspaces = %v, %v; want error", list, err)
	}
	if trusted, err := IsWorkspaceTrusted(ws); err == nil || trusted {
		t.Errorf("IsWorkspaceTrusted = %v, %v; want error and false", trusted, err)
	}
	for _, dir := range []string{ws, ""} {
		if _, err := NewManager(dir, CLIOverrides{}); err == nil {
			t.Errorf("NewManager(%q) must fail when the config dir is unavailable", dir)
		}
	}
	// A manager built while the config dir was still available must keep failing closed.
	if m.IsTrusted() {
		t.Error("IsTrusted must fail closed when the config dir is unavailable")
	}
	if err := m.SetRule(ScopeProject, CapWrite, Allow); err == nil {
		t.Error("SetRule(ScopeProject) must report the failed auto-trust")
	}
	if m.IsTrusted() {
		t.Error("failed auto-trust must leave the workspace untrusted")
	}
}

func TestTrustStoreConcurrentWritesAreSerialized(t *testing.T) {
	isolateConfig(t)
	const n = 16
	dirs := make([]string, n)
	for i := range dirs {
		dirs[i] = t.TempDir()
	}

	var wg sync.WaitGroup
	errs := make([]error, n)
	for i, dir := range dirs {
		wg.Add(1)
		go func(i int, dir string) {
			defer wg.Done()
			errs[i] = TrustWorkspace(dir)
		}(i, dir)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("TrustWorkspace(%s): %v", dirs[i], err)
		}
	}

	list, err := TrustedWorkspaces()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != n || !sort.StringsAreSorted(list) {
		t.Fatalf("trusted list has %d sorted=%v entries, want %d sorted", len(list), sort.StringsAreSorted(list), n)
	}
	for _, dir := range dirs {
		if trusted, err := IsWorkspaceTrusted(dir); err != nil || !trusted {
			t.Errorf("IsWorkspaceTrusted(%s) = %v, %v; want true", dir, trusted, err)
		}
	}
	if got := readTrustedFile(t); !reflect.DeepEqual(got, list) {
		t.Fatalf("trusted.json = %v, want %v", got, list)
	}
}

func TestManagerWorkspaceTrustDoesNotLeakAcrossWorkspaces(t *testing.T) {
	isolateConfig(t)
	trusted := t.TempDir()
	untrusted := t.TempDir()
	writeProjectPolicy(t, trusted, `{"rules":{"write":"allow"}}`)
	writeProjectPolicy(t, untrusted, `{"rules":{"write":"allow"}}`)
	if err := TrustWorkspace(trusted); err != nil {
		t.Fatal(err)
	}

	mTrusted, err := NewManager(trusted, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	mUntrusted, err := NewManager(untrusted, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if !mTrusted.IsTrusted() || mTrusted.EffectiveRule(CapWrite) != Allow {
		t.Fatalf("trusted ws: trusted=%v write=%s, want true allow", mTrusted.IsTrusted(), mTrusted.EffectiveRule(CapWrite))
	}
	if mUntrusted.IsTrusted() || mUntrusted.EffectiveRule(CapWrite) != Ask {
		t.Fatalf("untrusted ws: trusted=%v write=%s, want false ask", mUntrusted.IsTrusted(), mUntrusted.EffectiveRule(CapWrite))
	}
	if strings.Contains(strings.Join(readTrustedFile(t), "\n"), untrusted) {
		t.Fatal("untrusted workspace must not appear in trusted.json")
	}
}

func TestCloneForDelegateNilAndZeroValueManager(t *testing.T) {
	isolateConfig(t)
	var nilManager *Manager
	if got := nilManager.CloneForDelegate(t.TempDir(), false, true); got != nil {
		t.Fatalf("nil manager clone = %v, want nil", got)
	}

	var zero Manager
	child := zero.CloneForDelegate(t.TempDir(), false, true)
	if got := child.SessionID(); got != defaultSessionID {
		t.Errorf("zero-value manager clone SessionID = %q, want %q", got, defaultSessionID)
	}
	want := map[Capability]Decision{CapRead: Allow, CapWrite: Allow, CapShell: Ask, CapWeb: Ask, CapMCP: Ask}
	for _, cap := range AllCapabilities {
		if got, blocked := child.Evaluate(cap); got != want[cap] || blocked {
			t.Errorf("zero-value manager clone Evaluate(%s) = (%s, %v), want (%s, false)", cap, got, blocked, want[cap])
		}
	}
}

func TestCloneForDelegateWorktreeChildStaysUnderParent(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()
	wt := t.TempDir()
	writeGlobalPolicy(t, `{"sandbox":"read-only","rules":{"shell":"deny","web":"deny","read":"deny"}}`)

	// The parent runs with --allow-write and a session mcp deny.
	m, err := NewManager(ws, CLIOverrides{AllowWrite: true})
	if err != nil {
		t.Fatal(err)
	}
	m.SetSessionID("sess-wt")
	if err := m.SetRule(ScopeSession, CapMCP, Deny); err != nil {
		t.Fatal(err)
	}

	child := m.CloneForDelegate(wt, false, true)
	if child == nil || child == m {
		t.Fatalf("worktree clone = %v, want a new manager", child)
	}
	if got := child.SessionID(); got != "sess-wt" {
		t.Errorf("clone SessionID = %q, want the parent's sess-wt", got)
	}
	if got := child.workspace; got != wt {
		t.Errorf("clone workspace = %q, want %q", got, wt)
	}
	if !reflect.DeepEqual(child.project, PolicyFile{}) {
		t.Errorf("clone project = %+v, want empty: the worktree's own policy file is not loaded", child.project)
	}
	if got, want := child.cli, (PolicyFile{Sandbox: sandbox.ModeReadOnly}); !reflect.DeepEqual(got, want) {
		t.Errorf("clone cli = %+v, want only the parent's effective sandbox %+v", got, want)
	}
	if got, want := child.global, m.global; !reflect.DeepEqual(got, want) {
		t.Errorf("clone global = %+v, want the parent's verbatim %+v", got, want)
	}
	if got := child.EffectiveSandbox(); got != sandbox.ModeReadOnly {
		t.Errorf("clone sandbox = %s, want the parent's read-only", got)
	}
	if got := child.EffectiveMode(); got != ModeAuto {
		t.Errorf("clone mode = %s, want the parent's auto", got)
	}
	// Global denies survive both the worktree write grant and the parent's
	// --allow-write, and the parent's session mcp deny is carried as well.
	want := map[Capability]Decision{CapRead: Deny, CapWrite: Allow, CapShell: Deny, CapWeb: Deny, CapMCP: Deny}
	for _, cap := range AllCapabilities {
		if got := child.EffectiveRule(cap); got != want[cap] {
			t.Errorf("clone %s = %s, want %s", cap, got, want[cap])
		}
		wantEval := want[cap]
		if cap == CapWrite {
			wantEval = Deny
		}
		if got, blocked := child.Evaluate(cap); got != wantEval || blocked {
			t.Errorf("clone Evaluate(%s) = (%s, %v), want (%s, false)", cap, got, blocked, wantEval)
		}
	}

	// A global deny beats a looser parent session rule, for the parent itself
	// and for the clone alike.
	if err := m.SetRule(ScopeSession, CapShell, Allow); err != nil {
		t.Fatal(err)
	}
	if got := m.EffectiveRule(CapShell); got != Deny {
		t.Fatalf("parent session shell = %s, want deny from the global policy", got)
	}
	if got := m.CloneForDelegate(wt, false, true).EffectiveRule(CapShell); got != Deny {
		t.Errorf("clone shell under a parent session allow = %s, want deny from the global policy", got)
	}

	// Without the global deny, shell stays at the parent's ask instead of being granted
	// alongside write.
	writeGlobalPolicy(t, `{"rules":{"web":"deny"}}`)
	asking, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	askingChild := asking.CloneForDelegate(wt, false, true)
	want = map[Capability]Decision{CapRead: Allow, CapWrite: Allow, CapShell: Ask, CapWeb: Deny, CapMCP: Ask}
	for _, cap := range AllCapabilities {
		if got, blocked := askingChild.Evaluate(cap); got != want[cap] || blocked {
			t.Errorf("asking clone Evaluate(%s) = (%s, %v), want (%s, false)", cap, got, blocked, want[cap])
		}
	}

	// The write grant stops at a parent that denies write, runs in plan mode, or sits
	// under a global write deny, even when its own CLI allows write.
	cases := []struct {
		name     string
		global   string
		cli      CLIOverrides
		session  func(t *testing.T, m *Manager)
		wantMode Mode
	}{
		{"session write deny", `{"rules":{"web":"deny"}}`, CLIOverrides{AllowWrite: true}, func(t *testing.T, m *Manager) {
			if err := m.SetRule(ScopeSession, CapWrite, Deny); err != nil {
				t.Fatal(err)
			}
		}, ModeAuto},
		{"parent plan mode", `{"rules":{"web":"deny"}}`, CLIOverrides{AllowWrite: true, Plan: true}, nil, ModePlan},
		{"global write deny", `{"rules":{"write":"deny"}}`, CLIOverrides{AllowWrite: true}, nil, ModeAuto},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeGlobalPolicy(t, tc.global)
			parent, err := NewManager(ws, tc.cli)
			if err != nil {
				t.Fatal(err)
			}
			if tc.session != nil {
				tc.session(t, parent)
			}
			c := parent.CloneForDelegate(wt, false, true)
			if got := c.EffectiveRule(CapWrite); got != Deny {
				t.Errorf("clone write = %s, want deny", got)
			}
			if got, blocked := c.Evaluate(CapWrite); got != Deny || blocked != (tc.wantMode == ModePlan) {
				t.Errorf("clone Evaluate(write) = (%s, %v), want (deny, %v)", got, blocked, tc.wantMode == ModePlan)
			}
			if got := c.EffectiveMode(); got != tc.wantMode {
				t.Errorf("clone mode = %s, want %s", got, tc.wantMode)
			}
		})
	}
}

func TestCloneForDelegatePlanChildStaysUnderParent(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()
	writeGlobalPolicy(t, `{"rules":{"web":"deny"}}`)
	writeProjectPolicy(t, ws, `{"rules":{"read":"deny"}}`)
	if err := TrustWorkspace(ws); err != nil {
		t.Fatal(err)
	}

	// The parent may write and run shell, and denies mcp for this session only.
	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	m.SetSessionID("sess-plan")
	for _, cap := range []Capability{CapWrite, CapShell} {
		if err := m.SetRule(ScopeSession, cap, Allow); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.SetRule(ScopeSession, CapMCP, Deny); err != nil {
		t.Fatal(err)
	}
	if err := m.SetSandbox(ScopeSession, sandbox.ModeOff); err != nil {
		t.Fatal(err)
	}
	if got, blocked := m.Evaluate(CapWrite); got != Allow || blocked {
		t.Fatalf("parent Evaluate(write) = (%s, %v), want (allow, false)", got, blocked)
	}

	child := m.CloneForDelegate(ws, true, false)
	if got := child.SessionID(); got != "sess-plan" {
		t.Errorf("clone SessionID = %q, want the parent's sess-plan", got)
	}
	if got := child.EffectiveMode(); got != ModePlan {
		t.Errorf("clone mode = %s, want forced plan", got)
	}
	if !reflect.DeepEqual(child.project, PolicyFile{}) {
		t.Errorf("clone project = %+v, want empty", child.project)
	}
	if got := child.EffectiveSandbox(); got != sandbox.ModeOff {
		t.Errorf("clone sandbox = %s, want the parent's session sandbox", got)
	}
	// The parent's decisions are carried as rules, including the project read deny
	// and the session mcp deny. Plan mode independently blocks every non-read capability.
	wantRules := map[Capability]Decision{CapRead: Deny, CapWrite: Allow, CapShell: Allow, CapWeb: Deny, CapMCP: Deny}
	wantBlocked := map[Capability]bool{CapWrite: true, CapShell: true, CapWeb: true, CapMCP: true}
	for _, cap := range AllCapabilities {
		if got := child.EffectiveRule(cap); got != wantRules[cap] {
			t.Errorf("clone rule %s = %s, want the parent's %s", cap, got, wantRules[cap])
		}
		if got, blocked := child.Evaluate(cap); got != Deny || blocked != wantBlocked[cap] {
			t.Errorf("clone Evaluate(%s) = (%s, %v), want (deny, %v)", cap, got, blocked, wantBlocked[cap])
		}
	}

	// The parent keeps its own rights, and an unforced clone inherits its auto mode.
	if got, blocked := m.Evaluate(CapWrite); got != Allow || blocked {
		t.Errorf("after cloning parent Evaluate(write) = (%s, %v), want (allow, false)", got, blocked)
	}
	if got := m.EffectiveMode(); got != ModeAuto {
		t.Errorf("after cloning parent mode = %s, want auto", got)
	}
	if got := m.CloneForDelegate(ws, false, false).EffectiveMode(); got != ModeAuto {
		t.Errorf("unforced clone mode = %s, want the parent's auto", got)
	}

	// With both flags the write rule is clamped against the parent's mode only, and
	// the forced plan mode is what blocks it.
	both := m.CloneForDelegate(ws, true, true)
	if got := both.EffectiveRule(CapWrite); got != Allow {
		t.Errorf("forced plan + worktree grant write rule = %s, want the parent's allow", got)
	}
	if got, blocked := both.Evaluate(CapWrite); got != Deny || !blocked {
		t.Errorf("forced plan + worktree grant Evaluate(write) = (%s, %v), want (deny, true)", got, blocked)
	}
	if got := both.EffectiveMode(); got != ModePlan {
		t.Errorf("forced plan + worktree grant mode = %s, want plan", got)
	}
}

func TestCloneForDelegateSharesNoStateWithParent(t *testing.T) {
	isolateConfig(t)
	writeGlobalPolicy(t, `{"rules":{"web":"allow"}}`)
	m, err := NewManager(t.TempDir(), CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	m.SetSessionID("shared-id")

	child := m.CloneForDelegate(t.TempDir(), false, true)
	if child.SessionID() != "shared-id" {
		t.Fatalf("clone SessionID = %q, want the parent's shared-id", child.SessionID())
	}

	// Child-side changes stay in the child.
	if err := child.SetRule(ScopeSession, CapShell, Allow); err != nil {
		t.Fatal(err)
	}
	child.SetSessionMode(ModePlan)
	if err := child.SetSandbox(ScopeSession, sandbox.ModeOff); err != nil {
		t.Fatal(err)
	}
	child.global.Rules[CapWeb] = Deny
	if got := m.EffectiveRule(CapShell); got != Ask {
		t.Errorf("parent shell after child session rule = %s, want ask", got)
	}
	if got := m.EffectiveMode(); got != ModeAuto {
		t.Errorf("parent mode after child mode change = %s, want auto", got)
	}
	if got := m.EffectiveSandbox(); got != sandbox.ModeWorkspaceWrite {
		t.Errorf("parent sandbox after child sandbox change = %s, want workspace-write", got)
	}
	if got := m.EffectiveRule(CapWeb); got != Allow {
		t.Errorf("parent web after child global edit = %s, want allow", got)
	}

	// Parent-side changes do not reach a clone already taken. The child goes back to
	// auto first so a leaked mode change would be visible.
	child.SetSessionMode(ModeAuto)
	if err := m.SetRule(ScopeSession, CapMCP, Deny); err != nil {
		t.Fatal(err)
	}
	m.SetSessionMode(ModePlan)
	if got := child.EffectiveRule(CapMCP); got != Ask {
		t.Errorf("clone mcp after parent session rule = %s, want ask", got)
	}
	if got := child.EffectiveMode(); got != ModeAuto {
		t.Errorf("clone mode after parent mode change = %s, want auto", got)
	}
	if got := child.EffectiveRule(CapShell); got != Allow {
		t.Errorf("clone shell after parent changes = %s, want the allow the child set itself", got)
	}
}

func TestConcurrentGoroutinesTrustAndPolicyUpdates(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()

	// Concurrent SetRule/SetSandbox across separate Manager instances on ScopeGlobal.
	globalRules := map[Capability]Decision{
		CapRead:  Deny,
		CapWrite: Allow,
		CapShell: Allow,
		CapWeb:   Deny,
		CapMCP:   Allow,
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(globalRules)+1)
	for cap, dec := range globalRules {
		wg.Add(1)
		go func(c Capability, d Decision) {
			defer wg.Done()
			m, err := NewManager("", CLIOverrides{})
			if err != nil {
				errs <- err
				return
			}
			errs <- m.SetRule(ScopeGlobal, c, d)
		}(cap, dec)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		m, err := NewManager("", CLIOverrides{})
		if err != nil {
			errs <- err
			return
		}
		errs <- m.SetSandbox(ScopeGlobal, sandbox.ModeReadOnly)
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent global policy update failed: %v", err)
		}
	}

	reloadedGlobal, err := NewManager("", CLIOverrides{})
	if err != nil {
		t.Fatalf("NewManager global reload: %v", err)
	}
	for cap, want := range globalRules {
		if got := reloadedGlobal.EffectiveRule(cap); got != want {
			t.Fatalf("global %s = %s, want %s", cap, got, want)
		}
	}
	if got := reloadedGlobal.EffectiveSandbox(); got != sandbox.ModeReadOnly {
		t.Fatalf("global sandbox = %s, want %s", got, sandbox.ModeReadOnly)
	}

	// Concurrent SetRule/SetSandbox across separate Manager instances on ScopeProject.
	projectRules := map[Capability]Decision{
		CapRead:  Ask,
		CapWrite: Deny,
		CapShell: Ask,
		CapWeb:   Deny,
		CapMCP:   Allow,
	}
	perrs := make(chan error, len(projectRules)+1)
	var pwg sync.WaitGroup
	for cap, dec := range projectRules {
		pwg.Add(1)
		go func(c Capability, d Decision) {
			defer pwg.Done()
			m, err := NewManager(ws, CLIOverrides{})
			if err != nil {
				perrs <- err
				return
			}
			perrs <- m.SetRule(ScopeProject, c, d)
		}(cap, dec)
	}
	pwg.Add(1)
	go func() {
		defer pwg.Done()
		m, err := NewManager(ws, CLIOverrides{})
		if err != nil {
			perrs <- err
			return
		}
		perrs <- m.SetSandbox(ScopeProject, sandbox.ModeWorkspaceWrite)
	}()
	pwg.Wait()
	close(perrs)
	for err := range perrs {
		if err != nil {
			t.Fatalf("concurrent project policy update failed: %v", err)
		}
	}

	reloadedProj, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatalf("NewManager project reload: %v", err)
	}
	if !reloadedProj.IsTrusted() {
		t.Fatal("project must be trusted after ScopeProject saves")
	}
	if got := reloadedProj.project.Sandbox; got != sandbox.ModeWorkspaceWrite {
		t.Fatalf("project sandbox = %s, want %s", got, sandbox.ModeWorkspaceWrite)
	}
	for cap, want := range projectRules {
		if got := reloadedProj.project.Rules[cap]; got != want {
			t.Fatalf("project rule %s = %s, want %s", cap, got, want)
		}
	}
}

func TestPermissionsFlockHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_PERMISSIONS_HELPER") != "1" {
		return
	}
	mode := os.Getenv("GO_PERM_HELPER_MODE")
	ws := os.Getenv("GO_WORKSPACE")
	switch mode {
	case "trust":
		if err := TrustWorkspace(ws); err != nil {
			t.Fatalf("TrustWorkspace(%q): %v", ws, err)
		}
	case "revoke":
		if err := RevokeWorkspace(ws); err != nil {
			t.Fatalf("RevokeWorkspace(%q): %v", ws, err)
		}
	case "set-rule":
		scope := Scope(os.Getenv("GO_SCOPE"))
		cap := Capability(os.Getenv("GO_CAP"))
		dec := Decision(os.Getenv("GO_DECISION"))
		m, err := NewManager(ws, CLIOverrides{})
		if err != nil {
			t.Fatalf("NewManager(%q): %v", ws, err)
		}
		if err := m.SetRule(scope, cap, dec); err != nil {
			t.Fatalf("SetRule(%s,%s,%s): %v", scope, cap, dec, err)
		}
	case "set-sandbox":
		scope := Scope(os.Getenv("GO_SCOPE"))
		sb := sandbox.Mode(os.Getenv("GO_SANDBOX"))
		m, err := NewManager(ws, CLIOverrides{})
		if err != nil {
			t.Fatalf("NewManager(%q): %v", ws, err)
		}
		if err := m.SetSandbox(scope, sb); err != nil {
			t.Fatalf("SetSandbox(%s,%s): %v", scope, sb, err)
		}
	default:
		t.Fatalf("unknown GO_PERM_HELPER_MODE: %q", mode)
	}
}

func runPermissionsHelperSubprocess(t *testing.T, extraEnv ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestPermissionsFlockHelperProcess$")
	cmd.Env = append(os.Environ(), "GO_WANT_PERMISSIONS_HELPER=1")
	cmd.Env = append(cmd.Env, extraEnv...)
	return cmd
}

func TestSubprocessTrustWorkspaceNoLostUpdates(t *testing.T) {
	isolateConfig(t)
	const n = 8
	dirs := make([]string, n)
	want := make([]string, n)
	for i := range n {
		dirs[i] = t.TempDir()
		want[i] = mustCanonical(t, dirs[i])
	}
	sort.Strings(want)

	cmds := make([]*exec.Cmd, n)
	outs := make([]strings.Builder, n)
	for i, dir := range dirs {
		cmd := runPermissionsHelperSubprocess(t,
			"GO_PERM_HELPER_MODE=trust",
			"GO_WORKSPACE="+dir,
		)
		cmd.Stdout = &outs[i]
		cmd.Stderr = &outs[i]
		if err := cmd.Start(); err != nil {
			t.Fatalf("start trust helper %d: %v", i, err)
		}
		cmds[i] = cmd
	}
	for i, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("trust helper %d failed: %v\n%s", i, err, outs[i].String())
		}
	}

	got, err := TrustedWorkspaces()
	if err != nil {
		t.Fatalf("TrustedWorkspaces: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("trusted workspaces after concurrent subprocess trusts:\ngot:  %v\nwant: %v", got, want)
	}
	trustPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "lyon-business", "trusted.json")
	requirePrivateFile(t, trustPath)

	// Concurrent revokes + new trusts across processes also serialize cleanly.
	extra := []string{t.TempDir(), t.TempDir()}
	var batch []*exec.Cmd
	var batchOuts []*strings.Builder
	for i := range 4 {
		out := &strings.Builder{}
		cmd := runPermissionsHelperSubprocess(t,
			"GO_PERM_HELPER_MODE=revoke",
			"GO_WORKSPACE="+dirs[i],
		)
		cmd.Stdout, cmd.Stderr = out, out
		batch = append(batch, cmd)
		batchOuts = append(batchOuts, out)
	}
	for _, dir := range extra {
		out := &strings.Builder{}
		cmd := runPermissionsHelperSubprocess(t,
			"GO_PERM_HELPER_MODE=trust",
			"GO_WORKSPACE="+dir,
		)
		cmd.Stdout, cmd.Stderr = out, out
		batch = append(batch, cmd)
		batchOuts = append(batchOuts, out)
	}
	for i, cmd := range batch {
		if err := cmd.Start(); err != nil {
			t.Fatalf("start mixed helper %d: %v", i, err)
		}
	}
	for i, cmd := range batch {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("mixed helper %d failed: %v\n%s", i, err, batchOuts[i].String())
		}
	}

	wantAfter := make([]string, 0, n-4+len(extra))
	for _, dir := range dirs[4:] {
		wantAfter = append(wantAfter, mustCanonical(t, dir))
	}
	for _, dir := range extra {
		wantAfter = append(wantAfter, mustCanonical(t, dir))
	}
	sort.Strings(wantAfter)

	gotAfter, err := TrustedWorkspaces()
	if err != nil {
		t.Fatalf("TrustedWorkspaces after mixed batch: %v", err)
	}
	if !reflect.DeepEqual(gotAfter, wantAfter) {
		t.Fatalf("trusted workspaces after mixed batch:\ngot:  %v\nwant: %v", gotAfter, wantAfter)
	}
}

func TestSubprocessSetRuleNoLostUpdates(t *testing.T) {
	t.Run("ScopeGlobal", func(t *testing.T) {
		isolateConfig(t)
		wantRules := map[Capability]Decision{
			CapRead:  Deny,
			CapWrite: Allow,
			CapShell: Allow,
			CapWeb:   Deny,
			CapMCP:   Allow,
		}
		var cmds []*exec.Cmd
		var outs []*strings.Builder
		for cap, dec := range wantRules {
			out := &strings.Builder{}
			cmd := runPermissionsHelperSubprocess(t,
				"GO_PERM_HELPER_MODE=set-rule",
				"GO_SCOPE="+string(ScopeGlobal),
				"GO_CAP="+string(cap),
				"GO_DECISION="+string(dec),
			)
			cmd.Stdout, cmd.Stderr = out, out
			cmds = append(cmds, cmd)
			outs = append(outs, out)
		}
		sbOut := &strings.Builder{}
		sbCmd := runPermissionsHelperSubprocess(t,
			"GO_PERM_HELPER_MODE=set-sandbox",
			"GO_SCOPE="+string(ScopeGlobal),
			"GO_SANDBOX="+string(sandbox.ModeReadOnly),
		)
		sbCmd.Stdout, sbCmd.Stderr = sbOut, sbOut
		cmds = append(cmds, sbCmd)
		outs = append(outs, sbOut)

		for i, cmd := range cmds {
			if err := cmd.Start(); err != nil {
				t.Fatalf("start global helper %d: %v", i, err)
			}
		}
		for i, cmd := range cmds {
			if err := cmd.Wait(); err != nil {
				t.Fatalf("global helper %d failed: %v\n%s", i, err, outs[i].String())
			}
		}

		m, err := NewManager("", CLIOverrides{})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		for cap, want := range wantRules {
			if got := m.EffectiveRule(cap); got != want {
				t.Fatalf("global %s = %s, want %s", cap, got, want)
			}
		}
		if got := m.EffectiveSandbox(); got != sandbox.ModeReadOnly {
			t.Fatalf("global sandbox = %s, want %s", got, sandbox.ModeReadOnly)
		}
		requirePrivateFile(t, globalPolicyPath(t))
	})

	t.Run("ScopeProject", func(t *testing.T) {
		isolateConfig(t)
		ws := t.TempDir()
		wantRules := map[Capability]Decision{
			CapRead:  Ask,
			CapWrite: Allow,
			CapShell: Allow,
			CapWeb:   Deny,
			CapMCP:   Allow,
		}
		var cmds []*exec.Cmd
		var outs []*strings.Builder
		for cap, dec := range wantRules {
			out := &strings.Builder{}
			cmd := runPermissionsHelperSubprocess(t,
				"GO_PERM_HELPER_MODE=set-rule",
				"GO_WORKSPACE="+ws,
				"GO_SCOPE="+string(ScopeProject),
				"GO_CAP="+string(cap),
				"GO_DECISION="+string(dec),
			)
			cmd.Stdout, cmd.Stderr = out, out
			cmds = append(cmds, cmd)
			outs = append(outs, out)
		}
		sbOut := &strings.Builder{}
		sbCmd := runPermissionsHelperSubprocess(t,
			"GO_PERM_HELPER_MODE=set-sandbox",
			"GO_WORKSPACE="+ws,
			"GO_SCOPE="+string(ScopeProject),
			"GO_SANDBOX="+string(sandbox.ModeReadOnly),
		)
		sbCmd.Stdout, sbCmd.Stderr = sbOut, sbOut
		cmds = append(cmds, sbCmd)
		outs = append(outs, sbOut)

		for i, cmd := range cmds {
			if err := cmd.Start(); err != nil {
				t.Fatalf("start project helper %d: %v", i, err)
			}
		}
		for i, cmd := range cmds {
			if err := cmd.Wait(); err != nil {
				t.Fatalf("project helper %d failed: %v\n%s", i, err, outs[i].String())
			}
		}

		m, err := NewManager(ws, CLIOverrides{})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		if !m.IsTrusted() {
			t.Fatal("workspace must be trusted after ScopeProject updates")
		}
		for cap, want := range wantRules {
			if got := m.EffectiveRule(cap); got != want {
				t.Fatalf("project %s = %s, want %s", cap, got, want)
			}
		}
		if got := m.EffectiveSandbox(); got != sandbox.ModeReadOnly {
			t.Fatalf("project sandbox = %s, want %s", got, sandbox.ModeReadOnly)
		}

		projDir := filepath.Join(ws, ".lyon-business")
		entries, err := os.ReadDir(projDir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", projDir, err)
		}
		if len(entries) != 1 || entries[0].Name() != "permissions.json" {
			t.Fatalf("unexpected files in %s: %+v", projDir, entries)
		}
		requirePrivateFile(t, filepath.Join(projDir, "permissions.json"))
	})
}

// A global Deny is the floor under every later allowance: a session rule, a
// session grant or a command-line allowance, in either order, with or without a
// preset, never lifts it. Only the global scope itself can.
func TestGlobalDenyBeatsSessionAndCLIAllow(t *testing.T) {
	isolateConfig(t)
	writeGlobalPolicy(t, `{"rules":{"web":"deny"}}`)
	ws := t.TempDir()
	writeProjectPolicy(t, ws, `{"rules":{"web":"allow"}}`)

	m, err := NewManager(ws, CLIOverrides{AllowWeb: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.EffectiveRule(CapWeb); got != Deny {
		t.Fatalf("CLI allow lifted the global deny: %s", got)
	}
	if err := m.SetRule(ScopeSession, CapWeb, Allow); err != nil {
		t.Fatal(err)
	}
	m.GrantSession(CapWeb, "web_fetch")
	if got, blocked := m.Evaluate(CapWeb); got != Deny || blocked {
		t.Fatalf("session allow lifted the global deny: %s blocked=%v", got, blocked)
	}
	if got, _ := m.EvaluateTool(CapWeb, "web_fetch"); got != Deny {
		t.Fatalf("session grant lifted the global deny: %s", got)
	}
	for _, preset := range []Preset{PresetAuto, PresetFullAccess} {
		if err := m.SetPreset(preset, true); err != nil {
			t.Fatal(err)
		}
		if got := m.EffectiveRule(CapWeb); got != Deny {
			t.Fatalf("preset %s lifted the global deny: %s", preset, got)
		}
	}
	if got := m.EffectiveRule(CapRead); got != Allow {
		t.Fatalf("the deny leaked to another capability: %s", got)
	}

	// The other order: a session allowance already in place when the global
	// deny arrives is overridden the same way.
	m2, err := NewManager(ws, CLIOverrides{AllowShell: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := m2.SetRule(ScopeSession, CapShell, Allow); err != nil {
		t.Fatal(err)
	}
	if got := m2.EffectiveRule(CapShell); got != Allow {
		t.Fatalf("session allow before the deny: %s", got)
	}
	if err := m2.SetRule(ScopeGlobal, CapShell, Deny); err != nil {
		t.Fatal(err)
	}
	if got := m2.EffectiveRule(CapShell); got != Deny {
		t.Fatalf("session allow kept after the global deny: %s", got)
	}
	if err := m2.SetRule(ScopeGlobal, CapShell, Ask); err != nil {
		t.Fatal(err)
	}
	if got := m2.EffectiveRule(CapShell); got != Allow {
		t.Fatalf("session allow must return once the deny is lifted: %s", got)
	}
}
