package ui

import "testing"

func TestModelPickerExactCaseAndSpaces(t *testing.T) {
	items := []SelectItem{
		{Label: "Model A", Value: "a\x00Model A"},
		{Label: "model A", Value: "a\x00model A"},
		{Label: "b/model B", Value: "b\x00model B"},
	}
	if got := filterIndices(items, "model A"); len(got) != 2 || got[0] != 1 {
		t.Fatalf("exact case should rank first: %v", got)
	}
}
