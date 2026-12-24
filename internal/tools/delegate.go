package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/king-ly01/lyon-business/internal/permissions"
)

type DelegateTool struct{}

const delegateLimitsSchema = `"permissions":{"type":"object","additionalProperties":false,"properties":{"mode":{"enum":["plan","auto"]},"sandbox":{"enum":["read-only","workspace-write","off"]},"read":{"enum":["deny","ask","allow"]},"write":{"enum":["deny","ask","allow"]},"shell":{"enum":["deny","ask","allow"]}}},
 "writable":{"type":"boolean"},"timeout_secs":{"type":"integer","minimum":1,"maximum":600},"max_verify_rounds":{"type":"integer","minimum":0,"maximum":3},
 "verify":{"type":"array","minItems":1,"maxItems":16,"items":{"type":"object","required":["kind"],"properties":{"kind":{"enum":["exit_code","non_empty","file_size","file_exists","sha256","regex","json_field","process_running","window_title"]},"path":{"type":"string"},"expected":{},"pattern":{"type":"string"},"name":{"type":"string","maxLength":128},"min_bytes":{"type":"integer"},"max_bytes":{"type":"integer"},"pointer":{"type":"string"},"exists":{"type":"boolean"},"equals":{}}}},`

func (t *DelegateTool) Name() string                       { return "delegate" }
func (t *DelegateTool) Capability() permissions.Capability { return permissions.CapRead }
func (t *DelegateTool) Description() string {
	return "Delegate a scoped subtask (or a concurrent batch of subtasks via tasks) to isolated child agents (supports read-only exploration or isolated git worktree execution)."
}
func (t *DelegateTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			` + delegateLimitsSchema + `
			"role": {"type":"string","enum":["explore","core","audit"],"description":"Use the configured role model on this endpoint; defaults to explore for reads, core for edits."},
			"max_tool_calls": {"type":"integer","minimum":1},
			"max_read_calls": {"type":"integer","minimum":0},
			"prompt": {"type": "string", "description": "Clear task description for a single child agent (provide either prompt or tasks)."},
			"tasks": {
				"type": "array",
				"description": "Optional batch of subtasks to execute concurrently (provide either prompt or tasks). Unset task fields inherit top-level defaults.",
				"items": {
					"type": "object",
					"properties": {
						` + delegateLimitsSchema + `
			"role": {"type":"string","enum":["explore","core","audit"]},
						"max_tool_calls": {"type":"integer","minimum":1},
						"max_read_calls": {"type":"integer","minimum":0},
						"title": {"type": "string", "description": "Optional short label for this subtask."},
						"prompt": {"type": "string", "description": "Clear task description for this subtask."},
						"agent": {"type": "string", "description": "Optional custom agent name override."},
						"mode": {"type": "string", "enum": ["readonly", "worktree"], "description": "Execution mode override for this subtask."},
						"worktree": {"type": "boolean", "description": "Shorthand for mode='worktree' for this subtask."},
						"max_steps": {"type": "integer", "description": "Optional step cap override for this subtask."}
					},
					"required": ["prompt"]
				}
			},
			"agent": {"type": "string", "description": "Optional custom agent name from .lyon-business/agents/*.md or global agents."},
			"mode": {"type": "string", "enum": ["readonly", "worktree"], "description": "Execution mode: readonly (default) or worktree (isolated git worktree writable sandbox)."},
			"worktree": {"type": "boolean", "description": "Shorthand for mode='worktree'."},
			"max_steps": {"type": "integer", "description": "Optional step cap for child agent (default 24)."}
		}
	}`)
}

func normalizeDelegateMode(agent, mode string, worktree bool) (string, bool) {
	trimmedMode := strings.TrimSpace(mode)
	switch {
	case worktree || strings.EqualFold(trimmedMode, "worktree"):
		return "worktree", true
	case trimmedMode == "" && strings.TrimSpace(agent) != "":
		return "", false
	default:
		return "readonly", false
	}
}

func (t *DelegateTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args DelegateRequest
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	if strings.TrimSpace(args.Prompt) == "" && len(args.Tasks) == 0 {
		return "", errors.New("prompt cannot be empty (provide prompt or non-empty tasks)")
	}

	if err := ValidateLimits(args.Permissions, args.TimeoutSecs, args.MaxVerifyRounds, args.Verify); err != nil {
		return "", err
	}
	hasExplicitTopMode := args.Worktree || strings.TrimSpace(args.Mode) != ""
	args.Mode, args.Worktree = normalizeDelegateMode(args.Agent, args.Mode, args.Worktree)

	for i := range args.Tasks {
		task := &args.Tasks[i]
		if err := ValidateLimits(task.Permissions, task.TimeoutSecs, task.MaxVerifyRounds, task.Verify); err != nil {
			return "", err
		}
		if strings.TrimSpace(task.Prompt) == "" {
			return "", fmt.Errorf("tasks[%d]: prompt cannot be empty", i)
		}
		task.Title = strings.TrimSpace(task.Title)
		if strings.TrimSpace(task.Agent) == "" {
			task.Agent = args.Agent
		}
		if task.MaxSteps <= 0 {
			task.MaxSteps = args.MaxSteps
		}
		if !task.Worktree && strings.TrimSpace(task.Mode) == "" && hasExplicitTopMode {
			task.Mode = args.Mode
			task.Worktree = args.Worktree
		}
		task.Mode, task.Worktree = normalizeDelegateMode(task.Agent, task.Mode, task.Worktree)
	}

	if env == nil || env.Delegate == nil {
		return "", errors.New("sub-agent delegation is not configured in this environment")
	}
	return env.Delegate(ctx, args)
}

func ValidateLimits(cap *permissions.DelegateCap, timeout, rounds *int, checks []Assertion) error {
	if cap != nil && !cap.Valid() || timeout != nil && (*timeout < 1 || *timeout > 600) || rounds != nil && (*rounds < 0 || *rounds > 3) {
		return errors.New("invalid delegate limits")
	}
	if checks != nil && (len(checks) == 0 || len(checks) > 16) {
		return invalidCheck
	}
	for _, c := range checks {
		if c.validate() != nil {
			return invalidCheck
		}
	}
	return nil
}

// OrchestrateTool is a read-only composition of the normal delegation path.
type OrchestrateTool struct{ DelegateTool }

func (*OrchestrateTool) Name() string { return "orchestrate" }
func (*OrchestrateTool) Description() string {
	return "Run read-only child roles concurrently or pass each result to the next stage. Returns ordered JSON results. Model overrides stay on this endpoint."
}
func (*OrchestrateTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["mode","tasks"],"additionalProperties":false,"properties":{"mode":{"enum":["parallel","pipeline"]},"tasks":{"type":"array","minItems":1,"items":{"type":"object","additionalProperties":false,"required":["role","prompt"],"properties":{"role":{"enum":["explore","core","audit"]},"prompt":{"type":"string"},"model":{"type":"string"}}}}}}`)
}
func (*OrchestrateTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		Mode  string                                 `json:"mode"`
		Tasks []struct{ Role, Prompt, Model string } `json:"tasks"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	if len(args.Tasks) == 0 || args.Mode != "parallel" && args.Mode != "pipeline" {
		return "", errors.New("expected parallel or pipeline and non-empty tasks")
	}
	req := DelegateRequest{Orchestration: args.Mode, Mode: "readonly"}
	for i, t := range args.Tasks {
		if (t.Role != "explore" && t.Role != "core" && t.Role != "audit") || strings.TrimSpace(t.Prompt) == "" || len(t.Model) > 256 || strings.ContainsAny(t.Model, "\r\n\t\x1b") {
			return "", fmt.Errorf("invalid orchestration task %d", i+1)
		}
		req.Tasks = append(req.Tasks, DelegateTask{Role: t.Role, Prompt: t.Prompt, Model: strings.TrimSpace(t.Model), Mode: "readonly"})
	}
	if env == nil || env.Delegate == nil {
		return "", errors.New("sub-agent delegation unavailable")
	}
	return env.Delegate(ctx, req)
}
