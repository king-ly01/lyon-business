package ui

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

type markdown struct {
	marker     string
	tableLines []logicalLine
	pending    strings.Builder
	lang       string
	fence      bool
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
