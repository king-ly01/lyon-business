package permissions

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/king-ly01/lyonex/internal/config"
	"github.com/king-ly01/lyonex/internal/osport"
	"github.com/king-ly01/lyonex/internal/sandbox"
)

type Mode string

const (
	ModeAuto        Mode = "auto"
	ModeAcceptEdits Mode = "accept-edits"
	ModePlan        Mode = "plan"
)

type Decision string

const (
	Allow Decision = "allow"
	Ask   Decision = "ask"
	Deny  Decision = "deny"
)

type Capability string

const (
	CapRead  Capability = "read"
	CapWrite Capability = "write"
	CapShell Capability = "shell"
	CapWeb   Capability = "web"
	CapMCP   Capability = "mcp"
)

var AllCapabilities = []Capability{CapRead, CapWrite, CapShell, CapWeb, CapMCP}

type Scope string

const (
	ScopeSession Scope = "session"
	ScopeProject Scope = "project"
	ScopeGlobal  Scope = "global"
)

type PolicyFile struct {
	Mode    Mode                    `json:"mode,omitempty"`
	Sandbox sandbox.Mode            `json:"sandbox,omitempty"`
	Rules   map[Capability]Decision `json:"rules,omitempty"`
}

type CLIOverrides struct {
	AcceptEdits bool
	Plan        bool
	AllowWrite  bool
	AllowShell  bool
	AllowWeb    bool
	AllowMCP    bool
	Sandbox     sandbox.Mode
}

const defaultSessionID = "__default__"

type Manager struct {
	promptNextShell bool
	autoApprovePath string
	grants          map[grant]bool
	acceptEdits     bool
	mu              sync.RWMutex
	workspace       string
	global          PolicyFile
	project         PolicyFile
	cli             PolicyFile
	sessionID       string
	sessions        map[string]PolicyFile
	session         PolicyFile
}

type grant struct {
	session string
	cap     Capability
	tool    string
}

func (m *Manager) GrantSession(cap Capability, tool string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cap != CapMCP {
		tool = ""
	}
	if m.grants == nil {
		m.grants = make(map[grant]bool)
	}
	m.grants[grant{m.sessionID, cap, tool}] = true
}

func (m *Manager) EvaluateTool(cap Capability, tool string) (Decision, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	d, plan := m.evaluateRLocked(cap)
	if d == Ask && cap == CapWrite && m.acceptsEditsLocked() {
		switch tool {
		case "write_file", "edit_file", "apply_patch":
			return Allow, false
		}
	}
	if d == Ask && cap == CapMCP && m.grants[grant{m.sessionID, cap, tool}] {
		return Allow, false
	}
	return d, plan
}

func DefaultPolicy() PolicyFile {
	return PolicyFile{
		Mode: ModeAuto,
		Rules: map[Capability]Decision{
			CapRead:  Allow,
			CapWrite: Ask,
			CapShell: Ask,
			CapWeb:   Ask,
			CapMCP:   Ask,
		},
	}
}

// loadPolicyFile reads a policy file. Only a missing file (including a parent path that is
// not a directory) counts as absent and yields an empty policy; every other read or parse
// error is returned so callers can fail closed instead of falling back to the defaults.
func loadPolicyFile(path string) (PolicyFile, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return PolicyFile{}, nil
	}
	if err != nil {
		return PolicyFile{}, err
	}
	var pf PolicyFile
	if err := json.Unmarshal(data, &pf); err != nil {
		return PolicyFile{}, err
	}
	return pf, nil
}

