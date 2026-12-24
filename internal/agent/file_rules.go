package agent

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func (e *Engine) fileRuleTargets(name string, rawArgs json.RawMessage) []string {
	env := &tools.Env{Workspace: e.Workspace, ExtraDirs: e.ExtraDirsSnapshot()}
	switch name {
	case "manage_task":
		var args tools.ManageArgs
		if json.Unmarshal(rawArgs, &args) != nil {
			return nil
		}
		var targets []string
		seen := map[string]bool{}
		for _, path := range args.Paths() {
			for _, p := range env.PathCandidates(name, path) {
				if !seen[p] {
					targets = append(targets, p)
					seen[p] = true
				}
			}
		}
		return targets
	case "read_file", "view_image", "list_dir", "write_file", "office_create", "edit_file", "grep_search", "find_files", "browser":
		var args struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(rawArgs, &args) != nil {
			return nil
		}
		if name == "browser" {
			var browser struct {
				Action string `json:"action"`
			}
			if json.Unmarshal(rawArgs, &browser) != nil || !strings.EqualFold(strings.TrimSpace(browser.Action), "screenshot") {
				return nil
			}
			if strings.TrimSpace(args.Path) == "" {
				args.Path = "screenshot.png"
			}
		}
		return env.PathCandidates(name, args.Path)
	case "apply_patch":
		var args struct {
			Patch string `json:"patch"`
		}
		if json.Unmarshal(rawArgs, &args) != nil {
			return nil
		}
		var targets []string
		for _, rel := range tools.PatchTargets(args.Patch) {
			targets = append(targets, env.PathCandidates(name, rel)...)
		}
		return targets
	}
	return nil
}

func (e *Engine) fileRuleDecision(name string, rawArgs json.RawMessage) (permissions.Decision, bool, error) {
	targets := e.fileRuleTargets(name, rawArgs)
	if len(targets) == 0 {
		return "", false, nil
	}
	return e.Perms.EvaluateFile(name, targets)
}

// MandatoryFileReview reports whether the pending approval comes from a path rule,
// which global auto approval and session grants never satisfy.
func MandatoryFileReview(ctx context.Context) bool {
	return ctx.Value(mandatoryFileKey{}) == true
}
