package permissions

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandBoundaries(t *testing.T) {
	cfg := filepath.Join(isolateConfig(t), "lyon-business")
	ws := t.TempDir()
	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	write := func(dir, body string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, commandFile), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(manager *Manager, tool, cmd string, want Decision, force bool) {
		t.Helper()
		got, ask, err := manager.EvaluateCommand(tool, cmd)
		if err != nil || got != want || ask != force {
			t.Fatalf("%s %q: %v forced=%v err=%v", tool, cmd, got, ask, err)
		}
	}
	write(cfg, `{"allow":["command_prefix(git status)","command(echo ok)"]}`)
	check(m, "shell", "echo ok", Allow, false)
	check(m, "background_run", "echo ok", Ask, false)
	check(m, "background_run", "git  status -sb", Allow, false)
	for _, cmd := range []string{"git statusx", "git status; echo ok", "git status $(echo ok)", "git status\necho ok", "git status > marker"} {
		check(m, "shell", cmd, Ask, false)
	}
	project := filepath.Join(ws, ".lyon-business")
	write(project, `{"allow":["command_prefix(echo)"],"ask":["command_prefix(git status)"]}`)
	check(m, "shell", "echo new", Ask, false)
	if err := m.SetGlobalAutoApprove(true); err != nil {
		t.Fatal(err)
	}
	m.GrantSession(CapShell, "shell")
	child := m.CloneForDelegate(t.TempDir(), false, false)
	check(child, "shell", "git status", Ask, true)
	write(cfg, `{"deny":["command_prefix(git status)"],"allow":["command(git status)"]}`)
	check(m, "shell", "git status", Deny, false)
	check(child, "background_run", "git status; echo ok", Deny, false)
	for _, cmd := range []string{"true && git status", "echo ok;g'i't status", "echo $(git status)", "GIT_PAGER=cat git status", "echo ok\ngit status"} {
		check(child, "shell", cmd, Deny, false)
	}
	for _, bad := range []string{`null`, `{"ask":null}`, `{"deny":[],"deny":[]}`, `{"allow":["command_prefix(git;)"]}`, `{} {}`, `{"alow":[]}`} {
		write(cfg, bad)
		if d, _, err := m.EvaluateCommand("shell", "echo ok"); err == nil || d != Deny {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func TestExactCommandRule(t *testing.T) {
	for _, tc := range []struct {
		tool, command string
		want          string
	}{
		{"shell", "make build", "command(make build)"},
		{"shell", "git  status -sb", "command(git  status -sb)"},
		{"background_run", "make build", "background_run(make build)"},
		{"shell", "echo $HOME", "command(echo $HOME)"},
		{"shell", "find . -print", "command(find . -print)"},
		{"shell", "", ""},
		{"shell", "   ", ""},
		{"shell", "echo *", ""},
		{"shell", "echo ok\nrm -rf /", ""},
		{"shell", "echo \x1b[31m", ""},
		{"shell", "curl https://x@example.com/", ""},
		{"shell", "curl https://x/?a", ""},
		{"shell", "make CODE=x", ""},
		{"shell", "curl -u admin:secret https://x", ""},
		{"shell", "curl --user admin:secret https://x", ""},
		{"shell", "curl -H 'Authorization: Bearer k' https://x", ""},
		{"shell", "ssh -p 22 host", ""},
		{"shell", "find . -path ./.git -prune -o -print", "command(find . -path ./.git -prune -o -print)"},
		{"shell", strings.Repeat("a", 4097), ""},
		{"read_file", "/etc/passwd", ""},
		{"mcp__srv__tool", "x", ""},
	} {
		if got, ok := ExactCommandRule(tc.tool, tc.command); ok != (tc.want != "") || got != tc.want {
			t.Errorf("ExactCommandRule(%q, %q) = %q, %v; want %q", tc.tool, tc.command, got, ok, tc.want)
		}
	}
}

// "Always allow globally" saves one exact allow rule in the user's own rule
// file. A deny or ask rule that covers the command, in the user's file or in a
// project's, refuses the save; a project file is never written, so an
// untrusted checkout cannot grant anything.
func TestRememberGlobalAllow(t *testing.T) {
	cfg := filepath.Join(isolateConfig(t), "lyon-business")
	ws := t.TempDir()
	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	rulesPath := filepath.Join(cfg, commandFile)
	if d, _, _ := m.EvaluateCommand("shell", "make build"); d != Ask {
		t.Fatalf("before: %s", d)
	}
	if err := m.RememberGlobalAllow("shell", "make build"); err != nil {
		t.Fatalf("remember: %v", err)
	}
	if data, err := os.ReadFile(rulesPath); err != nil || string(data) != "{\n  \"allow\": [\n    \"command(make build)\"\n  ]\n}\n" {
		t.Fatalf("rule file = %q, %v", data, err)
	}
	if info, err := os.Stat(rulesPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("rule file mode = %v, %v", info, err)
	}
	// Remembering the same command again changes nothing.
	if err := m.RememberGlobalAllow("shell", "make build"); err != nil {
		t.Fatalf("remember again: %v", err)
	}
	if d, forced, err := m.EvaluateCommand("shell", "make build"); err != nil || d != Allow || forced {
		t.Fatalf("after: %s forced=%v err=%v", d, forced, err)
	}
	// The rule is exact: another command, and the same one as a background run, still asks.
	if d, _, _ := m.EvaluateCommand("shell", "make test"); d != Ask {
		t.Fatalf("sibling command: %s", d)
	}
	if d, _, _ := m.EvaluateCommand("background_run", "make build"); d != Ask {
		t.Fatalf("background_run: %s", d)
	}
	if err := m.RememberGlobalAllow("background_run", "make build"); err != nil {
		t.Fatal(err)
	}
	if d, _, _ := m.EvaluateCommand("background_run", "make build"); d != Allow {
		t.Fatalf("background_run after: %s", d)
	}

	project := filepath.Join(ws, ".lyon-business")
	write := func(dir, body string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, commandFile), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// A project ask rule, then a deny rule, keeps the save from happening.
	write(project, `{"ask":["command_prefix(make test)"]}`)
	if err := m.RememberGlobalAllow("shell", "make test"); !errors.Is(err, ErrStricterRule) {
		t.Fatalf("ask rule: %v", err)
	}
	write(project, `{"deny":["command_prefix(make test)"]}`)
	if err := m.RememberGlobalAllow("shell", "make test"); !errors.Is(err, ErrStricterRule) {
		t.Fatalf("deny rule: %v", err)
	}
	if d, _, _ := m.EvaluateCommand("shell", "make test"); d != Deny {
		t.Fatalf("project deny: %s", d)
	}
	// The user's own deny rule refuses too, and the earlier allow stays.
	write(cfg, `{"allow":["command(make build)"],"deny":["command(make install)"]}`)
	if err := m.RememberGlobalAllow("shell", "make install"); !errors.Is(err, ErrStricterRule) {
		t.Fatalf("user deny: %v", err)
	}
	if data, _ := os.ReadFile(rulesPath); strings.Contains(string(data), "make install\"") {
		t.Fatalf("deny rule was overwritten: %s", data)
	}
	// An untrusted project's allow rule never grants, so saving in the user's
	// file is what makes the command allowed; the project file is untouched.
	write(project, `{"allow":["command(make deploy)"]}`)
	if d, _, _ := m.EvaluateCommand("shell", "make deploy"); d != Ask {
		t.Fatalf("untrusted allow granted: %s", d)
	}
	if err := m.RememberGlobalAllow("shell", "make deploy"); err != nil {
		t.Fatal(err)
	}
	if d, _, _ := m.EvaluateCommand("shell", "make deploy"); d != Allow {
		t.Fatalf("after remember: %s", d)
	}
	if data, _ := os.ReadFile(filepath.Join(project, commandFile)); string(data) != `{"allow":["command(make deploy)"]}` {
		t.Fatalf("project rule file changed: %s", data)
	}
	// A command that cannot be pinned down is not saved; a corrupt file is not replaced.
	if err := m.RememberGlobalAllow("shell", "curl -u admin:secret https://x"); err == nil {
		t.Fatal("credential flag saved")
	}
	write(cfg, `{bad`)
	if err := m.RememberGlobalAllow("shell", "make clean"); err == nil {
		t.Fatal("saved over a corrupt rule file")
	}
	if data, _ := os.ReadFile(rulesPath); string(data) != `{bad` {
		t.Fatalf("corrupt file replaced: %s", data)
	}
}
