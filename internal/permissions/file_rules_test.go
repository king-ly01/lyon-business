package permissions

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFileRules(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, commandFile), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestFileRuleDecisions(t *testing.T) {
	cfg := filepath.Join(isolateConfig(t), "lyon-business")
	ws := t.TempDir()
	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if d, ask, err := m.EvaluateFile("read_file", []string{filepath.Join(ws, "x")}); err != nil || d != "" || ask {
		t.Fatalf("no rules: %q %v %v", d, ask, err)
	}
	if err := m.CheckSnapshotReads(); err != nil {
		t.Fatalf("no rules: %v", err)
	}
	// Command rules keep working next to path rules.
	writeFileRules(t, cfg, `{"allow":["command_prefix(echo)"],"deny":["read_file(~/.ssh/id_rsa)"]}`)
	writeFileRules(t, filepath.Join(ws, ".lyon-business"), `{"deny":["read_file(.env)","write_file(secrets/../lock.txt)","command(git clean -fd)"],"ask":["list_dir(secrets/)","edit_file(src/generated)"]}`)
	if d, _, err := m.EvaluateCommand("shell", "echo ok"); err != nil || d != Allow {
		t.Fatalf("echo: %q %v", d, err)
	}
	if d, _, err := m.EvaluateCommand("shell", "git clean -fd"); err != nil || d != Deny {
		t.Fatalf("git clean: %q %v", d, err)
	}
	check := func(tool string, path string, want Decision, force bool) {
		t.Helper()
		d, ask, err := m.EvaluateFile(tool, []string{path})
		if err != nil || d != want || ask != force {
			t.Fatalf("%s %s: %q forced=%v err=%v (want %q %v)", tool, path, d, ask, err, want, force)
		}
	}
	check("read_file", filepath.Join(ws, ".env"), Deny, false)
	check("read_file", filepath.Join(ws, "sub", "..", ".env"), Deny, false)
	check("read_file", filepath.Join(ws, ".env", "x"), Deny, false)
	check("view_image", filepath.Join(ws, ".env"), Deny, false)
	check("list_dir", filepath.Join(ws, ".env"), "", false)
	check("read_file", filepath.Join(ws, ".env.example"), "", false)
	check("write_file", filepath.Join(ws, "lock.txt"), Deny, false)
	check("edit_file", filepath.Join(ws, "lock.txt"), Deny, false)
	check("apply_patch", filepath.Join(ws, "lock.txt"), Deny, false)
	check("write_file", filepath.Join(ws, "secrets", "lock.txt"), "", false)
	check("list_dir", filepath.Join(ws, "secrets"), Ask, true)
	check("list_dir", filepath.Join(ws, "secrets", "sub"), Ask, true)
	check("list_dir", filepath.Join(ws), "", false)
	check("edit_file", filepath.Join(ws, "src", "generated", "x.go"), Ask, true)
	check("write_file", filepath.Join(ws, "src", "generated", "x.go"), Ask, true)
	check("apply_patch", filepath.Join(ws, "src", "generated", "x.go"), Ask, true)
	check("find_files", filepath.Join(ws, "secrets"), Ask, true)
	check("find_files", filepath.Join(ws), Ask, true)
	check("find_files", filepath.Join(ws, "src"), "", false)
	check("grep_search", filepath.Join(ws, "src", "generated", "x.go"), "", false)
	check("grep_search", filepath.Join(ws, ".env"), Deny, false)
	check("grep_search", filepath.Join(ws), Deny, false)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	check("read_file", filepath.Join(home, ".ssh", "id_rsa"), Deny, false)
	check("read_file", filepath.Join(ws, ".ssh", "id_rsa"), "", false)
	// A path rule's ask is mandatory: neither auto approval nor a grant reaches it.
	if err := m.SetGlobalAutoApprove(true); err != nil {
		t.Fatal(err)
	}
	m.GrantSession(CapWrite, "edit_file")
	m.GrantSession(CapRead, "list_dir")
	if d, _ := m.EvaluateTool(CapWrite, "edit_file"); d != Allow {
		t.Fatalf("auto approval: %q", d)
	}
	check("edit_file", filepath.Join(ws, "src", "generated", "x.go"), Ask, true)
	check("list_dir", filepath.Join(ws, "secrets"), Ask, true)
	// Delegates inherit the parent's path rules against their own workspace.
	child := m.CloneForDelegate(filepath.Join(ws, "worktree"), false, true)
	check = func(tool string, path string, want Decision, force bool) {
		t.Helper()
		d, ask, err := child.EvaluateFile(tool, []string{path})
		if err != nil || d != want || ask != force {
			t.Fatalf("child %s %s: %q forced=%v err=%v (want %q %v)", tool, path, d, ask, err, want, force)
		}
	}
	check("write_file", filepath.Join(ws, "worktree", "lock.txt"), Deny, false)
	check("write_file", filepath.Join(ws, "worktree", "other.txt"), "", false)
	check("read_file", filepath.Join(ws, "lock.txt"), "", false)
	// Writes do not block a workspace copy, reads and listings do. The rule is named
	// as the system spells it, with the separator filepath.Clean leaves.
	if err := m.CheckSnapshotReads(); err == nil || !errors.Is(err, ErrSnapshotReads) || !strings.Contains(err.Error(), "read_file("+filepath.Join("~", ".ssh", "id_rsa")+")") {
		t.Fatalf("snapshot reads: %v", err)
	}
	writeFileRules(t, cfg, `{"deny":["write_file(~/.config/lyon-business/permissions.json)"]}`)
	if err := m.CheckSnapshotReads(); err == nil || !strings.Contains(err.Error(), "deny read_file(.env) in") {
		t.Fatalf("project read: %v", err)
	}
	writeFileRules(t, filepath.Join(ws, ".lyon-business"), `{"deny":["write_file(lock.txt)"],"ask":["edit_file(src/generated)"]}`)
	if err := m.CheckSnapshotReads(); err != nil {
		t.Fatalf("write rules only: %v", err)
	}
	writeFileRules(t, filepath.Join(ws, ".lyon-business"), `{"ask":["list_dir(secrets)"]}`)
	if err := m.CheckSnapshotReads(); err == nil || !strings.Contains(err.Error(), "ask list_dir(secrets)") {
		t.Fatalf("list ask: %v", err)
	}
	writeFileRules(t, filepath.Join(ws, ".lyon-business"), `{"deny":["view_image(logo.png)"]}`)
	if err := m.CheckSnapshotReads(); err == nil || !strings.Contains(err.Error(), "deny view_image(logo.png)") {
		t.Fatalf("view ask: %v", err)
	}
}

