package permissions

import (
	"bytes"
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

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/osport"
	"github.com/king-ly01/lyon-business/internal/sandbox"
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
	Detached    bool
	AllowRead   bool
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
	detached         bool
	forbidEscalation bool
	parentRuleRoot   string
	preset           Preset
	inheritedGuard   bool
	promptNextCall   bool
	autoApprovePath  string
	grants           map[grant]bool
	acceptEdits      bool
	mu               sync.RWMutex
	workspace        string
	global           PolicyFile
	project          PolicyFile
	cli              PolicyFile
	sessionID        string
	sessions         map[string]PolicyFile
	session          PolicyFile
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
	if !m.forbidEscalation && d == Ask && cap == CapWrite && m.acceptsEditsLocked() {
		switch tool {
		case "write_file", "office_create", "edit_file", "apply_patch":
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
// The file must be regular: a directory in its place is reported as one on every system,
// because reading a directory on Windows fails with "Incorrect function" rather than EISDIR,
// and a pipe or device would hang or never end instead of failing.
func loadPolicyFile(path string) (PolicyFile, error) {
	f, err := openPolicyFile(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return PolicyFile{}, nil
	}
	if err != nil {
		return PolicyFile{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return PolicyFile{}, err
	}
	if !info.Mode().IsRegular() {
		if info.IsDir() {
			return PolicyFile{}, fmt.Errorf("%s: %w", path, syscall.EISDIR)
		}
		return PolicyFile{}, fmt.Errorf("%s: not a regular file", path)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return PolicyFile{}, err
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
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
		if err := writePrivateFile(path, data); err != nil {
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
		detached:    cli.Detached,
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
		projectPath := config.WorkspacePath(workspace, "permissions.json")
		project, err := loadPolicyFile(projectPath)
		if err != nil {
			return nil, fmt.Errorf("load project permissions %s: %w", projectPath, err)
		}
		m.project = project
	}

	if cli.Plan {
		m.cli.Mode = ModePlan
	}
	if cli.AllowRead {
		m.cli.Rules[CapRead] = Allow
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
		return writePrivateFile(path, []byte(value))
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
		m.preset = ""
		m.promptNextCall = false
	}
	m.sessionID = id
	m.session = m.sessions[id]
	m.syncSessionLocked()
}

// PromptNextCall asks for the next local tool call, whatever its capability, to be
// reviewed even when a rule would allow it. It never changes a decision to Allow.
func (m *Manager) PromptNextCall() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.promptNextCall = true
}

// TakeCallPrompt reports and clears a pending review request.
func (m *Manager) TakeCallPrompt() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := m.promptNextCall
	m.promptNextCall = false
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
	if b == "" || decisionStrictness(a) > decisionStrictness(b) {
		return a
	}
	return b
}

// StricterDecision is stricterDecision for callers that combine a capability decision
// with a rule from permission-rules.json.
func StricterDecision(a, b Decision) Decision {
	return stricterDecision(a, b)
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
	if m.preset == PresetPlan || m.cli.Mode == ModePlan || m.global.Mode == ModePlan || m.project.Mode == ModePlan || m.session.Mode == ModePlan {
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
// Precedence: global Deny > valid Session > CLI > Project vs valid Global/Default baseline.
// Invalid values are ignored. A trusted project overrides the baseline; an untrusted
// non-empty workspace may only tighten it (Deny > Ask > Allow). An explicit global Deny
// is never overridden: neither a session grant nor a command-line allowance relaxes it,
// with or without a preset.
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
	if m.forbidEscalation {
		return stricterDecision(rule, m.cli.Rules[cap])
	}
	if !m.detached && rule == Ask && m.GlobalAutoApprove() {
		return Allow
	}
	return rule
}

// RuleBeforeAutoApprove keeps the editor from saving an automatic approval as a rule.
func (m *Manager) RuleBeforeAutoApprove(cap Capability) Decision {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.configuredRuleRLocked(cap)
}

func (m *Manager) ruleBeforeAutoApproveRLocked(cap Capability) Decision {
	rule := m.configuredRuleRLocked(cap)
	if m.preset != "" {
		rule = m.presetRuleLocked(cap, rule)
	}
	if rule == Ask && cap != CapMCP && m.grants[grant{m.sessionID, cap, ""}] {
		return Allow
	}
	return rule
}

func (m *Manager) configuredRuleRLocked(cap Capability) Decision {
	if m.global.Rules[cap] == Deny {
		return Deny
	}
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
		m.preset = ""
		m.grants = nil
	}
	m.workspace = workspace
	m.project = PolicyFile{}
	if workspace == "" {
		return nil
	}
	projectPath := config.WorkspacePath(workspace, "permissions.json")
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
			if m.forbidEscalation {
				rules[cap] = stricterDecision(rules[cap], m.cli.Rules[cap])
			}
		}
	}
	mode := parentMode
	if forcePlanMode {
		mode = ModePlan
	}

	child := &Manager{
		inheritedGuard:  m.inheritedGuard || m.preset == PresetAutoSafe,
		parentRuleRoot:  m.workspace,
		autoApprovePath: m.autoApprovePath,
		workspace:       workspace,
		global:          m.global,
		cli:             PolicyFile{Sandbox: m.effectiveSandboxRLocked()},
		sessionID:       m.sessionID,
		session:         PolicyFile{Mode: mode, Rules: rules},
	}
	child.global.Rules = maps.Clone(m.global.Rules)
	if m.parentRuleRoot != "" {
		child.parentRuleRoot = m.parentRuleRoot
	}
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
	updated, err := updatePolicyFile(config.WorkspacePath(m.workspace, "permissions.json"), mutate)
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
	if m.forbidEscalation {
		return sandbox.Stricter(m.cli.Sandbox, m.configuredSandboxLocked())
	}
	if m.preset != "" {
		return m.presetSandboxLocked()
	}
	return m.configuredSandboxLocked()
}

func (m *Manager) ConfiguredSandbox() sandbox.Mode {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.configuredSandboxLocked()
}

func (m *Manager) configuredSandboxLocked() sandbox.Mode {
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

type DelegateCap struct {
	Mode    Mode         `json:"mode,omitempty"`
	Read    Decision     `json:"read,omitempty"`
	Write   Decision     `json:"write,omitempty"`
	Shell   Decision     `json:"shell,omitempty"`
	Sandbox sandbox.Mode `json:"sandbox,omitempty"`
}

func (c DelegateCap) Valid() bool {
	for _, d := range []Decision{c.Read, c.Write, c.Shell} {
		if d != "" && !validDecision(d) {
			return false
		}
	}
	return (c.Mode == "" || c.Mode == ModePlan || c.Mode == ModeAuto) && (c.Sandbox == "" || c.Sandbox == sandbox.ModeReadOnly || c.Sandbox == sandbox.ModeWorkspaceWrite || c.Sandbox == sandbox.ModeOff)
}

func (c DelegateCap) Intersect(other DelegateCap) DelegateCap {
	if !c.Valid() || !other.Valid() {
		return DelegateCap{Mode: ModePlan, Read: Deny, Write: Deny, Shell: Deny, Sandbox: sandbox.ModeReadOnly}
	}
	if c.Mode == "" || other.Mode == ModePlan {
		c.Mode = other.Mode
	}
	if c.Sandbox == "" {
		c.Sandbox = other.Sandbox
	} else if other.Sandbox != "" {
		c.Sandbox = sandbox.Stricter(c.Sandbox, other.Sandbox)
	}
	c.Read = stricterDecision(c.Read, other.Read)
	c.Write = stricterDecision(c.Write, other.Write)
	c.Shell = stricterDecision(c.Shell, other.Shell)
	return c
}

func (m *Manager) RestrictForDelegate(workspace string, cap DelegateCap) *Manager {
	child := m.CloneForDelegate(workspace, false, false)
	if child == nil {
		return nil
	}
	rules := child.session.Rules
	base := DelegateCap{Mode: child.session.Mode, Read: rules[CapRead], Write: rules[CapWrite], Shell: rules[CapShell], Sandbox: child.cli.Sandbox}
	limit := base.Intersect(cap)
	if limit.Mode == ModePlan {
		limit.Write = Deny
		limit.Shell = Deny
		limit.Sandbox = sandbox.ModeReadOnly
	}
	if limit.Sandbox == sandbox.ModeReadOnly {
		limit.Write = Deny
	}
	child.forbidEscalation = true
	child.cli.Mode = limit.Mode
	child.cli.Sandbox = limit.Sandbox
	rules[CapRead], rules[CapWrite], rules[CapShell] = limit.Read, limit.Write, limit.Shell
	rules[CapMCP], rules[CapWeb] = Deny, Deny
	child.cli.Rules = maps.Clone(rules)
	child.session.Mode = limit.Mode
	child.syncSessionLocked()
	return child
}

func (m *Manager) Detached() bool { return m.detached }

func (m *Manager) ForbidsEscalation() bool { return m.forbidEscalation }

func (c *DelegateCap) UnmarshalJSON(data []byte) error {
	type wire DelegateCap
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for key, value := range fields {
		switch key {
		case "mode", "sandbox", "read", "write", "shell":
		default:
			return errors.New("unknown delegate permission")
		}
		var v string
		if json.Unmarshal(value, &v) != nil || v == "" {
			return errors.New("invalid delegate permission")
		}
	}
	if fields == nil || json.Unmarshal(data, (*wire)(c)) != nil || !c.Valid() {
		return errors.New("invalid delegate permissions")
	}
	return nil
}
