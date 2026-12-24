package ui

import (
	"bytes"
	"strings"
	"testing"
)

func TestModelPickerExactCaseAndSpaces(t *testing.T) {
	items := []SelectItem{
		{Label: "Model A", Value: "a\x00Model A", Search: "tsen.ai-union.club"},
		{Label: "model A", Value: "a\x00model A", Search: "tsen.ai-union.club"},
		{Label: "b/model B", Value: "b\x00model B", Search: "api.example.com"},
	}
	if got := filterIndices(items, "model A"); len(got) != 2 || got[0] != 1 {
		t.Fatalf("exact case should rank first: %v", got)
	}
	if got := filterIndices(items, "api.example"); len(got) != 1 || got[0] != 2 {
		t.Fatalf("hidden Search field should still match: %v", got)
	}
}

func TestSelectRowAlignedCodexLayout(t *testing.T) {
	items := []SelectItem{
		{Label: "business-gpt-6-astra", Description: "[当前]"},
		{Label: "custom", Description: "→ staff-gpt-6.3-astra"},
		{Label: "business-gpt-6-sol"},
	}
	term := NewTerminal(strings.NewReader(""), &bytes.Buffer{}, 0, 0)
	col := selectLabelColumn(items, 80)
	rowA := term.formatSelectRow(items[0], true, col, 80)
	rowB := term.formatSelectRow(items[1], false, col, 80)
	rowC := term.formatSelectRow(items[2], false, col, 80)
	if !strings.HasPrefix(rowA, "› business-gpt-6-astra") {
		t.Fatalf("expected fixed cursor prefix: %q", rowA)
	}
	colA := DisplayWidth(rowA[:strings.Index(rowA, "[当前]")])
	colB := DisplayWidth(rowB[:strings.Index(rowB, "→")])
	if colA != colB {
		t.Fatalf("columns not aligned (%d vs %d):\n%q\n%q", colA, colB, rowA, rowB)
	}
	if rowC != "  business-gpt-6-sol" {
		t.Fatalf("empty description should have no trailing noise: %q", rowC)
	}
}

func TestCleanMarkdownTableBackticksAndBlockquoteInline(t *testing.T) {
	var md markdown
	input := "| 排名 | 目录 | 占用 | 说明 |\n| --- | --- | ---: | --- |\n| 1 | `.cache` | 48G | 缓存 |\n| **合计** | `/dev/nvme0n1p1` | **481G** | `a|b` |\n\n> 引用 **加粗** 与 `code`\n**粗体 `代码`**\n"
	out := md.cleanPush(input, true, 100, false)
	if strings.Contains(out, "| 1 |") || strings.Contains(out, "**") {
		t.Fatalf("table or bold leaked raw markers:\n%s", out)
	}
	if !strings.Contains(out, "a|b") || !strings.Contains(out, "引用 加粗 与 code") || !strings.Contains(out, "粗体 代码") {
		t.Fatalf("missing expected rendered content:\n%s", out)
	}
	colored := md.cleanPush("- 见 [copy_art.go](file:///tmp/copy_art.go#L1)\n  - 子项\n> [!TIP] 提示\n", true, 80, true)
	if !strings.Contains(colored, "\x1b]8;;file:///tmp/copy_art.go#L1\x1b\\") || !strings.Contains(colored, "• ") || !strings.Contains(StripANSI(colored), "\n      • 子项") || strings.Contains(colored, "▎ ") || !strings.Contains(colored, paint("TIP", 7, true)) {
		t.Fatalf("missing AGY styling (OSC 8 / bullets / frameless alert):\n%q", colored)
	}
}
