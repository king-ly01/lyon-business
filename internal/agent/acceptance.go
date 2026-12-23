package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/king-ly01/lyon-business/internal/model"
)

type taskVerification struct {
	Status           string `json:"status"`
	BusinessVerified bool   `json:"business_verified"`
	Passed           bool   `json:"passed"`
}

func verificationReport(text string) (taskVerification, bool) {
	var report taskVerification
	ok := json.Unmarshal([]byte(text), &report) == nil && report.Status == "verified"
	return report, ok
}

var (
	gameTask     = regexp.MustCompile(`(?i)\b(game(s|play)?|playtest|godot|phaser|pygame|unity(3d)?|platformer|rpg|arcade|unreal engine|three\.js)\b|游戏|玩法|玩家|关卡|实机试玩|出生点|地图碰撞|贪吃蛇|俄罗斯方块|打砖块|平台跳跃`)
	visualTask   = regexp.MustCompile(`(?i)\b(visual (review|verification|test|design|regression)|landing page|website|web page|frontend|front-end|ui|ux|hud|sprites?|animation|3d scene|canvas game|screenshot (review|comparison|verification))\b|视觉|网页|页面布局|界面|前端|动画|渲染效果|精灵图|贴图|截图验收|截图对比|美术资源|像素画`)
	e2eTask      = regexp.MustCompile(`(?i)\b(e2e|end.to.end|playwright|cypress)\b|端到端`)
	nonExecution = regexp.MustCompile(`(?i)^\s*(explain|describe|what is|how (does|to)|translate|解释|介绍|什么是|翻译|如何)|\b(plan only|do not implement)\b|只(?:给方案|做分析|要计划)|不要实现`)
	codeTask     = regexp.MustCompile(`(?i)\b(implement|fix|refactor|debug|build|test|verify|audit|review)\b|实现|修复|重构|验收|测试|审查`)
	claim        = regexp.MustCompile(`(?i)\bPASS(ED)?\b|验收通过|全部通过|全部完成`)
)

// Only current-turn, post-edit observations may satisfy acceptance criteria.
// Neither the final answer nor an independent reviewer can grant evidence.
type acceptance struct {
	mode, quality                  string
	entries                        int
	wrote, checked, e2e            bool
	page, route, asset             string
	captures                       map[string]capture
	frames                         map[string]string
	unverifiedImages               map[string]bool // Turn-wide diagnostics, not post-edit evidence.
	failures, blocks               map[string]string
	observations                   []string
	retries, previous              int
	review, vision                 string
	reviewRejected, visionRejected bool
	reviewed, summaryOnly          bool
}

func (e *Engine) newAcceptance(prompt string) *acceptance {
	if e.PlanOnly || e.DelegateDepth > 0 {
		return nil
	}
	mode := strings.ToLower(strings.TrimSpace(e.Verify))
	switch mode {
	case "code", "visual", "game", "e2e":
	default:
		mode = "auto"
	}
	if mode == "auto" {
		prompt, _, _ = strings.Cut(prompt, "=== @")
		switch {
		case nonExecution.MatchString(prompt):
			return nil
		case gameTask.MatchString(prompt):
			mode = "game"
		case visualTask.MatchString(prompt):
			mode = "visual"
		case e2eTask.MatchString(prompt):
			mode = "e2e"
		case strings.TrimSpace(e.ReviewModel) != "" && codeTask.MatchString(prompt):
			mode = "code"
		default:
			return nil
		}
	}
	quality := strings.ToLower(strings.TrimSpace(e.Quality))
	if quality != "fast" && quality != "thorough" {
		quality = "standard"
	}
	a := &acceptance{
		mode: mode, quality: quality,
		failures: map[string]string{}, blocks: map[string]string{},
		unverifiedImages: map[string]bool{},
	}
	if mode == "game" || mode == "visual" {
		a.entries = 2
	}
	a.invalidate()
	return a
}

func (a *acceptance) invalidate() {
	a.checked, a.e2e = false, false
	a.page, a.route, a.asset = "", "", ""
	a.frames = map[string]string{}
	if len(a.observations) > 0 {
		a.log("previous checks invalidated by change")
	}
	a.captures = map[string]capture{}
	a.reviewed, a.reviewRejected, a.visionRejected = false, false, false
	a.review, a.vision = "", ""
}

func (a *acceptance) rules() string {
	if a == nil {
		return ""
	}
	s := fmt.Sprintf("\nAcceptance: quality=%s verify=%s. Verify the actual request after the last change. Only successful tool evidence counts. Report gaps honestly, not a self-assigned verdict.", a.quality, a.mode)
	switch a.mode {
	case "code":
		s += " Run relevant foreground tests/build checks."
	case "e2e":
		s += " Run a real end-to-end test (Playwright/Cypress) or navigate, interact and inspect resulting browser state."
	default:
		s += ` For a web app or browser-rendered game/UI, exercise every requested entry path and at least two distinct real player/user routes (e.g. New Game and Continue). Start each route from launch: browser.navigate to the shipped app, browser.click the real entry control, browser.assets to confirm loaded production resources, browser.screenshot to a unique PNG and view_image on that exact path. Inspect nonblank pixels and the resulting state, not just dimensions. These browser click routes apply only when the deliverable runs in a browser: for offline deliverables (3D CAD, Blender, desktop renders, CLI pipelines) run the real tool or render script and inspect the freshly produced image files with view_image instead; do not open a browser for them. No fixtures, test floor, direct construction, injected state, eval or synthetic screenshots. Only browser screenshots whose digest matches the inspected full image count as browser evidence. Build results, tests and shell output cannot replace this evidence.`
	}
	if a.mode != "code" {
		s += ` Never disable the browser sandbox (including --no-sandbox). If unavailable, report the blocker. Do not mix screenshots from different turns or runs. A loading screen alone is not evidence of missing login credentials.`
	}
	if a.quality == "thorough" && a.mode != "code" {
		s += " Also run affected automated regression tests and check edge cases."
	}
	if a.quality == "fast" {
		s += " Use the shortest sufficient checks; do not skip required evidence."
	}
	return s
}

