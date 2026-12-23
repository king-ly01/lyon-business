package permissions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsCommandCase(t *testing.T) {
	path := filepath.Join(t.TempDir(), commandFile)
	if err := os.WriteFile(path, []byte(`{"deny":["command_prefix(del)"],"ask":["command(dir /s)"],"allow":["command_prefix(echo OK)"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for cmd, want := range map[string]Decision{"echo ok && DEL file": Deny, "DIR /S": Ask, "ECHO ok": "", "echo OK": Allow} {
		got, err := matchCommand(path, "shell", cmd, true)
		if err != nil || got != want {
			t.Errorf("%q got %q want %q: %v", cmd, got, want, err)
		}
	}
}

func TestWindowsFileRuleCase(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()
	// Backslashes written either way, a case that differs, and a trailing dot
	// that the filesystem strips all name the same path.
	writeFileRules(t, filepath.Join(ws, ".lyon-business"), `{"deny":["read_file(secrets\\Key.txt)","view_image(Photos/a.png)"],"ask":["list_dir(secrets)"]}`)
	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(ws, "SECRETS", "key.txt."), filepath.Join(ws, "secrets", "KEY.TXT"), ws + "/Secrets/key.txt", ws + `/secrets/Key.txt:stream`} {
		if d, _, err := m.EvaluateFile("read_file", []string{p}); err != nil || d != Deny {
			t.Errorf("read_file %s: %q %v", p, d, err)
		}
		if d, _, err := m.EvaluateFile("grep_search", []string{p}); err != nil || d != Deny {
			t.Errorf("grep_search %s: %q %v", p, d, err)
		}
	}
	if d, _, err := m.EvaluateFile("read_file", []string{filepath.Join(ws, "PHOTOS", "A.PNG")}); err != nil || d != Deny {
		t.Errorf("view_image rule: %q %v", d, err)
	}
	if d, ask, err := m.EvaluateFile("list_dir", []string{filepath.Join(ws, "Secrets", "Sub")}); err != nil || d != Ask || !ask {
		t.Errorf("list_dir: %q %v", d, err)
	}
	for tool, p := range map[string]string{"read_file": filepath.Join(ws, "secrets", "key.txtx"), "list_dir": ws, "write_file": filepath.Join(ws, "secrets", "key.txt")} {
		if d, _, err := m.EvaluateFile(tool, []string{p}); err != nil || d != "" {
			t.Errorf("%s %s: %q %v", tool, p, d, err)
		}
	}
}

// TestWindowsAlternateDataStreamRule runs a rule against a stream that exists on
// disk: "key.txt:hidden" is content of key.txt, so the rule on key.txt must cover
// every spelling of the stream and the stream must really hold the content.
func TestWindowsAlternateDataStreamRule(t *testing.T) {
	isolateConfig(t)
	ws := t.TempDir()
	key := filepath.Join(ws, "key.txt")
	if err := os.WriteFile(key, []byte("public"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key+":hidden", []byte("secret"), 0o600); err != nil {
		t.Fatalf("create the stream: %v", err)
	}
	if data, err := os.ReadFile(key + ":hidden"); err != nil || string(data) != "secret" {
		t.Fatalf("stream = %q, %v; want the content written to it", data, err)
	}
	if data, err := os.ReadFile(key); err != nil || string(data) != "public" {
		t.Fatalf("file = %q, %v; want its own content", data, err)
	}
	writeFileRules(t, filepath.Join(ws, ".lyon-business"), `{"deny":["read_file(key.txt)"]}`)
	m, err := NewManager(ws, CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{key, key + ":hidden", key + ":hidden:$DATA", key + ":$DATA", key + ":HIDDEN", strings.ToUpper(key) + ":hidden"} {
		if d, ask, err := m.EvaluateFile("read_file", []string{p}); err != nil || d != Deny || ask {
			t.Errorf("read_file %s: %q forced=%v err=%v (want deny)", p, d, ask, err)
		}
		if d, _, err := m.EvaluateFile("grep_search", []string{p}); err != nil || d != Deny {
			t.Errorf("grep_search %s: %q err=%v (want deny)", p, d, err)
		}
	}
	// A stream of another file is another file.
	if d, _, err := m.EvaluateFile("read_file", []string{filepath.Join(ws, "other.txt") + ":hidden"}); err != nil || d != "" {
		t.Errorf("other stream: %q %v", d, err)
	}
}
