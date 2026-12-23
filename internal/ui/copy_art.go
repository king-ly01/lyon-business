package ui

import (
	"regexp"
	"strings"
)

type logicalLine struct {
	text string
	lf   bool
}

// Fence delimiters may be indented by up to three spaces. A shorter or
// differently marked fence in the payload is literal code.
func fenceParts(s string) (marker, info string) {
	s = strings.TrimSuffix(s, "\r")
	v := strings.TrimLeft(s, " ")
	if len(s)-len(v) > 3 || len(v) < 3 || (v[0] != '`' && v[0] != '~') {
		return
	}
	n := 1
	for n < len(v) && v[n] == v[0] {
		n++
	}
	if n < 3 {
		return
	}
	info = strings.TrimSpace(v[n:])
	if v[0] == '`' && strings.Contains(info, "`") {
		return "", ""
	}
	return v[:n], info
}
func closes(marker, next, info string) bool { return info == "" && strings.HasPrefix(next, marker) }

func LastCodeBlock(answer string) (string, bool) {
	var marker, last string
	start := 0
	ok := false
	for at := 0; at < len(answer); {
		line, _, lf := strings.Cut(answer[at:], "\n")
		next := at + len(line)
		if lf {
			next++
		}
		f, info := fenceParts(line)
		if marker == "" && f != "" {
			marker = f
			start = next
		} else if marker != "" && closes(marker, f, info) {
			last = answer[start:at]
			if strings.HasSuffix(last, "\r\n") {
				last = strings.TrimSuffix(last, "\r\n")
			} else {
				last = strings.TrimSuffix(last, "\n")
			}
			ok = true
			marker = ""
		}
		at = next
	}
	return last, ok && marker == ""
}

var inlineSpan = regexp.MustCompile("`[^`]+`|\\*\\*[^*]+\\*\\*|\\[[^\\]\\r\\n]+\\]\\((?:https?|file)://[^\\s\\)]+\\)")
var tableDivider = regexp.MustCompile(`^:?-{3,}:?$`)

func boldText(s string, color bool) string {
	if color {
		return "\x1b[1m" + s + "\x1b[0m"
	}
	return s
}
func artRule(w int, lang string, color bool) string {
	if lang != "" && cells(lang)+8 <= w {
		return paint("─── ", 0, color) + paint(lang, 1, color) + paint(" ───", 0, color)
	}
	return paint(fit("──────────────", w), 0, color)
}
func artHR(w int, color bool) string {
	n := w - 1
	if n > 60 {
		n = 60
	}
	if n < 3 {
		return ""
	}
	return paint(strings.Repeat("─", n), 0, color)
}
func emitLine(b *strings.Builder, s string, lf bool) {
	b.WriteString(s)
	if lf {
		b.WriteByte('\n')
	}
}
func renderCleanInline(s string, color bool) string {
	return inlineSpan.ReplaceAllStringFunc(s, func(v string) string {
		if v[0] == '[' {
			mid := strings.Index(v, "](")
			if mid > 1 && strings.HasSuffix(v, ")") {
				label := v[1:mid]
				u := v[mid+2 : len(v)-1]
				if color {
					return "\x1b]8;;" + u + "\x1b\\\x1b[4m" + paint(label, 4, true) + "\x1b[0m\x1b]8;;\x1b\\"
				}
				return label
			}
		}
		if v[0] == '`' {
			return paint(v[1:len(v)-1], 11, color)
		}
		inner := v[2 : len(v)-2]
		if strings.Contains(inner, "`") {
			var b strings.Builder
			for inner != "" {
				i := strings.IndexByte(inner, '`')
				if i < 0 {
					b.WriteString(boldText(inner, color))
					break
				}
				if i > 0 {
					b.WriteString(boldText(inner[:i], color))
				}
				rest := inner[i+1:]
				j := strings.IndexByte(rest, '`')
				if j <= 0 {
					b.WriteString(boldText("`", color))
					inner = rest
					continue
				}
				b.WriteString(boldText(paint(rest[:j], 11, color), color))
				inner = rest[j+1:]
			}
			return b.String()
		}
		return boldText(inner, color)
	})
}

