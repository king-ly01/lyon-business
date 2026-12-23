package ui

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

// Sample at the same boundaries on both revisions. HeapAlloc includes garbage;
// the second high-water mark measures live memory after GC every ten turns.
func BenchmarkLongSessionMemory(b *testing.B) {
	root := b.TempDir()
	if err := os.WriteFile(filepath.Join(root, "log.txt"), []byte(strings.Repeat(strings.Repeat("x", 511)+"\n", 256)), 0600); err != nil {
		b.Fatal(err)
	}
	db, err := store.OpenDir(filepath.Join(root, "store"))
	if err != nil {
		b.Fatal(err)
	}
	answer := strings.Repeat("Build results: "+strings.Repeat("compiled package successfully; ", 48)+"\n", 40)
	var peak, live uint64
	var stats runtime.MemStats
	for b.Loop() {
		meta, err := db.Create(root, "bench", "long session")
		if err != nil {
			b.Fatal(err)
		}
		e := &agent.Engine{Store: db, SessionID: meta.ID, Workspace: root}
		env := &tools.Env{Workspace: root, StoreDir: db.Dir(), SessionID: meta.ID}
		term := NewTestTerminal(nil, io.Discard, 120, 40, false)
		term.screenRows = 40
		term.transcript = &transcript{}
		if !term.InAltScreen() {
			b.Fatal("inactive scrollback")
		}
		for turn := range 200 {
			id := fmt.Sprint(turn)
			call := model.ToolCall{ID: id, Type: "function", Function: model.FunctionCall{Name: "read_file", Arguments: `{"path":"log.txt","full":true}`}}
			output, err := new(tools.ReadFileTool).Execute(context.Background(), []byte(call.Function.Arguments), env)
			if err != nil || !strings.Contains(output, `"output_id"`) {
				b.Fatalf("spill: %v (%d bytes)", err, len(output))
			}
			for _, msg := range []model.Message{{Role: "user", Content: "inspect log " + id}, {Role: "assistant", ToolCalls: []model.ToolCall{call}}, {Role: "tool", Name: "read_file", ToolCallID: id, Content: agent.TrimHeadTail(output, agent.DefaultMaxToolOutputChars)}, {Role: "assistant", Content: "Build complete. See log above."}} {
				e.Messages = append(e.Messages, msg)
				if err := db.AppendMessage(meta.ID, msg); err != nil {
					b.Fatal(err)
				}
			}
			// Render the build log, not the abbreviated reply persisted in history.
			printer := NewStreamPrinter(term, "en", false)
			printer.OnTextDelta(answer)
			printer.Flush()
			runtime.ReadMemStats(&stats)
			peak = max(peak, stats.HeapAlloc)
			if turn%10 == 9 {
				runtime.GC()
				runtime.ReadMemStats(&stats)
				live = max(live, stats.HeapAlloc)
			}
			runtime.KeepAlive(term)
		}
		runtime.KeepAlive(e)
		if n := term.transcript.base + len(term.transcript.lines); n != 8000 {
			b.Fatalf("rendered %d lines", n)
		}
	}
	b.ReportMetric(float64(peak), "peak-heap-B")
	b.ReportMetric(float64(live), "peak-live-B")
}
