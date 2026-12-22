package tools

import (
	"fmt"
	"regexp"
	"strings"
)

var outlineDecl = regexp.MustCompile(`^\s*(?:(?:pub(?:\([^)]*\))?|async|public|private|protected|static|abstract|default)\s+)*(?:#{1,6}\s|(?:fn|struct|impl|class|function|def|export|func|type|interface|enum|trait|const|var|module|namespace|record)\b)`)

func clipLine(s string, n int) string {
	last, i := 0, 0
	for offset := range s {
		if i == n {
			return s[:last] + "…"
		}
		last = offset
		i++
	}
	return s
}

func normalizedLines(lines []string) []string {
	result := make([]string, len(lines))
	for i, line := range lines {
		result[i] = strings.Join(strings.Fields(line), " ")
	}
	return result
}

func uniqueBlock(lines, block []string) int {
	if strings.TrimSpace(strings.Join(block, "\n")) == "" {
		return -1
	}
	lines, block = normalizedLines(lines), normalizedLines(block)
	idx := findLineSequence(lines, block, 0)
	if idx >= 0 && findLineSequence(lines, block, idx+1) >= 0 {
		return -1
	}
	return idx
}

func fuzzyBlock(content, target string) (int, string, bool) {
	lines := strings.Split(content, "\n")
	block := strings.Split(strings.TrimSuffix(target, "\n"), "\n")
	idx := uniqueBlock(lines, block)
	if idx < 0 {
		return 0, "", false
	}
	start := 0
	for _, l := range lines[:idx] {
		start += len(l) + 1
	}
	match := strings.Join(lines[idx:idx+len(block)], "\n")
	if strings.HasSuffix(target, "\n") {
		if start+len(match) >= len(content) {
			return 0, "", false
		}
		match += "\n"
	} else {
		match = strings.TrimSuffix(match, "\r")
	}
	return start, match, true
}

func replaceLines(content string, start, end int, target *string, repl string) (string, error) {
	lines := strings.SplitAfter(content, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if start < 1 || end < start || end > len(lines) {
		return "", fmt.Errorf("invalid line range %d-%d (%d lines)", start, end, len(lines))
	}
	old := strings.Join(lines[start-1:end], "")
	trim := func(s string) string { return strings.TrimSuffix(strings.ReplaceAll(s, "\r\n", "\n"), "\n") }
	if target != nil && trim(old) != trim(*target) {
		return "", fmt.Errorf("target mismatch at lines %d-%d; %s", start, end, nearestLineHint(content, *target))
	}
	if repl != "" && !strings.HasSuffix(repl, "\n") && strings.HasSuffix(old, "\n") {
		repl += "\n"
	}
	if strings.HasSuffix(old, "\r\n") {
		repl = strings.ReplaceAll(strings.ReplaceAll(repl, "\r\n", "\n"), "\n", "\r\n")
	}
	return strings.Join(lines[:start-1], "") + repl + strings.Join(lines[end:], ""), nil
}

// Rank lines by shared character pairs so small typos still yield useful context.
func nearestLineHint(content, target string) string {
	if content == "" {
		return "empty file"
	}
	first, _, _ := strings.Cut(strings.TrimSpace(target), "\n")
	normalized := strings.Join(strings.Fields(first), " ")
	needle := []rune(clipLine(first, 300))
	pairs := map[[2]rune]bool{}
	for i := 1; i < len(needle); i++ {
		pairs[[2]rune{needle[i-1], needle[i]}] = true
	}
	lines := strings.Split(content, "\n")
	best, score := 0, -1.0
	for i, line := range lines {
		text := strings.TrimSpace(line)
		if strings.Join(strings.Fields(text), " ") == normalized {
			best = i
			break
		}
		r := []rune(clipLine(text, 300))
		hits := 0
		for j := 1; j < len(r); j++ {
			if pairs[[2]rune{r[j-1], r[j]}] {
				hits++
			}
		}
		s := float64(hits) / float64(1+len(needle)+len(r))
		if s > score {
			score = s
			best = i
		}
	}
	end := min(len(lines), best+1+strings.Count(strings.TrimSuffix(target, "\n"), "\n"))
	preview := RedactOutput(lines[best])
	return fmt.Sprintf("hint: closest match near lines %d-%d; re-read lines %d-%d before retrying; nearest line L%d: %s", best+1, end, max(1, best-6), min(len(lines), end+7), best+1, preview[:runeBoundary(preview, 120)])
}