func (a *acceptance) reserve(limit int) int {
	n := 2
	if a.mode == "e2e" && !a.e2e {
		n = 4
	}
	if remaining := a.entries - len(a.frames); remaining > 0 {
		n += 5 * remaining
	}
	switch a.quality {
	case "fast":
		n = max(2, n/2)
	case "thorough":
		n += 2
	}
	return min(limit/3, n)
}

func (a *acceptance) gaps() []string {
	var gaps []string
	if (a.mode == "code" || a.quality == "thorough") && !a.checked {
		gaps = append(gaps, "foreground tests/build")
	}
	if a.mode == "e2e" && !a.e2e {
		gaps = append(gaps, "end-to-end interaction and outcome")
	}
	if len(a.frames) < a.entries {
		gaps = append(gaps, fmt.Sprintf("real entries with production resources and inspected nonblank screenshots %d/%d", len(a.frames), a.entries))
	}
	if a.reviewRejected {
		gaps = append(gaps, "review findings")
	}
	if a.visionRejected {
		gaps = append(gaps, "visual findings")
	}
	return gaps
}

func (a *acceptance) verdict() string {
	switch {
	case len(a.failures) > 0:
		return "FAILED"
	case len(a.blocks) > 0:
		return "BLOCKED"
	case len(a.gaps()) == 0:
		return "PASS"
	case a.checked || a.e2e || a.page != "" || len(a.frames) > 0:
		return "PARTIAL"
	case a.wrote:
		return "IMPLEMENTED"
	default:
		return "UNVERIFIED"
	}
}

func (a *acceptance) checklist() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Acceptance: %s (%s/%s)\nChanges: %t; foreground check: %t", a.verdict(), a.mode, a.quality, a.wrote, a.checked)
	if a.mode == "e2e" {
		fmt.Fprintf(&b, "; e2e: %t", a.e2e)
	}
	if a.entries > 0 {
		fmt.Fprintf(&b, "; verified entries: %d/%d; production assets: %t; nonblank screenshots: %d", len(a.frames), a.entries, a.asset != "" || len(a.captures) > 0, len(a.frames))
	}
	if a.entries > 0 || len(a.unverifiedImages) > 0 {
		fmt.Fprintf(&b, "; unverified images: %d", len(a.unverifiedImages))
	}
	for _, line := range a.observations {
		b.WriteString("\n- " + line)
	}
	if gaps := a.gaps(); len(gaps) > 0 {
		b.WriteString("\nMissing: " + strings.Join(gaps, ", "))
	}
	var issues []string
	for _, group := range []map[string]string{a.failures, a.blocks} {
		for _, issue := range group {
			issues = append(issues, issue)
		}
	}
	sort.Strings(issues)
	for _, issue := range issues[:min(len(issues), 8)] {
		b.WriteString("\n- " + issue)
	}
	if a.vision != "" {
		b.WriteString("\nVision: " + truncateUTF8Bytes(a.vision, 512))
	}
	if a.review != "" {
		b.WriteString("\nReview: " + truncateUTF8Bytes(a.review, 512))
	}
	return b.String()
}

func (a *acceptance) report(answer string) string {
	if a.verdict() != "PASS" {
		var lines []string
		for _, line := range strings.Split(answer, "\n") {
			if !claim.MatchString(line) {
				lines = append(lines, line)
			}
		}
		answer = strings.Join(lines, "\n")
	}
	return strings.TrimSpace(a.checklist() + "\n\n" + answer)
}

func (e *Engine) limitReport(ctx context.Context, l *turnLedger, steps int, stop, reason, request string, cb Hooks) (*TurnResult, error) {
	response := l.report(reason)
	if a := l.acceptance; a != nil {
		a.blocks["limit"] = reason
		e.reviewAcceptance(ctx, a, request, cb)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		response = a.report(response)
	}
	if err := e.appendMessage(model.Message{Role: "assistant", Content: response}); err != nil {
		return nil, err
	}
	if cb.OnTextDelta != nil {
		cb.OnTextDelta(response)
	}
	return &TurnResult{Response: response, Steps: steps, Usage: e.SnapshotUsage(), StopReason: stop}, nil
}

func (a *acceptance) guard() string {
	limit := 2
	if a.quality == "fast" {
		limit = 0
	}
	if a.verdict() == "PASS" || len(a.blocks) > 0 || a.retries >= limit {
		return ""
	}
	// Count new milestones, never attempts, repeated failures or model text.
	score := len(a.frames) * 4
	for _, ok := range []bool{a.wrote, a.checked, a.e2e, a.page != "", a.route != "", a.asset != "", len(a.captures) > 0, len(a.failures) == 0} {
		if ok {
			score++
		}
	}
	if a.retries > 0 && score <= a.previous {
		return ""
	}
	a.retries++
	a.previous = score
	return fmt.Sprintf("Acceptance follow-up %d/%d. Address only missing or failed requirements using permitted tools. If blocked, stop and report the gap. Tool evidence:\n%s", a.retries, limit, a.checklist())
}
