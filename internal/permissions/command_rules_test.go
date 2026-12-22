package permissions

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCommandBoundaries(t *testing.T) {
	cfg := filepath.Join(isolateConfig(t), "lyonex")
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
	project := filepath.Join(ws, ".lyonex")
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
