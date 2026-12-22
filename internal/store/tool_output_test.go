package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolOutputSizeLimit(t *testing.T) {
	dir := t.TempDir()
	text := strings.Repeat("a", MaxToolOutputBytes)
	if _, err := SaveToolOutput(dir, "session", text+"b"); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("oversize save: %v", err)
	}
	id, err := SaveToolOutput(dir, "session", text)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ReadToolOutput(dir, "session", id); err != nil || string(got) != text {
		t.Fatalf("at limit: %d bytes, %v", len(got), err)
	}
	if err := os.Truncate(filepath.Join(dir, "tool-outputs", "session", id+".log"), MaxToolOutputBytes+1); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadToolOutput(dir, "session", id); !errors.Is(err, os.ErrInvalid) || got != nil {
		t.Fatalf("oversize read: %d bytes, %v", len(got), err)
	}
}