func tableCells(s string) ([]string, bool) {
	s = strings.TrimSpace(s)
	if len(s) < 2 || s[0] != '|' || s[len(s)-1] != '|' {
		return nil, false
	}
	body := s[1 : len(s)-1]
	var out []string
	var cur strings.Builder
	inCode := false
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c == '\\' && !inCode && i+1 < len(body) && body[i+1] == '|' {
			cur.WriteByte('|')
			i++
			continue
		}
		if c == '`' {
			inCode = !inCode
			cur.WriteByte(c)
			continue
		}
		if c == '|' && !inCode {
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	if inCode {
		return nil, false
	}
	out = append(out, strings.TrimSpace(cur.String()))
	return out, len(out) > 0
}

func (m *markdown) cleanTable(b *strings.Builder, w int, color bool) {
	lines := m.tableLines
	m.tableLines = nil
	if len(lines) == 0 {
		return
	}
	parsed := make([][]string, len(lines))
	valid := len(lines) >= 2
	n := 0
	for i, l := range lines {
		row, ok := tableCells(l.text)
		parsed[i] = row
		if i == 0 {
			n = len(row)
		}
		valid = valid && ok && len(row) == n && n > 0
		if i == 1 && ok {
			for _, c := range row {
				valid = valid && tableDivider.MatchString(c)
			}
		}
	}
	if !valid {
		for _, l := range lines {
			emitLine(b, renderCleanInline(l.text, color), l.lf)
		}
		return
	}
	right := make([]bool, n)
	for j, c := range parsed[1] {
		right[j] = strings.HasSuffix(c, ":")
	}
	colWidths := make([]int, n)
	for i, row := range parsed {
		if i == 1 {
			continue
		}
		for j, cell := range row {
			if cw := DisplayWidth(renderCleanInline(cell, false)); cw > colWidths[j] {
				colWidths[j] = cw
			}
		}
	}
	totalW := (n - 1) * 2
	for _, cw := range colWidths {
		totalW += cw
	}
	if n >= 2 && len(parsed) > 2 && w > 0 && (w < 60 || totalW > w-2) {
		for i, row := range parsed[2:] {
			if i > 0 {
				b.WriteByte('\n')
			}
			for j, cell := range row {
				line := renderCleanInline(parsed[0][j], color) + ":"
				if cell != "" {
					line += " " + renderCleanInline(cell, color)
				}
				wrapped, starts := visualRuns(line, w)
				start := 0
				for _, next := range starts[1:] {
					emitLine(b, strings.TrimRight(wrapped[start:next.at], " "), true)
					start = next.at
				}
				emitLine(b, strings.TrimRight(wrapped[start:], " "), j+1 < n || lines[i+2].lf)
			}
		}
		return
	}
	for i, row := range parsed {
		if i == 1 {
			ruleLen := totalW
			if ruleLen < 14 {
				ruleLen = 14
			}
			if w > 1 && ruleLen > w-1 {
				ruleLen = w - 1
			}
			emitLine(b, paint(strings.Repeat("─", ruleLen), 0, color), lines[i].lf)
			continue
		}
		var sb strings.Builder
		for j, cell := range row {
			if j > 0 {
				sb.WriteString("  ")
			}
			cw := DisplayWidth(renderCleanInline(cell, false))
			pad := colWidths[j] - cw
			if pad < 0 {
				pad = 0
			}
			formatted := renderCleanInline(cell, color)
			if i == 0 {
				formatted = boldText(formatted, color)
			}
			if right[j] {
				sb.WriteString(strings.Repeat(" ", pad))
				sb.WriteString(formatted)
			} else {
				sb.WriteString(formatted)
				if j+1 < n {
					sb.WriteString(strings.Repeat(" ", pad))
				}
			}
		}
		emitLine(b, strings.TrimRight(sb.String(), " "), lines[i].lf)
	}
}
func (m *markdown) cleanLine(b *strings.Builder, s string, lf bool, w int, color bool) {
	s = strings.TrimRight(cleanText(StripANSI(s)), " \t")
	v := strings.TrimSpace(s)
	if !m.fence && len(v) >= 2 && v[0] == '|' && v[len(v)-1] == '|' {
		m.tableLines = append(m.tableLines, logicalLine{s, lf})
		return
	}
	m.cleanTable(b, w, color)
	f, info := fenceParts(s)
	switch {
	case m.fence && closes(m.marker, f, info):
		m.fence = false
		s = artRule(w, "", color)
	case m.fence:
		s = highlight(s, m.lang, color)
	case f != "":
		m.marker = f
		m.fence = true
		m.lang = ""
		if fields := strings.Fields(info); len(fields) > 0 {
			m.lang = fields[0]
		}
		s = artRule(w, m.lang, color)
	case strings.HasPrefix(s, ">"):
		body := strings.TrimPrefix(s[1:], " ")
		bar := ""
		if color {
			bar = paint("▎ ", 1, true)
		}
		if strings.HasPrefix(body, "[!") {
			if end := strings.IndexByte(body, ']'); end > 2 {
				tag := body[2:end]
				rest := strings.TrimSpace(body[end+1:])
				alertColor := 4
				switch tag {
				case "TIP":
					alertColor = 7
				case "IMPORTANT":
					alertColor = 10
				case "WARNING":
					alertColor = 8
				case "CAUTION":
					alertColor = 9
				}
				if color {
					bar = paint("▎ ", alertColor, true)
				}
				s = bar + boldText(paint(tag, alertColor, color), color)
				if rest != "" {
					s += " " + renderCleanInline(rest, color)
				}
				break
			}
		}
		if strings.Contains(body, "`") || strings.Contains(body, "**") || strings.Contains(body, "[") {
			s = bar + renderCleanInline(body, color)
		} else {
			s = bar + paint(body, 1, color)
		}
	case v == "---":
		s = artHR(w, color)
	default:
		h := len(s) - len(strings.TrimLeft(s, "#"))
		heading := h > 0 && h <= 6 && len(s) > h && s[h] == ' '
		if heading {
			s = s[h+1:]
		}
		if !heading && color {
			indent := len(s) - len(strings.TrimLeft(s, " "))
			body := s[indent:]
			if strings.HasPrefix(body, "- ") || strings.HasPrefix(body, "* ") {
				bullet := "• "
				if indent > 0 {
					bullet = "◦ "
				}
				s = s[:indent] + paint(bullet, 1, true) + renderCleanInline(body[2:], true)
				break
			}
			if dot := strings.Index(body, ". "); dot > 0 && dot <= 3 {
				allDigits := true
				for i := 0; i < dot; i++ {
					if body[i] < '0' || body[i] > '9' {
						allDigits = false
						break
					}
				}
				if allDigits {
					s = s[:indent] + paint(body[:dot+2], 1, true) + renderCleanInline(body[dot+2:], true)
					break
				}
			}
		}
		s = renderCleanInline(s, color)
		if heading {
			paletteIdx := 4
			switch h {
			case 1:
				paletteIdx = 2
			case 3:
				paletteIdx = 3
			}
			s = boldText(paint(s, paletteIdx, color), color)
		}
	}
	emitLine(b, s, lf)
}
func (m *markdown) cleanPush(s string, finish bool, w int, color bool) string {
	var b strings.Builder
	for s != "" {
		part, rest, lf := strings.Cut(s, "\n")
		m.pending.WriteString(part)
		if lf {
			m.cleanLine(&b, m.pending.String(), true, w, color)
			m.pending.Reset()
		}
		s = rest
	}
	if finish {
		if m.pending.Len() > 0 {
			m.cleanLine(&b, m.pending.String(), false, w, color)
			m.pending.Reset()
		}
		m.cleanTable(&b, w, color)
		if m.fence {
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			emitLine(&b, artRule(w, "", color), true)
			m.fence = false
		}
	}
	return b.String()
}
