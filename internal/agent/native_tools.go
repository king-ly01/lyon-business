package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/king-ly01/lyonex/internal/agents"
	"github.com/king-ly01/lyonex/internal/i18n"
	"github.com/king-ly01/lyonex/internal/permissions"
	"github.com/king-ly01/lyonex/internal/tools"
)

const (
	maxWorktreeDiffBytes = 8 * 1024
	maxDelegateDepth     = 2
	defaultChildSteps    = 24
	gitOpTimeout         = 30 * time.Second
)

var (
	gitWorktreeMu sync.Mutex
	worktreeSeq   atomic.Uint64
)

type worktreeApprovedKey struct{}

func isWorktreeRequest(req tools.DelegateRequest) bool {
	return req.Worktree || strings.EqualFold(strings.TrimSpace(req.Mode), "worktree")
}

func expandDelegateTasks(raw tools.DelegateRequest) []tools.DelegateRequest {
	hasExplicitTopMode := raw.Worktree || strings.TrimSpace(raw.Mode) != ""
	topMode := strings.TrimSpace(raw.Mode)
	topWorktree := raw.Worktree
	if isWorktreeRequest(raw) {
		topMode = "worktree"
		topWorktree = true
	}
	out := make([]tools.DelegateRequest, len(raw.Tasks))
	for i, task := range raw.Tasks {
		sub := tools.DelegateRequest{
			Prompt:   task.Prompt,
			Agent:    task.Agent,
			Mode:     task.Mode,
			Worktree: task.Worktree,
			MaxSteps: task.MaxSteps,
		}
		if strings.TrimSpace(sub.Agent) == "" {
			sub.Agent = raw.Agent
		}
		if sub.MaxSteps <= 0 {
			sub.MaxSteps = raw.MaxSteps
		}
		if !sub.Worktree && strings.TrimSpace(sub.Mode) == "" && hasExplicitTopMode {
			sub.Mode = topMode
			sub.Worktree = topWorktree
		}
		out[i] = sub
	}
	return out
}

func (e *Engine) resolveDelegateReq(raw tools.DelegateRequest) (tools.DelegateRequest, *agents.AgentDef, error) {
	req := raw
	var matched *agents.AgentDef
	if name := strings.TrimSpace(req.Agent); name != "" {
		def, ok := agents.Find(e.Agents, name)
		if !ok {
			var avail []string
			for _, ag := range e.Agents {
				avail = append(avail, ag.Name)
			}
			sort.Strings(avail)
			if len(avail) == 0 {
				return req, nil, fmt.Errorf("custom agent %q not found (no custom agents loaded)", name)
			}
			return req, nil, fmt.Errorf("custom agent %q not found (available: %s)", name, strings.Join(avail, ", "))
		}
		matched = &def
		if !req.Worktree && strings.TrimSpace(req.Mode) == "" && def.Mode != "" {
			req.Mode = def.Mode
		}
		if req.MaxSteps == 0 && def.MaxSteps > 0 {
			req.MaxSteps = def.MaxSteps
		}
	}
	return req, matched, nil
}

func (e *Engine) isSingleWorktreeReq(req tools.DelegateRequest) bool {
	resolved, _, err := e.resolveDelegateReq(req)
	if err != nil {
		return isWorktreeRequest(req)
	}
	return isWorktreeRequest(resolved)
}

func (e *Engine) isDelegateWorktree(tool tools.Tool, rawArgs json.RawMessage) bool {
	if tool == nil || tool.Name() != "delegate" {
		return false
	}
	var req tools.DelegateRequest
	if err := json.Unmarshal(rawArgs, &req); err != nil {
		return false
	}
	if len(req.Tasks) > 0 {
		for _, sub := range expandDelegateTasks(req) {
			if e.isSingleWorktreeReq(sub) {
				return true
			}
		}
		return false
	}
	return e.isSingleWorktreeReq(req)
}

func (e *Engine) effectiveCapability(tool tools.Tool, rawArgs json.RawMessage) permissions.Capability {
	if tool == nil {
		return permissions.CapRead
	}
	if e.isDelegateWorktree(tool, rawArgs) {
		return permissions.CapWrite
	}
	return tool.Capability()
}

