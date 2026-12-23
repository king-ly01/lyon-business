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

var inlineSpan = regexp.MustCompile("`[^`]+`|\\*\\*[^*]+\\*\\*")
var tableDivider = regexp.MustCompile(`^:?-{3,}:?$`)

func boldText(s string, color bool) string {
	if color {
		return "\x1b[1m" + s + "\x1b[0m"
	}
	return s
}
func artRule(w int, lang string, color bool) string {
	s := "──────────────"
	if lang != "" && cells(lang)+8 <= w {
		s = "─── " + lang + " ───"
	}
	return paint(fit(s, w), 4, color)
}
func emitLine(b *strings.Builder, s string, lf bool) {
	b.WriteString(s)
	if lf {
		b.WriteByte('\n')
	}
}
func tableCells(s string) []string {
	s = strings.TrimSpace(s)
	row := strings.Split(s[1:len(s)-1], "|")
	for i := range row {
		row[i] = strings.TrimSpace(row[i])
	}
	return row
}
func (m *markdown) cleanTable(b *strings.Builder, w int, color bool) {
	lines := m.tableLines
	m.tableLines = nil
	if len(lines) == 0 {
		return
	}
	valid := len(lines) >= 2
	n := len(tableCells(lines[0].text))
	for i, l := range lines {
		row := tableCells(l.text)
		valid = valid && len(row) == n && !strings.Contains(l.text, `\|`)
		if i == 1 {
			for _, c := range row {
				valid = valid && tableDivider.MatchString(c)
			}
		}
	}
	for i, l := range lines {
		s := l.text
		if valid {
			s = strings.TrimSpace(strings.Join(tableCells(s), "  "))
			if i == 0 {
				s = boldText(s, color)
			} else if i == 1 {
				s = artRule(w, "", color)
			}
		}
		emitLine(b, s, l.lf)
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
		s = paint(strings.TrimPrefix(s[1:], " "), 3, color)
	case v == "---":
		s = artRule(w, "", color)
	default:
		h := len(s) - len(strings.TrimLeft(s, "#"))
		heading := h > 0 && h <= 6 && len(s) > h && s[h] == ' '
		if heading {
			s = s[h+1:]
		}
		s = inlineSpan.ReplaceAllStringFunc(s, func(v string) string {
			if v[0] == '`' {
				return paint(v[1:len(v)-1], 11, color)
			}
			return boldText(v[2:len(v)-2], color)
		})
		if heading {
			s = boldText(paint(s, 4, color), color)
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
