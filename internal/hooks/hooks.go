// Package hooks runs user-defined shell commands before and after tool calls.
// Rules come from the global config dir and from <workspace>/.lyon-business/hooks.json.
package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/king-ly01/lyon-business/internal/osport"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/plugins"
)

const (
	ScopeGlobal  = "global"
	ScopeProject = "project"

	EventPreApproval      = "pre_approval"
	EventToolError        = "tool_error"
	EventPreTool          = "pre_tool"
	EventPostTool         = "post_tool"
	EventSessionStart     = "session_start"
	EventUserPromptSubmit = "user_prompt_submit"
	EventPreCompact       = "pre_compact"
	EventStop             = "stop"

	// Every hook gets these three variables. Inherited copies are dropped first.
	EnvHookEvent = "LYON_BUSINESS_HOOK_EVENT"
	EnvToolName  = "LYON_BUSINESS_TOOL_NAME"
	EnvWorkspace = "LYON_BUSINESS_WORKSPACE"

	// DefaultTimeout bounds a hook that sets no timeout_ms.
	DefaultTimeout = 5 * time.Second

	maxHookOutputBytes = 64 * 1024
)

// ErrUntrustedProjectHook is returned when refusing to run a project-scoped hook
// in an untrusted workspace.
var ErrUntrustedProjectHook = errors.New("refusing to execute project hook in untrusted workspace")

// HookRule is one hook command from hooks.json.
type HookRule struct {
	Matcher   string `json:"matcher"`
	Command   string `json:"command"`
	TimeoutMS int    `json:"timeout_ms,omitempty"`
	Disabled  bool   `json:"disabled,omitempty"`
}

// HooksFile is the hooks.json document.
type HooksFile struct {
	PreApproval      []HookRule `json:"pre_approval,omitempty"`
	ToolError        []HookRule `json:"tool_error,omitempty"`
	PreTool          []HookRule `json:"pre_tool,omitempty"`
	PostTool         []HookRule `json:"post_tool,omitempty"`
	SessionStart     []HookRule `json:"session_start,omitempty"`
	UserPromptSubmit []HookRule `json:"user_prompt_submit,omitempty"`
	PreCompact       []HookRule `json:"pre_compact,omitempty"`
	Stop             []HookRule `json:"stop,omitempty"`
}

// LoadedRule is a HookRule together with the scope and file it came from.
type LoadedRule struct {
	HookRule
	Scope      string `json:"scope"`
	SourcePath string `json:"source_path"`
}

type loadedRules struct {
	preApproval      []LoadedRule
	toolError        []LoadedRule
	preTool          []LoadedRule
	postTool         []LoadedRule
	sessionStart     []LoadedRule
	userPromptSubmit []LoadedRule
	preCompact       []LoadedRule
	stop             []LoadedRule
}

// Manager holds the loaded rules. They are never edited in place; Load and
// Reload build a new set and the mutex only guards the swap.
type Manager struct {
	mu               sync.RWMutex
	preApproval      []LoadedRule
	toolError        []LoadedRule
	preTool          []LoadedRule
	postTool         []LoadedRule
	sessionStart     []LoadedRule
	userPromptSubmit []LoadedRule
	preCompact       []LoadedRule
	stop             []LoadedRule
	workspace        string
	trustCheck       func() bool
	projectAllowed   bool
}

// HasProjectFile reports whether <workspace>/.lyon-business/hooks.json exists as a non-directory file.
func HasProjectFile(workspace string) bool {
	if strings.TrimSpace(workspace) == "" {
		return false
	}
	info, err := os.Stat(config.WorkspacePath(workspace, "hooks.json"))
	return err == nil && !info.IsDir()
}

