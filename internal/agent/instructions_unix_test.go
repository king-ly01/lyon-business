//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Instruction files reach the system prompt through the workspace root: a
// symlink or a hard link inside the workspace to a file outside it is not
// followed, whichever of the three names it carries.
func TestInstructionFilesRefuseLinksToOutsideWorkspace(t *testing.T) {
	isolateAgentTest(t)
	ws := t.TempDir()
	outside := t.TempDir()
	const secret = "OUTSIDE-SECRET-RULES"
	outsideFile := filepath.Join(outside, "AGENTS.md")
	if err := os.WriteFile(outsideFile, []byte(secret), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("symlink", func(t *testing.T) {
		for _, name := range []string{"LYON.md", "AGENTS.md", "LYONEX.md"} {
			link := filepath.Join(ws, name)
			if err := os.Symlink(outsideFile, link); err != nil {
				t.Fatalf("symlink %s: %v", name, err)
			}
			if prompt := BuildSystemPrompt(ws, "en", nil); strings.Contains(prompt, secret) || strings.Contains(prompt, "## "+name) {
				t.Fatalf("%s through a symlink reached the prompt:\n%s", name, prompt)
			}
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
		}
		// A symlink that stays inside the workspace is refused too: an instruction
		// file is a plain file, whatever it points at. A plain file beside it loads.
		if err := os.WriteFile(filepath.Join(ws, "LYON.md"), []byte("INSIDE-RULES"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("LYON.md", filepath.Join(ws, "AGENTS.md")); err != nil {
			t.Fatal(err)
		}
		prompt := BuildSystemPrompt(ws, "en", nil)
		if strings.Contains(prompt, "## AGENTS.md") || strings.Count(prompt, "INSIDE-RULES") != 1 {
			t.Fatalf("in-workspace symlink followed or plain file missing:\n%s", prompt)
		}
		if err := os.Remove(filepath.Join(ws, "AGENTS.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(ws, "LYON.md")); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("hard link", func(t *testing.T) {
		for _, name := range []string{"LYON.md", "AGENTS.md", "LYONEX.md"} {
			link := filepath.Join(ws, name)
			if err := os.Link(outsideFile, link); err != nil {
				t.Fatalf("hard link %s: %v", name, err)
			}
			if prompt := BuildSystemPrompt(ws, "en", nil); strings.Contains(prompt, secret) || strings.Contains(prompt, "## "+name) {
				t.Fatalf("%s through a hard link reached the prompt:\n%s", name, prompt)
			}
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
		}
		// Two instruction names hard-linked to each other are both refused.
		if err := os.WriteFile(filepath.Join(ws, "LYON.md"), []byte("INSIDE-RULES"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(ws, "LYON.md"), filepath.Join(ws, "AGENTS.md")); err != nil {
			t.Fatal(err)
		}
		if prompt := BuildSystemPrompt(ws, "en", nil); strings.Contains(prompt, "INSIDE-RULES") {
			t.Fatalf("hard-linked pair reached the prompt:\n%s", prompt)
		}
		if err := os.Remove(filepath.Join(ws, "AGENTS.md")); err != nil {
			t.Fatal(err)
		}
		// Dropping the extra link leaves a plain file with one name, which loads.
		if prompt := BuildSystemPrompt(ws, "en", nil); !strings.Contains(prompt, "INSIDE-RULES") {
			t.Fatalf("single-link instruction file not loaded:\n%s", prompt)
		}
		if err := os.Remove(filepath.Join(ws, "LYON.md")); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("directory is not an instruction file", func(t *testing.T) {
		if err := os.Mkdir(filepath.Join(ws, "LYON.md"), 0o755); err != nil {
			t.Fatal(err)
		}
		if prompt := BuildSystemPrompt(ws, "en", nil); strings.Contains(prompt, "## LYON.md") {
			t.Fatalf("directory loaded as instructions")
		}
	})
}
