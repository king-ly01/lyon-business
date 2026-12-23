package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

type SelectItem struct {
	Label       string
	Description string
	Search      string
	Value       string
	Selected    bool
}

func (t *Terminal) colorize(code, s string) string {
	if !t.Color() {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func wrapText(s string, width int) []string {
	if width < 1 {
		width = 1
	}
	var out []string
	paras := strings.Split(s, "\n")
	for _, para := range paras {
		if para == "" {
			out = append(out, "")
			continue
		}
		var line strings.Builder
		w := 0
		for _, r := range para {
			if r == '\t' {
				r = ' '
			}
			if r == '\r' {
				continue
			}
			rw := RuneWidth(r)
			if w > 0 && w+rw > width {
				out = append(out, line.String())
				line.Reset()
				w = 0
			}
			line.WriteRune(r)
			w += rw
		}
		if line.Len() > 0 {
			out = append(out, line.String())
		}
	}
	if len(out) == 0 {
		out = append(out, "")
	}
	return out
}

// selectLabelColumn returns a stable column width for aligned two-column
// SelectOneWithAction rendering when descriptions are present.
func selectLabelColumn(items []SelectItem, maxCols int) int {
	hasDesc := false
	maxW := 0
	for _, it := range items {
		if it.Description != "" {
			hasDesc = true
		}
		if w := DisplayWidth(it.Label); w > maxW {
			maxW = w
		}
	}
	if !hasDesc {
		return 0
	}
	upper := maxCols / 2
	if upper > 36 {
		upper = 36
	}
	if upper < 14 {
		upper = 14
	}
	if limit := maxCols - 4; limit < upper {
		upper = limit
	}
	if upper < 4 {
		return 0
	}
	if maxW < 14 {
		maxW = 14
	}
	if maxW > upper {
		maxW = upper
	}
	return maxW
}

func (t *Terminal) formatSelectRow(it SelectItem, selected bool, labelCol, maxCols int) string {
	marker := "  "
	if selected {
		marker = "› "
	}
	if it.Description == "" || labelCol <= 0 {
		plain := truncateWidth(marker+it.Label, maxCols)
		if selected {
			return t.colorize("1;36", plain)
		}
		return plain
	}
	availLabel := labelCol
	if maxCols-2 < availLabel {
		availLabel = maxCols - 2
	}
	lbl := truncateWidth(it.Label, availLabel)
	pad := availLabel - DisplayWidth(lbl) + 2
	if pad < 2 {
		pad = 2
	}
	rem := maxCols - 2 - DisplayWidth(lbl) - pad
	if rem <= 0 {
		plain := truncateWidth(marker+it.Label, maxCols)
		if selected {
			return t.colorize("1;36", plain)
		}
		return plain
	}
	desc := truncateWidth(it.Description, rem)
	if !t.Color() {
		return marker + lbl + strings.Repeat(" ", pad) + desc
	}
	left := marker + lbl
	if selected {
		left = t.colorize("1;36", left)
	}
	descCode := "2"
	if strings.Contains(desc, "✗") {
		descCode = "31"
	}
	return left + strings.Repeat(" ", pad) + t.colorize(descCode, desc)
}

func filterIndices(items []SelectItem, query string) []int {
	q := strings.ToLower(strings.TrimSpace(query))
	all := make([]int, 0, len(items))
	// Profile-bound model values use NUL between the profile and the model ID.
	// Keep the case-sensitive ID first when two catalog entries differ only by case.
	exact := []int{}
	for i, item := range items {
		if _, id, ok := strings.Cut(item.Value, "\x00"); ok && query != "" && (item.Label == query || id == query) {
			exact = append(exact, i)
			continue
		}
		if q == "" ||
			strings.Contains(strings.ToLower(item.Label), q) ||
			strings.Contains(strings.ToLower(item.Description), q) ||
			strings.Contains(strings.ToLower(item.Search), q) ||
			strings.Contains(strings.ToLower(item.Value), q) {
			all = append(all, i)
		}
	}
	return append(exact, all...)
}

func (t *Terminal) SelectOne(title string, items []SelectItem, allowFilter bool) (idx int, item SelectItem, canceled bool, err error) {
	idx, item, _, canceled, err = t.SelectOneWithAction(title, items, allowFilter)
	return idx, item, canceled, err
}

// SelectOneWithAction returns a lowercase shortcut or zero for an ordinary selection.
// Start a filter with / to search for a name beginning with a shortcut.
func (t *Terminal) SelectOneWithAction(title string, items []SelectItem, allowFilter bool, actionKeys ...rune) (idx int, item SelectItem, action rune, canceled bool, err error) {
	if len(items) == 0 {
		return -1, SelectItem{}, 0, true, nil
	}
	bound := make(map[rune]bool, len(actionKeys))
	for _, k := range actionKeys {
		if lower := unicode.ToLower(k); lower != 0 {
			bound[lower] = true
		}
	}
	if !t.isInteractive() {
		initial := 0
		for i, it := range items {
			if it.Selected {
				initial = i
				break
			}
		}
		var b strings.Builder
		b.WriteString(title + "\n")
		for i, it := range items {
			b.WriteString(fmt.Sprintf("%d. %s", i+1, it.Label))
			if it.Description != "" {
				b.WriteString(" — " + it.Description)
			}
			b.WriteString("\n")
		}
		_ = t.writeString(b.String())
		line, _, rerr := t.readPlainLine()
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return -1, SelectItem{}, 0, true, nil
			}
			return -1, SelectItem{}, 0, false, rerr
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return initial, items[initial], 0, false, nil
		}
		num := line
		if bound['d'] {
			lower := strings.ToLower(line)
			fields := strings.Fields(lower)
			switch {
			case len(fields) == 2 && (fields[0] == "d" || fields[0] == "default"):
				num, action = fields[1], 'd'
			case strings.HasSuffix(lower, "d"):
				num, action = strings.TrimSpace(strings.TrimSuffix(lower, "d")), 'd'
			}
		}
		if n, perr := strconv.Atoi(num); perr == nil && n >= 1 && n <= len(items) {
			return n - 1, items[n-1], action, false, nil
		}
		for i, it := range items {
			if _, id, ok := strings.Cut(it.Value, "\x00"); ok && (it.Label == line || id == line) {
				return i, it, 0, false, nil
			}
		}
		for i, it := range items {
			if strings.EqualFold(it.Label, line) || strings.EqualFold(it.Value, line) {
				return i, it, 0, false, nil
			}
		}
		return initial, items[initial], 0, false, nil
	}

	restore := t.beginInteractive()
	defer restore()
	rs := NewRenderState(t)
	defer rs.Clear()

	sel := 0
	for i, it := range items {
		if it.Selected {
			sel = i
			break
		}
	}
	filter := []rune{}
	visible := func() []int {
		if !allowFilter {
			out := make([]int, len(items))
			for i := range items {
				out[i] = i
			}
			return out
		}
		return filterIndices(items, strings.TrimPrefix(string(filter), "/"))
	}
	cols, rows := t.Size()
	maxCols := cols - 1
	if maxCols < 1 {
		maxCols = 1
	}
	window := 10
	if rows > 0 && rows-4 < window {
		window = rows - 4
		if window < 3 {
			window = 3
		}
	}

	for {
		vi := visible()
		if len(vi) == 0 {
			sel = 0
		} else {
			if sel < 0 {
				sel = 0
			}
			if sel >= len(vi) {
				sel = len(vi) - 1
			}
		}
		lines := wrapText(title, maxCols)
		if allowFilter {
			lines = append(lines, truncateWidth("Filter: "+strings.ReplaceAll(string(filter), "\t", "    "), maxCols))
		}
		if len(vi) == 0 {
			lines = append(lines, truncateWidth("  (no matches)", maxCols))
		} else {
			start := 0
			if sel >= window {
				start = sel - window + 1
			}
			end := start + window
			if end > len(vi) {
				end = len(vi)
			}
			labelCol := selectLabelColumn(items, maxCols)
			for i := start; i < end; i++ {
				orig := vi[i]
				it := items[orig]
				lines = append(lines, t.formatSelectRow(it, i == sel, labelCol, maxCols))
			}
		}
		if rerr := rs.RenderWithCursor(lines, len(lines)-1, 0); rerr != nil {
			return -1, SelectItem{}, 0, false, rerr
		}

		ke, kerr := t.ReadKey()
		if kerr != nil || ke.Kind == KeyEsc || ke.Kind == KeyCtrlC {
			_ = rs.Clear()
			if kerr != nil && !errors.Is(kerr, io.EOF) {
				return -1, SelectItem{}, 0, false, kerr
			}
			return -1, SelectItem{}, 0, true, nil
		}
		var shortcut rune
		if ke.Kind == KeyCtrlD {
			if bound['d'] {
				shortcut = 'd'
			} else if bound['\x04'] {
				shortcut = '\x04'
			} else if len(filter) == 0 {
				_ = rs.Clear()
				return -1, SelectItem{}, 0, true, nil
			}
		} else if len(filter) == 0 && (ke.Kind == KeyRune || ke.Kind == KeySpace) {
			shortcut = unicode.ToLower(ke.Rune)
			if ke.Kind == KeySpace {
				shortcut = ' '
			}
		}
		if bound[shortcut] && sel >= 0 && sel < len(vi) {
			_ = rs.Clear()
			orig := vi[sel]
			return orig, items[orig], shortcut, false, nil
		}
		switch ke.Kind {
		case KeyPaste:
			if allowFilter {
				if ins := pasteToSingleLineRunes(ke.Text); len(ins) > 0 {
					filter = append(filter, ins...)
					sel = 0
				}
			}
		case KeyUp:
			if len(vi) > 0 {
				sel--
				if sel < 0 {
					sel = len(vi) - 1
				}
			}
		case KeyDown:
			if len(vi) > 0 {
				sel++
				if sel >= len(vi) {
					sel = 0
				}
			}
		case KeyPageUp:
			if len(vi) > 0 {
				sel -= window
				if sel < 0 {
					sel = 0
				}
			}
		case KeyPageDown:
			if len(vi) > 0 {
				sel += window
				if sel >= len(vi) {
					sel = len(vi) - 1
				}
			}
		case KeyHome:
			sel = 0
		case KeyEnd:
			if len(vi) > 0 {
				sel = len(vi) - 1
			}
		case KeyEnter:
			if len(vi) > 0 && sel >= 0 && sel < len(vi) {
				orig := vi[sel]
				_ = rs.Clear()
				return orig, items[orig], 0, false, nil
			}
		case KeyBackspace:
			if allowFilter && len(filter) > 0 {
				filter = filter[:len(filter)-1]
				sel = 0
			}
		case KeyCtrlU:
			if allowFilter {
				filter = nil
				sel = 0
			}
		case KeyRune, KeySpace:
			if allowFilter {
				r := ke.Rune
				if ke.Kind == KeySpace {
					r = ' '
				}
				if r != 0 {
					filter = append(filter, r)
					sel = 0
				}
			}
		}
	}
}