// LoadGlobal loads only global rules and runs them in workspace by default.
func LoadGlobal(workspace string) (*Manager, error) {
	m := &Manager{workspace: workspace}
	if dir, err := config.ConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		lr, err := loadFile(filepath.Join(dir, "hooks.json"), ScopeGlobal)
		if err != nil {
			return nil, err
		}
		m.preApproval = lr.preApproval
		m.toolError = lr.toolError
		m.preTool = lr.preTool
		m.postTool = lr.postTool
		m.sessionStart = lr.sessionStart
		m.userPromptSubmit = lr.userPromptSubmit
		m.preCompact = lr.preCompact
		m.stop = lr.stop
	}
	for _, pf := range plugins.InstalledHookFiles(plugins.PluginsRoot()) {
		if lr, err := loadFile(pf, ScopeGlobal); err == nil {
			m.preApproval = append(m.preApproval, lr.preApproval...)
			m.toolError = append(m.toolError, lr.toolError...)
			m.preTool = append(m.preTool, lr.preTool...)
			m.postTool = append(m.postTool, lr.postTool...)
			m.sessionStart = append(m.sessionStart, lr.sessionStart...)
			m.userPromptSubmit = append(m.userPromptSubmit, lr.userPromptSubmit...)
			m.preCompact = append(m.preCompact, lr.preCompact...)
			m.stop = append(m.stop, lr.stop...)
		}
	}
	return m, nil
}

// Load reads global rules followed by rules from <workspace>/.lyon-business/hooks.json.
func Load(workspace string) (*Manager, error) {
	return LoadWithTrust(workspace, true)
}

// LoadWithTrust loads global rules and, when projectTrusted is true, also loads
// rules from <workspace>/.lyon-business/hooks.json.
func LoadWithTrust(workspace string, projectTrusted bool) (*Manager, error) {
	m, err := LoadGlobal(workspace)
	if err != nil || !projectTrusted {
		return m, err
	}
	m.projectAllowed = true
	if workspace != "" {
		lr, err := loadFile(config.WorkspacePath(workspace, "hooks.json"), ScopeProject)
		if err != nil {
			return nil, err
		}
		m.preApproval = append(m.preApproval, lr.preApproval...)
		m.toolError = append(m.toolError, lr.toolError...)
		m.preTool = append(m.preTool, lr.preTool...)
		m.postTool = append(m.postTool, lr.postTool...)
		m.sessionStart = append(m.sessionStart, lr.sessionStart...)
		m.userPromptSubmit = append(m.userPromptSubmit, lr.userPromptSubmit...)
		m.preCompact = append(m.preCompact, lr.preCompact...)
		m.stop = append(m.stop, lr.stop...)
	}
	return m, nil
}

// Reload preserves both rules and workspace on failure. Call SetWorkspace to
// reuse the previous rules in a new directory or LoadGlobal to drop project rules.
func (m *Manager) Reload(workspace string) error {
	if m == nil {
		return errors.New("hooks: reload of nil manager")
	}
	m.mu.RLock()
	check := m.trustCheck
	m.mu.RUnlock()
	return m.ReloadWithTrust(workspace, check == nil || check())
}

// ReloadWithTrust reloads rules for workspace using the explicit projectTrusted flag,
// preserving trustCheck across reloads and preserving prior state on failure.
func (m *Manager) ReloadWithTrust(workspace string, projectTrusted bool) error {
	if m == nil {
		return errors.New("hooks: reload of nil manager")
	}
	next, err := LoadWithTrust(workspace, projectTrusted)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.preApproval = next.preApproval
	m.toolError = next.toolError
	m.preTool = next.preTool
	m.postTool = next.postTool
	m.sessionStart = next.sessionStart
	m.userPromptSubmit = next.userPromptSubmit
	m.preCompact = next.preCompact
	m.stop = next.stop
	m.workspace = next.workspace
	m.projectAllowed = next.projectAllowed
	m.mu.Unlock()
	return nil
}

// SetTrustCheck registers an optional runtime predicate consulted before
// executing or reloading project-scoped hooks.
func (m *Manager) SetTrustCheck(fn func() bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.trustCheck = fn
	m.mu.Unlock()
}

// ProjectAllowed reports whether project-scoped hooks are currently allowed to run.
func (m *Manager) ProjectAllowed() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	allowed, check := m.projectAllowed, m.trustCheck
	m.mu.RUnlock()
	return allowed && (check == nil || check())
}

