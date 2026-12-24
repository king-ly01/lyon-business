package ui

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

type markdown struct {
	marker           string
	tableLines       []logicalLine
	pending          strings.Builder
	lang             string
	fence            bool
	reflow           bool // preserve logical prose in the alternate-screen transcript
	childIndent, col int
}

func digit(c byte) bool      { return '0' <= c && c <= '9' }
func identStart(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// Return the end of the next token starting at i, or i for punctuation.
func tokenEnd(s string, i int) int {
	c := s[i]
	j := i + 1
	switch {
	case c == '#' || c == '/' && j < len(s) && s[j] == '/':
		return len(s)
	case c == '"' || c == '\'':
		for ; j < len(s); j++ {
			if s[j] == c {
				return j + 1
			}
			if s[j] == '\\' {
				j++
			}
		}
		return i
	case digit(c):
		for j < len(s) && digit(s[j]) {
			j++
		}
		if j+1 < len(s) && s[j] == '.' && digit(s[j+1]) {
			j++
			for j < len(s) && digit(s[j]) {
				j++
			}
		}
	case identStart(c):
		for j < len(s) && (identStart(s[j]) || digit(s[j])) {
			j++
		}
	default:
		return i
	}
	return j
}

func highlight(s, lang string, style colorStyle) string {
	if style < 0 {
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
		return style.paint(s, i)
	}
	hash := strings.Contains(" py python bash sh toml shell ", " "+lang+" ")
	var b strings.Builder
	b.Grow(len(s) + 48)
	pos := 0
	for start := 0; start < len(s); {
		end := tokenEnd(s, start)
		if end == start {
			start++
			continue
		}
		b.WriteString(s[pos:start])
		pos = end
		v := s[start:end]
		start = end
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
		b.WriteString(paintCodes[i][style])
		b.WriteString(v)
		b.WriteString("\x1b[0m")
	}
	b.WriteString(s[pos:])
	return b.String()
}
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}
func (m *markdown) push(s string, finish bool, w int, density string, color bool) string {
	if density == "plain" {
		m.pending.WriteString(s)
		tail := m.pending.String()
		n := len(tail)
		if !finish {
			for n > 0 && !utf8.RuneStart(tail[n-1]) {
				n--
			}
			if n > 0 && !utf8.FullRuneInString(tail[n-1:]) {
				n--
			} else {
				n = len(tail)
			}
		}
		m.pending.Reset()
		m.pending.WriteString(tail[n:])
		return cleanText(tail[:n])
	}
	return m.cleanPush(s, finish, w, color)
}

// Commit only complete inline spans. Leave whitespace and the last grapheme
// pending so a later delta can extend them without rewriting scrollback.
func stablePrefix(s string, continued bool) int {
	if len(s) < 2 || !continued && strings.ContainsRune(" #>|-+~0123456789", rune(s[0])) || !continued && (strings.HasPrefix(s, "* ") || strings.HasPrefix(s, "``") || strings.HasPrefix(s, "***")) {
		return 0
	}
	safe := 0
	for i := 0; i < len(s); {
		if strings.ContainsRune("\r\t\x1b", rune(s[i])) {
			break
		}
		if s[i] == ' ' {
			safe = i
		}
		if s[i] == '`' || s[i] == '*' || s[i] == '[' {
			at := inlineSpan.FindStringIndex(s[i:])
			if at == nil || at[0] != 0 {
				return len(strings.TrimRight(s[:i], " "))
			}
			i += at[1]
			safe = i
			continue
		}
		if !utf8.FullRuneInString(s[i:]) {
			break
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		if unicode.IsControl(r) {
			break
		}
		i += n
		if strings.ContainsRune("。！？；，", r) {
			safe = i
		}
	}
	return len(strings.TrimRight(s[:safe], " "))
}

func (m *markdown) prose(b *strings.Builder, prefix, s string, w int, partial bool) {
	if s == "" {
		return
	}
	pad := min(2, max(0, w-2))
	if m.col == 0 {
		b.WriteString("  "[:pad])
		b.WriteString(prefix)
	}
	if prefix != "" {
		pad += DisplayWidth(prefix)
	}
	width := max(2, w-pad)
	if m.reflow && prefix == "" || w <= pad+1 || len(s)+m.col <= width || DisplayWidth(s)+m.col <= width {
		b.WriteString(s)
		if partial {
			m.col += DisplayWidth(s)
		}
		return
	}
	run, rows := visualFrom(s, width, m.col)
	for i, row := range rows {
		end := len(run)
		if i+1 < len(rows) {
			end = rows[i+1].at
		}
		piece := strings.TrimRight(run[row.at:end], " ")
		if i > 0 {
			b.WriteByte('\n')
			b.WriteString(strings.Repeat(" ", pad))
			b.WriteString(row.style)
		}
		b.WriteString(piece)
		if i+1 < len(rows) && rows[i+1].style != "" {
			if strings.HasPrefix(rows[i+1].style, "\x1b]") {
				b.WriteString(closeLink)
			}
			b.WriteString("\x1b[0m")
		}
		if partial {
			m.col = DisplayWidth(piece)
		}
	}
}
