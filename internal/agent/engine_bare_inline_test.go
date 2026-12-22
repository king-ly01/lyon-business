//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A hard link inside the workspace to a file outside it looks like an ordinary
// file to every symlink check, and a symlink swapped in after the path was
// resolved does the same. Bare-file inlining opens the file as read_file does,
// O_NOFOLLOW and a single directory entry, so neither carries outside content
// into the prompt; a plain file is still inlined.
func TestInlineBareWorkspaceFilesRefusesLinksToOutsideWorkspace(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	const secret = "OUTSIDE-SECRET-CONTENT"
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outsideFile, filepath.Join(ws, "linked.txt")); err != nil {
		t.Skipf("hard links unsupported here: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(ws, "sym.txt")); err != nil {
		t.Skipf("symlinks unsupported here: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, "plain.txt"), []byte("plain content\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out := inlineBareWorkspaceFiles(ws, "Read linked.txt, sym.txt and plain.txt.")
	if strings.Contains(out, secret) {
		t.Fatalf("hard-linked outside content inlined into the prompt:\n%s", out)
	}
	if strings.Contains(out, "linked.txt ===") || strings.Contains(out, "sym.txt ===") {
		t.Fatalf("a link to an outside file was inlined:\n%s", out)
	}
	if !strings.Contains(out, "=== @plain.txt ===\nplain content\n") {
		t.Fatalf("plain file not inlined:\n%s", out)
	}
}

// The read is bounded: a file that grows past the limit between the size
// check and the read is left out rather than inlined past the cap.
func TestInlineBareWorkspaceFilesBoundedRead(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "big.txt"), []byte(strings.Repeat("a", maxBareInlineBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := inlineBareWorkspaceFiles(ws, "Read big.txt."); out != "Read big.txt." {
		t.Fatalf("oversized file inlined: %d bytes", len(out))
	}
	if err := os.WriteFile(filepath.Join(ws, "edge.txt"), []byte(strings.Repeat("a", maxBareInlineBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := inlineBareWorkspaceFiles(ws, "Read edge.txt."); !strings.Contains(out, "=== @edge.txt ===") {
		t.Fatalf("file at the exact limit not inlined:\n%s", out)
	}
}
