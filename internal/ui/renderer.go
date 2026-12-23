package ui

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
)

const spinnerThrottle = 85 * time.Millisecond

var (
	thinkingHeader = [5]int{96, 165, 250, 68, 36}
	thinkingRail   = [5]int{100, 116, 139, 67, 36}
	thinkingBody   = [5]int{148, 163, 184, 103, 36}
)

var thinkingFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

type pendingTool struct {
	started time.Time
	args    string
}

type StreamPrinter struct {
	mu              sync.Mutex
	term            *Terminal
	lang            string
	showThinking    bool
	thinking        bool
	thinkingChars   int
	thinkingStart   time.Time
	thinkingBuf     strings.Builder
	spinnerIdx      int
	lastIndicatorAt time.Time
	indicatorOn     bool
	atLineStart     bool
	tools           map[string][]pendingTool
	activeTools     int
	collapseTools   bool
	batch           toolBatch
	started         time.Time
	md              markdown
	density         string
	usage           model.Usage
	hasUsage        bool
}

func NewStreamPrinter(term *Terminal, lang string, showThinking bool) *StreamPrinter {
	d := "plain"
	if term != nil {
		d, _ = term.Display()
	}
	return &StreamPrinter{started: time.Now(), tools: make(map[string][]pendingTool), density: d,
		term:         term,
		md:           markdown{clean: term != nil && term.CopyMode()},
		lang:         lang,
		showThinking: showThinking,
		atLineStart:  true,
	}
}

func (sp *StreamPrinter) SetShowThinking(show bool) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.showThinking = show
}

func (sp *StreamPrinter) SetCollapseTools(collapse bool) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if !collapse {
		sp.flushBatchLocked()
	}
	sp.collapseTools = collapse && (sp.density == "rich" || sp.density == "compact")
}

// ActiveTools reports how many parallel tool invocations are still in flight.
func (sp *StreamPrinter) ActiveTools() int {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.activeTools
}

// Headless diagnostics go exclusively to stderr, outside the plain answer stream.
func NewDiagnostics(term *Terminal, lang string, show bool) *StreamPrinter {
	sp := NewStreamPrinter(term, lang, show)
	sp.density = "diagnostic"
	sp.md.clean = false
	return sp
}

func (sp *StreamPrinter) maxCols() int {
	if sp.term == nil {
		return 120
	}
	cols, _ := sp.term.Size()
	if cols >= 120 {
		return 104
	}
	if cols >= 96 {
		return 92
	}
	return max(1, cols-1)
}

func (sp *StreamPrinter) writeLocked(s string) {
	if sp.term == nil || s == "" {
		return
	}
	sp.term.contentWrite(s)
}

func (sp *StreamPrinter) colorLocked(code, s string) string {
	if sp.term == nil {
		return s
	}
	return sp.term.colorize(code, s)
}

func (sp *StreamPrinter) ensureLineStartLocked() {
	if !sp.atLineStart {
		sp.writeLocked("\n")
		sp.atLineStart = true
	}
}

func (sp *StreamPrinter) renderIndicatorLocked() {
	if sp.term == nil || !sp.term.isInteractive() {
		return
	}
	if !sp.indicatorOn {
		sp.ensureLineStartLocked()
	}
	frame := thinkingFrames[sp.spinnerIdx%len(thinkingFrames)]
	sp.spinnerIdx++
	text := frame + " " + i18n.T(sp.lang, "thinking") + fmt.Sprintf(" (%d chars)", sp.thinkingChars)
	text = truncateWidth(text, sp.maxCols())
	text = tint(text, thinkingHeader, sp.term.Color())
	_ = sp.term.writeString("\r\x1b[K" + text)
	sp.indicatorOn = true
	sp.atLineStart = false
}

func (sp *StreamPrinter) clearIndicatorLocked() {
	sp.thinking = false
	sp.thinkingChars = 0
	sp.thinkingBuf.Reset()
	if sp.indicatorOn {
		erase := "\r\x1b[2K"
		if sp.term != nil && sp.term.Color() {
			erase += "\x1b[0m"
		}
		_ = sp.term.writeString(erase)
		sp.indicatorOn = false
		sp.atLineStart = true
	}
}

