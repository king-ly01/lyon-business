package tools

import (
	"strings"
	"testing"
)

func BenchmarkToolPatchTargets(b *testing.B) {
	patch := "*** Begin Patch\n*** Update File: src/main.go\n@@\n" + strings.Repeat("-old\n+new\n", 50) + "*** End Patch\n"
	if paths := PatchTargets(patch); len(paths) != 1 || paths[0] != "src/main.go" {
		b.Fatal(paths)
	}
	for b.Loop() {
		PatchTargets(patch)
	}
}
