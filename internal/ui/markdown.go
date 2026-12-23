package ui

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

type markdown struct {
	clean         bool
	marker        string
	tableLines    []logicalLine
	pending       strings.Builder
	table         [][]string
	lang, label   string
	fence         bool
	heading, tone int
}

var tokens = regexp.MustCompile(`//.*|#[^\n]*|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[0-9]+(?:\.[0-9]+)?|[A-Za-z_][A-Za-z_0-9]*`)

func highlight(s, lang string, color bool) string {
	if !color {
		return s
	}
	if lang == "diff" {
		i := 12
		if len(s) > 0 {
			switch s[0] {
			case '+':
				i = 7
			case '-':
				i = 9
			case '@':
				i = 4
			}
		}
		return paint(s, i, color)
	}
	hash := strings.Contains(" py python bash sh toml shell ", " "+lang+" ")
	var b strings.Builder
	pos := 0
	for _, m := range tokens.FindAllStringIndex(s, -1) {
		b.WriteString(s[pos:m[0]])
		pos = m[1]
		v := s[m[0]:pos]
		i := 12
		switch {
		case hash && v[0] == '#' || !hash && strings.HasPrefix(v, "//"):
			i = 1
		case v[0] == '"' || v[0] == '\'':
			i = 7
		case v[0] >= '0' && v[0] <= '9':
			i = 8
		case strings.Contains(" fn let mut use pub impl struct enum match if else while for in loop break continue return as mod const static async await move true false null nil func var type package import go defer range switch case default interface chan map select err def class from and or not is with try except pass lambda None True False self yield elif export function new this extends throw catch of echo then fi do done esac local set source printf exit readonly declare ", " "+v+" "):
			i = 10
		case strings.HasPrefix(s[pos:], "("):
			i = 11
		case v[0] >= 'A' && v[0] <= 'Z' || strings.Contains(" usize i32 u64 int string bool number ", " "+v+" "):
			i = 4
		}
		b.WriteString(paint(v, i, color))
	}
	return b.String() + s[pos:]
}
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}
func (m *markdown) push(s string, finish bool, w int, d string, color bool) string {
	if m.clean && d != "plain" {
		return m.cleanPush(s, finish, w, color)
	}
	s = cleanText(s)
	if d == "plain" {
		return s
	}
	var b strings.Builder
	for len(s) > 0 {
		part, rest, end := strings.Cut(s, "\n")
		s = rest
		m.pending.WriteString(part)
		if end {
			m.line(&b, m.pending.String(), w, d, color)
			m.pending.Reset()
		}
	}
	if finish {
		if m.pending.Len() > 0 {
			m.line(&b, m.pending.String(), w, d, color)
			m.pending.Reset()
		}
		m.flush(&b, w, d, color)
		if m.fence {
			m.line(&b, "~~~", w, d, color)
		}
		m.tone = 0
	}
	return b.String()
}
func (m *markdown) flush(b *strings.Builder, w int, d string, color bool) {
	rows := m.table
	m.table = nil
	if len(rows) == 0 {
		return
	}
	valid := len(rows) > 1
	if valid {
		for _, v := range rows[1] {
			v = strings.Trim(v, ":")
			if v == "" || strings.Trim(v, "-") != "" {
				valid = false
			}
		}
	}
	if !valid {
		for _, row := range rows {
			fmt.Fprintf(b, "|%s|\n", strings.Join(row, " | "))
		}
		return
	}
	n := 0
	for _, row := range rows {
		n = max(n, len(row))
	}
	sizes := make([]int, n)
	right := make([]bool, n)
	for i, row := range rows {
		for j, v := range row {
			if i == 1 {
				right[j] = strings.HasSuffix(v, ":")
			} else {
				sizes[j] = max(sizes[j], cells(v))
			}
		}
	}
	total := 3*n + 1
	var bars []string
	for _, size := range sizes {
		total += size
		bars = append(bars, strings.Repeat("─", size+2))
	}
	border := func(a, x, z string) {
		if total <= w && d == "rich" {
			b.WriteString(paint(a+strings.Join(bars, x)+z+"\n", 0, color))
		}
	}
	border("╭", "┬", "╮")
	for i, row := range rows {
		if i == 1 {
			border("├", "┼", "┤")
			continue
		}
		if total > w {
			if i > 1 {
				for j, v := range row {
					k := "?"
					if j < len(rows[0]) {
						k = rows[0][j]
					}
					fmt.Fprintf(b, "%s: %s\n", k, v)
				}
			}
			continue
		}
		if d == "compact" {
			b.WriteString(strings.Join(row, " | ") + "\n")
			continue
		}
		bar := paint("│", 0, color)
		b.WriteString(bar)
		for j, size := range sizes {
			v := ""
			if j < len(row) {
				v = row[j]
			}
			pad := strings.Repeat(" ", size-cells(v))
			if _, err := strconv.ParseFloat(v, 64); err == nil || right[j] {
				v = pad + v
			} else {
				v += pad
			}
			b.WriteString(" " + v + " " + bar)
		}
		b.WriteByte('\n')
	}
	border("╰", "┴", "╯")
}
func (m *markdown) line(b *strings.Builder, s string, w int, d string, color bool) {
	s = strings.ReplaceAll(s, "\t", "    ")
	line := strings.TrimSpace(s)
	rich := d == "rich"
	if !m.fence && len(line) > 1 && line[0] == '|' && line[len(line)-1] == '|' {
		row := strings.Split(line[1:len(line)-1], "|")
		for j := range row {
			row[j] = strings.TrimSpace(row[j])
		}
		m.table = append(m.table, row)
		return
	}
	m.flush(b, w, d, color)
	switch {
	case strings.HasPrefix(line, "```") || line == "~~~":
		m.fence = !m.fence
		m.lang = ""
		tag := strings.TrimSpace(line[3:])
		if fields := strings.Fields(tag); len(fields) > 0 {
			m.lang = strings.ToLower(fields[0])
		}
		if !rich {
			b.WriteString(s)
		} else if m.fence {
			tag = fit(tag, w-6)
			b.WriteString(paint("╭─ "+tag+" "+strings.Repeat("─", w-5-cells(tag))+"╮", 4, color))
		} else {
			b.WriteString(paint("╰"+strings.Repeat("─", w-2)+"╯", 0, color))
		}
	case m.fence:
		if !rich {
			b.WriteString(s)
			break
		}
		bar := paint("│", 0, color)
		for {
			v := fit(s, w-4)
			b.WriteString(bar + " " + highlight(v, m.lang, color) + strings.Repeat(" ", w-4-cells(v)) + " " + bar)
			s = s[len(v):]
			if s == "" {
				break
			}
			b.WriteByte('\n')
		}
	case strings.HasPrefix(s, ">"):
		q := strings.TrimSpace(s[1:])
		if strings.HasPrefix(q, "[!") {
			tag, body, ok := strings.Cut(q[2:], "]")
			tone := map[string]int{"NOTE": 4, "TIP": 7, "IMPORTANT": 10, "WARNING": 8, "CAUTION": 9}[tag]
			if ok && tone > 0 {
				m.label = tag
				m.tone = tone
				q = strings.TrimSpace(body)
				if q == "" {
					return
				}
			}
		}
		if m.tone == 0 {
			b.WriteString(paint("│ "+q, 1, color))
		} else {
			label := m.label
			if rich {
				label = fmt.Sprintf("│  %-10s", label)
			} else if label != "" {
				label += ": "
			}
			b.WriteString(paint(label, m.tone, color) + q)
			m.label = ""
		}
	default:
		m.tone = 0
		h := len(s) - len(strings.TrimLeft(s, "#"))
		if h > 0 && h <= 6 && len(s) > h && s[h] == ' ' {
			title := s[h+1:]
			prefix := ""
			tone := 12
			switch h {
			case 1:
				prefix = "◆  "
				tone = 2
			case 2:
				m.heading++
				if len(title) == 0 || title[0] < '0' || title[0] > '9' {
					prefix = fmt.Sprintf("%02d   ", m.heading)
				}
				tone = 4
			case 3:
				prefix = "── "
				tone = 3
			}
			if !rich {
				prefix = ""
			}
			v := paint(prefix+title, tone, color)
			if color {
				v = "\033[1m" + v + "\033[0m"
			}
			b.WriteString(v)
			if rich && h == 1 {
				b.WriteString(paint("\n"+strings.Repeat("─", w), 0, color))
			}
		} else if line == "---" {
			b.WriteString(paint(strings.Repeat("─", w), 0, color))
		} else if !rich && line == "" {
			return
		} else {
			if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
				indent := len(s) - len(strings.TrimLeft(s, " "))
				prefix := "• "
				if indent > 0 {
					prefix = strings.Repeat(" ", indent) + "├─ "
				}
				s = prefix + line[2:]
			}
			for i, part := range strings.Split(s, "`") {
				if i%2 == 1 {
					v := paint(" "+part+" ", 11, color)
					if color {
						v = "\033[48;5;236m" + v + "\033[0m"
					}
					b.WriteString(v)
				} else {
					for j, v := range strings.Split(part, "**") {
						if color && j%2 == 1 {
							v = "\033[1m" + v + "\033[0m"
						}
						b.WriteString(v)
					}
				}
			}
		}
	}
	b.WriteByte('\n')
}
