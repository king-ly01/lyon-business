package agent

import (
	"crypto/sha256"
	"regexp"
	"strings"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
)

var commandHandoff = regexp.MustCompile("(?i)```(?:bash|sh|shell|zsh|powershell|cmd)[ \\t]*\\r?\\n\\s*[^`\\s]|(?:请运行|\\brun:)\\s*\\S")
var spillID = regexp.MustCompile(`\bout-[A-Z2-7]{26}\b|\bout-\d+\b`)

type turnGuard struct {
	blocked, corrected, verified bool
	previous                     [32]byte
	repeats                      int
}

func (g *turnGuard) handoff(e *Engine, text string) bool {
	if g.blocked || g.corrected || g.verified || e.PlanOnly || e.Perms == nil || !commandHandoff.MatchString(text) {
		return false
	}
	if d, _ := e.Perms.EvaluateTool(permissions.CapShell, "shell"); d != permissions.Allow {
		return false
	}
	g.corrected = true
	return true
}

func (g *turnGuard) observeInRequestOrder(tc model.ToolCall, out *ToolOutcome) {
	if g == nil {
		return
	}
	if out.Status == ToolSucceeded {
		g.repeats = 0
		switch out.Name {
		case "write_file", "office_create", "edit_file", "apply_patch":
			g.verified = false
		case "shell":
			a := classify(tc)
			if a.check || a.write {
				g.verified = a.check
			}
		}
		return
	}
	if out.Name == "shell" && (out.Status == ToolBlocked || out.Status == ToolUnknown || (out.Err != nil && strings.Contains(strings.ToLower(out.Err.Error()), "sandbox"))) {
		g.blocked = true
	}
	if out.Status != ToolFailed {
		g.repeats = 0
		return
	}
	sig := toolFailureSignature(out.Name, normalizeToolArgs(tc.Function.Arguments))
	text := strings.Join(strings.Fields(out.Output), " ")
	key := sha256.Sum256([]byte(sig + "\x00" + spillID.ReplaceAllString(text, "<output>")))
	if key != g.previous {
		g.previous, g.repeats = key, 0
	}
	g.repeats++
	if g.repeats == 2 {
		out.Output += "\n[self-heal hint] Identical failure repeated twice; do not retry the same call—inspect full context or switch strategy."
	}
}