func marshalPolicyFile(pf PolicyFile) ([]byte, error) {
	data, err := json.MarshalIndent(pf, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// updatePolicyFile atomically loads path, applies mutate, writes the result
// under cross-process target lock, and returns the persisted policy.
func updatePolicyFile(path string, mutate func(*PolicyFile) error) (PolicyFile, error) {
	var updated PolicyFile
	err := config.WithTargetLock(path, func() error {
		pf, err := loadPolicyFile(path)
		if err != nil {
			return err
		}
		if err := mutate(&pf); err != nil {
			return err
		}
		data, err := marshalPolicyFile(pf)
		if err != nil {
			return err
		}
		if err := config.WriteFileSecureUnlocked(path, data); err != nil {
			return err
		}
		updated = pf
		return nil
	})
	if err != nil {
		return PolicyFile{}, err
	}
	return updated, nil
}

// failClosedPolicy is the most restrictive policy: plan mode, read-only sandbox, every
// capability denied. A Manager falls back to it when a project policy cannot be loaded.
func failClosedPolicy() PolicyFile {
	rules := make(map[Capability]Decision, len(AllCapabilities))
	for _, cap := range AllCapabilities {
		rules[cap] = Deny
	}
	return PolicyFile{Mode: ModePlan, Sandbox: sandbox.ModeReadOnly, Rules: rules}
}

// NewManager loads global and project permissions and applies CLI overrides. An unreadable
// or malformed policy file, or an unresolvable config dir, is an error: silently dropping a
// policy would fall back to the permissive defaults.
func NewManager(workspace string, cli CLIOverrides) (*Manager, error) {
	m := &Manager{
		acceptEdits: cli.AcceptEdits,
		workspace:   workspace,
		cli:         PolicyFile{Rules: make(map[Capability]Decision)},
	}
	m.SetSessionID(defaultSessionID)

	cfgDir, err := config.ConfigDir()
	if err != nil {
		return nil, fmt.Errorf("resolve config dir for permissions: %w", err)
	}
	globalPath := filepath.Join(cfgDir, "permissions.json")
	global, err := loadPolicyFile(globalPath)
	if err != nil {
		return nil, fmt.Errorf("load global permissions %s: %w", globalPath, err)
	}
	m.global = global
	m.autoApprovePath = filepath.Join(cfgDir, "auto-approve")
	if workspace != "" {
		projectPath := filepath.Join(workspace, ".lyonex", "permissions.json")
		project, err := loadPolicyFile(projectPath)
		if err != nil {
			return nil, fmt.Errorf("load project permissions %s: %w", projectPath, err)
		}
		m.project = project
	}

	if cli.Plan {
		m.cli.Mode = ModePlan
	}
	if cli.AllowWrite {
		m.cli.Rules[CapWrite] = Allow
	}
	if cli.AllowShell {
		m.cli.Rules[CapShell] = Allow
	}
	if cli.AllowWeb {
		m.cli.Rules[CapWeb] = Allow
	}
	if cli.AllowMCP {
		m.cli.Rules[CapMCP] = Allow
	}
	if cli.Sandbox != "" {
		if parsed, serr := sandbox.ParseMode(string(cli.Sandbox)); serr == nil {
			m.cli.Sandbox = parsed
		}
	}

	return m, nil
}

// Read the current opt-in on each ask so revocation reaches existing windows and delegates.
func (m *Manager) GlobalAutoApprove() bool {
	f, err := osport.Open(m.autoApprovePath)
	if err != nil {
		return false
	}
	defer f.Close()
	const enabled = "on\n"
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(enabled)) {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(enabled)+1)))
	return err == nil && string(data) == enabled
}

func (m *Manager) SetGlobalAutoApprove(enabled bool) error {
	value := "off\n"
	if enabled {
		value = "on\n"
	}
	path := m.autoApprovePath
	return config.WithTargetLock(path, func() error {
		if info, err := os.Lstat(path); err == nil {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("refusing non-regular auto-approve file: %s", path)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return config.WriteFileSecureUnlocked(path, []byte(value))
	})
}

// SetSessionID selects a session, restoring its previous overrides if any.
func (m *Manager) SetSessionID(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if strings.TrimSpace(id) == "" {
		id = defaultSessionID
	}
	if m.sessionID != id {
		m.promptNextShell = false
	}
	m.sessionID = id
	m.session = m.sessions[id]
	m.syncSessionLocked()
}

// PromptNextShell requests review only; it never changes a decision to Allow.
func (m *Manager) PromptNextShell() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.promptNextShell = true
}