func TestFileRuleInvalidFiles(t *testing.T) {
	cfg := filepath.Join(isolateConfig(t), "lyon-business")
	ws := t.TempDir()
	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"allow":["read_file(.env)"]}`,
		`{"allow":["command_prefix(echo)","list_dir(secrets)"]}`,
		`{"deny":["read_file()"]}`,
		`{"deny":["read_file( )"]}`,
		`{"deny":["read_file(a\nb)"]}`,
		`{"deny":["read_file(` + strings.Repeat("a", 4097) + `)"]}`,
		`{"deny":["read_file(.env)"],"ask":["command_prefix(git;)"]}`,
		`{"deny":["read_filex(.env)"]}`,
	} {
		writeFileRules(t, cfg, bad)
		if d, _, err := m.EvaluateFile("read_file", []string{filepath.Join(ws, ".env")}); err == nil || d != Deny {
			t.Fatalf("accepted %s: %q %v", bad, d, err)
		}
		if d, _, err := m.EvaluateCommand("shell", "echo ok"); err == nil || d != Deny {
			t.Fatalf("command accepted %s: %q %v", bad, d, err)
		}
		if err := m.CheckSnapshotReads(); err == nil || !errors.Is(err, ErrSnapshotReads) {
			t.Fatalf("snapshot accepted %s: %v", bad, err)
		}
	}
	// The global file is clear again; a broken project file still fails closed.
	writeFileRules(t, cfg, `{"deny":["write_file(lock.txt)"]}`)
	writeFileRules(t, filepath.Join(ws, ".lyon-business"), `{"deny":["read_file(.env)"}`)
	if d, _, err := m.EvaluateFile("write_file", []string{filepath.Join(ws, "x")}); err == nil || d != Deny {
		t.Fatalf("project: %q %v", d, err)
	}
	if err := m.CheckSnapshotReads(); err == nil || !errors.Is(err, ErrSnapshotReads) {
		t.Fatalf("project snapshot: %v", err)
	}
	// A project file cannot turn its rules off with allow either.
	writeFileRules(t, filepath.Join(ws, ".lyon-business"), `{"allow":["read_file(.env)"]}`)
	if _, _, err := m.EvaluateFile("read_file", []string{filepath.Join(ws, ".env")}); err == nil {
		t.Fatal("project allow accepted")
	}
}

func TestFilePathKey(t *testing.T) {
	defer func(v bool) { windowsPaths = v }(windowsPaths)
	if pathKey("a/../b/") != pathKey("b") || pathKey("a//b") != pathKey("a/b") {
		t.Fatal("clean")
	}
	// Case is folded exactly where the filesystem ignores it.
	if folded := pathKey("A/B") == pathKey("a/b"); folded != windowsPaths {
		t.Fatalf("case folded = %v with windowsPaths = %v", folded, windowsPaths)
	}
	windowsPaths = true
	for _, same := range [][2]string{
		{`C:/Users/Bob/Secret.txt`, `c:\users\bob\secret.TXT`},
		{`C:\Users\Bob\secret.txt.`, `C:\Users\Bob\secret.txt`},
		{`C:\Users\Bob\secret.txt . .`, `C:\Users\Bob\secret.txt`},
		{`\\Server\Share\dir\..\x`, `\\server\share\x`},
		// An alternate data stream is content of the same file, "::$DATA" names its
		// default stream, and the drive letter is not a stream name.
		{`C:\Users\Bob\secret.txt:hidden`, `C:\Users\Bob\secret.txt`},
		{`C:\Users\Bob\secret.txt:stream:$DATA`, `C:\Users\Bob\secret.txt::$DATA`},
		{`C:\Users\Bob\secret.txt.:hidden`, `C:\Users\Bob\secret.txt`},
	} {
		if pathKey(same[0]) != pathKey(same[1]) {
			t.Errorf("%q != %q", same[0], same[1])
		}
	}
	if pathKey(`C:\Users\Bob\secret.txt`) == pathKey(`C:\Users\Bob\secret.txtx`) {
		t.Fatal("prefix collision")
	}
	if pathKey(`C:\Users\Bob\secret.txt`) == pathKey(`D:\Users\Bob\secret.txt`) {
		t.Fatal("another drive is another file")
	}
	if !within(pathKey(`C:\Users\Bob\secret.txt`), pathKey(`c:\users\bob`)) || within(pathKey(`c:\users\bobx\y`), pathKey(`c:\users\bob`)) {
		t.Fatal("within")
	}
	// Rules follow the same comparison.
	isolateConfig(t)
	ws := t.TempDir()
	writeFileRules(t, filepath.Join(ws, ".lyon-business"), `{"deny":["read_file(Secret.txt)"]}`)
	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"secret.txt", "SECRET.TXT.", filepath.Join(ws, "secret.TXT")} {
		if d, _, err := m.EvaluateFile("read_file", []string{p}); err != nil || d != Deny {
			t.Errorf("%s: %q %v", p, d, err)
		}
	}
	if d, _, err := m.EvaluateFile("read_file", []string{"secret.txtx"}); err != nil || d != "" {
		t.Errorf("secret.txtx: %q %v", d, err)
	}
}
