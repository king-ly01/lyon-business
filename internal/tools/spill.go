package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/store"
)

const spillDefaultLimit = 80
const maxSpillBytes = store.MaxToolOutputBytes

var anchorWord = regexp.MustCompile(`(?i)\b(error|fail(?:ed|ure)?|panic|traceback|assertion|exception|fatal)\b`)

// credentials blanks the value of a named credential. A quoted value goes whole, spaces
// and all, up to its closing quote or the end of the line; a bare one up to its first
// space or delimiter. After a name comes a scheme whole: `Authorization: Bearer x`,
// `Token x` and `Basic x` are the credential's prefix, not a word to leave behind while
// only the token after it is blanked.
var credentials = regexp.MustCompile(`(?i)(\b(?:bearer|basic)[ \t]+|(?:token|api[-_ ]?key|secret(?:_access_key)?|password|passwd|authorization)["']?[ \t]*[:=][ \t]*(?:(?:bearer|basic|token)[ \t]+)?)(?:"[^"\n]*"?|'[^'\n]*'?|[^\s,;}&]+)`)
var urlCredentials = regexp.MustCompile(`(://)[^/\s@]+@`)
var privateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|$)`)
var vendorKey = regexp.MustCompile(`\b(?:(?:sk-|gh[pousr]_|github_pat_|glpat-|xox[abprs]-)[a-zA-Z0-9_-]{8,}|` +
	`(?:AKIA|ASIA)[0-9A-Z]{16}\b|AIza[0-9A-Za-z_-]{35}\b|ya29\.[A-Za-z0-9_-]{16,}|hf_[A-Za-z0-9]{30,}|` +
	`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})`)

func RedactOutput(s string) string {
	if !strings.ContainsAny(s, ":= \t-_.") && !strings.Contains(s, "AKIA") && !strings.Contains(s, "ASIA") && !strings.Contains(s, "AIza") {
		return s
	}
	if strings.Contains(s, "-----BEGIN ") {
		s = privateKey.ReplaceAllStringFunc(s, func(block string) string {
			return "[REDACTED]" + strings.Repeat("\n", strings.Count(block, "\n"))
		})
	}
	if credentials.MatchString(s) {
		s = credentials.ReplaceAllString(s, `${1}[REDACTED]`)
	}
	if strings.Contains(s, "://") {
		s = urlCredentials.ReplaceAllString(s, `${1}[REDACTED]@`)
	}
	if vendorKey.MatchString(s) {
		return vendorKey.ReplaceAllString(s, "[REDACTED]")
	}
	return s
}

func runeBoundary(s string, n int) int {
	if n >= len(s) {
		return len(s)
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}

func splitLines(s string) []string { return strings.Split(strings.TrimSuffix(s, "\n"), "\n") }

type spillBuffer struct {
	buf             strings.Builder
	tail            []byte
	total, newlines int
	last            byte
}

func (b *spillBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n > 0 {
		b.last = p[n-1]
	}
	b.total += n
	b.newlines += bytes.Count(p, []byte{'\n'})
	if room := maxSpillBytes - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(n, room)])
		if room >= n {
			return n, nil
		}
		p = p[room:]
	}
	if b.tail == nil {
		b.tail = append(make([]byte, 0, 128<<10), b.buf.String()[maxSpillBytes-(64<<10):]...)
	}
	if len(p) > 64<<10 {
		p = p[len(p)-(64<<10):]
	}
	if len(b.tail)+len(p) > cap(b.tail) {
		b.tail = b.tail[:copy(b.tail, b.tail[len(b.tail)-(64<<10):])]
	}
	b.tail = append(b.tail, p...)
	return n, nil
}

type spillInfo struct {
	Spilled     bool   `json:"spilled"`
	Unavailable bool   `json:"spill_unavailable,omitempty"`
	ID          string `json:"output_id,omitempty"`
	Bytes       int    `json:"total_bytes"`
	Lines       int    `json:"total_lines"`
	Anchors     []int  `json:"anchor_lines"`
	Hint        string `json:"hint,omitempty"`
}

func (b *spillBuffer) summary(env *Env, tool string) (string, bool) {
	n := b.newlines
	if b.total > 0 && b.last != '\n' {
		n++
	}
	if b.total <= 16<<10 && n <= 200 {
		return "", false
	}
	text := RedactOutput(b.buf.String())
	if b.total > maxSpillBytes || len(text) > maxSpillBytes {
		const marker = "\n[output truncated at 4 MiB]\n"
		text = text[:runeBoundary(text, maxSpillBytes-len(marker))] + marker
	}
	id, err := store.SaveToolOutput(env.StoreDir, env.SessionID, text)
	meta := spillInfo{Spilled: err == nil, Unavailable: err != nil, ID: id, Bytes: b.total, Lines: n, Anchors: []int{}}
	var tail []string
	if b.tail != nil {
		tail = splitLines(RedactOutput(string(b.tail)))
		tail = tail[max(1, len(tail)-40):]
	}
	var out strings.Builder
	out.Grow(min(len(text), min(n, 80)*211) + 512)
	seen := map[string]bool{}
	recordAnchor := func(line string, number int) bool {
		if len(meta.Anchors) >= 24 || !anchorWord.MatchString(line) {
			return false
		}
		key := line
		if tool == "read_file" {
			if _, body, ok := strings.Cut(line, ": "); ok {
				key = body
			}
		}
		if seen[key] {
			return false
		}
		seen[key] = true
		meta.Anchors = append(meta.Anchors, number)
		return true
	}
	i := -1
	for raw := range strings.Lines(text) {
		i++
		line := strings.TrimSuffix(raw, "\n")
		if i >= n-len(tail) {
			break
		}
		anchor := recordAnchor(line, i+1)
		if i >= 40 && i < n-40 {
			if !anchor {
				continue
			}
			fmt.Fprintf(&out, "L%d: ", i+1)
		}
		if len(line) > 210 && !(tool == "read_file" && n == 1 && len(line) <= maxReadBytes) {
			line = line[:runeBoundary(line, 207)] + "…"
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	for j, line := range tail {
		recordAnchor(line, n-len(tail)+j+1)
		out.WriteString(line[:runeBoundary(line, 210)])
		out.WriteByte('\n')
	}
	if err == nil {
		offset := 1
		if len(meta.Anchors) > 0 {
			offset = max(1, meta.Anchors[0]-20)
		}
		meta.Hint = fmt.Sprintf(`Use read_tool_output(output_id=%q, offset_line=%d, limit_lines=80) to inspect full lines.`, id, offset)
	}
	data, _ := json.Marshal(meta)
	out.Write(data)
	return out.String(), true
}
