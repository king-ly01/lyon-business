package ui

import (
	"regexp"
	"strings"
	"sync"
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

func tableDivider(s string) bool {
	s = strings.TrimSuffix(strings.TrimPrefix(s, ":"), ":")
	return len(s) >= 3 && strings.Trim(s, "-") == ""
}

func boldText(s string, color bool) string {
	if color {
		return "\x1b[1m" + strings.ReplaceAll(s, "\x1b[0m", "\x1b[0m\x1b[1m") + "\x1b[0m"
	}
	return s
}
func artRule(w int, lang string, style colorStyle) string {
	if lang != "" && DisplayWidth(lang)+8 <= w {
		return style.paint("─── ", 0) + style.paint(lang, 1) + style.paint(" ───", 0)
	}
	return style.paint("──────────────"[:3*min(14, max(0, w))], 0)
}
func artHR(w int, style colorStyle) string {
	return style.paint("──────"[:3*max(1, min(6, w-2))], 0)
}
func emitLine(b *strings.Builder, s string, lf bool) {
	b.WriteString(s)
	if lf {
		b.WriteByte('\n')
	}
}
func renderCleanInline(s string, color bool) string { return styledInline(s, renderStyle(color)) }
func styledInline(s string, style colorStyle) string {
	if !strings.ContainsAny(s, "`*[") {
		return s
	}
	if len(s) > 2 && s[0] == '`' && strings.IndexByte(s[1:], '`') == len(s)-2 {
		return style.paint(s[1:len(s)-1], 11)
	}
	if len(s) > 4 && strings.HasPrefix(s, "**") && strings.HasSuffix(s, "**") && !strings.ContainsAny(s[2:len(s)-2], "*`[") {
		return boldText(s[2:len(s)-2], style >= 0)
	}
	return inlineSpan.ReplaceAllStringFunc(s, func(v string) string {
		if v[0] == '[' {
			mid := strings.Index(v, "](")
			if mid > 1 && strings.HasSuffix(v, ")") {
				label := v[1:mid]
				u := v[mid+2 : len(v)-1]
				if style >= 0 {
					return "\x1b]8;;" + u + "\x1b\\\x1b[4m" + style.paint(label, 4) + "\x1b[0m\x1b]8;;\x1b\\"
				}
				return label
			}
		}
		if v[0] == '`' {
			return style.paint(v[1:len(v)-1], 11)
		}
		inner := v[2 : len(v)-2]
		if strings.ContainsAny(inner, "`[") {
			inner = styledInline(inner, style)
		}
		return boldText(inner, style >= 0)
	})
}

// One flat scratch slice for the whole table. Don't retain input strings
// or oversized backing stores between independent renders.
var tableScratch = sync.Pool{New: func() any { p := make([]string, 0, 32); return &p }}

func tableCells(out []string, s string) ([]string, bool) {
	s = strings.TrimSpace(s)
	if len(s) < 2 || s[0] != '|' || s[len(s)-1] != '|' {
		return out, false
	}
	body := s[1 : len(s)-1]
	start := 0
	code := false
	var escaped strings.Builder
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '`':
			code = !code
		case '\\':
			if !code && i+1 < len(body) && body[i+1] == '|' {
				escaped.WriteString(body[start:i])
				escaped.WriteByte('|')
				i++
				start = i + 1
			}
		case '|':
			if !code {
				cell := body[start:i]
				if escaped.Len() > 0 {
					escaped.WriteString(cell)
					cell = escaped.String()
					escaped.Reset()
				}
				out = append(out, strings.TrimSpace(cell))
				start = i + 1
			}
		}
	}
	last := body[start:]
	if escaped.Len() > 0 {
		escaped.WriteString(last)
		last = escaped.String()
	}
	return append(out, strings.TrimSpace(last)), !code
}

