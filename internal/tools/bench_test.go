package tools

import (
	"encoding/json"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"runtime"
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

func BenchmarkShellDispatch(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("Unix worker")
	}
	for _, warm := range []bool{false, true} {
		name := "Cold"
		if warm {
			name = "Pool"
		}
		b.Run(name, func(b *testing.B) {
			tm := NewTaskManager()
			b.Cleanup(tm.cleanupTemps)
			env := &Env{Workspace: b.TempDir(), Tasks: tm, Sandbox: sandbox.ModeOff}
			raw := json.RawMessage(`{"command":"echo lyon"}`)
			if !warm {
				tm.shells.close()
			}
			b.ReportAllocs()
			for b.Loop() {
				out, err := (&ShellTool{}).ExecuteRich(b.Context(), raw, env)
				if err != nil || out.Text != "lyon" {
					b.Fatal(out, err)
				}

			}
			if warm && len(tm.shells.idle) == 0 {
				b.Fatal("no reusable worker (network policy?)")
			}
		})
	}
}