// Rules returns copies of the loaded pre_tool and post_tool rules in run order.
func (m *Manager) Rules() (pre, post []LoadedRule) {
	if m == nil {
		return nil, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]LoadedRule(nil), m.preTool...), append([]LoadedRule(nil), m.postTool...)
}

// AllRules returns copies of all loaded rules keyed by event name.
func (m *Manager) AllRules() map[string][]LoadedRule {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return map[string][]LoadedRule{
		EventPreApproval:      append([]LoadedRule(nil), m.preApproval...),
		EventToolError:        append([]LoadedRule(nil), m.toolError...),
		EventPreTool:          append([]LoadedRule(nil), m.preTool...),
		EventPostTool:         append([]LoadedRule(nil), m.postTool...),
		EventSessionStart:     append([]LoadedRule(nil), m.sessionStart...),
		EventUserPromptSubmit: append([]LoadedRule(nil), m.userPromptSubmit...),
		EventPreCompact:       append([]LoadedRule(nil), m.preCompact...),
		EventStop:             append([]LoadedRule(nil), m.stop...),
	}
}

// SetWorkspace changes the default working directory without reloading rules.
func (m *Manager) SetWorkspace(workspace string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.workspace = workspace
	m.mu.Unlock()
}

// Workspace returns the default working directory for hooks.
func (m *Manager) Workspace() string {
	if m == nil {
		return ""
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.workspace
}

// RunPreTool runs the matching pre_tool hooks in order and stops at the first
// failure, including a hook that cannot start, times out or is cancelled. The
// returned error carries the hook's trimmed output.
func (m *Manager) RunPreTool(ctx context.Context, toolName string, args json.RawMessage, workspace string) error {
	return m.RunToolEvent(ctx, EventPreTool, toolName, args, workspace)
}
func (m *Manager) RunToolEvent(ctx context.Context, kind, toolName string, args json.RawMessage, workspace string) error {

	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rules, ws, allowProject := m.snapshotEvent(kind, workspace)
	event := hookEvent{
		Event:     kind,
		Tool:      toolName,
		Arguments: normalizeJSON(args),
		Workspace: ws,
	}
	for _, rule := range rules {
		if !rule.appliesTo(toolName) {
			continue
		}
		out, err := runHook(ctx, rule, event, allowProject)
		if err != nil {
			return hookError(kind, rule.HookRule, out, err)
		}
	}
	return nil
}

// RunPostTool runs the matching post_tool hooks in order and returns the
// trimmed output of each. A failing hook adds a warning instead and the
// remaining hooks still run.
func (m *Manager) RunPostTool(ctx context.Context, toolName string, args json.RawMessage, output string, execErr error, workspace string) []string {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rules, ws, allowProject := m.snapshot(true, workspace)
	errText := ""
	if execErr != nil {
		errText = execErr.Error()
	}
	event := hookEvent{
		Event:     EventPostTool,
		Tool:      toolName,
		Arguments: normalizeJSON(args),
		Workspace: ws,
		Output:    &output,
		Error:     &errText,
	}
	var results []string
	for _, rule := range rules {
		if !rule.appliesTo(toolName) {
			continue
		}
		out, err := runHook(ctx, rule, event, allowProject)
		if err != nil {
			results = append(results, hookError(EventPostTool, rule.HookRule, out, err).Error())
			continue
		}
		if out != "" {
			results = append(results, out)
		}
	}
	return results
}

// RunLifecycle runs matching lifecycle hooks (session_start, user_prompt_submit,
// pre_compact, stop) in order. An empty matcher or "*" matches all invocations.
// When blocking is true, the first failing hook stops execution and returns an error.
func (m *Manager) RunLifecycle(ctx context.Context, eventName string, payload any, workspace string, blocking bool) ([]string, error) {
	if m == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rules, ws, allowProject := m.snapshotEvent(eventName, workspace)
	if len(rules) == 0 {
		return nil, nil
	}
	var encodedPayload json.RawMessage
	if payload != nil {
		if raw, err := json.Marshal(payload); err == nil {
			encodedPayload = raw
		}
	}
	event := hookEvent{
		Event:     eventName,
		Arguments: json.RawMessage("null"),
		Payload:   encodedPayload,
		Workspace: ws,
	}
	var results []string
	for _, rule := range rules {
		if !rule.appliesToLifecycle(eventName) {
			continue
		}
		out, err := runHook(ctx, rule, event, allowProject)
		if err != nil {
			herr := hookError(eventName, rule.HookRule, out, err)
			if blocking {
				return results, herr
			}
			results = append(results, herr.Error())
			continue
		}
		if out != "" {
			results = append(results, out)
		}
	}
	return results, nil
}

// snapshot returns the rules of one phase and the directory to run them in.
// The rule slices are immutable, so they are safe to use after the unlock.
// An empty workspace uses the manager's current default.
func (m *Manager) snapshot(post bool, workspace string) ([]LoadedRule, string, bool) {
	if post {
		return m.snapshotEvent(EventPostTool, workspace)
	}
	return m.snapshotEvent(EventPreTool, workspace)
}

func (m *Manager) snapshotEvent(eventName, workspace string) ([]LoadedRule, string, bool) {
	m.mu.RLock()
	allowed, check := m.projectAllowed, m.trustCheck
	var rules []LoadedRule
	switch eventName {
	case EventPreApproval:
		rules = m.preApproval
	case EventToolError:
		rules = m.toolError
	case EventPreTool:
		rules = m.preTool
	case EventPostTool:
		rules = m.postTool
	case EventSessionStart:
		rules = m.sessionStart
	case EventUserPromptSubmit:
		rules = m.userPromptSubmit
	case EventPreCompact:
		rules = m.preCompact
	case EventStop:
		rules = m.stop
	}
	if workspace == "" {
		workspace = m.workspace
	}
	m.mu.RUnlock()
	return rules, workspace, allowed && (check == nil || check())
}

// loadFile reads one hooks.json. Only a missing file is tolerated.
func loadFile(path, scope string) (loadedRules, error) {
	var lr loadedRules
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return lr, nil
	}
	if err != nil {
		return lr, fmt.Errorf("read %s: %w", path, err)
	}
	var hf HooksFile
	if err := json.Unmarshal(data, &hf); err != nil {
		return lr, fmt.Errorf("parse %s: %w", path, err)
	}
	wrap := func(rules []HookRule) []LoadedRule {
		if len(rules) == 0 {
			return nil
		}
		out := make([]LoadedRule, 0, len(rules))
		for _, r := range rules {
			out = append(out, LoadedRule{HookRule: r, Scope: scope, SourcePath: path})
		}
		return out
	}
	lr.preApproval = wrap(hf.PreApproval)
	lr.toolError = wrap(hf.ToolError)
	lr.preTool = wrap(hf.PreTool)
	lr.postTool = wrap(hf.PostTool)
	lr.sessionStart = wrap(hf.SessionStart)
	lr.userPromptSubmit = wrap(hf.UserPromptSubmit)
	lr.preCompact = wrap(hf.PreCompact)
	lr.stop = wrap(hf.Stop)
	return lr, nil
}

