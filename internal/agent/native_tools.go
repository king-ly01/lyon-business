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
	"github.com/king-ly01/lyonex/internal/model"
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
			Role:         cmp.Or(task.Role, raw.Role),
			MaxToolCalls: positiveMin(raw.MaxToolCalls, task.MaxToolCalls),
			MaxReadCalls: readMin(raw.MaxReadCalls, task.MaxReadCalls),
			Title:        task.Title,
			Prompt:       task.Prompt,
			Agent:        task.Agent,
			Mode:         task.Mode,
			Worktree:     task.Worktree,
			MaxSteps:     positiveMin(raw.MaxSteps, task.MaxSteps),
		}
		if strings.TrimSpace(sub.Agent) == "" {
			sub.Agent = raw.Agent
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
		req.MaxSteps = positiveMin(req.MaxSteps, def.MaxSteps)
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
			e.Perms.GrantSession(permissions.CapWrite, "delegate")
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
	gate               *Scheduler
	exclusive, success bool
	mu                 sync.Mutex
	held               bool
	nested             int
}

func (e *Engine) acquireDelegateSlot(ctx context.Context) (func(), error) {
	slot, err := e.acquireDelegateSlotHandle(ctx, false)
	if err != nil {
		return nil, err
	}
	return slot.release, nil
}

func (e *Engine) acquireDelegateSlotHandle(ctx context.Context, exclusive bool) (*delegateSlot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	gate := e.DelegateScheduler()
	if err := gate.acquire(ctx, exclusive); err != nil {
		return nil, err
	}
	return &delegateSlot{gate: gate, exclusive: exclusive, held: true}, nil
}

