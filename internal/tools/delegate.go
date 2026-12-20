package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/king-ly01/lyonex/internal/permissions"
)

type DelegateTool struct{}

func (t *DelegateTool) Name() string                       { return "delegate" }
func (t *DelegateTool) Capability() permissions.Capability { return permissions.CapRead }
func (t *DelegateTool) Description() string {
	return "Delegate a scoped subtask (or a concurrent batch of subtasks via tasks) to isolated child agents (supports read-only exploration or isolated git worktree execution)."
}
func (t *DelegateTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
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
			"agent": {"type": "string", "description": "Optional custom agent name from .lyonex/agents/*.md or global agents."},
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

	hasExplicitTopMode := args.Worktree || strings.TrimSpace(args.Mode) != ""
	args.Mode, args.Worktree = normalizeDelegateMode(args.Agent, args.Mode, args.Worktree)

	for i := range args.Tasks {
		task := &args.Tasks[i]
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
