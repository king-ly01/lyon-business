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
	return sp
}

func (sp *StreamPrinter) maxCols() int {
	if sp.term == nil {
		return 120
	}
	cols, _ := sp.term.Size()
	return max(1, cols)
}

func (sp *StreamPrinter) writeLocked(s string) {
	if sp.term == nil || s == "" {
		return
	}
	sp.term.contentWrite(s)
}

// The alternate screen already reflows the transcript. Native scrollback
// needs explicit breaks so a PTY doesn't split double-width cells or OSC 8.
func wrapStreamRows(s string, cols int) string {
	var b strings.Builder
	start := 0
	for offset := 0; offset < len(s); {
		line, _, lf := strings.Cut(s[offset:], "\n")
		end := offset + len(line)
		if len(line) > cols && DisplayWidth(line) > cols {
			b.WriteString(s[start:offset])
			run, rows := visualRuns(line, cols)
			for i := 1; i < len(rows); i++ {
				b.WriteString(strings.TrimRight(run[rows[i-1].at:rows[i].at], " "))
				b.WriteByte('\n')
			}
			b.WriteString(strings.TrimRight(run[rows[len(rows)-1].at:], " "))
			start = end
		}
		if !lf {
			break
		}
		offset = end + 1
	}
	if start == 0 {
		return s
	}
	b.WriteString(s[start:])
	return b.String()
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
	_ = sp.term.writeString("\r\x1b[K" + rowStartSeq + text + rowEndSeq)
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
	sp.md = markdown{}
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
	expanded := sp.showThinking
	if expanded && full == "" {
		return nil
	}
	sp.ensureLineStartLocked()
	sp.writeLocked(thinkingSection(full, chars, elapsed, sp.lang, sp.density, sp.term.Color(), expanded))
	sp.atLineStart = true
	return nil
}
func thinkingSection(full string, chars int, elapsed time.Duration, lang, density string, color, expanded bool) string {
	icon := "▸ "
	if expanded {
		icon = "▾ "
	}
	header := icon + i18n.T(lang, "copy_thinking_title")
	estTokens := 0
	if chars > 0 {
		estTokens = max(1, (chars+2)/3)
	}
	if density == "diagnostic" {
		// Headless stderr retains its localized character-count summary.
		header = icon + i18n.T(lang, "thought_summary", chars, elapsed.Seconds())
	} else if elapsed > 0 && estTokens > 0 {
		if strings.HasPrefix(strings.ToLower(lang), "en") {
			header = fmt.Sprintf("%sThought for %.1fs, %d tokens", icon, elapsed.Seconds(), estTokens)
		} else {
			header = fmt.Sprintf("%s思考 · %.1fs · %d tokens", icon, elapsed.Seconds(), estTokens)
		}
	} else if elapsed > 0 {
		header += fmt.Sprintf(" · %.1fs", elapsed.Seconds())
	}
	var b strings.Builder
	b.WriteString(tint(header, thinkingHeader, color) + "\n")
	if expanded {
		body := strings.ReplaceAll(NormalizePastedText(full), "****", "**\n**")
		for _, line := range strings.Split(strings.TrimSuffix(body, "\n"), "\n") {
			line = displayText(line)
			if strings.HasPrefix(line, "**") && strings.HasSuffix(line, "**") && len(line) > 4 {
				b.WriteString(boldText(paint(renderCleanInline(line, color), 1, color), color))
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
	if sp.showThinking {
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

func (sp *StreamPrinter) endThinkingLocked() {
	if sp.thinking || sp.indicatorOn {
		_ = sp.finishThinkingLocked(0, 0)
	}
}

func (sp *StreamPrinter) OnTextDelta(delta string) {
	if delta == "" {
		return
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.endThinkingLocked()
	sp.flushBatchLocked()
	sp.renderLocked(delta, false)
}
func (sp *StreamPrinter) renderLocked(delta string, finish bool) {
	if sp.term == nil {
		return
	}
	cols := sp.maxCols()
	sp.md.reflow = true
	s := sp.md.push(delta, finish, cols, sp.density, sp.term.Color())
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
	if sp.density == "rich" || sp.density == "compact" {
		for name, q := range sp.tools {
			for _, p := range q {
				sp.writeLocked(sp.formatToolHeaderLocked(name, p.args) + "\n")
			}
		}
	}
	clear(sp.tools)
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
		rule := strings.Repeat("─", min(sp.maxCols(), 72))
		sp.writeStatusLocked(rule)
	}
	sp.writeStatusLocked(v)
}

func (sp *StreamPrinter) writeStatusLocked(s string) {
	line := paint(s, 1, sp.term.Color())
	if sp.term.TTY() {
		line = rowStartSeq + line + rowEndSeq
	}
	sp.term.contentWrite(line + "\n")
}

func (sp *StreamPrinter) formatToolHeaderLocked(name, args string) string {
	color := sp.term != nil && sp.term.Color()
	detail := collapseWhitespace(displayText(args))
	head := paint("┌─ ", 0, color) + boldText(paint(name, 4, color), color)
	if detail == "" {
		return head
	}
	if sp.collapseTools {
		budget := max(20, sp.maxCols()-DisplayWidth(name)-6)
		if DisplayWidth(detail) > budget {
			detail = truncateWidth(detail, budget-1) + "…"
		}
	}
	return head + "  " + paint(detail, 1, color)
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func (sp *StreamPrinter) OnToolStart(name, args string) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.endThinkingLocked()
	sp.renderLocked("", true)
	sp.ensureLineStartLocked()
	if sp.density == "diagnostic" {
		sp.writeLocked(i18n.T(sp.lang, "tool_running", name) + "\n")
	}
	sp.tools[name] = append(sp.tools[name], pendingTool{started: time.Now(), args: args})
	sp.activeTools++
	if sp.term != nil {
		sp.term.UpsertActivity(ActivityItem{
			Key:    fmt.Sprintf("tool:%s:%d", name, len(sp.tools[name])),
			Kind:   ActivityTool,
			Label:  FormatToolMarquee(name, args, 88),
			Status: "running",
		})
	}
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
		q[0] = pendingTool{} // release arguments even while sibling calls are running
		sp.tools[name] = q[1:]
		if len(sp.tools[name]) == 0 {
			delete(sp.tools, name)
		}
		if sp.activeTools > 0 {
			sp.activeTools--
		}
	}
	output = strings.TrimSpace(displayText(output))
	partial := partialTool(output, err)
	failed := err != nil && !partial
	add, del := toolDiff(name, output)
	if sp.term != nil {
		st := "done"
		if failed {
			st = "failed"
		} else if partial {
			st = "partial"
		}
		sp.term.CompleteActivity(fmt.Sprintf("tool:%s:%d", name, len(sp.tools[name])+1), st, duration)
	}
	if failed {
		sp.flushBatchLocked()
	} else if sp.collapseTools && sp.density == "rich" {
		// Option A (AGY-surpassing inline execution marquee): emit a crisp 1-line
		// semantic event (`● Bash(...)  ✓ 142ms`) with inline diff stats & partial
		// diagnostic instead of burying tools in an opaque check counter.
		color := sp.term != nil && sp.term.Color()
		maxArg := max(16, min(110, sp.maxCols()-24))
		argsStr := ""
		if matched != nil {
			argsStr = matched.args
		}
		headline := FormatToolMarquee(name, argsStr, maxArg)
		timeStr := fmt.Sprintf("%dms", duration.Milliseconds())
		if duration >= time.Second {
			timeStr = fmt.Sprintf("%.1fs", duration.Seconds())
		}
		dot, dotTone, mark, badgeTone := "●", 7, "✓", 1
		if partial {
			dot, dotTone, mark, badgeTone = "!", 8, "!", 8
		}
		extra := diffStat(add, del, color)
		row := paint(dot, dotTone, color) + " " + headline + extra + "  " + paint(mark+" "+timeStr, badgeTone, color)
		sp.writeLocked(row + "\n")
		if partial && output != "" {
			firstLine, _, _ := strings.Cut(output, "\n")
			firstLine = strings.TrimSpace(firstLine)
			if firstLine != "" {
				sp.writeLocked(paint("  • ", 8, color) + fit(firstLine, max(20, sp.maxCols()-6)) + "\n")
			}
		}
		return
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
	if (sp.density == "rich" || sp.density == "compact") && matched != nil && (!failed || !sp.collapseTools) {
		sp.writeLocked(sp.formatToolHeaderLocked(name, matched.args) + "\n")
	}
	if failed {
		message := name + elapsed + ": " + err.Error()
		if err.Error() == "tool reported failure" && output != "" {
			message = name + elapsed + ": " + collapseWhitespace(output)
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
	summary := output
	if add != 0 || del != 0 {
		line, _, _ := strings.Cut(output, "\n")
		summary = ""
		if m := lineCounts.FindStringIndex(line); m != nil {
			summary = strings.TrimSpace(line[:m[0]])
		}
		summary = strings.TrimSpace(summary + diffStat(add, del, color))
	}
	if sp.density == "diagnostic" {
		sp.writeLocked(name + " " + mark + elapsed + " " + summary + "\n")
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
	body := strings.TrimSpace(label + name + " " + summary)
	sp.writeLocked(body + " " + paint(badge, idx, color) + "\n")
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
	width, density, color := 80, "rich", false
	if t != nil {
		width, _ = t.Size()
		density, _ = t.Display()
		color = t.Color()
	}
	if show && density != "compact" && density != "plain" && m.LyonThinking != "" {
		thinking = thinkingSection(m.LyonThinking, 0, time.Duration(m.LyonElapsedMS)*time.Millisecond, lang, density, color, true)
	}
	md := markdown{}
	answer = md.push(m.Content, true, width, density, color)
	if answer != "" && !strings.HasSuffix(answer, "\n") {
		answer += "\n"
	}
	return
}