func (e *Engine) loadSkill(name string) (string, error) {
	requested := strings.TrimSpace(name)
	if requested == "" {
		return "", errors.New("skill name cannot be empty")
	}
	for _, skill := range e.Skills {
		if strings.EqualFold(strings.TrimSpace(skill.Name), requested) {
			return skill.Format()
		}
	}

	names := make([]string, 0, len(e.Skills))
	for _, skill := range e.Skills {
		if name := strings.TrimSpace(skill.Name); name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "", fmt.Errorf("skill %q not found (no skills loaded)", requested)
	}
	return "", fmt.Errorf("skill %q not found (available: %s)", requested, strings.Join(names, ", "))
}

func (e *Engine) runGit(ctx context.Context, dir string, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, gitOpTimeout)
		defer cancel()
	}
	if e != nil && e.gitRunner != nil {
		return e.gitRunner(ctx, dir, args...)
	}
	gitArgs := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", gitArgs...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return strings.TrimRight(stdout.String(), "\r\n"), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, detail)
		}
		return strings.TrimRight(stdout.String(), "\r\n"), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimRight(stdout.String(), "\r\n"), nil
}

func (e *Engine) runGitBounded(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitOpTimeout)
	defer cancel()
	return e.runGit(ctx, dir, args...)
}

func filterRegistryTools(reg *tools.Registry, allow []string) *tools.Registry {
	if reg == nil || len(allow) == 0 {
		return reg
	}
	out := tools.NewRegistry()
	for _, name := range allow {
		if t, ok := reg.Get(strings.TrimSpace(name)); ok {
			out.Register(t)
		}
	}
	return out
}

func (e *Engine) approveWorktreeDelegate(ctx context.Context, req tools.DelegateRequest) (context.Context, error) {
	if ctx.Value(worktreeApprovedKey{}) != nil || e.Perms == nil {
		return ctx, nil
	}
	decision, blockedByPlan := e.Perms.Evaluate(permissions.CapWrite)
	switch decision {
	case permissions.Deny:
		if blockedByPlan {
			return ctx, errors.New(i18n.T(e.Lang, "plan_mode_blocked", "delegate(worktree)"))
		}
		return ctx, errors.New("worktree delegation denied by permission policy")
	case permissions.Ask:
		choice := ApproveDeny
		if e.Approve != nil {
			rawArgs, _ := json.Marshal(req)
			var err error
			choice, err = e.Approve(ctx, "delegate", permissions.CapWrite, rawArgs)
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, context.Canceled) {
					return ctx, err
				}
				choice = ApproveDeny
			}
		}
		switch choice {
		case ApproveSession:
			_ = e.Perms.SetRule(permissions.ScopeSession, permissions.CapWrite, permissions.Allow)
			return context.WithValue(ctx, worktreeApprovedKey{}, true), nil
		case ApproveOnce:
			return context.WithValue(ctx, worktreeApprovedKey{}, true), nil
		default:
			return ctx, errors.New(i18n.T(e.Lang, "approval_denied_msg", "delegate"))
		}
	}
	return ctx, nil
}

type delegateSlotKey struct{}

type delegateSlot struct {
	sem    chan struct{}
	mu     sync.Mutex
	held   bool
	nested int
}

func (e *Engine) getDelegateSem() chan struct{} {
	if e == nil {
		return make(chan struct{}, maxConcurrentDelegates)
	}
	e.delegateSemOnce.Do(func() {
		if e.delegateSem == nil {
			e.delegateSem = make(chan struct{}, maxConcurrentDelegates)
		}
	})
	return e.delegateSem
}

func (e *Engine) acquireDelegateSlot(ctx context.Context) (func(), error) {
	slot, err := e.acquireDelegateSlotHandle(ctx)
	if err != nil {
		return nil, err
	}
	return slot.release, nil
}

func (e *Engine) acquireDelegateSlotHandle(ctx context.Context) (*delegateSlot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sem := e.getDelegateSem()
	select {
	case sem <- struct{}{}:
		return &delegateSlot{sem: sem, held: true}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *delegateSlot) release() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held {
		<-s.sem
		s.held = false
	}
}

func (s *delegateSlot) yield() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nested++
	if s.nested == 1 && s.held {
		<-s.sem
		s.held = false
	}
}