// appliesTo reports whether the rule runs for toolName.
func (r LoadedRule) appliesTo(toolName string) bool {
	return !r.Disabled && strings.TrimSpace(r.Command) != "" && MatchTool(r.Matcher, toolName)
}

// appliesToLifecycle reports whether the rule runs for a lifecycle event.
func (r LoadedRule) appliesToLifecycle(eventName string) bool {
	if r.Disabled || strings.TrimSpace(r.Command) == "" {
		return false
	}
	matcher := strings.TrimSpace(r.Matcher)
	if matcher == "" || matcher == "*" {
		return true
	}
	return MatchTool(matcher, eventName)
}

// MatchTool reports whether matcher selects toolName. An empty matcher or "*"
// selects every tool. A matcher containing a regular expression
// metacharacter is tried as the anchored expression ^(?:matcher)$. Otherwise
// the match is a case-insensitive exact or glob comparison.
func MatchTool(matcher, toolName string) bool {
	matcher = strings.TrimSpace(matcher)
	if matcher == "" || matcher == "*" {
		return true
	}
	if strings.ContainsAny(matcher, "^$.*+?()[]{}|") {
		if re, err := regexp.Compile(`^(?:` + matcher + `)$`); err == nil {
			return re.MatchString(toolName)
		}
	}
	if strings.EqualFold(matcher, toolName) {
		return true
	}
	matched, err := filepath.Match(strings.ToLower(matcher), strings.ToLower(toolName))
	return err == nil && matched
}