func (m *Manager) TakeShellPrompt() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := m.promptNextShell
	m.promptNextShell = false
	return pending
}

// SessionID returns the active session ID.
func (m *Manager) SessionID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.sessionID == "" {
		return defaultSessionID
	}
	return m.sessionID
}

func (m *Manager) syncSessionLocked() {
	if m.sessionID == "" {
		m.sessionID = defaultSessionID
	}
	if m.sessions == nil {
		m.sessions = make(map[string]PolicyFile)
	}
	if m.session.Rules == nil {
		m.session.Rules = make(map[Capability]Decision)
	}
	m.sessions[m.sessionID] = m.session
}

func validDecision(d Decision) bool {
	return d == Allow || d == Ask || d == Deny
}

// decisionStrictness returns a relative ordering where higher values are more restrictive.
func decisionStrictness(d Decision) int {
	switch d {
	case Deny:
		return 2
	case Ask:
		return 1
	default:
		return 0
	}
}

// stricterDecision returns whichever valid decision is more restrictive: Deny > Ask > Allow.
func stricterDecision(a, b Decision) Decision {
	if decisionStrictness(a) > decisionStrictness(b) {
		return a
	}
	return b
}

// isUntrustedWorkspace reports whether project policy must be clamped to the baseline:
// a non-empty workspace that is not in the trusted list. Trust lookup failures fail closed.
func (m *Manager) isUntrustedWorkspace() bool {
	return m.workspace != "" && !m.IsTrusted()
}

// A plan restriction at any scope takes precedence over automatic edits.
func (m *Manager) EffectiveMode() Mode {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.effectiveModeRLocked()
}

func (m *Manager) effectiveModeRLocked() Mode {
	if m.cli.Mode == ModePlan || m.global.Mode == ModePlan || m.project.Mode == ModePlan || m.session.Mode == ModePlan {
		return ModePlan
	}
	return ModeAuto
}

// SetSessionMode sets the mode for the current session.
func (m *Manager) SetSessionMode(mode Mode) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.session.Mode = mode
	m.syncSessionLocked()
}

// EffectiveRule returns the resolved decision for a capability (ignoring plan-mode override).
// Precedence: valid Session > CLI > global Deny > Project vs valid Global/Default baseline.
// Invalid values are ignored. A trusted project overrides the baseline; an untrusted
// non-empty workspace may only tighten it (Deny > Ask > Allow). An explicit global Deny
// is never overridden.
func (m *Manager) EffectiveRule(cap Capability) Decision {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.effectiveRuleRLocked(cap)
}

func (m *Manager) AcceptsEdits() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.acceptsEditsLocked() && m.effectiveModeRLocked() != ModePlan
}

func (m *Manager) acceptsEditsLocked() bool {
	return m.session.Mode == ModeAcceptEdits || (m.session.Mode == "" && m.acceptEdits)
}

func (m *Manager) effectiveRuleRLocked(cap Capability) Decision {
	rule := m.ruleBeforeAutoApproveRLocked(cap)
	if rule == Ask && m.GlobalAutoApprove() {
		return Allow
	}
	return rule
}

// RuleBeforeAutoApprove keeps the editor from saving an automatic approval as a rule.
func (m *Manager) RuleBeforeAutoApprove(cap Capability) Decision {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.ruleBeforeAutoApproveRLocked(cap)
}

func (m *Manager) ruleBeforeAutoApproveRLocked(cap Capability) Decision {
	rule := m.configuredRuleRLocked(cap)
	if rule == Ask && cap != CapMCP && m.grants[grant{m.sessionID, cap, ""}] {
		return Allow
	}
	return rule
}

