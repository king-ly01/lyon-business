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