func approvalSummary(choice int, toolName string) string {
	switch choice {
	case 0:
		return "✓ allow once: " + toolName
	case 1:
		return "✓ allow session: " + toolName
	case 4:
		return "✓ allow always: " + toolName + " (saving global rule)"
	case 6:
		return "✓ unsandboxed session: " + toolName
	case 5:
		return "✓ unsandboxed once: " + toolName
	default:
		return "✗ deny: " + toolName
	}
}

func (t *Terminal) SelectApproval(toolName string, cap permissions.Capability, detail string, lang string) (choice int, err error) {
	return t.SelectApprovalContext(context.Background(), toolName, cap, detail, lang)
}

// SelectApprovalContext presents an approval prompt that aborts cleanly with ctx.Err() if ctx cancels.
func (t *Terminal) SelectApprovalContext(ctx context.Context, toolName string, cap permissions.Capability, detail string, lang string) (choice int, err error) {
	return t.SelectLocalApproval(ctx, toolName, cap, detail, lang, StandardApproval)
}

// approvalGrace is how long after an approval that can run a command without the
// sandbox opens before a key that allows anything counts. Such an approval opens
// on Deny, and a key left over from before it opened, the second Enter of a
// double press or a digit typed into what a moment ago was the prompt cannot be
// the consent: for this long Enter, 1, 2, 4, 5, 6 and y do nothing, while the
// keys that deny, Esc, 3 and n, answer at once. The arrow keys move the
// selection and never end the window early.
const approvalGrace = 400 * time.Millisecond