// hookEvent is the JSON document every hook receives on stdin. Output and
// Error are nil for pre_tool and always set for post_tool, even when empty.
type hookEvent struct {
	Event     string          `json:"event"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	Workspace string          `json:"workspace"`
	Output    *string         `json:"output,omitempty"`
	Error     *string         `json:"error,omitempty"`
}

// normalizeJSON turns empty, missing or invalid input into null so the event
// always encodes.
func normalizeJSON(raw json.RawMessage) json.RawMessage {
	if !json.Valid(raw) {
		return json.RawMessage("null")
	}
	return raw
}

// hookEnv returns the inherited environment without any model provider
// credential, with the three hook variables replaced, so a hook never sees a
// stale LYON_BUSINESS_* value or the user's upstream keys.
func hookEnv(event, tool, workspace string) []string {
	env := make([]string, 0, len(os.Environ())+3)
	for _, kv := range config.WithoutProviderCredentials(os.Environ()) {
		if key, _, _ := strings.Cut(kv, "="); key == EnvHookEvent || key == EnvToolName || key == EnvWorkspace {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		EnvHookEvent+"="+event,
		EnvToolName+"="+tool,
		EnvWorkspace+"="+workspace,
	)
}

// hookError describes a failed hook, with its trimmed output when it has any.
func hookError(event string, rule HookRule, output string, err error) error {
	if output == "" {
		return fmt.Errorf("%s hook %q: %w", event, rule.Command, err)
	}
	return fmt.Errorf("%s hook %q: %w\n%s", event, rule.Command, err, output)
}

// runHook runs one hook with /bin/sh -c in workspace, feeds it the event on
// stdin and returns its trimmed combined output. The whole process group is
// killed when the hook exceeds its timeout or the context ends.
func runHook(ctx context.Context, rule LoadedRule, event hookEvent, allowProject bool) (string, error) {
	if rule.Scope == ScopeProject && !allowProject {
		return "", fmt.Errorf("%w: %s", ErrUntrustedProjectHook, rule.SourcePath)
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return "", fmt.Errorf("encode event: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("cancelled before start: %w", err)
	}

	timeout := DefaultTimeout
	if rule.TimeoutMS > 0 {
		timeout = time.Duration(rule.TimeoutMS) * time.Millisecond
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := osport.Shell(rule.Command)
	cmd.Dir = event.Workspace
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Env = hookEnv(event.Event, event.Tool, event.Workspace)
	osport.Group(cmd)
	cmd.WaitDelay = 250 * time.Millisecond
	outBuf := newBoundedBuffer(maxHookOutputBytes)
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start: %w", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	var waitErr error
	timedOut := false
	select {
	case waitErr = <-done:
	case <-runCtx.Done():
		timedOut = true
		if cmd.Process != nil && cmd.Process.Pid > 0 {
			_ = osport.Kill(cmd.Process.Pid)
		}
		waitErr = <-done
	}

	output := strings.TrimSpace(outBuf.String())
	switch {
	case timedOut && ctx.Err() != nil:
		return output, fmt.Errorf("cancelled (process group killed): %w", ctx.Err())
	case timedOut:
		return output, fmt.Errorf("timed out after %s (process group killed)", timeout)
	case waitErr != nil:
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() >= 0 {
			return output, fmt.Errorf("exited with code %d", exitErr.ExitCode())
		}
		return output, fmt.Errorf("%w", waitErr)
	}
	return output, nil
}

// boundedBuffer is a writer shared by stdout and stderr that keeps at most
// max bytes, so a flooding hook cannot grow the result without limit.
type boundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func newBoundedBuffer(max int) *boundedBuffer {
	return &boundedBuffer{max: max}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.max - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
