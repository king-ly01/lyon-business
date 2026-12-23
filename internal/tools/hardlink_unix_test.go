//go:build unix

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A hard link inside the workspace to a file outside it looks like an ordinary
// file to every symlink check. The read tools refuse it on the link count, so
// nothing from outside the workspace is read, edited or carried into a patch.
func TestFileToolsRefuseHardLinksToOutsideWorkspace(t *testing.T) {
	ctx := context.Background()
	env, realWS := newTestEnv(t)
	outside := t.TempDir()
	const secret = "OUTSIDE-SECRET-CONTENT"
	src := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(src, []byte(secret+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(realWS, "linked.txt")
	if err := os.Link(src, link); err != nil {
		t.Skipf("hard links unsupported here: %v", err)
	}
	if out, err := (&ReadFileTool{}).Execute(ctx, mustJSON(t, map[string]any{"path": "linked.txt"}), env); err == nil || !strings.Contains(err.Error(), "hard-linked") {
		t.Fatalf("read_file through a hard link = %q, %v; want the hard-link rejection", out, err)
	}

	if _, err := (&EditFileTool{}).Execute(ctx, mustJSON(t, map[string]any{
		"path":  "linked.txt",
		"edits": []map[string]string{{"target": secret, "replacement": "edited"}},
	}), env); err == nil || !strings.Contains(err.Error(), "hard-linked") {
		t.Fatalf("edit_file through a hard link: %v; want the hard-link rejection", err)
	}

	patch := "*** Begin Patch\n*** Update File: linked.txt\n@@\n-" + secret + "\n+edited\n*** End Patch"
	if out, err := (&ApplyPatchTool{}).Execute(ctx, mustJSON(t, map[string]string{"patch": patch}), env); err == nil || !strings.Contains(err.Error(), "hard-linked") || strings.Contains(out, "M linked.txt") {
		t.Fatalf("apply_patch through a hard link = %q, %v; want the hard-link rejection", out, err)
	}

	if out, err := (&GrepSearchTool{}).Execute(ctx, mustJSON(t, map[string]any{"query": secret}), env); err != nil || strings.Contains(out, secret) {
		t.Fatalf("grep_search read a hard-linked file: %q, %v", out, err)
	}

	if _, err := (&RememberTool{}).Execute(ctx, mustJSON(t, map[string]any{"key": "k", "content": "v"}), env); err != nil {
		t.Fatal(err)
	}
	memSrc := filepath.Join(outside, "memory.json")
	data, err := os.ReadFile(filepath.Join(realWS, ".lyon-business", "memory.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(memSrc, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(realWS, ".lyon-business", "memory.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(memSrc, filepath.Join(realWS, ".lyon-business", "memory.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := (&RememberTool{}).Execute(ctx, mustJSON(t, map[string]any{"key": "k2", "content": "v2"}), env); err == nil || !strings.Contains(err.Error(), "hard-linked") {
		t.Fatalf("memory write through a hard link: %v; want the hard-link rejection", err)
	}

	// Nothing outside the workspace was touched.
	if got, err := os.ReadFile(src); err != nil || string(got) != secret+"\n" {
		t.Fatalf("outside file changed: %q, %v", got, err)
	}

	// Dropping the outside name leaves a plain file with one link, which the
	// tools treat as any other workspace file.
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if out, err := (&ReadFileTool{}).Execute(ctx, mustJSON(t, map[string]any{"path": "linked.txt"}), env); err != nil || !strings.Contains(out, secret) {
		t.Fatalf("read_file after the outside link is gone = %q, %v", out, err)
	}
}

// The workspace root keeps writes and deletes inside the workspace even when
// a path component is a symlink: the operation resolves beneath the root's
// own descriptor, not beneath the validated absolute path.
func TestWorkspaceRootWritesStayInsideWorkspace(t *testing.T) {
	env, realWS := newTestEnv(t)
	outside := t.TempDir()

	t.Run("write_file", func(t *testing.T) {
		if _, err := (&WriteFileTool{}).Execute(context.Background(), mustJSON(t, map[string]string{"path": "dir/new.txt", "content": "inside"}), env); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(realWS, "dir", "new.txt")); err != nil || string(got) != "inside" {
			t.Fatalf("write_file = %q, %v", got, err)
		}
		// Mode of an existing file survives the rewrite.
		if err := os.Chmod(filepath.Join(realWS, "dir", "new.txt"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := (&WriteFileTool{}).Execute(context.Background(), mustJSON(t, map[string]string{"path": "dir/new.txt", "content": "again"}), env); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(filepath.Join(realWS, "dir", "new.txt")); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v, %v; want 0600 kept", info.Mode().Perm(), err)
		}
	})

	t.Run("symlinked directory component", func(t *testing.T) {
		if err := os.Symlink(outside, filepath.Join(realWS, "esc")); err != nil {
			t.Skipf("symlinks unsupported here: %v", err)
		}
		if _, err := (&WriteFileTool{}).Execute(context.Background(), mustJSON(t, map[string]string{"path": "esc/evil.txt", "content": "x"}), env); err == nil {
			t.Fatalf("write_file through a symlink escaping the workspace succeeded")
		}
		if _, err := os.Stat(filepath.Join(outside, "evil.txt")); !os.IsNotExist(err) {
			t.Fatalf("file landed outside the workspace: %v", err)
		}
		entries, _ := os.ReadDir(outside)
		if len(entries) != 0 {
			t.Fatalf("outside directory has %d entries, want none", len(entries))
		}
	})

	t.Run("apply_patch delete and rollback", func(t *testing.T) {
		for name, content := range map[string]string{"a.txt": "one\n", "b.txt": "two\n"} {
			if err := os.WriteFile(filepath.Join(realWS, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		patch := "*** Begin Patch\n*** Delete File: a.txt\n*** Update File: b.txt\n@@\n-two\n+changed\n*** End Patch"
		out, err := (&ApplyPatchTool{}).Execute(context.Background(), mustJSON(t, map[string]string{"patch": patch}), env)
		if err != nil || !strings.Contains(out, "D a.txt") || !strings.Contains(out, "M b.txt") {
			t.Fatalf("apply_patch = %q, %v", out, err)
		}
		if _, err := os.Lstat(filepath.Join(realWS, "a.txt")); !os.IsNotExist(err) {
			t.Fatalf("a.txt still present: %v", err)
		}
		if got, _ := os.ReadFile(filepath.Join(realWS, "b.txt")); string(got) != "changed\n" {
			t.Fatalf("b.txt = %q", got)
		}
	})
}
