package ui

import (
	"strings"
	"testing"
)

func BenchmarkRenderMarkdown(b *testing.B) {
	s := strings.Repeat("## 结果\n| 项 | 值 |\n| --- | ---: |\n| `a|b` | **12G** |\n```sh\ndu -sh .\n```\n", 8)
	for b.Loop() {
		var m markdown
		m.cleanPush(s, true, 80, true)
	}
}

func BenchmarkDisplayWidth(b *testing.B) {
	s := strings.Repeat("目录🚀 \x1b[32mfile\x1b[0m ", 10)
	for b.Loop() {
		DisplayWidth(s)
	}
}

func BenchmarkToolDiff(b *testing.B) {
	s := "--- a\n+++ b\n" + strings.Repeat("-old\n+new\n+two\n", 50)
	for b.Loop() {
		toolDiff("apply_patch", s)
	}
}
