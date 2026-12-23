package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/king-ly01/lyon-business/internal/permissions"
)

type AskQuestionTool struct{}

func (t *AskQuestionTool) Name() string                       { return "ask_question" }
func (t *AskQuestionTool) Capability() permissions.Capability { return permissions.CapRead }
func (t *AskQuestionTool) Description() string {
	return "Ask the user an interactive multiple-choice question (supports single-select, multi-select, and custom text input)."
}
func (t *AskQuestionTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"question": {"type": "string", "description": "Question to ask the user."},
			"options": {"type": "array", "items": {"type": "string"}, "description": "Choices presented to the user."},
			"multi_select": {"type": "boolean", "description": "Allow selecting multiple options."}
		},
		"required": ["question", "options"]
	}`)
}

func (t *AskQuestionTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args QuestionRequest
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	if strings.TrimSpace(args.Question) == "" {
		return "", errors.New("question cannot be empty")
	}
	if env.AskQuestion == nil {
		return "User interaction is unavailable in non-interactive mode. Proceed with your recommended default.", nil
	}
	resp, err := env.AskQuestion(ctx, args)
	if err != nil {
		return "", err
	}
	if resp.Canceled {
		return "User cancelled the question.", nil
	}
	if resp.Custom != "" {
		return fmt.Sprintf("User custom response: %s", resp.Custom), nil
	}
	return fmt.Sprintf("User selected: %s", strings.Join(resp.Selected, ", ")), nil
}
