package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/king-ly01/lyonex/internal/permissions"
	"github.com/king-ly01/lyonex/internal/sandbox"
)

func isolateToolDirs(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
}

func newTestEnv(t *testing.T) (*Env, string) {
	t.Helper()
	isolateToolDirs(t)
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatalf("EvalSymlinks(workspace): %v", err)
	}
	tm := NewTaskManager()
	t.Cleanup(tm.KillAll)
	return &Env{
		Workspace: ws,
		Tasks:     tm,
	}, realWS
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			s := strings.TrimSpace(string(data))
			if s != "" {
				pid, perr := strconv.Atoi(s)
				if perr == nil && pid > 0 {
					return pid
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for valid PID in %s", path)
	return 0
}

func waitProcessGone(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("process pid=%d still alive after %v", pid, timeout)
}

func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func TestResolveSafePathAndOpenReadNoFollow(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("outside-secret"), 0o644); err != nil {
		t.Fatalf("write outsideFile: %v", err)
	}

	subDir := filepath.Join(ws, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	insideFile := filepath.Join(subDir, "note.txt")
	if err := os.WriteFile(insideFile, []byte("inside-note"), 0o644); err != nil {
		t.Fatalf("write insideFile: %v", err)
	}

	// Empty workspace root rejected.
	if _, err := ResolveSafePath("", "a.txt"); err == nil {
		t.Fatalf("expected error for empty workspace root")
	}

	// Relative path, empty path ('.'), and absolute path within workspace.
	got, err := ResolveSafePath(ws, "sub/note.txt")
	if err != nil {
		t.Fatalf("ResolveSafePath relative: %v", err)
	}
	if got != filepath.Join(realWS, "sub", "note.txt") {
		t.Errorf("relative resolved = %q, want %q", got, filepath.Join(realWS, "sub", "note.txt"))
	}

	gotDot, err := ResolveSafePath(ws, "")
	if err != nil {
		t.Fatalf("ResolveSafePath empty target: %v", err)
	}
	if gotDot != realWS {
		t.Errorf("empty target resolved = %q, want %q", gotDot, realWS)
	}

	gotAbs, err := ResolveSafePath(ws, filepath.Join(realWS, "sub", "new.txt"))
	if err != nil {
		t.Fatalf("ResolveSafePath absolute inside root: %v", err)
	}
	if gotAbs != filepath.Join(realWS, "sub", "new.txt") {
		t.Errorf("abs resolved = %q", gotAbs)
	}

	// Reject ".." escapes and out-of-workspace absolute paths.
	escapes := []string{
		"../outside.txt",
		"sub/../../outside.txt",
		outsideFile,
	}
	for _, p := range escapes {
		if _, err := ResolveSafePath(ws, p); err == nil {
			t.Errorf("expected error for escaping path %q", p)
		}
	}

	// Reject symlink pointing outside workspace (file symlink).
	fileLink := filepath.Join(ws, "escape-link.txt")
	if err := os.Symlink(outsideFile, fileLink); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if _, err := ResolveSafePath(ws, "escape-link.txt"); err == nil {
		t.Errorf("expected error for file symlink pointing outside workspace")
	}

	// Reject directory symlink pointing outside workspace (existing & non-existing child).
	dirLink := filepath.Join(ws, "escape-dir")
	if err := os.Symlink(outside, dirLink); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	if _, err := ResolveSafePath(ws, "escape-dir/secret.txt"); err == nil {
		t.Errorf("expected error for existing file behind escaping dir symlink")
	}
	if _, err := ResolveSafePath(ws, "escape-dir/nonexistent.txt"); err == nil {
		t.Errorf("expected error for non-existent child behind escaping dir symlink")
	}

	// OpenReadNoFollow succeeds on regular file.
	f, err := OpenReadNoFollow(insideFile)
	if err != nil {
		t.Fatalf("OpenReadNoFollow regular file: %v", err)
	}
	buf := make([]byte, 32)
	n, _ := f.Read(buf)
	_ = f.Close()
	if string(buf[:n]) != "inside-note" {
		t.Errorf("OpenReadNoFollow read = %q, want inside-note", string(buf[:n]))
	}

	// OpenReadNoFollow rejects symlinks (both escaping and internal).
	if rf, err := OpenReadNoFollow(fileLink); err == nil {
		_ = rf.Close()
		t.Errorf("expected OpenReadNoFollow to reject escaping symlink")
	}
	internalLink := filepath.Join(ws, "internal-link.txt")
	if err := os.Symlink(insideFile, internalLink); err != nil {
		t.Fatalf("internal symlink: %v", err)
	}
	if rf, err := OpenReadNoFollow(internalLink); err == nil {
		_ = rf.Close()
		t.Errorf("expected OpenReadNoFollow to reject internal symlink")
	}
}

func TestReadWriteEditFileTools(t *testing.T) {
	ctx := context.Background()
	env, realWS := newTestEnv(t)

	writeTool := &WriteFileTool{}
	readTool := &ReadFileTool{}
	editTool := &EditFileTool{}

	// Write new nested file atomically.
	out, err := writeTool.Execute(ctx, mustJSON(t, map[string]any{
		"path":    "nested/sample.txt",
		"content": "line one\nline two\nline three\nline four\nline five\n",
	}), env)
	if err != nil {
		t.Fatalf("WriteFileTool create: %v", err)
	}
	if !strings.Contains(out, "wrote ") {
		t.Errorf("unexpected write output: %q", out)
	}

	// Verify no leftover temp files in target directory.
	entries, err := os.ReadDir(filepath.Join(realWS, "nested"))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "sample.txt" {
		t.Errorf("unexpected directory entries after atomic write: %+v", entries)
	}

	// Preserve permissions on overwrite.
	targetPath := filepath.Join(realWS, "nested", "sample.txt")
	if err := os.Chmod(targetPath, 0o600); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	if _, err := writeTool.Execute(ctx, mustJSON(t, map[string]any{
		"path":    "nested/sample.txt",
		"content": "alpha\nbeta\ngamma\ndelta\nepsilon\n",
	}), env); err != nil {
		t.Fatalf("WriteFileTool overwrite: %v", err)
	}
	info, err := os.Stat(targetPath)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("overwritten file mode = %o, want 600", info.Mode().Perm())
	}

	// WriteFileTool rejects symlink and leaves link target untouched.
	outside := t.TempDir()
	outsideTarget := filepath.Join(outside, "untouched.txt")
	if err := os.WriteFile(outsideTarget, []byte("original"), 0o644); err != nil {
		t.Fatalf("write outsideTarget: %v", err)
	}
	if err := os.Symlink(outsideTarget, filepath.Join(realWS, "sym.txt")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if _, err := writeTool.Execute(ctx, mustJSON(t, map[string]any{
		"path":    "sym.txt",
		"content": "hijacked",
	}), env); err == nil {
		t.Errorf("expected WriteFileTool to reject symlink")
	}
	gotOutside, _ := os.ReadFile(outsideTarget)
	if string(gotOutside) != "original" {
		t.Errorf("symlink target was modified: %q", string(gotOutside))
	}

	// ReadFileTool full read & line range.
	full, err := readTool.Execute(ctx, mustJSON(t, map[string]any{
		"path": "nested/sample.txt",
	}), env)
	if err != nil {
		t.Fatalf("ReadFileTool full: %v", err)
	}
	wantFull := "1: alpha\n2: beta\n3: gamma\n4: delta\n5: epsilon\n"
	if full != wantFull {
		t.Errorf("full read = %q, want %q", full, wantFull)
	}

	ranged, err := readTool.Execute(ctx, mustJSON(t, map[string]any{
		"path":       "nested/sample.txt",
		"start_line": 2,
		"end_line":   4,
	}), env)
	if err != nil {
		t.Fatalf("ReadFileTool range: %v", err)
	}
	wantRange := "2: beta\n3: gamma\n4: delta\n"
	if ranged != wantRange {
		t.Errorf("ranged read = %q, want %q", ranged, wantRange)
	}

	outOfRange, err := readTool.Execute(ctx, mustJSON(t, map[string]any{
		"path":       "nested/sample.txt",
		"start_line": 50,
	}), env)
	if err != nil {
		t.Fatalf("ReadFileTool out of range: %v", err)
	}
	if outOfRange != "(empty or out of range)" {
		t.Errorf("outOfRange = %q", outOfRange)
	}

	// ReadFileTool rejects directory.
	if _, err := readTool.Execute(ctx, mustJSON(t, map[string]any{
		"path": "nested",
	}), env); err == nil {
		t.Errorf("expected ReadFileTool to reject directory")
	}

	// EditFileTool single target replacement.
	editOut, err := editTool.Execute(ctx, mustJSON(t, map[string]any{
		"path":        "nested/sample.txt",
		"target":      "beta",
		"replacement": "BETA",
	}), env)
	if err != nil {
		t.Fatalf("EditFileTool single: %v", err)
	}
	if !strings.Contains(editOut, "applied 1 edit(s)") {
		t.Errorf("unexpected editOut: %q", editOut)
	}

	// EditFileTool edits array.
	editMultiOut, err := editTool.Execute(ctx, mustJSON(t, map[string]any{
		"path": "nested/sample.txt",
		"edits": []map[string]string{
			{"target": "gamma", "replacement": "GAMMA"},
			{"target": "epsilon", "replacement": "EPSILON"},
		},
	}), env)
	if err != nil {
		t.Fatalf("EditFileTool edits array: %v", err)
	}
	if !strings.Contains(editMultiOut, "applied 2 edit(s)") {
		t.Errorf("unexpected editMultiOut: %q", editMultiOut)
	}

	afterEdits, _ := os.ReadFile(targetPath)
	wantAfterEdits := "alpha\nBETA\nGAMMA\ndelta\nEPSILON\n"
	if string(afterEdits) != wantAfterEdits {
		t.Errorf("afterEdits = %q, want %q", string(afterEdits), wantAfterEdits)
	}

	// EditFileTool missing target (single and second item in edits array) leaves file untouched.
	if _, err := editTool.Execute(ctx, mustJSON(t, map[string]any{
		"path":        "nested/sample.txt",
		"target":      "nonexistent",
		"replacement": "x",
	}), env); err == nil {
		t.Errorf("expected error when single target missing")
	}
	if _, err := editTool.Execute(ctx, mustJSON(t, map[string]any{
		"path": "nested/sample.txt",
		"edits": []map[string]string{
			{"target": "alpha", "replacement": "ALPHA"},
			{"target": "missing-second", "replacement": "x"},
		},
	}), env); err == nil {
		t.Errorf("expected error when 2nd edit target missing")
	}
	afterFailedEdit, _ := os.ReadFile(targetPath)
	if string(afterFailedEdit) != wantAfterEdits {
		t.Errorf("file changed despite failed edit: got %q, want %q", string(afterFailedEdit), wantAfterEdits)
	}
}

func TestListFindGrepTools(t *testing.T) {
	ctx := context.Background()
	env, realWS := newTestEnv(t)

	// Build workspace layout.
	dirs := []string{
		"pkg",
		"empty_dir",
		".git/objects",
		"node_modules/mod",
	}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(realWS, d), 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", d, err)
		}
	}
	files := map[string][]byte{
		"main.go":                   []byte("package main\nfunc main() {\n\tprintln(\"Hello World\")\n}\n"),
		"pkg/helper.go":             []byte("package pkg\n// hello helper\nfunc Helper123() {}\n"),
		"README.md":                 []byte("Notes about something else\n"),
		".git/config":               []byte("[core]\n\trepositoryformatversion = 0\nHello from git\n"),
		".git/ignored.go":           []byte("package ignored\n"),
		"node_modules/mod/index.go": []byte("package mod\n"),
		"binary.dat":                []byte("hdr\x00binary\nHello hidden\nHelper123\n"),
		"binary_inline.bin":         []byte("Hello\x00World\n"),
	}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(realWS, rel), content, 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	// ListDirTool
	listTool := &ListDirTool{}
	listed, err := listTool.Execute(ctx, mustJSON(t, map[string]any{}), env)
	if err != nil {
		t.Fatalf("ListDirTool: %v", err)
	}
	if !strings.Contains(listed, "pkg/\n") || !strings.Contains(listed, "main.go\n") || !strings.Contains(listed, "empty_dir/\n") {
		t.Errorf("ListDirTool unexpected output:\n%s", listed)
	}
	emptyOut, err := listTool.Execute(ctx, mustJSON(t, map[string]any{"path": "empty_dir"}), env)
	if err != nil {
		t.Fatalf("ListDirTool empty: %v", err)
	}
	if emptyOut != "(empty directory)" {
		t.Errorf("emptyOut = %q", emptyOut)
	}

	// FindFilesTool
	findTool := &FindFilesTool{}
	foundGo, err := findTool.Execute(ctx, mustJSON(t, map[string]any{"pattern": "*.go"}), env)
	if err != nil {
		t.Fatalf("FindFilesTool: %v", err)
	}
	wantFound := "main.go\n" + filepath.Join("pkg", "helper.go") + "\n"
	if foundGo != wantFound {
		t.Errorf("foundGo = %q, want %q", foundGo, wantFound)
	}
	if strings.Contains(foundGo, ".git") || strings.Contains(foundGo, "node_modules") {
		t.Errorf("FindFilesTool should ignore .git and node_modules, got: %s", foundGo)
	}

	// GrepSearchTool: plain case-sensitive
	grepTool := &GrepSearchTool{}
	plainOut, err := grepTool.Execute(ctx, mustJSON(t, map[string]any{"query": "Hello"}), env)
	if err != nil {
		t.Fatalf("GrepSearchTool plain: %v", err)
	}
	if !strings.Contains(plainOut, "main.go:3:") {
		t.Errorf("expected main.go match, got:\n%s", plainOut)
	}
	if strings.Contains(plainOut, "pkg/helper.go") {
		t.Errorf("case-sensitive search should not match lowercase 'hello':\n%s", plainOut)
	}
	if strings.Contains(plainOut, ".git") {
		t.Errorf("grep should ignore .git:\n%s", plainOut)
	}
	if strings.Contains(plainOut, "binary.dat") || strings.Contains(plainOut, "binary_inline.bin") {
		t.Errorf("grep should skip binary files with \\x00, got:\n%s", plainOut)
	}

	// GrepSearchTool: case-insensitive
	ciOut, err := grepTool.Execute(ctx, mustJSON(t, map[string]any{
		"query":            "hello",
		"case_insensitive": true,
	}), env)
	if err != nil {
		t.Fatalf("GrepSearchTool case_insensitive: %v", err)
	}
	if !strings.Contains(ciOut, "main.go:3:") || !strings.Contains(ciOut, filepath.Join("pkg", "helper.go")+":2:") {
		t.Errorf("expected both main.go and pkg/helper.go matches, got:\n%s", ciOut)
	}
	if strings.Contains(ciOut, "binary.dat") || strings.Contains(ciOut, "binary_inline.bin") {
		t.Errorf("case-insensitive grep should skip binary files, got:\n%s", ciOut)
	}

	// GrepSearchTool: regex
	reOut, err := grepTool.Execute(ctx, mustJSON(t, map[string]any{
		"query": `Helper[0-9]{3}\(\)`,
		"regex": true,
	}), env)
	if err != nil {
		t.Fatalf("GrepSearchTool regex: %v", err)
	}
	if !strings.Contains(reOut, filepath.Join("pkg", "helper.go")+":3:") || strings.Contains(reOut, "binary.dat") {
		t.Errorf("unexpected regex grep output:\n%s", reOut)
	}

	invalid, err := grepTool.Execute(ctx, json.RawMessage(`{"query":"[unclosed","regex":true}`), env)
	if err != nil || invalid != "(no matches)" {
		t.Errorf("invalid pattern = %q, %v; want no matches", invalid, err)
	}
}