// Clear discards pending thinking text and erases the active indicator.
func (sp *StreamPrinter) Clear() {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.clearIndicatorLocked()
	sp.md = markdown{clean: sp.md.clean}
	sp.batch = toolBatch{}
}

func (sp *StreamPrinter) finishThinkingLocked(chars int, elapsed time.Duration) error {
	wasThinking := sp.thinking
	if chars <= 0 && sp.thinkingChars > 0 {
		chars = sp.thinkingChars
	}
	if elapsed <= 0 && !sp.thinkingStart.IsZero() {
		elapsed = time.Since(sp.thinkingStart)
	}
	full := sp.thinkingBuf.String()
	sp.clearIndicatorLocked()
	if sp.term == nil || (!wasThinking && chars == 0 && elapsed == 0) {
		return nil
	}
	expanded := sp.showThinking && sp.density != "compact"
	if expanded && full == "" {
		return nil
	}
	sp.ensureLineStartLocked()
	sp.writeLocked(thinkingSection(full, chars, elapsed, sp.lang, sp.density, sp.maxCols(), sp.term.Color(), expanded, sp.md.clean))
	sp.atLineStart = true
	return nil
}
func thinkingSection(full string, chars int, elapsed time.Duration, lang, density string, width int, color, expanded, clean bool) string {
	icon := "▸ "
	if expanded {
		icon = "▾ "
	}
	title := strings.TrimSuffix(i18n.T(lang, "thinking"), "...")
	if clean {
		title = i18n.T(lang, "copy_thinking_title")
	}
	header := icon + title
	if elapsed > 0 || !clean {
		header += fmt.Sprintf(" · %.1fs", elapsed.Seconds())
	}
	if density == "diagnostic" {
		// Headless stderr retains its localized character-count summary.
		header = icon + i18n.T(lang, "thought_summary", chars, elapsed.Seconds())
	}
	var b strings.Builder
	b.WriteString(tint(header, thinkingHeader, color) + "\n")
	if expanded {
		rail := tint("  │ ", thinkingRail, color)
		body := strings.TrimSuffix(NormalizePastedText(full), "\n")
		var lines []string
		if clean && density != "diagnostic" {
			rail = ""
			lines = strings.Split(body, "\n")
		} else {
			lines = wrapText(body, width-4)
		}
		for _, line := range lines {
			if clean {
				line = strings.TrimRight(line, " \t")
			}
			b.WriteString(rail)
			if clean && strings.HasPrefix(line, "**") && strings.HasSuffix(line, "**") && len(line) > 4 && !strings.Contains(line[2:len(line)-2], "**") {
				heading := line[2 : len(line)-2]
				b.WriteString(boldText(paint(heading, 1, color), color))
			} else {
				b.WriteString(styledTint(line, thinkingBody, color, "3;", "2;3;"))
			}
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func (sp *StreamPrinter) OnThinkingDelta(delta string) {
	if sp.density == "plain" {
		return
	}
	if delta == "" {
		return
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if !sp.thinking {
		sp.thinking = true
		sp.thinkingStart = time.Now()
		sp.thinkingChars = 0
		sp.thinkingBuf.Reset()
		sp.spinnerIdx = 0
		sp.lastIndicatorAt = time.Time{}
		sp.indicatorOn = false
	}
	sp.thinkingChars += utf8.RuneCountInString(delta)
	if sp.showThinking && sp.density != "compact" {
		if strings.HasSuffix(sp.thinkingBuf.String(), "**") && strings.HasPrefix(delta, "**") {
			sp.thinkingBuf.WriteByte('\n')
		}
		sp.thinkingBuf.WriteString(delta)
		return
	}
	if sp.term != nil && sp.term.isInteractive() {
		now := time.Now()
		if !sp.indicatorOn || now.Sub(sp.lastIndicatorAt) >= spinnerThrottle {
			sp.renderIndicatorLocked()
			sp.lastIndicatorAt = now
		}
	}
}

func (sp *StreamPrinter) OnThinkingDone(chars int, elapsed time.Duration) {
	if sp.density == "plain" {
		return
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if !sp.thinking && !sp.indicatorOn && sp.thinkingBuf.Len() == 0 && chars == 0 && elapsed == 0 {
		return
	}
	_ = sp.finishThinkingLocked(chars, elapsed)
}

func (sp *StreamPrinter) OnTextDelta(delta string) {
	if delta == "" {
		return
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.thinking || sp.indicatorOn || (sp.showThinking && sp.thinkingBuf.Len() > 0) {
		elapsed := time.Duration(0)
		if !sp.thinkingStart.IsZero() {
			elapsed = time.Since(sp.thinkingStart)
		}
		_ = sp.finishThinkingLocked(sp.thinkingChars, elapsed)
	}
	sp.flushBatchLocked()
	sp.renderLocked(delta, false)
}
func (sp *StreamPrinter) renderLocked(delta string, finish bool) {
	if sp.term == nil {
		return
	}
	s := sp.md.push(delta, finish, sp.maxCols(), sp.density, sp.term.Color())
	if s != "" {
		sp.writeLocked(s)
		sp.atLineStart = strings.HasSuffix(s, "\n")
	}
}
func (sp *StreamPrinter) Flush() {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.flushBatchLocked()
	sp.renderLocked("", true)
}
func (sp *StreamPrinter) flushPendingToolsLocked() {
	if sp.density != "rich" || len(sp.tools) == 0 {
		sp.tools = make(map[string][]pendingTool)
		sp.activeTools = 0
		return
	}
	for name, q := range sp.tools {
		for _, p := range q {
			sp.writeLocked(sp.formatToolHeaderLocked(name, p.args) + "\n")
		}
	}
	sp.tools = make(map[string][]pendingTool)
	sp.activeTools = 0
}

func (sp *StreamPrinter) Finish(background int) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.flushBatchLocked()
	sp.flushPendingToolsLocked()
	sp.renderLocked("", true)
	if sp.density == "plain" || sp.term == nil {
		return
	}
	sp.ensureLineStartLocked()
	u := sp.usage
	total := u.TotalTokens
	if total == 0 {
		total = u.PromptTokens + u.CompletionTokens
	}
	v := fmt.Sprintf("%.1fs", time.Since(sp.started).Seconds())
	if total > 0 {
		v += fmt.Sprintf(" · %d tokens", total)
	}
	if sp.density == "rich" {
		if u.CachedTokens > 0 && u.PromptTokens > 0 {
			v += fmt.Sprintf(" · 缓存 %d%%", min(100, u.CachedTokens*100/u.PromptTokens))
		}
		if background > 0 {
			v += fmt.Sprintf(" · 后台 %d", background)
		}
		v = strings.Repeat("─", min(sp.maxCols(), 72)) + "\n" + v
	}
	sp.writeLocked(paint(v, 1, sp.term.Color()) + "\n")
}

func (sp *StreamPrinter) formatToolHeaderLocked(name, args string) string {
	color := sp.term != nil && sp.term.Color()
	detail := capRunes(collapseWhitespace(cleanText(args)), 2048)
	if !color {
		if detail == "" {
			return "┌─ " + name
		}
		return "┌─ " + name + "  " + detail
	}
	head := paint("┌─ ", 0, true) + boldText(paint(name, 4, true), true)
	if detail == "" {
		return head
	}
	return head + "  " + paint(detail, 1, true)
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func (sp *StreamPrinter) OnToolStart(name, args string) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.thinking || sp.indicatorOn || (sp.showThinking && sp.thinkingBuf.Len() > 0) {
		elapsed := time.Duration(0)
		if !sp.thinkingStart.IsZero() {
			elapsed = time.Since(sp.thinkingStart)
		}
		_ = sp.finishThinkingLocked(sp.thinkingChars, elapsed)
	}
	sp.renderLocked("", true)
	sp.ensureLineStartLocked()
	if sp.density == "diagnostic" {
		sp.writeLocked(i18n.T(sp.lang, "tool_running", name) + "\n")
	}
	sp.tools[name] = append(sp.tools[name], pendingTool{started: time.Now(), args: args})
	sp.activeTools++
}

type toolBatch struct {
	count, partial int
	elapsed        time.Duration
	added, removed int
}

func toolMark(partial bool) (string, int) {
	if partial {
		return "!", 8
	}
	return "✓", 7
}

func (sp *StreamPrinter) flushBatchLocked() {
	b := sp.batch
	if b.count == 0 {
		return
	}
	sp.batch = toolBatch{}
	sp.ensureLineStartLocked()
	mark, idx := toolMark(b.partial > 0)
	color := sp.term != nil && sp.term.Color()
	line := paint(mark, idx, color) + " " + i18n.T(sp.lang, "tools_completed", b.count)
	if b.partial > 0 {
		line += i18n.T(sp.lang, "tools_partial", b.partial)
	}
	line += diffStat(b.added, b.removed, color) + fmt.Sprintf(" · %.1fs", b.elapsed.Seconds())
	hint := "  " + i18n.T(sp.lang, "tools_expand")
	if DisplayWidth(line+hint) <= sp.maxCols() {
		line += paint(hint, 1, color)
	}
	sp.writeLocked(line + "\n")
}

var (
	permissionWarning = regexp.MustCompile(`(?i)permission denied|access (?:is )?denied|operation not permitted|权限不足|没有权限|拒绝访问|部分统计`)
	failureLine       = regexp.MustCompile(`(?i)^(?:exit (?:code|status) -?\d+|error:|fatal:|failed\b|\[redacted\]|错误[:：])|: (?:command not found|not found|no such file or directory)`)
)

// Tool errors may be echoed in the result. An exit code or a diagnostic alone
// is not useful output and must never disappear into a collapsed batch.
func partialTool(output string, err error) bool {
	if err == nil {
		return permissionWarning.MatchString(output)
	}
	if output == "" || output == err.Error() {
		return false
	}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && line != err.Error() && !failureLine.MatchString(line) && !permissionWarning.MatchString(line) {
			return true
		}
	}
	return false
}

var (
	lineCounts   = regexp.MustCompile(`\+(\d+)\s*[,/]?\s*-(\d+)\b`)
	addedLines   = regexp.MustCompile(`(?i)\b(\d+) (?:insertions?|additions?|lines? added)\b`)
	removedLines = regexp.MustCompile(`(?i)\b(\d+) (?:deletions?|lines? (?:removed|deleted))\b`)
)

func toolDiff(name, output string) (int, int) {
	switch name {
	case "edit_file", "write_file", "apply_patch":
	default:
		return 0, 0
	}
	if m := lineCounts.FindStringSubmatch(output); m != nil {
		add, _ := strconv.Atoi(m[1])
		del, _ := strconv.Atoi(m[2])
		return add, del
	}
	var add, del int
	if m := addedLines.FindStringSubmatch(output); m != nil {
		add, _ = strconv.Atoi(m[1])
	}
	if m := removedLines.FindStringSubmatch(output); m != nil {
		del, _ = strconv.Atoi(m[1])
	}
	if add+del == 0 {
		for _, line := range strings.Split(output, "\n") {
			switch {
			case strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++"):
				add++
			case strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---"):
				del++
			}
		}
	}
	return add, del
}

func diffStat(add, del int, color bool) string {
	if add == 0 && del == 0 {
		return ""
	}
	return " " + paint(fmt.Sprintf("+%d", add), 7, color) + " " + paint(fmt.Sprintf("-%d", del), 9, color)
}

func (sp *StreamPrinter) OnToolEnd(name, output string, err error) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.ensureLineStartLocked()
	elapsed := ""
	var duration time.Duration
	var matched *pendingTool
	// Pair each tool start header with its matching end footer so parallel
	// tool batches never interleave (头1/尾1, 头2/尾2 instead of 头1/头2/尾1/尾2).
	if q := sp.tools[name]; len(q) > 0 {
		p := q[0]
		matched = &p
		duration = time.Since(p.started)
		elapsed = fmt.Sprintf(" · %.1fs", duration.Seconds())
		sp.tools[name] = q[1:]
		if len(sp.tools[name]) == 0 {
			delete(sp.tools, name)
		}
		if sp.activeTools > 0 {
			sp.activeTools--
		}
	}
	output = strings.TrimSpace(cleanText(StripANSI(output)))
	partial := partialTool(output, err)
	failed := err != nil && !partial
	add, del := toolDiff(name, output)
	if failed {
		sp.flushBatchLocked()
	} else if sp.collapseTools {
		sp.batch.count++
		if partial {
			sp.batch.partial++
		}
		sp.batch.elapsed += duration
		sp.batch.added += add
		sp.batch.removed += del
		return
	}
	if sp.density == "rich" && matched != nil && (!failed || !sp.collapseTools) {
		args := matched.args
		if add != 0 || del != 0 {
			args = fit(collapseWhitespace(args), max(1, sp.maxCols()-len(name)-6))
		}
		sp.writeLocked(sp.formatToolHeaderLocked(name, args) + "\n")
	}
	if failed {
		message := name + elapsed + ": " + err.Error()
		if err.Error() == "tool reported failure" && output != "" {
			message = name + elapsed + ": " + fit(collapseWhitespace(output), sp.maxCols())
		}
		if sp.density == "plain" {
			PrintError(os.Stderr, message)
		} else {
			sp.writeLocked(RenderError(message, sp.maxCols(), sp.term != nil && sp.term.Color()) + "\n")
		}
		return
	}
	mark, idx := toolMark(partial)
	color := sp.term != nil && sp.term.Color()
	summary := collapseWhitespace(output)
	if add != 0 || del != 0 {
		line, _, _ := strings.Cut(output, "\n")
		summary = ""
		if m := lineCounts.FindStringIndex(line); m != nil {
			summary = fit(strings.TrimSpace(line[:m[0]]), max(1, sp.maxCols()-36))
		}
		summary = strings.TrimSpace(summary + diffStat(add, del, color))
	}
	if sp.density == "diagnostic" {
		sp.writeLocked(name + " " + mark + elapsed + " " + fit(summary, 72) + "\n")
		return
	}
	if sp.density == "plain" {
		fmt.Fprintln(os.Stderr, name, mark, elapsed)
		return
	}
	label := ""
	if sp.density == "rich" {
		label = "╰─ "
	}
	badge := "[ " + mark + elapsed + " ]"
	body := capRunes(strings.TrimSpace(label+name+" "+summary), 2048)
	sp.writeLocked(body + " " + paint(badge, idx, color) + "\n")
}

func capRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= max {
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}
func (sp *StreamPrinter) OnUsage(u model.Usage) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.density == "diagnostic" {
		sp.usage = u
		sp.writeLocked("⛁ " + sp.formatUsageLocked() + "\n")
		return
	}
	if !sp.hasUsage {
		sp.usage = u
		sp.hasUsage = true
		return
	}
	sp.usage.PromptTokens += u.PromptTokens
	sp.usage.CompletionTokens += u.CompletionTokens
	sp.usage.CachedTokens += u.CachedTokens
	sp.usage.TotalTokens += u.TotalTokens
}

func (sp *StreamPrinter) Usage() model.Usage {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.usage
}

func (sp *StreamPrinter) FormatUsage() string {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.formatUsageLocked()
}

func (sp *StreamPrinter) formatUsageLocked() string {
	u := sp.usage
	total := u.TotalTokens
	if total == 0 {
		total = u.PromptTokens + u.CompletionTokens
	}
	return fmt.Sprintf("Tokens: %d prompt, %d completion, %d total", u.PromptTokens, u.CompletionTokens, total)
}

// ReplaySections formats retained user-visible fields using the live styles,
// without driving the spinner or copying anything to the clipboard.
func ReplaySections(t *Terminal, lang string, m model.Message, show bool) (thinking, answer string) {
	width, density, color, clean := 80, "rich", false, true
	if t != nil {
		width, _ = t.Size()
		density, _ = t.Display()
		color = t.Color()
		clean = t.CopyMode()
	}
	if show && density != "compact" && density != "plain" && m.LyonThinking != "" {
		thinking = thinkingSection(m.LyonThinking, 0, time.Duration(m.LyonElapsedMS)*time.Millisecond, lang, density, width, color, true, clean)
	}
	md := markdown{clean: clean}
	answer = md.push(m.Content, true, width, density, color)
	if answer != "" && !strings.HasSuffix(answer, "\n") {
		answer += "\n"
	}
	return
}