func (s *delegateSlot) resume(ctx context.Context) {
	if s == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.nested > 0 {
		s.nested--
	}
	for s.nested == 0 && !s.held {
		if ctx.Err() != nil {
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		select {
		case s.sem <- struct{}{}:
			s.mu.Lock()
			if s.nested == 0 && !s.held {
				s.held = true
			} else {
				<-s.sem
			}
		case <-ctx.Done():
			return
		}
	}
	s.mu.Unlock()
}

func (e *Engine) delegate(ctx context.Context, rawReq tools.DelegateRequest) (string, error) {
	if e.DelegateDepth >= maxDelegateDepth {
		return "", errors.New("delegate depth limit reached (max depth 2)")
	}
	if parentSlot, _ := ctx.Value(delegateSlotKey{}).(*delegateSlot); parentSlot != nil {
		parentSlot.yield()
		defer parentSlot.resume(ctx)
	}
	if len(rawReq.Tasks) > 0 {
		return e.delegateBatch(ctx, rawReq)
	}
	return e.delegateSingle(ctx, rawReq)
}

func (e *Engine) delegateBatch(ctx context.Context, rawReq tools.DelegateRequest) (string, error) {
	subReqs := expandDelegateTasks(rawReq)
	anyWorktree := false
	for _, sub := range subReqs {
		if e.isSingleWorktreeReq(sub) {
			anyWorktree = true
			break
		}
	}
	if anyWorktree {
		var err error
		ctx, err = e.approveWorktreeDelegate(ctx, rawReq)
		if err != nil {
			return "", err
		}
	}

	type taskOutcome struct {
		title  string
		output string
		err    error
	}
	outcomes := make([]taskOutcome, len(subReqs))
	var wg sync.WaitGroup
	for i, sub := range subReqs {
		outcomes[i].title = strings.TrimSpace(rawReq.Tasks[i].Title)
		wg.Add(1)
		go func(idx int, req tools.DelegateRequest) {
			defer wg.Done()
			outcomes[idx].output, outcomes[idx].err = e.delegateSingle(ctx, req)
		}(i, sub)
	}
	wg.Wait()

	var b strings.Builder
	successCount := 0
	hasPreservedWorktree := false
	for i, out := range outcomes {
		if i > 0 {
			b.WriteString("\n\n")
		}
		if out.title != "" {
			fmt.Fprintf(&b, "### Task %d: %s\n", i+1, out.title)
		} else {
			fmt.Fprintf(&b, "### Task %d\n", i+1)
		}
		if out.output != "" {
			b.WriteString(strings.TrimRight(out.output, "\n"))
		}
		if out.err != nil {
			if out.output != "" {
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "Error: %s", out.err.Error())
			if strings.Contains(out.err.Error(), "worktree preserved") || strings.Contains(out.output, "Worktree preserved") {
				hasPreservedWorktree = true
			}
		} else {
			successCount++
		}
	}

	if ctx.Err() != nil {
		if hasPreservedWorktree {
			return b.String(), ctx.Err()
		}
		return "", ctx.Err()
	}

	if successCount == 0 {
		if len(outcomes) == 1 && outcomes[0].err != nil {
			return b.String(), outcomes[0].err
		}
		return b.String(), fmt.Errorf("all %d delegated tasks failed", len(outcomes))
	}
	return b.String(), nil
}

type worktreeState struct {
	status        string
	statusErr     error
	ahead         int
	revErr        error
	hasChanges    bool
	stateCheckErr error
}

func (e *Engine) inspectWorktreeState(wtDir, baseHead string) worktreeState {
	status, statusErr := e.runGitBounded(wtDir, "status", "--porcelain")
	aheadStr, revErr := e.runGitBounded(wtDir, "rev-list", "--count", baseHead+"..HEAD")

	var ahead int
	var checkErrs []error
	if statusErr != nil {
		checkErrs = append(checkErrs, fmt.Errorf("git status check failed: %w", statusErr))
	}
	if revErr != nil {
		checkErrs = append(checkErrs, fmt.Errorf("git commit count check failed: %w", revErr))
	} else {
		parsed, parseErr := strconv.Atoi(strings.TrimSpace(aheadStr))
		if parseErr != nil {
			revErr = fmt.Errorf("parse git rev-list count %q: %w", strings.TrimSpace(aheadStr), parseErr)
			checkErrs = append(checkErrs, revErr)
		} else if parsed < 0 {
			revErr = fmt.Errorf("unexpected negative git rev-list count: %d", parsed)
			checkErrs = append(checkErrs, revErr)
		} else {
			ahead = parsed
		}
	}

	hasChanges := (statusErr == nil && strings.TrimSpace(status) != "") || ahead > 0
	return worktreeState{
		status:        status,
		statusErr:     statusErr,
		ahead:         ahead,
		revErr:        revErr,
		hasChanges:    hasChanges,
		stateCheckErr: errors.Join(checkErrs...),
	}
}

func (e *Engine) finalizePreservedWorktree(wtDir, branch, baseHead string, state worktreeState, canceled bool) string {
	var (
		diffStat string
		diff     string
		warnings []string
		notes    []string
	)

	if state.stateCheckErr != nil {
		warnings = append(warnings, fmt.Sprintf("worktree state check failed (%v); treating worktree as possibly dirty and preserving it without cleanup or auto-commit", state.stateCheckErr))
		notes = append(notes, "uncommitted or unverified files remain preserved in the worktree directory")
	} else {
		if _, err := e.runGitBounded(wtDir, "add", "-N", "--", "."); err != nil {
			warnings = append(warnings, fmt.Sprintf("git add -N failed: %v", err))
		}
		var diffStatErr error
		diffStat, diffStatErr = e.runGitBounded(wtDir, "diff", "--stat", baseHead)
		if diffStatErr != nil {
			diffStat = ""
			warnings = append(warnings, fmt.Sprintf("git diff --stat failed: %v", diffStatErr))
		}

		if !canceled {
			var diffErr error
			diff, diffErr = e.runGitBounded(wtDir, "diff", baseHead)
			if diffErr != nil {
				diff = ""
				warnings = append(warnings, fmt.Sprintf("git diff failed: %v", diffErr))
			} else if len(diff) > maxWorktreeDiffBytes {
				budget := maxWorktreeDiffBytes - len(promptTruncationMarker)
				if budget < 0 {
					budget = 0
				}
				diff = truncateUTF8Bytes(diff, budget) + promptTruncationMarker
			}

			if strings.TrimSpace(state.status) != "" {
				if _, addErr := e.runGitBounded(wtDir, "add", "-A"); addErr != nil {
					warnings = append(warnings, fmt.Sprintf("git add -A failed (%v); uncommitted files remain preserved in the worktree", addErr))
				} else if _, stagedErr := e.runGitBounded(wtDir, "diff", "--cached", "--quiet"); stagedErr != nil {
					var exitErr *exec.ExitError
					if errors.As(stagedErr, &exitErr) && exitErr.ExitCode() == 1 {
						if _, commitErr := e.runGitBounded(
							wtDir,
							"-c", "user.name=Lyonex",
							"-c", "user.email=lyonex@local",
							"commit", "--no-gpg-sign", "-q", "-m", "lyonex worktree changes",
						); commitErr != nil {
							warnings = append(warnings, fmt.Sprintf("git commit failed (%v); uncommitted files remain preserved in the worktree", commitErr))
						}
					} else {
						warnings = append(warnings, fmt.Sprintf("git diff --cached check failed (%v); uncommitted files remain preserved in the worktree", stagedErr))
					}
				}
			}
		} else {
			if strings.TrimSpace(state.status) != "" {
				notes = append(notes, "auto-commit skipped after cancellation; uncommitted files remain preserved in the worktree directory")
			} else if state.ahead > 0 {
				notes = append(notes, "preserved child commit(s) on branch after cancellation")
			}
		}
	}

	var b strings.Builder
	if canceled {
		b.WriteString("Worktree preserved after cancellation:\n")
	} else {
		b.WriteString("Worktree preserved:\n")
	}
	fmt.Fprintf(&b, "Worktree: %s\n", wtDir)
	fmt.Fprintf(&b, "Branch: %s\n", branch)
	for _, w := range warnings {
		fmt.Fprintf(&b, "Warning: %s\n", w)
	}
	for _, n := range notes {
		fmt.Fprintf(&b, "Note: %s\n", n)
	}
	b.WriteString("\nWorktree changes:\n")
	switch {
	case state.statusErr != nil:
		b.WriteString("Status: (unknown — git status check failed)\n")
	case strings.TrimSpace(state.status) == "" && state.ahead > 0:
		b.WriteString("Status: (clean — committed on branch)\n")
	case strings.TrimSpace(state.status) == "" && state.revErr != nil:
		b.WriteString("Status: (clean working tree; commit count check failed)\n")
	case strings.TrimSpace(state.status) == "":
		b.WriteString("Status: (clean)\n")
	default:
		b.WriteString("Status:\n")
		b.WriteString(state.status)
		b.WriteString("\n")
	}

	b.WriteString("Diffstat:\n")
	if state.stateCheckErr != nil && strings.TrimSpace(diffStat) == "" {
		b.WriteString("(unavailable — git state check failed)\n")
	} else if strings.TrimSpace(diffStat) == "" {
		b.WriteString("(none)\n")
	} else {
		b.WriteString(diffStat)
		b.WriteString("\n")
	}

	if !canceled && state.stateCheckErr == nil {
		b.WriteString("Diff:\n")
		if strings.TrimSpace(diff) == "" {
			b.WriteString("(no changes)")
		} else {
			b.WriteString(diff)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func (e *Engine) delegateSingle(ctx context.Context, rawReq tools.DelegateRequest) (string, error) {
	if strings.TrimSpace(rawReq.Prompt) == "" {
		return "", errors.New("prompt cannot be empty")
	}
	req, customAgent, err := e.resolveDelegateReq(rawReq)
	if err != nil {
		return "", err
	}
	isWorktree := isWorktreeRequest(req)
	isAuto := strings.EqualFold(strings.TrimSpace(req.Mode), "auto")

	if isWorktree {
		ctx, err = e.approveWorktreeDelegate(ctx, req)
		if err != nil {
			return "", err
		}
	}

	slot, err := e.acquireDelegateSlotHandle(ctx)
	if err != nil {
		return "", err
	}
	defer slot.release()
	childCtx := context.WithValue(ctx, delegateSlotKey{}, slot)

	childSteps := defaultChildSteps
	if req.MaxSteps > 0 && req.MaxSteps < childSteps {
		childSteps = req.MaxSteps
	}

	childReg := tools.NewRegistry()
	if e.Registry != nil {
		childReg = e.Registry.CloneWithout("delegate", "task", "ask_question")
	}
	var modelOverride, effortOverride, childSys string
	if customAgent != nil {
		modelOverride = strings.TrimSpace(customAgent.Model)
		effortOverride = strings.TrimSpace(customAgent.Effort)
		childSys = customAgent.SystemPrompt
		if len(customAgent.Tools) > 0 {
			childReg = filterRegistryTools(childReg, customAgent.Tools)
		}
	}

	extraDirs := e.ExtraDirsSnapshot()

	if !isWorktree {
		childPerms := e.Perms
		if !isAuto {
			childPerms = e.Perms.CloneForDelegate(e.Workspace, true, false)
			if childPerms == nil {
				childPerms, err = permissions.NewManager(e.Workspace, permissions.CLIOverrides{Plan: true})
				if err != nil {
					return "", err
				}
			}
		}
		if e.Registry != nil {
			if _, hasShell := e.Registry.Get("shell"); !hasShell {
				constraint := "Shell execution is unavailable in this session; verify edits by reading files directly without requesting shell commands."
				if strings.TrimSpace(childSys) == "" {
					childSys = constraint
				} else {
					childSys += "\n\n" + constraint
				}
			}
		}
		child := &Engine{
			Client:          e.CurrentClient(),
			Model:           cmp.Or(modelOverride, e.CurrentModel()),
			ReasoningEffort: effortOverride,
			Workspace:       e.Workspace,
			Lang:            e.Lang,
			Skills:          e.Skills,
			Agents:          e.Agents,
			ExtraDirs:       extraDirs,
			HooksManager:    e.HooksManager,
			SystemOverride:  childSys,
			Perms:           childPerms,
			Registry:        childReg,
			Approve:         e.Approve,
			DelegateDepth:   e.DelegateDepth + 1,
			MaxStepOverride: childSteps,
			delegateSem:     e.getDelegateSem(),
		}
		defer func() { e.AddUsage(child.SnapshotUsage()) }()
		res, err := child.RunTurn(childCtx, req.Prompt, Hooks{})
		if err != nil {
			return "", err
		}
		if res == nil {
			return "", errors.New("child agent returned no result")
		}
		return res.Response, nil
	}

	if strings.TrimSpace(e.Workspace) == "" {
		return "", errors.New("worktree mode requires a git repository")
	}
	repoRoot, err := e.runGit(ctx, e.Workspace, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSpace(repoRoot) == "" {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("worktree mode requires a git repository")
	}
	repoRoot = strings.TrimSpace(repoRoot)

	head, err := e.runGit(ctx, repoRoot, "rev-parse", "--verify", "HEAD")
	if err != nil || strings.TrimSpace(head) == "" {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			return "", fmt.Errorf("worktree mode requires a git commit: %w", err)
		}
		return "", errors.New("worktree mode requires a git commit")
	}
	baseHead := strings.TrimSpace(head)

	wtDir, err := os.MkdirTemp("", "lyonex-wt-*")
	if err != nil {
		return "", err
	}
	branch := fmt.Sprintf("lyonex-wt-%d-%d", time.Now().UnixNano(), worktreeSeq.Add(1))

	gitWorktreeMu.Lock()
	_, wtErr := e.runGit(ctx, repoRoot, "worktree", "add", "-b", branch, wtDir, "HEAD")
	gitWorktreeMu.Unlock()
	if wtErr != nil {
		_ = os.RemoveAll(wtDir)
		gitWorktreeMu.Lock()
		_, _ = e.runGitBounded(repoRoot, "worktree", "prune")
		_, _ = e.runGitBounded(repoRoot, "branch", "-D", branch)
		gitWorktreeMu.Unlock()
		return "", wtErr
	}

	preserveWorktree := false
	cleanupWorktree := func() {
		gitWorktreeMu.Lock()
		defer gitWorktreeMu.Unlock()
		_, _ = e.runGitBounded(repoRoot, "worktree", "remove", "--force", wtDir)
		_ = os.RemoveAll(wtDir)
		_, _ = e.runGitBounded(repoRoot, "worktree", "prune")
		_, _ = e.runGitBounded(repoRoot, "branch", "-D", branch)
	}
	defer func() {
		if !preserveWorktree {
			cleanupWorktree()
		}
	}()

	childPerms := e.Perms.CloneForDelegate(wtDir, false, true)
	if childPerms == nil {
		childPerms, err = permissions.NewManager(wtDir, permissions.CLIOverrides{})
		if err != nil {
			return "", err
		}
	}
	childTasks := tools.NewTaskManager()
	defer childTasks.KillAll()

	child := &Engine{
		Client:          e.CurrentClient(),
		Model:           cmp.Or(modelOverride, e.CurrentModel()),
		ReasoningEffort: effortOverride,
		Workspace:       wtDir,
		Lang:            e.Lang,
		Skills:          e.Skills,
		Agents:          e.Agents,
		ExtraDirs:       extraDirs,
		HooksManager:    e.HooksManager,
		SystemOverride:  childSys,
		Perms:           childPerms,
		Registry:        childReg,
		Approve:         e.Approve,
		Tasks:           childTasks,
		DelegateDepth:   e.DelegateDepth + 1,
		MaxStepOverride: childSteps,
		delegateSem:     e.getDelegateSem(),
	}
	defer func() { e.AddUsage(child.SnapshotUsage()) }()

	res, turnErr := child.RunTurn(childCtx, req.Prompt, Hooks{})
	canceled := ctx.Err() != nil || errors.Is(turnErr, context.Canceled)
	state := e.inspectWorktreeState(wtDir, baseHead)
	confirmedClean := state.stateCheckErr == nil && !state.hasChanges

	if confirmedClean {
		if turnErr != nil {
			return "", turnErr
		}
		if canceled {
			return "", ctx.Err()
		}
		if res == nil {
			return "", errors.New("child agent returned no result")
		}
		return res.Response + "\n\nWorktree changes:\nStatus: (clean)\nDiff:\n(no changes)", nil
	}

	preserveWorktree = true
	notice := e.finalizePreservedWorktree(wtDir, branch, baseHead, state, canceled)

	if turnErr != nil || canceled {
		cause := turnErr
		if cause == nil {
			cause = ctx.Err()
		}
		prefix := ""
		if res != nil && strings.TrimSpace(res.Response) != "" {
			prefix = res.Response + "\n\n"
		}
		return prefix + notice, fmt.Errorf("%w (worktree preserved at %s on branch %s)", cause, wtDir, branch)
	}
	if res == nil {
		return notice, fmt.Errorf("child agent returned no result (worktree preserved at %s on branch %s)", wtDir, branch)
	}
	return res.Response + "\n\n" + notice, nil
}