type ApprovalMode int

const (
	StandardApproval ApprovalMode = iota
	OptionalUnsandboxed
	RequireUnsandboxed
	RequireUnsandboxedWithSession
	OnceOnly
	OnceOrUnsandboxed
	// RememberApproval adds "4. Always allow globally", which saves an allow
	// rule for the exact command in the user's rule file; the unsandboxed
	// variant also offers running once without the sandbox.
	RememberApproval
	RememberUnsandboxedApproval
)

func (t *Terminal) SelectLocalApproval(ctx context.Context, toolName string, cap permissions.Capability, detail string, lang string, mode ApprovalMode) (choice int, err error) {
	onceOnly := mode == OnceOnly || mode == OnceOrUnsandboxed
	remember := mode == RememberApproval || mode == RememberUnsandboxedApproval
	unsandboxed := mode != StandardApproval && mode != OnceOnly && mode != RememberApproval && cap == permissions.CapShell && (toolName == "shell" || toolName == "background_run")
	if onceOnly && !t.isInteractive() {
		return 2, nil
	}
	required := mode == RequireUnsandboxed || mode == RequireUnsandboxedWithSession
	if required && (!unsandboxed || !t.isInteractive()) {
		return 2, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cols, _ := t.Size()
	maxCols := cols - 1
	if maxCols < 1 {
		maxCols = 1
	}
	finish := func(c int) (int, error) {
		summary := truncateWidth(approvalSummary(c, toolName), maxCols)
		if c == 2 {
			summary = RenderError(strings.TrimPrefix(summary, "✗ "), maxCols, t.Color())
		} else {
			summary = t.colorize("32", summary)
		}
		if werr := t.writeString(summary + "\n"); werr != nil {
			return c, werr
		}
		return c, nil
	}

	if !t.isInteractive() {
		_ = t.writeString(truncateWidth(i18n.T(lang, "approval_title", toolName), maxCols) + "\n")
		_ = t.writeString(truncateWidth(fmt.Sprintf("capability: %s", cap), maxCols) + "\n")
		line, _, rerr := t.readPlainLine()
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return 2, rerr
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes", "1":
			return finish(0)
		case "a", "2":
			return finish(1)
		default:
			return finish(2)
		}
	}

	restore := t.beginInteractive()
	defer restore()
	rs := NewRenderState(t)
	defer rs.Clear()

	options := []string{
		i18n.T(lang, "approval_once"),
		i18n.T(lang, "approval_session"),
		i18n.T(lang, "approval_deny"),
	}
	if cap == permissions.CapMCP {
		options[1] = "2. Allow only this MCP tool for this session"
		if lang == "zh-CN" {
			options[1] = "2. 本会话仅允许此 MCP 工具"
		}
		if lang == "zh-TW" {
			options[1] = "2. 本工作階段僅允許此 MCP 工具"
		}
	}
	choices := []int{0, 1, 2}
	if remember {
		options = append(options, i18n.T(lang, "approval_always"))
		choices = append(choices, 4)
	}
	cursor := 0
	if required {
		options = []string{i18n.T(lang, "unsandboxed_once"), i18n.T(lang, "unsandboxed_deny")}
		choices = []int{5, 2}
		if mode == RequireUnsandboxedWithSession {
			options = []string{options[0], i18n.T(lang, "unsandboxed_session"), options[1]}
			choices = []int{5, 6, 2}
		}
		cursor = len(options) - 1
	}
	if onceOnly {
		cursor = 2
	}
	// The window starts as the popup first renders; only an unsandboxed approval,
	// the one a stray key could talk into running a command outside the sandbox,
	// is guarded.
	now := t.clock()
	openedAt := now()
	inGrace := func() bool { return required && now().Sub(openedAt) < approvalGrace }
	for {
		var lines []string
		lines = append(lines, wrapText(i18n.T(lang, "approval_title", toolName), maxCols)...)
		capLine := truncateWidth(fmt.Sprintf("capability: %s", cap), maxCols)
		lines = append(lines, t.colorize("33", capLine))
		if d := strings.TrimSpace(detail); d != "" {
			detailMax := maxCols - 2
			if detailMax < 1 {
				detailMax = 1
			}
			wrapped := wrapText(d, detailMax)
			if !unsandboxed && !onceOnly && len(wrapped) > 3 {
				wrapped = wrapped[:3]
				if detailMax > 1 {
					wrapped[2] = truncateWidth(wrapped[2]+"…", detailMax)
				}
			}
			for _, dl := range wrapped {
				lines = append(lines, truncateWidth("  "+dl, maxCols))
			}
		}
		for i, opt := range options {
			if onceOnly && i == 1 {
				continue
			}
			marker := "  "
			if i == cursor {
				marker = "› "
			}
			plain := truncateWidth(marker+opt, maxCols)
			if i == cursor {
				plain = t.colorize("7", plain)
			}
			lines = append(lines, plain)
		}
		if unsandboxed && !required {
			for _, line := range wrapText(i18n.T(lang, "approval_unsandboxed"), maxCols) {
				lines = append(lines, t.colorize("33", line))
			}
		}
		if rerr := rs.RenderWithCursor(lines, len(lines)-1, 0); rerr != nil {
			return 2, rerr
		}

		ke, kerr := t.ReadKeyContext(ctx)
		if kerr != nil {
			_ = rs.Clear()
			if ctx.Err() != nil && errors.Is(kerr, ctx.Err()) {
				return 2, kerr
			}
			if errors.Is(kerr, io.EOF) {
				return finish(2)
			}
			return 2, kerr
		}
		if onceOnly {
			if ke.Kind == KeyRune && (ke.Rune == '2' || ke.Rune == 'a' || ke.Rune == 'A') {
				continue
			}
			if ke.Kind == KeyUp || ke.Kind == KeyDown {
				cursor = 2 - cursor
				continue
			}
		}
		switch ke.Kind {
		case KeyEsc, KeyCtrlC, KeyCtrlD:
			_ = rs.Clear()
			return finish(2)
		case KeyUp:
			cursor = (cursor + len(options) - 1) % len(options)
		case KeyDown:
			cursor = (cursor + 1) % len(options)
		case KeyEnter:
			if inGrace() {
				continue
			}
			_ = rs.Clear()
			return finish(choices[cursor])
		case KeyRune:
			if required {
				switch ke.Rune {
				case '3', 'n', 'N':
					_ = rs.Clear()
					return finish(2)
				case '5', '6':
					if inGrace() {
						continue
					}
					if ke.Rune == '5' || mode == RequireUnsandboxedWithSession {
						_ = rs.Clear()
						return finish(int(ke.Rune - '0'))
					}
				}
				continue
			}
			switch ke.Rune {
			case 'y', 'Y':
				cursor = 0
			case 'a', 'A':
				cursor = 1
			case 'n', 'N':
				cursor = 2
			case '1':
				_ = rs.Clear()
				return finish(0)
			case '2':
				_ = rs.Clear()
				return finish(1)
			case '3':
				_ = rs.Clear()
				return finish(2)
			case '4':
				if remember {
					_ = rs.Clear()
					return finish(4)
				}
			case '5':
				if unsandboxed {
					_ = rs.Clear()
					return finish(5)
				}
			}
		}
	}
}

