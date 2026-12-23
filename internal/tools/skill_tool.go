package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/skills"
)

type LoadSkillTool struct{}

func (t *LoadSkillTool) Name() string                       { return "load_skill" }
func (t *LoadSkillTool) Capability() permissions.Capability { return permissions.CapRead }
func (t *LoadSkillTool) Description() string {
	return "Load the full SKILL.md instructions for a named project or global skill."
}
func (t *LoadSkillTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"name": {"type": "string", "description": "Skill name to load."}
		},
		"required": ["name"]
	}`)
}

func (t *LoadSkillTool) Execute(_ context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		Name string `json:"name"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	name := strings.TrimSpace(args.Name)
	if name == "" {
		return "", errors.New("skill name cannot be empty")
	}
	if env == nil {
		return "", fmt.Errorf("skill %q not found (no skill loader configured)", name)
	}
	if env.LoadSkill != nil {
		return env.LoadSkill(name)
	}
	return loadWorkspaceSkillFallback(env.Workspace, name)
}

// loadWorkspaceSkillFallback finds a skill by name across every directory
// skills.Discover scans (project first, then the global ones), without an
// engine-provided loader. An empty workspace scans only the global directories.
func loadWorkspaceSkillFallback(workspace, name string) (string, error) {
	found, err := skills.Discover(workspace)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(found))
	for _, skill := range found {
		names = append(names, skill.Name)
		if strings.EqualFold(skill.Name, name) {
			return skill.Format()
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "", fmt.Errorf("skill %q not found (no skills available)", name)
	}
	return "", fmt.Errorf("skill %q not found (available: %s)", name, strings.Join(names, ", "))
}