func (m *Manager) configuredRuleRLocked(cap Capability) Decision {
	if d, ok := m.session.Rules[cap]; ok && validDecision(d) {
		return d
	}
	if d, ok := m.cli.Rules[cap]; ok && validDecision(d) {
		return d
	}
	baseline := Ask
	if d, ok := DefaultPolicy().Rules[cap]; ok {
		baseline = d
	}
	if d, ok := m.global.Rules[cap]; ok && validDecision(d) {
		baseline = d
	}
	project, ok := m.project.Rules[cap]
	if !ok || !validDecision(project) {
		return baseline
	}
	if baseline == Deny {
		return Deny
	}
	if m.isUntrustedWorkspace() {
		return stricterDecision(project, baseline)
	}
	return project
}

// ReloadWorkspace switches the active workspace and reloads project-level permissions
// while preserving session, CLI, and global rules. If the new project policy cannot be
// loaded, the project policy becomes fail-closed, so the manager stays safe even when the
// caller ignores the returned error.
func (m *Manager) ReloadWorkspace(workspace string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.workspace != workspace {
		m.grants = nil
	}
	m.workspace = workspace
	m.project = PolicyFile{}
	if workspace == "" {
		return nil
	}
	projectPath := filepath.Join(workspace, ".lyonex", "permissions.json")
	project, err := loadPolicyFile(projectPath)
	if err != nil {
		m.project = failClosedPolicy()
		return fmt.Errorf("load project permissions %s: %w", projectPath, err)
	}
	m.project = project
	return nil
}

// Evaluate checks whether cap is allowed, requires asking, or is denied, taking plan mode into account.
// Returns (decision, blockedByPlanMode).
func (m *Manager) Evaluate(cap Capability) (Decision, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.evaluateRLocked(cap)
}

func (m *Manager) evaluateRLocked(cap Capability) (Decision, bool) {
	if m.effectiveModeRLocked() == ModePlan && cap != CapRead {
		return Deny, true
	}
	if cap == CapWrite && m.effectiveSandboxRLocked() == sandbox.ModeReadOnly {
		return Deny, false
	}
	return m.effectiveRuleRLocked(cap), false
}

// CloneForDelegate snapshots the parent's policy without trusting the child's workspace.
// Worktree approval covers writes only. Global denies always take precedence.
func (m *Manager) CloneForDelegate(workspace string, forcePlanMode, allowWorktreeWrite bool) *Manager {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	parentMode := m.effectiveModeRLocked()
	rules := make(map[Capability]Decision, len(AllCapabilities))
	for _, cap := range AllCapabilities {
		switch {
		case m.global.Rules[cap] == Deny:
			rules[cap] = Deny
		case allowWorktreeWrite && cap == CapWrite:
			if m.ruleBeforeAutoApproveRLocked(CapWrite) == Deny || parentMode == ModePlan {
				rules[CapWrite] = Deny
			} else {
				rules[CapWrite] = Allow
			}
		default:
			rules[cap] = m.ruleBeforeAutoApproveRLocked(cap)
		}
	}
	mode := parentMode
	if forcePlanMode {
		mode = ModePlan
	}

	child := &Manager{
		autoApprovePath: m.autoApprovePath,
		workspace:       workspace,
		global:          m.global,
		cli:             PolicyFile{Sandbox: m.effectiveSandboxRLocked()},
		sessionID:       m.sessionID,
		session:         PolicyFile{Mode: mode, Rules: rules},
	}
	child.global.Rules = maps.Clone(m.global.Rules)
	child.syncSessionLocked()
	return child
}

// SetRule sets a capability rule in the specified scope and persists if project or global.
func (m *Manager) SetRule(scope Scope, cap Capability, dec Decision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for g := range m.grants {
		if g.cap == cap && (scope != ScopeSession || g.session == m.sessionID) {
			delete(m.grants, g)
		}
	}

	return m.updateScopePolicyLocked(scope, func(pf *PolicyFile) error {
		if pf.Rules == nil {
			pf.Rules = make(map[Capability]Decision)
		}
		pf.Rules[cap] = dec
		return nil
	})
}