type askItemKind int

const (
	askOption askItemKind = iota
	askSubmit
	askCustom
)

type askItem struct {
	kind      askItemKind
	optionIdx int
	label     string
}

func (t *Terminal) AskQuestion(req tools.QuestionRequest, lang string) (tools.QuestionResponse, error) {
	return t.AskQuestionContext(context.Background(), req, lang)
}

// AskQuestionContext presents an interactive question prompt that aborts cleanly with ctx.Err() if ctx cancels.
func (t *Terminal) AskQuestionContext(ctx context.Context, req tools.QuestionRequest, lang string) (tools.QuestionResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cols, rows := t.Size()
	maxCols := cols - 1
	if maxCols < 1 {
		maxCols = 1
	}
	if !t.isInteractive() {
		var b strings.Builder
		for _, ql := range wrapText(req.Question, maxCols) {
			b.WriteString(ql + "\n")
		}
		for i, opt := range req.Options {
			b.WriteString(fmt.Sprintf("%d. %s\n", i+1, opt))
		}
		_ = t.writeString(b.String())
		line, _, rerr := t.readPlainLine()
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return tools.QuestionResponse{Canceled: true}, nil
			}
			return tools.QuestionResponse{}, rerr
		}
		line = strings.TrimSpace(line)
		if line == "" {
			if len(req.Options) > 0 {
				return tools.QuestionResponse{Selected: []string{req.Options[0]}}, nil
			}
			return tools.QuestionResponse{Canceled: true}, nil
		}
		if req.MultiSelect {
			var selected []string
			parts := strings.FieldsFunc(line, func(r rune) bool { return r == ',' || r == ' ' })
			for _, part := range parts {
				if n, perr := strconv.Atoi(part); perr == nil && n >= 1 && n <= len(req.Options) {
					selected = append(selected, req.Options[n-1])
					continue
				}
				for _, opt := range req.Options {
					if strings.EqualFold(opt, part) {
						selected = append(selected, opt)
					}
				}
			}
			if len(selected) > 0 {
				return tools.QuestionResponse{Selected: selected}, nil
			}
			return tools.QuestionResponse{Custom: line}, nil
		}
		if n, perr := strconv.Atoi(line); perr == nil && n >= 1 && n <= len(req.Options) {
			return tools.QuestionResponse{Selected: []string{req.Options[n-1]}}, nil
		}
		for _, opt := range req.Options {
			if strings.EqualFold(opt, line) {
				return tools.QuestionResponse{Selected: []string{opt}}, nil
			}
		}
		return tools.QuestionResponse{Custom: line}, nil
	}

	restore := t.beginInteractive()
	defer restore()
	rs := NewRenderState(t)
	defer rs.Clear()

	items := make([]askItem, 0, len(req.Options)+2)
	for i, opt := range req.Options {
		items = append(items, askItem{kind: askOption, optionIdx: i, label: opt})
	}
	if req.MultiSelect {
		items = append(items, askItem{kind: askSubmit, optionIdx: -1, label: i18n.T(lang, "question_submit")})
	}
	items = append(items, askItem{kind: askCustom, optionIdx: -1, label: i18n.T(lang, "question_custom")})

	checked := make([]bool, len(req.Options))
	cursor := 0
	selectedOptions := func() []string {
		var out []string
		for i, ok := range checked {
			if ok {
				out = append(out, req.Options[i])
			}
		}
		return out
	}

	for {
		lines := wrapText(req.Question, maxCols)
		maxVisible := len(items)
		if rows > 0 {
			availRows := rows - 1 - len(lines)
			if availRows < 3 {
				availRows = 3
			}
			if maxVisible > availRows {
				maxVisible = availRows
			}
		}
		start := 0
		if cursor >= maxVisible {
			start = cursor - maxVisible + 1
		}
		end := start + maxVisible
		if end > len(items) {
			end = len(items)
		}
		for i := start; i < end; i++ {
			it := items[i]
			marker := "  "
			if i == cursor {
				marker = "› "
			}
			prefix := marker
			if req.MultiSelect && it.kind == askOption {
				if checked[it.optionIdx] {
					prefix += "[x] "
				} else {
					prefix += "[ ] "
				}
			}
			plain := truncateWidth(prefix+it.label, maxCols)
			if i == cursor {
				plain = t.colorize("7", plain)
			}
			lines = append(lines, plain)
		}
		if rerr := rs.RenderWithCursor(lines, len(lines)-1, 0); rerr != nil {
			return tools.QuestionResponse{}, rerr
		}

		ke, kerr := t.ReadKeyContext(ctx)
		if kerr != nil || ke.Kind == KeyEsc || ke.Kind == KeyCtrlC || ke.Kind == KeyCtrlD {
			checked, cursor = nil, 0
			_ = rs.Clear()
			if ctx.Err() != nil && errors.Is(kerr, ctx.Err()) {
				return tools.QuestionResponse{Canceled: true}, kerr
			}
			if errors.Is(kerr, io.EOF) {
				kerr = nil
			}
			return tools.QuestionResponse{Canceled: true}, kerr
		}
		switch ke.Kind {
		case KeyUp:
			cursor--
			if cursor < 0 {
				cursor = len(items) - 1
			}
		case KeyDown:
			cursor++
			if cursor >= len(items) {
				cursor = 0
			}
		case KeySpace:
			if req.MultiSelect && len(items) > 0 && cursor >= 0 && cursor < len(items) {
				it := items[cursor]
				if it.kind == askOption {
					checked[it.optionIdx] = !checked[it.optionIdx]
				}
			}
		case KeyEnter:
			if len(items) == 0 {
				_ = rs.Clear()
				return tools.QuestionResponse{Canceled: true}, nil
			}
			it := items[cursor]
			switch it.kind {
			case askCustom:
				_ = rs.Clear()
				input, canceled, rerr := t.ReadLineContext(ctx, i18n.T(lang, "custom_input_prompt"), "", false)
				if rerr != nil {
					return tools.QuestionResponse{}, rerr
				}
				if canceled {
					return tools.QuestionResponse{Canceled: true}, nil
				}
				return tools.QuestionResponse{Custom: input}, nil
			case askSubmit:
				_ = rs.Clear()
				return tools.QuestionResponse{Selected: selectedOptions()}, nil
			case askOption:
				_ = rs.Clear()
				if req.MultiSelect {
					if sel := selectedOptions(); len(sel) > 0 {
						return tools.QuestionResponse{Selected: sel}, nil
					}
				}
				return tools.QuestionResponse{Selected: []string{req.Options[it.optionIdx]}}, nil
			}
		}
	}
}

