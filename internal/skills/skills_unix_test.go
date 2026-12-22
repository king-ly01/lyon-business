//go:build unix

package skills

import (
	"syscall"
	"testing"
)

// TestSkillFormatRejectsFIFOFallback covers the one unsafe fallback shape that
// has no Windows equivalent: a named pipe at SKILL.md must be refused without
// blocking on the open.
func TestSkillFormatRejectsFIFOFallback(t *testing.T) {
	assertUnsafeFallbackRejected(t, "fifo", func(path string) error {
		return syscall.Mkfifo(path, 0o600)
	})
}