func (m *Manager) updateScopePolicyLocked(scope Scope, mutate func(*PolicyFile) error) error {
	switch scope {
	case ScopeSession:
		if err := mutate(&m.session); err != nil {
			return err
		}
		m.syncSessionLocked()
		return nil
	case ScopeProject:
		return m.updateProjectPolicyLocked(mutate)
	case ScopeGlobal:
		return m.updateGlobalPolicyLocked(mutate)
	default:
		return errors.New("unknown permission scope")
	}
}

func (m *Manager) updateGlobalPolicyLocked(mutate func(*PolicyFile) error) error {
	cfgDir, err := config.ConfigDir()
	if err != nil {
		return err
	}
	updated, err := updatePolicyFile(filepath.Join(cfgDir, "permissions.json"), mutate)
	if err != nil {
		return err
	}
	m.global = updated
	return nil
}

// updateProjectPolicyLocked persists the mutated project policy under lock and,
// because editing it is an explicit act of trust in this workspace, records the
// workspace as trusted.
func (m *Manager) updateProjectPolicyLocked(mutate func(*PolicyFile) error) error {
	if strings.TrimSpace(m.workspace) == "" {
		return errors.New("no workspace configured for project permissions")
	}
	updated, err := updatePolicyFile(filepath.Join(m.workspace, ".lyonex", "permissions.json"), mutate)
	if err != nil {
		return err
	}
	m.project = updated
	return TrustWorkspace(m.workspace)
}

// EffectiveSummary returns a map of all capabilities to their effective decisions.
func (m *Manager) EffectiveSummary() map[Capability]Decision {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make(map[Capability]Decision, len(AllCapabilities))
	for _, c := range AllCapabilities {
		d, _ := m.evaluateRLocked(c)
		if c == CapWrite && d == Ask && m.acceptsEditsLocked() {
			d = Allow
		}
		out[c] = d
	}
	return out
}

func normalizedSandboxOrEmpty(raw sandbox.Mode) sandbox.Mode {
	if raw == "" {
		return ""
	}
	parsed, err := sandbox.ParseMode(string(raw))
	if err != nil {
		return ""
	}
	return parsed
}

// EffectiveSandbox returns the resolved Linux kernel sandbox mode.
// Precedence: Session > CLI > Stricter(GlobalBaseline, Project), where GlobalBaseline
// defaults to workspace-write if unset so untrusted project configs cannot disable isolation.
func (m *Manager) EffectiveSandbox() sandbox.Mode {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.effectiveSandboxRLocked()
}

// effectiveSandboxRLocked is EffectiveSandbox for a caller that already holds m.mu.
func (m *Manager) effectiveSandboxRLocked() sandbox.Mode {
	if s := normalizedSandboxOrEmpty(m.session.Sandbox); s != "" {
		return s
	}
	if s := normalizedSandboxOrEmpty(m.cli.Sandbox); s != "" {
		return s
	}
	baseline := normalizedSandboxOrEmpty(m.global.Sandbox)
	if baseline == "" {
		baseline = sandbox.ModeWorkspaceWrite
	}
	if proj := normalizedSandboxOrEmpty(m.project.Sandbox); proj != "" {
		return sandbox.Stricter(baseline, proj)
	}
	return baseline
}

// SetSandbox sets the sandbox mode in the specified scope and persists if project or global.
func (m *Manager) SetSandbox(scope Scope, mode sandbox.Mode) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	parsed, err := sandbox.ParseMode(string(mode))
	if err != nil {
		return err
	}
	return m.updateScopePolicyLocked(scope, func(pf *PolicyFile) error {
		pf.Sandbox = parsed
		return nil
	})
}