func (t *Terminal) ReadLine(label, defaultVal string, secret bool) (string, bool, error) {
	return t.ReadLineContext(context.Background(), label, defaultVal, secret)
}

// ReadLineContext reads one line interactively and aborts cleanly with ctx.Err() if ctx cancels.
func (t *Terminal) ReadLineContext(ctx context.Context, label, defaultVal string, secret bool) (string, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !t.isInteractive() {
		if label != "" {
			_ = t.writeString(label)
		}
		line, _, rerr := t.readPlainLine()
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return "", true, nil
			}
			return "", false, rerr
		}
		if line == "\x03" {
			return "", true, nil
		}
		if line == "" && defaultVal != "" {
			return defaultVal, false, nil
		}
		return line, false, nil
	}

	restore := t.beginInteractive()
	defer restore()
	rs := NewRenderState(t)
	defer rs.Clear()

	buf := []rune{}
	cursor := 0
	for {
		lineText, cursorCol := t.buildInputLine(label, buf, cursor, secret)
		if rerr := rs.RenderWithCursor([]string{lineText}, 0, cursorCol); rerr != nil {
			return "", false, rerr
		}
		ke, kerr := t.ReadKeyContext(ctx)
		if kerr != nil || ke.Kind == KeyEsc || ke.Kind == KeyCtrlC || (ke.Kind == KeyCtrlD && len(buf) == 0) {
			buf, cursor = nil, 0
			_ = rs.Clear()
			if ctx.Err() != nil && errors.Is(kerr, ctx.Err()) {
				return "", true, kerr
			}
			if kerr != nil && !errors.Is(kerr, io.EOF) {
				return "", false, kerr
			}
			return "", true, nil
		}
		switch ke.Kind {
		case KeyCtrlD:
			if cursor < len(buf) {
				buf = append(buf[:cursor], buf[cursor+1:]...)
			}
		case KeyEnter:
			val := string(buf)
			if val == "" && defaultVal != "" {
				val = defaultVal
			}
			_ = rs.Clear()
			outLabel := label
			if t.Color() {
				outLabel = "\x1b[1;36m" + label + "\x1b[0m"
			}
			out := outLabel
			if !secret {
				out += val
			}
			if werr := t.writeString(out + "\n"); werr != nil {
				return val, false, werr
			}
			return val, false, nil
		default:
			buf, cursor, _, _ = applyLineEdit(buf, cursor, ke)
		}
	}
}
