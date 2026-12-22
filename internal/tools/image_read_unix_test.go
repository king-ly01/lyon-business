//go:build unix

package tools

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

// TestReadFileImageFIFOExceedsLimit needs a named pipe, which has no Windows
// equivalent, so it is kept apart from the portable image_read_test.go.
func TestReadFileImageFIFOExceedsLimit(t *testing.T) {
	ctx := context.Background()
	env, ws := imageTestEnv(t)
	tool := &ReadFileTool{}

	pipe := filepath.Join(ws, "pipe.png")
	if err := syscall.Mkfifo(pipe, 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	// An O_RDWR handle counts as a writer, so the tool's O_RDONLY open returns at once.
	holder, err := os.OpenFile(pipe, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open fifo O_RDWR: %v", err)
	}

	const chunk = 4096
	total := maxImageBytes + chunk
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		buf := bytes.Repeat([]byte{0xa5}, chunk)
		for written := 0; written < total; written += chunk {
			if _, err := holder.Write(buf); err != nil {
				return
			}
		}
	}()

	rich, err := tool.ExecuteRich(ctx, imageArgs(t, map[string]any{"path": "pipe.png"}), env)
	_ = holder.Close()
	writer.Wait()

	// Stat reports size 0 for a FIFO, so this rejection can only come from the read cap, not the size check.
	if err == nil || err.Error() != "pipe.png: image exceeds the 4 MiB limit" {
		t.Fatalf("ExecuteRich pipe.png error = %v, want the read-cap rejection", err)
	}
	if rich.Images != nil {
		t.Errorf("Images = %v, want nil on error", rich.Images)
	}
}
