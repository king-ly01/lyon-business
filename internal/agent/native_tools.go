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

func (e *Engine) delegate(ctx context.Context, rawReq tools.DelegateRequest) (string, error) {
	if e.DelegateDepth >= maxDelegateDepth {
		return "", errors.New("delegate depth limit reached (max depth 2)")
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
	sem := make(chan struct{}, maxConcurrentDelegates)
	var wg sync.WaitGroup
	for i, sub := range subReqs {
		outcomes[i].title = strings.TrimSpace(rawReq.Tasks[i].Title)
		wg.Add(1)
		go func(idx int, req tools.DelegateRequest) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				outcomes[idx].err = ctx.Err()
				return
			}
			defer func() { <-sem }()
			outcomes[idx].output, outcomes[idx].err = e.delegateSingle(ctx, req)
		}(i, sub)
	}
	wg.Wait()

	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	var b strings.Builder
	successCount := 0
	for i, out := range outcomes {
		if i > 0 {
			b.WriteString("\n\n")
		}
		if out.title != "" {
			fmt.Fprintf(&b, "### Task %d: %s\n", i+1, out.title)
		} else {
			fmt.Fprintf(&b, "### Task %d\n", i+1)
		}
		if out.err != nil {
			fmt.Fprintf(&b, "Error: %s", out.err.Error())
		} else {
			successCount++
			b.WriteString(strings.TrimRight(out.output, "\n"))
		}
	}
	if successCount == 0 {
		if len(outcomes) == 1 && outcomes[0].err != nil {
			return b.String(), outcomes[0].err
		}
		return b.String(), fmt.Errorf("all %d delegated tasks failed", len(outcomes))
	}
	return b.String(), nil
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
		}
		defer func() { e.AddUsage(child.SnapshotUsage()) }()
		res, err := child.RunTurn(ctx, req.Prompt, Hooks{})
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
		return "", errors.New("worktree mode requires a git repository")
	}
	repoRoot = strings.TrimSpace(repoRoot)

	head, err := e.runGit(ctx, repoRoot, "rev-parse", "--verify", "HEAD")
	if err != nil || strings.TrimSpace(head) == "" {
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
		_, _ = e.runGit(context.Background(), repoRoot, "worktree", "prune")
		_, _ = e.runGit(context.Background(), repoRoot, "branch", "-D", branch)
		gitWorktreeMu.Unlock()
		return "", wtErr
	}

	preserveWorktree := false
	cleanupWorktree := func() {
		gitWorktreeMu.Lock()
		defer gitWorktreeMu.Unlock()
		_, _ = e.runGit(context.Background(), repoRoot, "worktree", "remove", "--force", wtDir)
		_ = os.RemoveAll(wtDir)
		_, _ = e.runGit(context.Background(), repoRoot, "worktree", "prune")
		_, _ = e.runGit(context.Background(), repoRoot, "branch", "-D", branch)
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
	}
	defer func() { e.AddUsage(child.SnapshotUsage()) }()

	res, turnErr := child.RunTurn(ctx, req.Prompt, Hooks{})
	canceled := ctx.Err() != nil || errors.Is(turnErr, context.Canceled)

	status, _ := e.runGit(context.Background(), wtDir, "status", "--porcelain")
	aheadStr, _ := e.runGit(context.Background(), wtDir, "rev-list", "--count", baseHead+"..HEAD")
	aheadInt, _ := strconv.Atoi(strings.TrimSpace(aheadStr))
	hasChanges := strings.TrimSpace(status) != "" || aheadInt > 0

	if canceled || !hasChanges {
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

	_, _ = e.runGit(context.Background(), wtDir, "add", "-N", "--", ".")
	diffStat, _ := e.runGit(context.Background(), wtDir, "diff", "--stat", baseHead)
	diff, diffErr := e.runGit(context.Background(), wtDir, "diff", baseHead)
	if diffErr != nil {
		diff = ""
	}
	if len(diff) > maxWorktreeDiffBytes {
		budget := maxWorktreeDiffBytes - len(promptTruncationMarker)
		if budget < 0 {
			budget = 0
		}
		diff = truncateUTF8Bytes(diff, budget) + promptTruncationMarker
	}

	if strings.TrimSpace(status) != "" {
		_, _ = e.runGit(context.Background(), wtDir, "add", "-A")
		if _, stagedErr := e.runGit(context.Background(), wtDir, "diff", "--cached", "--quiet"); stagedErr != nil {
			_, _ = e.runGit(
				context.Background(), wtDir,
				"-c", "user.name=Lyonex",
				"-c", "user.email=lyonex@local",
				"commit", "--no-gpg-sign", "-q", "-m", "lyonex worktree changes",
			)
		}
	}

	if turnErr != nil {
		return "", fmt.Errorf("%w (worktree preserved at %s on branch %s)", turnErr, wtDir, branch)
	}
	if res == nil {
		return "", fmt.Errorf("child agent returned no result (worktree preserved at %s on branch %s)", wtDir, branch)
	}

	var b strings.Builder
	b.WriteString(res.Response)
	b.WriteString("\n\nWorktree preserved:\n")
	fmt.Fprintf(&b, "Worktree: %s\n", wtDir)
	fmt.Fprintf(&b, "Branch: %s\n\n", branch)
	b.WriteString("Worktree changes:\n")
	if strings.TrimSpace(status) == "" {
		b.WriteString("Status: (clean — committed on branch)\n")
	} else {
		b.WriteString("Status:\n")
		b.WriteString(status)
		b.WriteString("\n")
	}
	b.WriteString("Diffstat:\n")
	if strings.TrimSpace(diffStat) == "" {
		b.WriteString("(none)\n")
	} else {
		b.WriteString(diffStat)
		b.WriteString("\n")
	}
	b.WriteString("Diff:\n")
	if strings.TrimSpace(diff) == "" {
		b.WriteString("(no changes)")
	} else {
		b.WriteString(diff)
	}
	return b.String(), nil
}
