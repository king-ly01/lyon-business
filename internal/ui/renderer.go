package ui

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/king-ly01/lyonex/internal/i18n"
	"github.com/king-ly01/lyonex/internal/model"
)

const spinnerThrottle = 85 * time.Millisecond

var thinkingFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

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
	tools           map[string][]time.Time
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
	return &StreamPrinter{started: time.Now(), tools: make(map[string][]time.Time), density: d,
		term:         term,
		lang:         lang,
		showThinking: showThinking,
		atLineStart:  true,
	}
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
	if cols >= 120 {
		return 104
	}
	if cols >= 96 {
		return 92
	}
	if cols < 20 {
		return 20
	}
	return cols - 1
}

func (sp *StreamPrinter) writeLocked(s string) {
	if sp.term == nil || s == "" {
		return
	}
	_ = sp.term.writeString(s)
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
	text = sp.colorLocked("2", text)
	sp.writeLocked("\r\x1b[K" + text)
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
		sp.writeLocked(erase)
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
	if sp.showThinking && sp.density != "compact" {
		if full != "" {
			sp.ensureLineStartLocked()
			sp.writeLocked(sp.colorLocked("2", full))
			if !strings.HasSuffix(full, "\n") {
				sp.writeLocked("\n")
			}
			sp.atLineStart = true
		}
		return nil
	}
	if !wasThinking && chars == 0 && elapsed == 0 {
		return nil
	}
	sp.ensureLineStartLocked()
	summary := "▸ " + i18n.T(sp.lang, "thought_summary", chars, elapsed.Seconds())
	if sp.density == "compact" {
		summary = fmt.Sprintf("Thinking · %.1fs", elapsed.Seconds())
	}
	summary = sp.colorLocked("2", summary)
	sp.writeLocked(summary + "\n")
	sp.atLineStart = true
	return nil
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
	sp.renderLocked("", true)
}
func (sp *StreamPrinter) Finish(background int) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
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
		v = strings.Repeat("─", sp.maxCols()) + "\n" + v
	}
	sp.writeLocked(paint(v, 1, sp.term.Color()) + "\n")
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
	sp.tools[name] = append(sp.tools[name], time.Now())
	if sp.density == "rich" {
		sp.writeLocked(sp.colorLocked("94", fit("┌─ "+name+"  "+collapseWhitespace(cleanText(args)), sp.maxCols())) + "\n")
	}
}

func (sp *StreamPrinter) OnToolEnd(name, output string, err error) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.ensureLineStartLocked()
	elapsed := ""
	// The engine publishes each parallel batch in call order, including repeated names.
	if q := sp.tools[name]; len(q) > 0 {
		elapsed = fmt.Sprintf(" · %dms", time.Since(q[0]).Milliseconds())
		sp.tools[name] = q[1:]
	}
	mark, tone := "✓", 7
	summary := collapseWhitespace(cleanText(output))
	if err != nil {
		mark, tone = "×", 9
		summary = collapseWhitespace(cleanText(err.Error()))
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
		if err != nil {
			sp.writeLocked(fit("├─ "+summary, sp.maxCols()) + "\n")
			summary = ""
		}
	}
	badge := "[ " + mark + elapsed + " ]"
	room := sp.maxCols() - cells(badge) - 1
	sp.writeLocked(fit(strings.TrimSpace(label+name+" "+summary), room) + " " + paint(badge, tone, sp.term != nil && sp.term.Color()) + "\n")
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