func TestReadFileNumbersUnterminatedLastLine(t *testing.T) {
	env, ws := newTestEnv(t)
	if err := os.WriteFile(filepath.Join(ws, "lines.txt"), []byte("first\nsecond"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := (&ReadFileTool{}).Execute(context.Background(), json.RawMessage(`{"path":"lines.txt"}`), env)
	if err != nil || out != "1: first\n2: second\n" {
		t.Fatalf("full read = %q, %v", out, err)
	}
}

func TestGrepSearchModes(t *testing.T) {
	env, ws := newTestEnv(t)
	if err := os.WriteFile(filepath.Join(ws, "input"), []byte("Foo\nBar\nFoo|Bar\nfunc(\nFUNC(\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ args, want string }{
		{`{"query":"Foo|Bar"}`, "input:1: Foo\ninput:2: Bar\ninput:3: Foo|Bar\n"},
		{`{"query":"Foo|Bar","regex":false}`, "input:3: Foo|Bar\n"},
		{`{"query":"foo|bar","regex":false,"case_insensitive":true}`, "input:3: Foo|Bar\n"},
		{`{"query":"func("}`, "input:4: func(\n"},
		{`{"query":"func(","regex":true}`, "input:4: func(\n"},
		{`{"query":"Func(","case_insensitive":true}`, "input:4: func(\ninput:5: FUNC(\n"},
	} {
		out, err := (&GrepSearchTool{}).Execute(context.Background(), json.RawMessage(tc.args), env)
		if err != nil || out != tc.want {
			t.Errorf("grep_search(%s) = %q, %v; want %q", tc.args, out, err, tc.want)
		}
	}
}

func TestApplyPatchTool(t *testing.T) {
	ctx := context.Background()
	patchTool := &ApplyPatchTool{}

	t.Run("CodexStyleMultiFileAddUpdateDelete", func(t *testing.T) {
		env, realWS := newTestEnv(t)
		if err := os.WriteFile(filepath.Join(realWS, "keep.txt"), []byte("line1\nold line\nline3\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realWS, "obsolete.txt"), []byte("bye\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		codexPatch := strings.Join([]string{
			"*** Begin Patch",
			"*** Add File: dir/created.txt",
			"+hello new",
			"+second line",
			"*** Update File: keep.txt",
			"@@",
			" line1",
			"-old line",
			"+new line",
			" line3",
			"*** Delete File: obsolete.txt",
			"*** End Patch",
		}, "\n")

		res, err := patchTool.Execute(ctx, mustJSON(t, map[string]any{"patch": codexPatch}), env)
		if err != nil {
			t.Fatalf("ApplyPatchTool codex: %v", err)
		}
		if !strings.Contains(res, "A dir/created.txt") || !strings.Contains(res, "M keep.txt") || !strings.Contains(res, "D obsolete.txt") {
			t.Errorf("unexpected summary:\n%s", res)
		}

		created, err := os.ReadFile(filepath.Join(realWS, "dir", "created.txt"))
		if err != nil || string(created) != "hello new\nsecond line\n" {
			t.Errorf("created.txt = %q, err=%v", string(created), err)
		}
		updated, err := os.ReadFile(filepath.Join(realWS, "keep.txt"))
		if err != nil || string(updated) != "line1\nnew line\nline3\n" {
			t.Errorf("keep.txt = %q, err=%v", string(updated), err)
		}
		if _, err := os.Stat(filepath.Join(realWS, "obsolete.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("obsolete.txt should be deleted, stat err=%v", err)
		}
	})

	t.Run("UnifiedDiffMultiFileAddUpdateDelete", func(t *testing.T) {
		env, realWS := newTestEnv(t)
		if err := os.WriteFile(filepath.Join(realWS, "mod.txt"), []byte("a\nb\nc\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realWS, "del.txt"), []byte("remove me\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		unified := strings.Join([]string{
			"diff --git a/mod.txt b/mod.txt",
			"--- a/mod.txt",
			"+++ b/mod.txt",
			"@@ -1,3 +1,3 @@",
			" a",
			"-b",
			"+B",
			" c",
			"--- /dev/null",
			"+++ b/added.txt",
			"@@ -0,0 +1,2 @@",
			"+first",
			"+second",
			"--- a/del.txt",
			"+++ /dev/null",
			"@@ -1 +0,0 @@",
			"-remove me",
		}, "\n")

		res, err := patchTool.Execute(ctx, mustJSON(t, map[string]any{"patch": unified}), env)
		if err != nil {
			t.Fatalf("ApplyPatchTool unified: %v", err)
		}
		if !strings.Contains(res, "M mod.txt") || !strings.Contains(res, "A added.txt") || !strings.Contains(res, "D del.txt") {
			t.Errorf("unexpected summary:\n%s", res)
		}

		modBytes, _ := os.ReadFile(filepath.Join(realWS, "mod.txt"))
		if string(modBytes) != "a\nB\nc\n" {
			t.Errorf("mod.txt = %q", string(modBytes))
		}
		addBytes, _ := os.ReadFile(filepath.Join(realWS, "added.txt"))
		if string(addBytes) != "first\nsecond\n" {
			t.Errorf("added.txt = %q", string(addBytes))
		}
		if _, err := os.Stat(filepath.Join(realWS, "del.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("del.txt should be deleted, stat err=%v", err)
		}
	})

	t.Run("AtomicRollbackWhenSecondFileFailsToMatch", func(t *testing.T) {
		env, realWS := newTestEnv(t)
		origFirst := "one\ntwo\nthree\n"
		origSecond := "foo\nbar\n"
		if err := os.WriteFile(filepath.Join(realWS, "first.txt"), []byte(origFirst), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realWS, "second.txt"), []byte(origSecond), 0o644); err != nil {
			t.Fatal(err)
		}

		failingPatch := strings.Join([]string{
			"*** Begin Patch",
			"*** Update File: first.txt",
			"@@",
			" one",
			"-two",
			"+TWO",
			" three",
			"*** Update File: second.txt",
			"@@",
			" foo",
			"-NON_MATCHING_LINE",
			"+BAR",
			"*** End Patch",
		}, "\n")

		if _, err := patchTool.Execute(ctx, mustJSON(t, map[string]any{"patch": failingPatch}), env); err == nil {
			t.Fatalf("expected error when second file hunk fails to match")
		}

		gotFirst, err := os.ReadFile(filepath.Join(realWS, "first.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if string(gotFirst) != origFirst {
			t.Errorf("first.txt was modified despite patch failure: got %q, want %q", string(gotFirst), origFirst)
		}
		gotSecond, err := os.ReadFile(filepath.Join(realWS, "second.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if string(gotSecond) != origSecond {
			t.Errorf("second.txt was modified: got %q, want %q", string(gotSecond), origSecond)
		}
	})

	t.Run("CommitRollbackOnWriteFailure", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0555 does not block writes as root")
		}
		env, realWS := newTestEnv(t)
		origFirst := "before commit\n"
		if err := os.WriteFile(filepath.Join(realWS, "first.txt"), []byte(origFirst), 0o600); err != nil {
			t.Fatal(err)
		}
		roDir := filepath.Join(realWS, "rodir")
		if err := os.MkdirAll(roDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(roDir, 0o755)
		})

		patch := strings.Join([]string{
			"*** Begin Patch",
			"*** Update File: first.txt",
			"@@",
			"-before commit",
			"+after commit",
			"*** Add File: rodir/cannot_write.txt",
			"+nope",
			"*** End Patch",
		}, "\n")

		if _, err := patchTool.Execute(ctx, mustJSON(t, map[string]any{"patch": patch}), env); err == nil {
			t.Fatalf("expected error committing add in read-only dir")
		}
		gotFirst, err := os.ReadFile(filepath.Join(realWS, "first.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if string(gotFirst) != origFirst {
			t.Errorf("first.txt was not rolled back: got %q, want %q", string(gotFirst), origFirst)
		}
	})
}

// skillFixture writes <dir>/<name>/SKILL.md and returns its path.
func skillFixture(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	content := fmt.Sprintf("---\nname: %s\ndescription: %s description\n---\n%s\n", name, name, body)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// read_file may reach the global skill directories read-only, through symlinked
// HOME/XDG_CONFIG_HOME too, and nothing else outside the workspace. The write
// tools stay confined to the workspace.
func TestReadFileGlobalSkillAllowlist(t *testing.T) {
	ctx := context.Background()
	readTool := &ReadFileTool{}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	xdg := filepath.Join(root, "xdg")
	ws := filepath.Join(root, "workspace")
	for _, d := range []string{ws, home, xdg, filepath.Join(home, ".ssh")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	// HOME and XDG_CONFIG_HOME are symlinks, as on many real machines.
	homeLink, xdgLink := filepath.Join(root, "home-link"), filepath.Join(root, "xdg-link")
	for link, target := range map[string]string{homeLink: home, xdgLink: xdg} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink %s: %v", link, err)
		}
	}
	t.Setenv("HOME", homeLink)
	t.Setenv("XDG_CONFIG_HOME", xdgLink)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	env := &Env{Workspace: ws}

	type fixture struct {
		path string
		want string
	}
	var allowed []fixture
	linkForm := func(path string) string {
		return strings.ReplaceAll(strings.ReplaceAll(path, home, homeLink), xdg, xdgLink)
	}
	for i, dir := range []string{
		filepath.Join(xdg, "lyonex", "skills"),
		filepath.Join(home, ".agents", "skills"),
		filepath.Join(home, ".codex", "skills"),
		filepath.Join(home, ".claude", "skills"),
	} {
		name := fmt.Sprintf("skill-%d", i)
		path := skillFixture(t, dir, name, "body")
		want := fmt.Sprintf("1: ---\n2: name: %s\n3: description: %s description\n4: ---\n5: body\n", name, name)
		allowed = append(allowed, fixture{path, want}, fixture{linkForm(path), want})
	}
	for _, tc := range allowed {
		out, err := readTool.Execute(ctx, mustJSON(t, map[string]any{"path": tc.path}), env)
		if err != nil || out != tc.want {
			t.Errorf("read_file %s = (%q, %v), want (%q, nil)", tc.path, out, err, tc.want)
		}
	}

	if err := os.WriteFile(filepath.Join(home, ".ssh", "id_rsa"), []byte("PRIVATE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", "skills", ".DS_Store"), []byte("binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		filepath.Join(home, ".claude", "skills", "leak.md"):      filepath.Join(home, ".ssh", "id_rsa"),
		filepath.Join(home, ".claude", "skills", "evil"):         home,
		filepath.Join(home, ".codex", "skills", "loop", "inner"): filepath.Join(home, ".codex", "skills", "skill-2"),
	} {
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink %s: %v", link, err)
		}
	}
	var rejected []string
	for _, path := range []string{
		filepath.Join(home, ".ssh", "id_rsa"),
		filepath.Join(home, ".ssh"),
		filepath.Join(home, ".codex", "config.toml"),
		filepath.Join(home, ".codex", "skills"),
		filepath.Join(home, ".codex", "skillsX", "skill-2", "SKILL.md"),
		filepath.Join(home, ".claude", "skills", ".DS_Store"),
		skillFixture(t, filepath.Join(home, ".codex", "skills", ".system"), "launcher", "hidden"),
		skillFixture(t, filepath.Join(home, ".agents", "skills", ".git"), "hooks", "hidden"),
		filepath.Join(home, ".claude", "skills", "leak.md"),
		filepath.Join(home, ".claude", "skills", "evil", ".ssh", "id_rsa"),
		filepath.Join(home, ".codex", "skills", "loop", "inner", "SKILL.md"),
	} {
		rejected = append(rejected, path, linkForm(path))
	}
	for _, path := range rejected {
		if out, err := readTool.Execute(ctx, mustJSON(t, map[string]any{"path": path}), env); err == nil {
			t.Errorf("read_file %s succeeded with %q, want an error", path, out)
		}
	}

	// A "~/" target is never workspace-relative, and without a workspace a relative
	// path never resolves against the process directory either.
	noWS := &Env{}
	t.Chdir(filepath.Join(home, ".claude", "skills"))
	cases := map[string]string{
		"~/.claude/skills/skill-3/SKILL.md":         allowed[len(allowed)-1].want,
		"~/.codex/skills/.system/launcher/SKILL.md": "",
		"~/.ssh/id_rsa":        "",
		"~/.codex/config.toml": "",
		"skill-3/SKILL.md":     "",
		"../.ssh/id_rsa":       "",
	}
	for _, e := range []*Env{env, noWS} {
		for path, want := range cases {
			out, err := readTool.Execute(ctx, mustJSON(t, map[string]any{"path": path}), e)
			if want == "" {
				if err == nil {
					t.Errorf("read_file %q with workspace %q succeeded with %q, want an error", path, e.Workspace, out)
				}
				continue
			}
			if err != nil || out != want {
				t.Errorf("read_file %q with workspace %q = (%q, %v), want (%q, nil)", path, e.Workspace, out, err, want)
			}
		}
	}

	// Write tools and the other read tools stay confined to the workspace.
	target := allowed[4].path // ~/.codex/skills/skill-2/SKILL.md
	original, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"path": target}
	if _, err := (&WriteFileTool{}).Execute(ctx, mustJSON(t, map[string]any{"path": target, "content": "hacked"}), env); err == nil {
		t.Errorf("write_file wrote %s outside the workspace", target)
	}
	if _, err := (&EditFileTool{}).Execute(ctx, mustJSON(t, map[string]any{"path": target, "target": "body", "replacement": "hacked"}), env); err == nil {
		t.Errorf("edit_file edited %s outside the workspace", target)
	}
	patch := "*** Begin Patch\n*** Update File: " + target + "\n@@\n-body\n+hacked\n*** End Patch"
	if _, err := (&ApplyPatchTool{}).Execute(ctx, mustJSON(t, map[string]any{"patch": patch}), env); err == nil {
		t.Errorf("apply_patch patched %s outside the workspace", target)
	}
	if _, err := (&ListDirTool{}).Execute(ctx, mustJSON(t, args), env); err == nil {
		t.Errorf("list_dir listed %s outside the workspace", target)
	}
	if after, err := os.ReadFile(target); err != nil || string(after) != string(original) {
		t.Errorf("global skill changed through a write tool: %q (err %v)", after, err)
	}
}

// Without an engine loader, load_skill resolves skills from every directory
// Discover scans, matching names case-insensitively, with project skills
// winning over global ones.
func TestLoadSkillToolCompatGlobalSkills(t *testing.T) {
	ctx := context.Background()
	tool := &LoadSkillTool{}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	xdg := filepath.Join(root, "xdg")
	ws := filepath.Join(root, "workspace")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	global := map[string]string{
		"config-skill": skillFixture(t, filepath.Join(xdg, "lyonex", "skills"), "config-skill", "body"),
		"agents-skill": skillFixture(t, filepath.Join(home, ".agents", "skills"), "agents-skill", "body"),
		"codex-skill":  skillFixture(t, filepath.Join(home, ".codex", "skills"), "codex-skill", "body"),
		"claude-skill": skillFixture(t, filepath.Join(home, ".claude", "skills"), "claude-skill", "body"),
	}

	// No workspace: every compat directory still resolves.
	env := &Env{}
	for name, path := range global {
		want := fmt.Sprintf("Skill: %s (global)\nPath: %s\nDescription: %s description\n\nbody", name, path, name)
		out, err := tool.Execute(ctx, mustJSON(t, map[string]any{"name": strings.ToUpper(name)}), env)
		if err != nil || out != want {
			t.Errorf("load_skill %s = (%q, %v), want (%q, nil)", name, out, err, want)
		}
	}
	_, err := tool.Execute(ctx, mustJSON(t, map[string]any{"name": "nope"}), env)
	wantErr := `skill "nope" not found (available: agents-skill, claude-skill, codex-skill, config-skill)`
	if err == nil || err.Error() != wantErr {
		t.Errorf("missing skill error = %v, want %q", err, wantErr)
	}

	// Same names in the workspace win over the global copies, project scope first.
	env.Workspace = ws
	project := map[string]string{
		"codex-skill":  skillFixture(t, filepath.Join(ws, ".lyonex", "skills"), "codex-skill", "project body"),
		"claude-skill": skillFixture(t, filepath.Join(ws, ".agents", "skills"), "claude-skill", "project body"),
	}
	for name, path := range project {
		want := fmt.Sprintf("Skill: %s (project)\nPath: %s\nDescription: %s description\n\nproject body", name, path, name)
		out, err := tool.Execute(ctx, mustJSON(t, map[string]any{"name": name}), env)
		if err != nil || out != want {
			t.Errorf("load_skill %s with a workspace = (%q, %v), want (%q, nil)", name, out, err, want)
		}
	}
	if out, err := tool.Execute(ctx, mustJSON(t, map[string]any{"name": "agents-skill"}), env); err != nil || !strings.Contains(out, "Path: "+global["agents-skill"]+"\n") {
		t.Errorf("load_skill agents-skill = (%q, %v), want the global copy", out, err)
	}
}

func TestShellToolExecuteRich(t *testing.T) {
	env, _ := newTestEnv(t)
	for _, tc := range []struct {
		command, text string
		isError       bool
	}{
		{"echo 'exit code 2'; exit 0", "exit code 2", false},
		{"exit 2", "exit code 2", true},
		{"echo failed >&2; exit 2", "exit code 2\nfailed", true},
	} {
		args := mustJSON(t, map[string]string{"command": tc.command})
		out, err := (&ShellTool{}).ExecuteRich(context.Background(), args, env)
		if err != nil || out.Text != tc.text || out.IsError != tc.isError {
			t.Errorf("ExecuteRich(%q) = %+v, %v; want text %q, IsError %t", tc.command, out, err, tc.text, tc.isError)
		}
	}
}

func TestShellTool(t *testing.T) {
	ctx := context.Background()
	shell := &ShellTool{}

	t.Run("WorkspaceStdoutStderrAndExitCodes", func(t *testing.T) {
		env, realWS := newTestEnv(t)

		out, err := shell.Execute(ctx, mustJSON(t, map[string]any{
			"command": "pwd; echo out_msg; echo err_msg >&2",
		}), env)
		if err != nil {
			t.Fatalf("ShellTool normal: %v", err)
		}
		if !strings.Contains(out, realWS) || !strings.Contains(out, "out_msg") || !strings.Contains(out, "err_msg") {
			t.Errorf("unexpected output:\n%s", out)
		}

		silent, err := shell.Execute(ctx, mustJSON(t, map[string]any{
			"command": "true",
		}), env)
		if err != nil {
			t.Fatalf("ShellTool silent: %v", err)
		}
		if silent != "(no output, exit code 0)" {
			t.Errorf("silent = %q", silent)
		}

		nonZero, err := shell.Execute(ctx, mustJSON(t, map[string]any{
			"command": "echo failing; exit 7",
		}), env)
		if err != nil {
			t.Fatalf("ShellTool non-zero returned err=%v, want nil with exit code output", err)
		}
		if !strings.HasPrefix(nonZero, "exit code 7\n") || !strings.Contains(nonZero, "failing") {
			t.Errorf("unexpected nonZero output: %q", nonZero)
		}
	})

	t.Run("TimeoutKillsChildProcessGroup", func(t *testing.T) {
		env, realWS := newTestEnv(t)
		pidFile := filepath.Join(realWS, "timeout_child.pid")

		out, err := shell.ExecuteRich(ctx, mustJSON(t, map[string]any{
			"command":         fmt.Sprintf("echo started; sleep 30 & echo $! > %q; wait", pidFile),
			"timeout_seconds": 1,
		}), env)
		if !out.IsError || out.Text != "started" {
			t.Errorf("timeout output = %+v, want started with IsError", out)
		}
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected timeout error, got: %v", err)
		}
		childPID := waitForPIDFile(t, pidFile, 2*time.Second)
		waitProcessGone(t, childPID, 2*time.Second)
	})

	t.Run("ContextCancelKillsChildProcessGroup", func(t *testing.T) {
		env, realWS := newTestEnv(t)
		pidFile := filepath.Join(realWS, "cancel_child.pid")

		runCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		type execResult struct {
			out RichOutput
			err error
		}
		ch := make(chan execResult, 1)
		go func() {
			out, err := shell.ExecuteRich(runCtx, mustJSON(t, map[string]any{
				"command":         fmt.Sprintf("sleep 30 & echo $! > %q; wait", pidFile),
				"timeout_seconds": 30,
			}), env)
			ch <- execResult{out: out, err: err}
		}()

		childPID := waitForPIDFile(t, pidFile, 3*time.Second)
		cancel()

		select {
		case res := <-ch:
			if !res.out.IsError || res.err == nil || !strings.Contains(res.err.Error(), "cancelled") {
				t.Fatalf("expected cancellation error, got out=%+v err=%v", res.out, res.err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("ShellTool did not return promptly after ctx cancellation")
		}
		waitProcessGone(t, childPID, 2*time.Second)
	})
}

func TestShellTimeoutWithGrandchildHoldingPipe(t *testing.T) {
	env, realWS := newTestEnv(t)
	env.Sandbox = sandbox.ModeOff
	pidFile := filepath.Join(realWS, "detached_grandchild.pid")

	command := `setsid sh -c 'echo $$ > detached_grandchild.pid; exec sleep 30' & sleep 30`
	args := mustJSON(t, map[string]any{
		"command":         command,
		"timeout_seconds": 1,
	})

	type execResult struct {
		out     string
		err     error
		elapsed time.Duration
	}
	done := make(chan execResult, 1)
	go func() {
		start := time.Now()
		out, err := (&ShellTool{}).Execute(context.Background(), args, env)
		done <- execResult{out: out, err: err, elapsed: time.Since(start)}
	}()

	grandchildPID := waitForPIDFile(t, pidFile, 3*time.Second)
	t.Cleanup(func() {
		_ = syscall.Kill(-grandchildPID, syscall.SIGKILL)
		_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
	})

	select {
	case res := <-done:
		if res.err == nil || !strings.Contains(res.err.Error(), "timed out") {
			t.Fatalf("expected timeout error, got out=%q err=%v", res.out, res.err)
		}
		if res.elapsed >= 5*time.Second {
			t.Fatalf("1s timeout returned after %v, want well under 5s; the detached grandchild kept cmd.Wait blocked on the output pipe", res.elapsed)
		}
		if !processAlive(grandchildPID) {
			t.Fatalf("detached grandchild pid=%d did not survive the process-group kill", grandchildPID)
		}
		t.Logf("1s timeout with a pipe-holding detached grandchild returned in %v", res.elapsed)
	case <-time.After(10 * time.Second):
		t.Fatal("ShellTool.Execute did not return within 10s of a 1s timeout; the setsid grandchild holds the output pipe open")
	}
}

func TestTaskManagerWaitDelayWithGrandchildHoldingPipe(t *testing.T) {
	isolateToolDirs(t)
	ws := t.TempDir()
	tm := NewTaskManager()
	defer tm.KillAll()

	pidFile := filepath.Join(ws, "bg_grandchild.pid")
	start := time.Now()
	snap, err := tm.StartWithSandbox(ws, `setsid sh -c 'echo $$ > bg_grandchild.pid; exec sleep 30' &`, sandbox.ModeOff)
	if err != nil {
		t.Fatalf("StartWithSandbox: %v", err)
	}

	grandchildPID := waitForPIDFile(t, pidFile, 3*time.Second)
	t.Cleanup(func() {
		_ = syscall.Kill(-grandchildPID, syscall.SIGKILL)
		_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
	})

	ended := waitForTaskEnd(t, tm, snap.ID)
	elapsed := time.Since(start)
	if elapsed >= 5*time.Second {
		t.Fatalf("background wait finished after %v, want under 5s via WaitDelay", elapsed)
	}
	if ended.Status == TaskRunning {
		t.Fatalf("task still running after waitForTaskEnd: %+v", ended)
	}
	assertSlots(t, tm, 0)
	if !processAlive(grandchildPID) {
		t.Fatalf("detached grandchild pid=%d did not outlive parent exit", grandchildPID)
	}
}

func TestBoundedBuffer(t *testing.T) {
	b := newBoundedBuffer(64)
	chunkA := bytes.Repeat([]byte("A"), 40)
	chunkB := bytes.Repeat([]byte("B"), 50)

	if _, err := b.Write(chunkA); err != nil {
		t.Fatalf("Write A: %v", err)
	}
	if _, err := b.Write(chunkB); err != nil {
		t.Fatalf("Write B: %v", err)
	}
	got := b.String()
	want := strings.Repeat("A", 14) + strings.Repeat("B", 50)
	if got != want {
		t.Errorf("boundedBuffer tail = %q (len=%d), want %q (len=%d)", got, len(got), want, len(want))
	}

	// Single write larger than max keeps exact tail.
	big := "PREFIX_" + strings.Repeat("X", 100) + "_TAIL64"
	if _, err := b.Write([]byte(big)); err != nil {
		t.Fatalf("Write big: %v", err)
	}
	gotBig := b.String()
	if len(gotBig) != 64 || !strings.HasSuffix(gotBig, "_TAIL64") {
		t.Errorf("big tail corrupted: len=%d got=%q", len(gotBig), gotBig)
	}

	// Concurrent writes remain bounded and race-free.
	conc := newBoundedBuffer(256)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			msg := bytes.Repeat([]byte{byte('a' + id)}, 64)
			_, _ = conc.Write(msg)
			_ = conc.String()
		}(i)
	}
	wg.Wait()
	if len(conc.String()) > 256 {
		t.Errorf("concurrent boundedBuffer exceeded max: len=%d", len(conc.String()))
	}
}

func TestBoundedBufferOutput(t *testing.T) {
	b := newBoundedBuffer(10)
	if _, err := b.Write([]byte("abc")); err != nil {
		t.Fatalf("Write abc: %v", err)
	}
	if got := b.Output(); got != "abc" {
		t.Errorf("Output() before overflow = %q, want the plain buffer", got)
	}

	// 3 kept + 12 new = 15 total; the first 5 bytes are dropped.
	n, err := b.Write([]byte("defghijklmno"))
	if n != 12 || err != nil {
		t.Fatalf("Write = (%d, %v), want (12, nil) so the writer never sees a short write", n, err)
	}
	want := "[output truncated: omitted 5 bytes, showing last 10 of 15 bytes]\nfghijklmno"
	if got := b.Output(); got != want {
		t.Errorf("Output() = %q, want %q", got, want)
	}
	if got := b.String(); got != "fghijklmno" {
		t.Errorf("String() = %q, want the raw tail", got)
	}

	// A write at least as large as max keeps only its own tail.
	if _, err := b.Write([]byte("PQRSTUVWXYZ123")); err != nil {
		t.Fatalf("Write big: %v", err)
	}
	want = "[output truncated: omitted 19 bytes, showing last 10 of 29 bytes]\nTUVWXYZ123"
	if got := b.Output(); got != want {
		t.Errorf("Output() after big write = %q, want %q", got, want)
	}
	if n, err := b.Write(nil); n != 0 || err != nil {
		t.Errorf("empty Write = (%d, %v), want (0, nil)", n, err)
	}
	if got := b.Output(); got != want {
		t.Errorf("Output() after empty Write = %q, want %q", got, want)
	}
}

// A command producing more than the 64KB cap must run to EOF with exit 0 (the
// pipe is never closed early, so no SIGPIPE) and report exactly what was dropped.
func TestShellToolDrainsLargeOutput(t *testing.T) {
	ctx := context.Background()
	env, _ := newTestEnv(t)
	shell := &ShellTool{}

	const lines = 6000 // 6000 * 11 bytes + "TAIL_MARKER\n" = 66011 bytes
	out, err := shell.Execute(ctx, mustJSON(t, map[string]any{
		"command": fmt.Sprintf(`awk 'BEGIN { for (i = 0; i < %d; i++) printf "0123456789\n"; printf "TAIL_MARKER\n" }'`, lines),
	}), env)
	if err != nil {
		t.Fatalf("ShellTool large output: %v", err)
	}
	const total = lines*11 + len("TAIL_MARKER\n")
	notice := fmt.Sprintf("[output truncated: omitted %d bytes, showing last %d of %d bytes]\n", total-maxShellOutputBytes, maxShellOutputBytes, total)
	if !strings.HasPrefix(out, notice) {
		t.Errorf("output does not start with the truncation notice %q:\n%.120s", notice, out)
	}
	if !strings.HasSuffix(out, "\nTAIL_MARKER") || strings.Contains(out, "exit code") {
		t.Errorf("output was not drained to EOF with exit 0: suffix=%q", out[max(0, len(out)-40):])
	}
	if len(out) != len(notice)+maxShellOutputBytes-1 { // TrimSpace dropped the final newline
		t.Errorf("len(output) = %d, want %d (notice plus exactly the %d byte tail)", len(out), len(notice)+maxShellOutputBytes-1, maxShellOutputBytes)
	}
}

func TestBackgroundRunAndManageTaskTools(t *testing.T) {
	ctx := context.Background()
	bgTool := &BackgroundRunTool{}
	manageTool := &ManageTaskTool{}

	t.Run("StartListStatusAndLargeOutputTailRetention", func(t *testing.T) {
		env, _ := newTestEnv(t)

		// Empty list.
		emptyList, err := manageTool.Execute(ctx, mustJSON(t, map[string]any{"action": "list"}), env)
		if err != nil {
			t.Fatalf("ManageTaskTool list empty: %v", err)
		}
		if emptyList != "(no background tasks)" {
			t.Errorf("emptyList = %q", emptyList)
		}

		// Produce > 64KB output: HEAD_MARKER followed by 75KB filler and TAIL_MARKER.
		cmd := `printf 'HEAD_MARKER\n'; awk 'BEGIN { for (i=0; i<1200; i++) printf "line-%04d-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n", i }'; printf 'TAIL_MARKER\n'`
		startOut, err := bgTool.Execute(ctx, mustJSON(t, map[string]any{"command": cmd}), env)
		if err != nil {
			t.Fatalf("BackgroundRunTool start: %v", err)
		}
		if !strings.HasPrefix(startOut, "started task-1 ") {
			t.Fatalf("unexpected start output: %q", startOut)
		}

		listOut, err := manageTool.Execute(ctx, mustJSON(t, map[string]any{"action": "list"}), env)
		if err != nil {
			t.Fatalf("ManageTaskTool list: %v", err)
		}
		if !strings.Contains(listOut, "task-1 [") {
			t.Errorf("listOut missing task-1:\n%s", listOut)
		}

		// Wait for task completion.
		deadline := time.Now().Add(5 * time.Second)
		var snap *TaskSnapshot
		for time.Now().Before(deadline) {
			snap, err = env.Tasks.Status("task-1")
			if err != nil {
				t.Fatalf("Tasks.Status: %v", err)
			}
			if snap.Status != TaskRunning {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if snap.Status != TaskDone || snap.ExitCode != 0 {
			t.Fatalf("task did not finish cleanly: %+v", snap)
		}

		statusOut, err := manageTool.Execute(ctx, mustJSON(t, map[string]any{
			"action":  "status",
			"task_id": "task-1",
		}), env)
		if err != nil {
			t.Fatalf("ManageTaskTool status: %v", err)
		}
		if !strings.Contains(statusOut, "task-1 [done] exit=0") {
			t.Errorf("unexpected status header:\n%s", statusOut[:minInt(len(statusOut), 120)])
		}
		if !strings.Contains(snap.Output, "TAIL_MARKER") {
			t.Errorf("expected TAIL_MARKER to be preserved in bounded output")
		}
		if strings.Contains(snap.Output, "HEAD_MARKER") {
			t.Errorf("expected HEAD_MARKER to be evicted when output > 64KB")
		}
		// The retained tail is capped at 64KB and preceded by one truncation notice line
		// whose byte counts add up.
		notice, tail, _ := strings.Cut(snap.Output, "\n")
		var omitted, kept, total int
		if _, err := fmt.Sscanf(notice, "[output truncated: omitted %d bytes, showing last %d of %d bytes]", &omitted, &kept, &total); err != nil {
			t.Fatalf("truncation notice = %q, want the [output truncated: ...] format", notice)
		}
		if omitted <= 0 || kept != maxShellOutputBytes || len(tail) != kept || omitted+kept != total {
			t.Errorf("truncation notice %q with tail len %d, want omitted > 0, kept = tail len = %d and omitted+kept = total", notice, len(tail), maxShellOutputBytes)
		}
		// Verify lines in the retained tail are well-formed.
		if !strings.HasSuffix(strings.TrimSpace(snap.Output), "TAIL_MARKER") {
			t.Errorf("tail appears corrupted: suffix=%q", snap.Output[max(0, len(snap.Output)-64):])
		}
	})

	t.Run("KillTerminatesProcessGroup", func(t *testing.T) {
		env, realWS := newTestEnv(t)
		pidFile := filepath.Join(realWS, "bg_child.pid")

		startOut, err := bgTool.Execute(ctx, mustJSON(t, map[string]any{
			"command": fmt.Sprintf("sleep 30 & echo $! > %q; wait", pidFile),
		}), env)
		if err != nil {
			t.Fatalf("BackgroundRunTool start: %v", err)
		}
		if !strings.Contains(startOut, "started task-1") {
			t.Fatalf("unexpected startOut: %q", startOut)
		}
		childPID := waitForPIDFile(t, pidFile, 3*time.Second)

		killOut, err := manageTool.Execute(ctx, mustJSON(t, map[string]any{
			"action":  "kill",
			"task_id": "task-1",
		}), env)
		if err != nil {
			t.Fatalf("ManageTaskTool kill: %v", err)
		}
		if killOut != "killed task-1" {
			t.Errorf("killOut = %q", killOut)
		}

		snap, err := env.Tasks.Status("task-1")
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if snap.Status != TaskKilled {
			t.Errorf("status after kill = %q, want %q", snap.Status, TaskKilled)
		}
		waitProcessGone(t, childPID, 2*time.Second)
	})
}

// runningSlots reads the reserved slot count and the number of TaskRunning tasks under
// the manager's own lock order, so the two must agree whenever tm.mu is held.
func runningSlots(t *testing.T, tm *TaskManager) (active, running int) {
	t.Helper()
	tm.mu.Lock()
	defer tm.mu.Unlock()
	active = tm.active
	for _, bt := range tm.tasks {
		bt.mu.Lock()
		if bt.Status == TaskRunning {
			running++
		}
		bt.mu.Unlock()
	}
	return active, running
}

func assertSlots(t *testing.T, tm *TaskManager, want int) {
	t.Helper()
	if active, running := runningSlots(t, tm); active != want || running != want {
		t.Fatalf("slots active=%d running=%d, want both %d", active, running, want)
	}
}

func isLimitError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, fmt.Sprintf("%d/%d running", MaxBackgroundTasks, MaxBackgroundTasks)) && strings.Contains(msg, "manage_task")
}

// TestTaskManagerMaxBackgroundTasksLimit drives more concurrent starters than slots
// through both entry points, then proves a kill frees exactly one slot, a failed spawn
// rolls its reservation back, and kill/status/list can race starters without losing
// or double-counting a slot. Run with -race for the lock-order evidence.
func TestTaskManagerMaxBackgroundTasksLimit(t *testing.T) {
	isolateToolDirs(t)
	ctx := context.Background()
	ws := t.TempDir()
	tm := NewTaskManager()
	defer tm.KillAll()
	bg := &BackgroundRunTool{}
	env := &Env{Workspace: ws, Sandbox: sandbox.ModeOff, Tasks: tm}
	bgArgs := mustJSON(t, map[string]any{"command": "sleep 30"})

	type result struct {
		id  string
		err error
	}
	const attempts = 32
	results := make(chan result, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				snap, err := tm.StartWithSandbox(ws, "sleep 30", sandbox.ModeOff)
				if err != nil {
					results <- result{err: err}
					return
				}
				results <- result{id: snap.ID}
				return
			}
			out, err := bg.Execute(ctx, bgArgs, env)
			if err != nil {
				results <- result{err: err}
				return
			}
			var id string
			if _, err := fmt.Sscanf(out, "started %s", &id); err != nil {
				results <- result{err: fmt.Errorf("parse %q: %w", out, err)}
				return
			}
			results <- result{id: id}
		}(i)
	}
	wg.Wait()
	close(results)

	var started []string
	refused := 0
	for r := range results {
		if r.err != nil {
			if !isLimitError(r.err) {
				t.Fatalf("unexpected start error: %v", r.err)
			}
			refused++
			continue
		}
		started = append(started, r.id)
	}
	if len(started) != MaxBackgroundTasks || refused != attempts-MaxBackgroundTasks {
		t.Fatalf("started=%d refused=%d, want %d and %d", len(started), refused, MaxBackgroundTasks, attempts-MaxBackgroundTasks)
	}
	assertSlots(t, tm, MaxBackgroundTasks)
	for _, s := range tm.List() {
		if s.Status != TaskRunning || s.PID <= 0 || !processAlive(s.PID) {
			t.Fatalf("task %+v is not a live running process", s)
		}
	}

	// The 17th start is refused with guidance through both entry points.
	if _, err := tm.StartWithSandbox(ws, "true", sandbox.ModeOff); !isLimitError(err) {
		t.Fatalf("17th StartWithSandbox error = %v, want the limit error", err)
	}
	if _, err := bg.Execute(ctx, bgArgs, env); !isLimitError(err) {
		t.Fatalf("17th background_run error = %v, want the limit error", err)
	}
	assertSlots(t, tm, MaxBackgroundTasks)

	// Kill frees exactly one slot and it can be refilled.
	if err := tm.Kill(started[0]); err != nil {
		t.Fatalf("Kill %s: %v", started[0], err)
	}
	if snap := waitForTaskEnd(t, tm, started[0]); snap.Status != TaskKilled {
		t.Fatalf("killed task ended %+v", snap)
	}
	assertSlots(t, tm, MaxBackgroundTasks-1)
	refill, err := tm.StartWithSandbox(ws, "sleep 30", sandbox.ModeOff)
	if err != nil {
		t.Fatalf("refill after kill: %v", err)
	}
	started = append(started[1:], refill.ID)
	assertSlots(t, tm, MaxBackgroundTasks)

	// A start that reserves a slot and then cannot spawn rolls the slot back.
	if err := tm.Kill(started[0]); err != nil {
		t.Fatalf("Kill %s: %v", started[0], err)
	}
	waitForTaskEnd(t, tm, started[0])
	if _, err := tm.StartWithSandbox(filepath.Join(ws, "missing"), "true", sandbox.ModeOff); err == nil || isLimitError(err) {
		t.Fatalf("start in missing dir error = %v, want a spawn failure rather than the limit", err)
	}
	assertSlots(t, tm, MaxBackgroundTasks-1)
	rolled, err := tm.StartWithSandbox(ws, "sleep 30", sandbox.ModeOff)
	if err != nil {
		t.Fatalf("start after rolled-back failure: %v", err)
	}
	started = append(started[1:], rolled.ID)
	assertSlots(t, tm, MaxBackgroundTasks)

	// Natural completion (both TaskDone and TaskFailed) releases the slot too, allowing refill back to 16.
	if err := tm.Kill(started[0]); err != nil {
		t.Fatalf("Kill %s: %v", started[0], err)
	}
	waitForTaskEnd(t, tm, started[0])
	started = started[1:]

	quick, err := tm.StartWithSandbox(ws, "true", sandbox.ModeOff)
	if err != nil {
		t.Fatalf("start short task: %v", err)
	}
	if snap := waitForTaskEnd(t, tm, quick.ID); snap.Status != TaskDone || snap.ExitCode != 0 {
		t.Fatalf("short task ended %+v", snap)
	}
	assertSlots(t, tm, len(started))

	failing, err := tm.StartWithSandbox(ws, "false", sandbox.ModeOff)
	if err != nil {
		t.Fatalf("start failing task after TaskDone: %v", err)
	}
	if snap := waitForTaskEnd(t, tm, failing.ID); snap.Status != TaskFailed || snap.ExitCode == 0 {
		t.Fatalf("failing task ended %+v, want TaskFailed", snap)
	}
	assertSlots(t, tm, len(started))

	refillAfterNatural, err := tm.StartWithSandbox(ws, "sleep 30", sandbox.ModeOff)
	if err != nil {
		t.Fatalf("refill after natural completion: %v", err)
	}
	started = append(started, refillAfterNatural.ID)
	assertSlots(t, tm, MaxBackgroundTasks)
	if _, err := tm.StartWithSandbox(ws, "true", sandbox.ModeOff); !isLimitError(err) {
		t.Fatalf("17th after natural refill error = %v, want the limit error", err)
	}

	// Kill, status and list race against starters; afterwards every slot is accounted for.
	var racers sync.WaitGroup
	for i := 0; i < 8; i++ {
		racers.Add(1)
		go func() {
			defer racers.Done()
			for j := 0; j < 20; j++ {
				_ = tm.List()
				_, _ = tm.Status(fmt.Sprintf("task-%d", j%40+1))
				_ = tm.Kill(fmt.Sprintf("task-%d", j%40+1))
				_, _ = tm.StartWithSandbox(ws, "true", sandbox.ModeOff)
			}
		}()
	}
	racers.Wait()
	tm.KillAll()
	assertSlots(t, tm, 0)

	// After a full kill all 16 slots are back; a double release would admit a 17th.
	for i := 0; i < MaxBackgroundTasks; i++ {
		if _, err := tm.StartWithSandbox(ws, "sleep 30", sandbox.ModeOff); err != nil {
			t.Fatalf("restart %d after KillAll: %v", i, err)
		}
	}
	if _, err := tm.StartWithSandbox(ws, "sleep 30", sandbox.ModeOff); !isLimitError(err) {
		t.Fatalf("17th after KillAll error = %v, want the limit error", err)
	}
	assertSlots(t, tm, MaxBackgroundTasks)
}

// TestTaskManagerSessionAndCompletedHistoryCap covers session attribution and the
// finished-task history cap: beyond MaxCompletedBackgroundTasks the oldest
// finished tasks are pruned while running tasks, however old, are never dropped.
func TestTaskManagerSessionAndCompletedHistoryCap(t *testing.T) {
	isolateToolDirs(t)
	ctx := context.Background()
	ws := t.TempDir()
	tm := NewTaskManager()
	defer tm.KillAll()

	var finished []string // tasks that reached a terminal state, in start order
	start := func(sessionID, command string) TaskSnapshot {
		t.Helper()
		snap, err := tm.StartWithSession(ws, sessionID, command, sandbox.ModeOff)
		if err != nil {
			t.Fatalf("StartWithSession(%q, %q): %v", sessionID, command, err)
		}
		if snap.WorkDir != ws {
			t.Errorf("snapshot WorkDir = %q, want %q", snap.WorkDir, ws)
		}
		return *snap
	}
	finish := func(sessionID, command string) TaskSnapshot {
		t.Helper()
		snap := start(sessionID, command)
		end := waitForTaskEnd(t, tm, snap.ID)
		finished = append(finished, snap.ID)
		return end
	}

	// An explicit session wins, a blank one falls back to the bound session, and
	// both are optional.
	if got := finish("", "true").SessionID; got != "" {
		t.Errorf("blank session with nothing bound = %q, want empty", got)
	}
	tm.SetSession("bound-session")
	if got := tm.Session(); got != "bound-session" {
		t.Errorf("Session() = %q, want bound-session", got)
	}
	if got := finish("", "true").SessionID; got != "bound-session" {
		t.Errorf("blank session = %q, want the bound session", got)
	}
	if got := finish("explicit-session", "true").SessionID; got != "explicit-session" {
		t.Errorf("explicit session = %q, want explicit-session", got)
	}
	if snap := finish("", "true"); snap.SessionID != "bound-session" || snap.Status != TaskDone {
		t.Errorf("finished snapshot = %+v, want the bound session and TaskDone", snap)
	}
	if sandbox.Supported() {
		snap, err := tm.Start(ws, "true")
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitForTaskEnd(t, tm, snap.ID)
		finished = append(finished, snap.ID)
		if snap.SessionID != "bound-session" || snap.WorkDir != ws {
			t.Errorf("Start snapshot = %+v, want the bound session and work dir %s", snap, ws)
		}
	}

	bg := &BackgroundRunTool{}
	for _, tc := range []struct {
		name        string
		bound, want string
	}{
		{name: "env session wins over the bound one", bound: "tm-session", want: "env-session"},
		{name: "blank env session falls back to the bound one", bound: "tm-session", want: "tm-session"},
		{name: "no session anywhere", bound: "", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tm.SetSession(tc.bound)
			env := &Env{Workspace: ws, SessionID: "env-session", Sandbox: sandbox.ModeOff, Tasks: tm}
			if tc.want != "env-session" {
				env.SessionID = ""
			}
			out, err := bg.Execute(ctx, mustJSON(t, map[string]any{"command": "true"}), env)
			if err != nil {
				t.Fatalf("background_run: %v", err)
			}
			var id string
			if _, err := fmt.Sscanf(out, "started %s", &id); err != nil {
				t.Fatalf("parse %q: %v", out, err)
			}
			if snap := waitForTaskEnd(t, tm, id); snap.SessionID != tc.want || snap.WorkDir != ws {
				t.Errorf("snapshot = %+v, want session %q and work dir %s", snap, tc.want, ws)
			}
			finished = append(finished, id)
		})
	}
	tm.SetSession("")

	// Runners older than every surviving finished task must survive every prune.
	var runners []string
	for i := 0; i < 2; i++ {
		runners = append(runners, start("", "sleep 30").ID)
	}
	killed := start("", "sleep 30")
	if err := tm.Kill(killed.ID); err != nil {
		t.Fatalf("Kill %s: %v", killed.ID, err)
	}
	if snap := waitForTaskEnd(t, tm, killed.ID); snap.Status != TaskKilled {
		t.Errorf("killed task ended %+v", snap)
	}
	finished = append(finished, killed.ID)
	if snap := finish("", "false"); snap.Status != TaskFailed {
		t.Errorf("failing task ended %+v", snap)
	}
	for i := len(finished); i <= MaxCompletedBackgroundTasks+2; i++ {
		finish("", "true")
	}

	assertHistory := func(step string) {
		t.Helper()
		var running []string
		var completed []TaskSnapshot
		for _, s := range tm.List() {
			if s.Status == TaskRunning {
				running = append(running, s.ID)
			} else {
				completed = append(completed, s)
			}
		}
		// Finished keeps completion order; List keeps start order, so compare by end time.
		slices.SortStableFunc(completed, func(a, b TaskSnapshot) int { return a.EndedAt.Compare(b.EndedAt) })
		var kept []string
		for _, s := range completed {
			kept = append(kept, s.ID)
		}
		if !slices.Equal(kept, finished[len(finished)-MaxCompletedBackgroundTasks:]) {
			t.Errorf("%s: completed tasks = %v, want the newest %d of %v", step, kept, MaxCompletedBackgroundTasks, finished)
		}
		for _, id := range finished[:len(finished)-MaxCompletedBackgroundTasks] {
			if _, err := tm.Status(id); err == nil || !strings.Contains(err.Error(), "not found") {
				t.Errorf("%s: Status(%s) = %v, want a pruned-task error", step, id, err)
			}
		}
		if !slices.Equal(running, runners) {
			t.Errorf("%s: running tasks = %v, want the never-pruned runners %v", step, running, runners)
		}
	}
	assertHistory("after overflow")
	if pruned := len(finished) - MaxCompletedBackgroundTasks; pruned < 3 {
		t.Fatalf("only %d tasks pruned, want the killed and failed ones among them", pruned)
	}

	// Killing a runner finishes it and prunes exactly one more finished task.
	if err := tm.Kill(runners[0]); err != nil {
		t.Fatalf("Kill %s: %v", runners[0], err)
	}
	waitForTaskEnd(t, tm, runners[0])
	finished = append(finished, runners[0])
	runners = runners[1:]
	assertHistory("after kill")
}

func TestWebFetchTool(t *testing.T) {
	ctx := context.Background()
	env, _ := newTestEnv(t)

	strictTool := &WebFetchTool{}

	// Blocks plain http:// when AllowInsecureHTTPForTest is false.
	if _, err := strictTool.Execute(ctx, mustJSON(t, map[string]any{
		"url": "http://example.com/page",
	}), env); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Errorf("expected https-only error for http://, got: %v", err)
	}

	// Blocks SSRF targets.
	ssrfTargets := []string{
		"https://localhost/secret",
		"https://sub.localhost/secret",
		"https://service.local/secret",
		"https://127.0.0.1/secret",
		"https://10.0.0.1/secret",
		"https://169.254.169.254/latest/meta-data/",
		"https://100.64.0.1/internal",
		"https://[::1]/secret",
	}
	for _, target := range ssrfTargets {
		_, err := strictTool.Execute(ctx, mustJSON(t, map[string]any{"url": target}), env)
		if err == nil || !strings.Contains(err.Error(), "SSRF blocked") {
			t.Errorf("target %q: expected SSRF blocked error, got: %v", target, err)
		}
	}

	// Fetches HTML from httptest.Server when test flags are enabled and strips script/style/noscript.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<!doctype html>
<html>
<head>
<title>Test Page</title>
<style>body { color: red; display: none; }</style>
<script type="text/javascript">console.log("secret_script");</script>
</head>
<body>
<h1>Hello Lyonex</h1>
<noscript>js disabled text</noscript>
<p>Welcome &amp; enjoy &lt;testing&gt;.</p>
<script>alert("xss")</script>
</body>
</html>`)
		case "/error":
			http.NotFound(w, r)
		default:
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprint(w, "0123456789ABCDEF")
		}
	}))
	defer srv.Close()

	testTool := &WebFetchTool{
		AllowInsecureHTTPForTest: true,
		AllowPrivateForTest:      true,
	}

	text, err := testTool.Execute(ctx, mustJSON(t, map[string]any{
		"url": srv.URL + "/page",
	}), env)
	if err != nil {
		t.Fatalf("WebFetchTool fetch HTML: %v", err)
	}
	if !strings.Contains(text, "Test Page") || !strings.Contains(text, "Hello Lyonex") || !strings.Contains(text, "Welcome & enjoy <testing>.") {
		t.Errorf("missing expected extracted text:\n%s", text)
	}
	for _, forbidden := range []string{"secret_script", "color: red", "alert", "js disabled text", "<script", "<style", "<h1>"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("HTML extraction leaked %q in:\n%s", forbidden, text)
		}
	}

	// Truncation with max_chars.
	trunc, err := testTool.Execute(ctx, mustJSON(t, map[string]any{
		"url":       srv.URL + "/plain",
		"max_chars": 10,
	}), env)
	if err != nil {
		t.Fatalf("WebFetchTool max_chars: %v", err)
	}
	if !strings.HasPrefix(trunc, "0123456789\n... (truncated)") {
		t.Errorf("unexpected truncation output: %q", trunc)
	}

	// HTTP >= 400 error.
	if _, err := testTool.Execute(ctx, mustJSON(t, map[string]any{
		"url": srv.URL + "/error",
	}), env); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("expected HTTP 404 error, got: %v", err)
	}
}

func TestAskQuestionTool(t *testing.T) {
	ctx := context.Background()
	tool := &AskQuestionTool{}
	args := mustJSON(t, map[string]any{
		"question":     "Which database?",
		"options":      []string{"SQLite", "Postgres"},
		"multi_select": true,
	})

	// Empty question rejected.
	if _, err := tool.Execute(ctx, mustJSON(t, map[string]any{
		"question": "   ",
		"options":  []string{"A"},
	}), &Env{}); err == nil {
		t.Errorf("expected error for empty question")
	}

	// Nil handler fallback.
	out, err := tool.Execute(ctx, args, &Env{})
	if err != nil {
		t.Fatalf("nil handler: %v", err)
	}
	if !strings.Contains(out, "non-interactive mode") {
		t.Errorf("unexpected nil handler output: %q", out)
	}

	// Custom response.
	out, err = tool.Execute(ctx, args, &Env{
		AskQuestion: func(ctx context.Context, req QuestionRequest) (QuestionResponse, error) {
			if req.Question != "Which database?" || !req.MultiSelect || len(req.Options) != 2 {
				t.Errorf("unexpected QuestionRequest: %+v", req)
			}
			return QuestionResponse{Custom: "DuckDB"}, nil
		},
	})
	if err != nil || out != "User custom response: DuckDB" {
		t.Errorf("custom response: out=%q err=%v", out, err)
	}

	// Selected options.
	out, err = tool.Execute(ctx, args, &Env{
		AskQuestion: func(ctx context.Context, req QuestionRequest) (QuestionResponse, error) {
			return QuestionResponse{Selected: []string{"SQLite", "Postgres"}}, nil
		},
	})
	if err != nil || out != "User selected: SQLite, Postgres" {
		t.Errorf("selected response: out=%q err=%v", out, err)
	}

	// Cancelled response.
	out, err = tool.Execute(ctx, args, &Env{
		AskQuestion: func(ctx context.Context, req QuestionRequest) (QuestionResponse, error) {
			return QuestionResponse{Canceled: true}, nil
		},
	})
	if err != nil || out != "User cancelled the question." {
		t.Errorf("cancelled response: out=%q err=%v", out, err)
	}

	// Handler error propagates.
	if _, err := tool.Execute(ctx, args, &Env{
		AskQuestion: func(ctx context.Context, req QuestionRequest) (QuestionResponse, error) {
			return QuestionResponse{}, errors.New("ui closed")
		},
	}); err == nil || !strings.Contains(err.Error(), "ui closed") {
		t.Errorf("expected handler error, got: %v", err)
	}
}

func TestDefaultRegistry(t *testing.T) {
	reg := NewDefaultRegistry()
	names := reg.Names()
	if len(names) != 20 {
		t.Fatalf("expected 20 built-in tools, got %d: %v", len(names), names)
	}
	defs := reg.ToolDefs()
	if len(defs) != len(names) {
		t.Fatalf("ToolDefs len = %d, want %d", len(defs), len(names))
	}
	if tool, ok := reg.Get("apply_patch"); !ok || tool.Capability() != permissions.CapWrite {
		t.Errorf("apply_patch lookup/capability unexpected: ok=%v tool=%v", ok, tool)
	}
	if tool, ok := reg.Get("task"); !ok || tool.Name() != "delegate" {
		t.Errorf("task alias lookup unexpected: ok=%v tool=%v", ok, tool)
	}
}