func (m *markdown) cleanTable(b *strings.Builder, w int, style colorStyle) {
	lines := m.tableLines
	if len(lines) == 0 {
		return
	}
	defer func() {
		clear(lines)
		m.tableLines = lines[:0]
		if cap(lines) > 128 {
			m.tableLines = nil
		}
	}()
	scratch := tableScratch.Get().(*[]string)
	flat := *scratch
	defer func() {
		if cap(flat) <= 1024 {
			clear(flat)
			*scratch = flat[:0]
			tableScratch.Put(scratch)
		}
	}()

	valid := len(lines) >= 2
	n := 0
	for i, l := range lines {
		start := len(flat)
		var ok bool
		flat, ok = tableCells(flat, l.text)
		if i == 0 {
			n = len(flat)
		}
		if !ok || len(flat)-start != n {
			valid = false
			break
		}
		if i == 1 {
			for _, c := range flat[start:] {
				valid = valid && tableDivider(c)
			}
		}
	}
	if !valid {
		for _, l := range lines {
			emitLine(b, styledInline(l.text, style), l.lf)
		}
		return
	}
	rowAt := func(i int) []string { return flat[i*n : (i+1)*n] }
	right := make([]bool, n)
	for j, c := range rowAt(1) {
		right[j] = strings.HasSuffix(c, ":")
	}
	colWidths := make([]int, n)
	for i := range lines {
		row := rowAt(i)
		if i == 1 {
			continue
		}
		for j, cell := range row {
			row[j] = styledInline(cell, style)
			colWidths[j] = max(colWidths[j], DisplayWidth(row[j]))
		}
	}
	totalW := (n - 1) * 2
	for _, cw := range colWidths {
		totalW += cw
	}
	if len(lines) > 2 && w > 0 && (w < 60 || totalW > w-2) {
		for i := range lines[2:] {
			row := rowAt(i + 2)
			if i > 0 {
				b.WriteByte('\n')
			}
			for j, cell := range row {
				line := rowAt(0)[j] + ":"
				if cell != "" {
					line += " " + cell
				}
				emitLine(b, line, j+1 < n || lines[i+2].lf)
			}
		}
		return
	}
	for i := range lines {
		row := rowAt(i)
		if i == 1 {
			ruleLen := totalW
			ruleLen = max(ruleLen, 14)
			ruleLen = min(ruleLen, max(1, w-1))
			emitLine(b, style.paint(strings.Repeat("─", ruleLen), 0), lines[i].lf)
			continue
		}
		trailing := 0
		for j, cell := range row {
			if j > 0 {
				trailing += 2
			}
			padding := colWidths[j] - DisplayWidth(cell)
			if i == 0 && cell != "" {
				cell = boldText(cell, style >= 0)
			}
			if right[j] {
				trailing += padding
			}
			if cell != "" {
				b.WriteString(strings.Repeat(" ", trailing))
				trailing = 0
				b.WriteString(cell)
			}
			if !right[j] && j+1 < n {
				trailing += padding
			}
		}
		if lines[i].lf {
			b.WriteByte('\n')
		}
	}
}
func displayText(s string) string {
	s = expandTabs(cleanText(StripANSI(s)))
	if !strings.Contains(s, " \n") {
		return strings.TrimRight(s, " ")
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " ")
	}
	return strings.Join(lines, "\n")
}
func (m *markdown) cleanLine(b *strings.Builder, s string, lf bool, w int, style colorStyle) {
	s = displayText(s)
	if m.col > 0 {
		m.prose(b, "", styledInline(s, style), w, false)
		if lf {
			b.WriteByte('\n')
		}
		m.col = 0
		return
	}
	v := strings.TrimSpace(s)
	if !m.fence && len(v) >= 2 && v[0] == '|' && v[len(v)-1] == '|' {
		m.tableLines = append(m.tableLines, logicalLine{s, lf})
		return
	}
	m.cleanTable(b, w, style)
	f, info := fenceParts(s)
	margin := !m.fence && f == ""
	var prefix string
	switch {
	case m.fence && closes(m.marker, f, info):
		m.fence = false
		s = artRule(w, "", style)
	case m.fence:
		s = highlight(s, m.lang, style)
	case f != "":
		m.marker = f
		m.fence = true
		m.lang = ""
		if fields := strings.Fields(info); len(fields) > 0 {
			m.lang = fields[0]
		}
		s = artRule(w, m.lang, style)
	case strings.HasPrefix(s, ">"):
		body := strings.TrimPrefix(s[1:], " ")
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
				s = boldText(style.paint(tag, alertColor), style >= 0)
				if rest != "" {
					s += " " + styledInline(rest, style)
				}
				break
			}
		}
		if strings.Contains(body, "`") || strings.Contains(body, "**") || strings.Contains(body, "[") {
			s = styledInline(body, style)
		} else {
			s = style.paint(body, 1)
		}
	case v == "---" || v == "***":
		s = artHR(w, style)
	default:
		h := len(s) - len(strings.TrimLeft(s, "#"))
		heading := h > 0 && h <= 6 && len(s) > h && s[h] == ' '
		if heading {
			s = s[h+1:]
		}
		if !heading {
			indent := len(s) - len(strings.TrimLeft(s, " "))
			body := s[indent:]
			if strings.HasPrefix(body, "- ") || strings.HasPrefix(body, "* ") || strings.HasPrefix(body, "+ ") {
				bullet := "• "
				if indent > 0 {
					if indent > 4 || (m.childIndent > 0 && indent > m.childIndent) {
						bullet = "◦ "
						indent = 6
					} else {
						m.childIndent = indent
						indent = 4
					}
				} else {
					m.childIndent = 0
				}
				prefix = strings.Repeat(" ", indent) + style.paint(bullet, 1)
				s = styledInline(strings.TrimLeft(body[2:], " "), style)
				break
			}
			if dot := strings.Index(body, ". "); dot > 0 && dot <= 3 && strings.Trim(body[:dot], "0123456789") == "" {
				m.childIndent = 0
				prefix = s[:indent] + style.paint(body[:dot+2], 1)
				s = styledInline(strings.TrimLeft(body[dot+2:], " "), style)
				break
			}
		}
		s = styledInline(s, style)
		if heading {
			paletteIdx := 4
			switch h {
			case 1:
				paletteIdx = 2
			case 3:
				paletteIdx = 3
			}
			s = boldText(style.paint(s, paletteIdx), style >= 0)
		}
	}
	if margin && s != "" {
		m.prose(b, prefix, s, w, false)
		s = ""
	}
	emitLine(b, s, lf)
	if lf {
		m.col = 0
	}
}
func (m *markdown) cleanPush(s string, finish bool, w int, color bool) string {
	style := renderStyle(color)
	var b strings.Builder
	if len(s) > 128 && strings.Contains(s, "\n") {
		b.Grow(min(4*len(s), 65536))
	}
	for s != "" {
		part, rest, lf := strings.Cut(s, "\n")
		if lf && m.pending.Len() == 0 {
			m.cleanLine(&b, part, true, w, style)
			s = rest
			continue
		}
		m.pending.WriteString(part)
		if lf {
			m.cleanLine(&b, m.pending.String(), true, w, style)
			m.pending.Reset()
		}
		s = rest
	}
	if !finish && !m.fence && len(m.tableLines) == 0 {
		line := m.pending.String()
		if n := stablePrefix(line, m.col > 0); n > 0 {
			m.prose(&b, "", styledInline(displayText(line[:n]), style), w, true)
			m.pending.Reset()
			m.pending.WriteString(line[n:])
		}
	}
	if finish {
		defer func() { m.col, m.childIndent = 0, 0 }()
		if m.pending.Len() > 0 {
			m.cleanLine(&b, m.pending.String(), false, w, style)
			m.pending.Reset()
		}
		m.cleanTable(&b, w, style)
		if m.fence {
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			emitLine(&b, artRule(w, "", style), true)
			m.fence = false
		}
	}
	return b.String()
}
