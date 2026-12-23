package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
)

type TodoItem = model.TodoItem

type TodoStore struct {
	mu    sync.Mutex
	items []TodoItem
}

func NewTodoStore() *TodoStore {
	return &TodoStore{}
}

func RestoreTodos(messages []model.Message) *TodoStore {
	s := NewTodoStore()
	updates := make(map[string]string)
	for _, msg := range messages {
		if msg.CompactFacts != nil {
			s.items = msg.CompactFacts.Tasks
		}
		for _, call := range msg.ToolCalls {
			if call.Function.Name == "update_tasks" {
				updates[call.ID] = call.Function.Arguments
			}
		}
		if msg.Role != "tool" {
			continue
		}
		raw, ok := updates[msg.ToolCallID]
		delete(updates, msg.ToolCallID)
		if !ok || msg.ToolFailed || strings.HasPrefix(msg.Content, "Error:") {
			continue
		}
		var args struct {
			Todos []TodoItem `json:"todos"`
		}
		if json.Unmarshal([]byte(raw), &args) == nil {
			_, _ = s.Replace(args.Todos)
		}
	}
	return s
}

func normalizeTodoStatus(s string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(s))
	if v == "" {
		return "pending", nil
	}
	switch v {
	case "pending", "in_progress", "completed", "cancelled":
		return v, nil
	default:
		return "", fmt.Errorf("invalid task status %q (expected pending, in_progress, completed, or cancelled)", s)
	}
}

func normalizeTodoPriority(p string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(p))
	if v == "" {
		return "medium", nil
	}
	switch v {
	case "high", "medium", "low":
		return v, nil
	default:
		return "", fmt.Errorf("invalid task priority %q (expected high, medium, or low)", p)
	}
}

func (s *TodoStore) Replace(items []TodoItem) ([]TodoItem, error) {
	normalized := make([]TodoItem, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for i, it := range items {
		content := strings.TrimSpace(it.Content)
		if content == "" {
			return nil, fmt.Errorf("task[%d]: content cannot be empty", i)
		}
		id := strings.TrimSpace(it.ID)
		if id == "" {
			id = fmt.Sprintf("task-%d", i+1)
		}
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("duplicate task id %q", id)
		}
		seen[id] = struct{}{}

		status, err := normalizeTodoStatus(it.Status)
		if err != nil {
			return nil, fmt.Errorf("task %q: %w", id, err)
		}
		priority, err := normalizeTodoPriority(it.Priority)
		if err != nil {
			return nil, fmt.Errorf("task %q: %w", id, err)
		}
		normalized = append(normalized, TodoItem{
			ID:       id,
			Content:  content,
			Status:   status,
			Priority: priority,
		})
	}

	s.mu.Lock()
	s.items = normalized
	s.mu.Unlock()

	out := make([]TodoItem, len(normalized))
	copy(out, normalized)
	return out, nil
}

func (s *TodoStore) List() []TodoItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TodoItem, len(s.items))
	copy(out, s.items)
	return out
}

func (s *TodoStore) Format() string {
	items := s.List()
	if len(items) == 0 {
		return "(no tasks)"
	}
	var b strings.Builder
	for _, it := range items {
		mark := "[ ]"
		switch it.Status {
		case "in_progress":
			mark = "[~]"
		case "completed":
			mark = "[x]"
		case "cancelled":
			mark = "[-]"
		}
		fmt.Fprintf(&b, "%s %s (%s, %s): %s\n", mark, it.ID, it.Status, it.Priority, it.Content)
	}
	return b.String()
}

// --- update_tasks ---

type UpdateTasksTool struct{}

func (t *UpdateTasksTool) Name() string                       { return "update_tasks" }
func (t *UpdateTasksTool) Capability() permissions.Capability { return permissions.CapRead }
func (t *UpdateTasksTool) Description() string {
	return "Create or replace the structured session task checklist (pending, in_progress, completed, cancelled)."
}
func (t *UpdateTasksTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"todos": {
				"type": "array",
				"description": "Ordered task list for the current session.",
				"items": {
					"type": "object",
					"properties": {
						"id": {"type": "string"},
						"content": {"type": "string"},
						"status": {"type": "string", "enum": ["pending", "in_progress", "completed", "cancelled"]},
						"priority": {"type": "string", "enum": ["high", "medium", "low"]}
					},
					"required": ["content"]
				}
			}
		},
		"required": ["todos"]
	}`)
}

func (t *UpdateTasksTool) Execute(_ context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		Todos []TodoItem `json:"todos"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	if env == nil || env.Todos == nil {
		return "", errors.New("todo store not initialized")
	}
	if _, err := env.Todos.Replace(args.Todos); err != nil {
		return "", err
	}
	return env.Todos.Format(), nil
}

// --- read_tasks ---

type ReadTasksTool struct{}

func (t *ReadTasksTool) Name() string                       { return "read_tasks" }
func (t *ReadTasksTool) Capability() permissions.Capability { return permissions.CapRead }
func (t *ReadTasksTool) Description() string {
	return "Read the current session task checklist."
}
func (t *ReadTasksTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {}
	}`)
}

func (t *ReadTasksTool) Execute(_ context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct{}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	if env == nil || env.Todos == nil {
		return "(no tasks)", nil
	}
	return env.Todos.Format(), nil
}