func (s *delegateSlot) release() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held {
		s.gate.release(s.success)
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
		s.gate.release(false)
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
		if s.gate.acquire(ctx, s.exclusive) == nil {
			s.mu.Lock()
			if s.nested == 0 && !s.held {
				s.held = true
			} else {
				s.gate.release(false)
			}
		} else {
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
	if wave, _ := ctx.Value(delegateWaveKey{}).(*delegateWave); wave == nil {
		ctx = withDelegateWave(ctx)
	}
	if len(rawReq.Tasks) > 0 {
		return e.delegateBatch(ctx, rawReq)
	}
	return e.delegateSingle(ctx, rawReq)
}

func (e *Engine) delegateBatch(ctx context.Context, rawReq tools.DelegateRequest) (string, error) {
	cfg, _, _, _ := e.DelegateScheduler().Snapshot()
	if len(rawReq.Tasks) > cfg.Batch {
		return "", fmt.Errorf("delegate batch exceeds %d tasks; split into smaller batches", cfg.Batch)
	}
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
	if successCount < len(outcomes) {
		return b.String(), fmt.Errorf("%d of %d delegated tasks failed", len(outcomes)-successCount, len(outcomes))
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

func (e *Engine) finalizePreservedWorktree(wtDir, branch, baseHead string, state worktreeState, canceled, failed bool) string {
	var (
		diffStat string
		diff     string
		warnings []string
		notes    []string
	)

	if state.stateCheckErr != nil {
		warnings = append(warnings, fmt.Sprintf("worktree state check failed (%v); treating worktree as possibly dirty and preserving it without cleanup or auto-commit", state.stateCheckErr))
		notes = append(notes, "uncommitted or unverified files remain preserved in the worktree directory")
	} else if failed && !canceled {
		notes = append(notes, "auto-commit skipped after failure; uncommitted files remain preserved in the worktree directory")
	} else {
		if !canceled {
			if _, err := e.runGitBounded(wtDir, "add", "-N", "--", "."); err != nil {
				warnings = append(warnings, fmt.Sprintf("git add -N failed: %v", err))
			}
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

	if !canceled && !failed && state.stateCheckErr == nil {
		b.WriteString("Diff:\n")
		if strings.TrimSpace(diff) == "" {
			b.WriteString("(no changes)")
		} else {
			b.WriteString(diff)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

type agentActivityKey struct{}

func positiveMin(a, b int) int {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	return min(a, b)
}
func readMin(a, b *int) *int {
	if a == nil || (b != nil && *b < *a) {
		return b
	}
	return a
}

func childError(res *TurnResult, err error) error {
	if err != nil {
		return err
	}
	if res == nil {
		return errors.New("child agent returned no result")
	}
	if res.StopReason != "" {
		return fmt.Errorf("child stopped: %s", res.StopReason)
	}
	if res.Verification == "FAILED" {
		return errors.New("child verification failed")
	}
	if strings.TrimSpace(res.Response) == "" {
		return errors.New("child agent returned empty response")
	}
	return nil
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
	if req.MaxSteps < 0 || req.MaxToolCalls < 0 || (req.MaxReadCalls != nil && *req.MaxReadCalls < 0) {
		return "", errors.New("invalid child budget")
	}
	cfg, _, _, _ := e.DelegateScheduler().Snapshot()
	if req.Role == "" {
		req.Role = "explore"
		if isWorktree || isAuto {
			req.Role = "core"
		}
	}
	var roleModel string
	switch req.Role {
	case "explore":
		roleModel = cfg.Explore
	case "core":
		roleModel = cfg.Core
	case "audit":
		roleModel = cfg.Audit
	default:
		return "", fmt.Errorf("invalid delegate role %q", req.Role)
	}
	if customAgent != nil {
		roleModel = cmp.Or(strings.TrimSpace(customAgent.Model), roleModel)
	}
	e.modelMu.RLock()
	modelID := cmp.Or(roleModel, e.Model)
	client := e.Client
	e.modelMu.RUnlock()
	key := ""
	if !isAuto && !isWorktree {
		data, err := json.Marshal(req)
		if err != nil {
			return "", err
		}
		key = fmt.Sprintf("%p:%q:%s", client, modelID, data)
	}
	run := func() (string, error) { return e.runChild(ctx, req, customAgent, client, modelID) }
	if wave, _ := ctx.Value(delegateWaveKey{}).(*delegateWave); wave != nil {
		return wave.run(ctx, key, run)
	}
	return run()
}

func (e *Engine) runChild(ctx context.Context, req tools.DelegateRequest, customAgent *agents.AgentDef, client *model.Client, modelID string) (output string, runErr error) {
	var err error
	isWorktree := isWorktreeRequest(req)
	isAuto := strings.EqualFold(strings.TrimSpace(req.Mode), "auto")

	if isWorktree {
		ctx, err = e.approveWorktreeDelegate(ctx, req)
		if err != nil {
			return "", err
		}
	}

	slot, err := e.acquireDelegateSlotHandle(ctx, isAuto && !isWorktree)
	if err != nil {
		return "", err
	}
	defer func() { slot.success = runErr == nil; slot.release() }()
	childCtx := context.WithValue(ctx, delegateSlotKey{}, slot)
	childCtx = model.WithRateLimitObserver(childCtx, slot.gate.limited)
	childCtx = context.WithValue(childCtx, delegateWaveKey{}, (*delegateWave)(nil))
	if client != nil {
		client = client.CloneWithMaxRetries(client.MaxRetries)
	}
	var childHooks Hooks
	if start, ok := ctx.Value(agentActivityKey{}).(func(string) (Hooks, func(bool))); ok {
		title := strings.TrimSpace(req.Title)
		if title == "" {
			title, _, _ = strings.Cut(strings.TrimSpace(req.Prompt), "\n")
		}
		var done func(bool)
		childHooks, done = start(title)
		defer func() { done(runErr == nil) }()
	}

	childSteps := positiveMin(defaultChildSteps, positiveMin(req.MaxSteps, e.MaxStepOverride))
	childTools := positiveMin(64, positiveMin(req.MaxToolCalls, e.MaxToolCallsOverride))
	childReads := readMin(req.MaxReadCalls, e.MaxReadCalls)

	childReg := tools.NewRegistry()
	if e.Registry != nil {
		childReg = e.Registry.CloneWithout("delegate", "task", "ask_question")
	}
	var effortOverride, childSys string
	if customAgent != nil {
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
			Client:          client,
			Model:           modelID,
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
			Scheduler:       slot.gate, MaxToolCallsOverride: childTools, MaxReadCalls: childReads, PlanOnly: e.PlanOnly,
		}
		defer func() { e.AddUsage(child.SnapshotUsage()) }()
		res, err := child.RunTurn(childCtx, req.Prompt, childHooks)
		if res == nil {
			return "", childError(res, err)
		}
		return res.Response, childError(res, err)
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

	// Only an explicit worktree approval may outlive a global auto-approve toggle.
	childPerms := e.Perms.CloneForDelegate(wtDir, false, ctx.Value(worktreeApprovedKey{}) != nil)
	if childPerms == nil {
		childPerms, err = permissions.NewManager(wtDir, permissions.CLIOverrides{})
		if err != nil {
			return "", err
		}
	}
	childTasks := tools.NewTaskManager()
	defer childTasks.KillAll()

	child := &Engine{
		Client:          client,
		Model:           modelID,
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
		Scheduler:       slot.gate, MaxToolCallsOverride: childTools, MaxReadCalls: childReads, PlanOnly: e.PlanOnly,
	}
	defer func() { e.AddUsage(child.SnapshotUsage()) }()

	res, turnErr := child.RunTurn(childCtx, req.Prompt, childHooks)
	turnErr = childError(res, turnErr)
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
	notice := e.finalizePreservedWorktree(wtDir, branch, baseHead, state, canceled, turnErr != nil)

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
