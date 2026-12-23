//go:build unix

package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
)

func spillTestEnv(t *testing.T) *Env {
	return &Env{Workspace: t.TempDir(), StoreDir: t.TempDir(), SessionID: "session", Sandbox: sandbox.ModeOff}
}

func spillMeta(t *testing.T, text string) spillInfo {
	t.Helper()
	var info spillInfo
	if err := json.Unmarshal([]byte(text[strings.LastIndexByte(text, '\n')+1:]), &info); err != nil {
		t.Fatalf("missing metadata: %v %.300s", err, text)
	}
	return info
}

func TestSpillAndPage(t *testing.T) {
	env := spillTestEnv(t)
	var log strings.Builder
	for i := 1; i <= 251; i++ {
		if i == 111 {
			log.WriteString("row PANIC token=never_print_me Authorization: Bearer private-token\n")
		} else {
			fmt.Fprintf(&log, "row %d\n", i)
		}
	}
	if err := os.WriteFile(filepath.Join(env.Workspace, "log"), []byte(log.String()), 0600); err != nil {
		t.Fatal(err)
	}
	r := NewDefaultRegistry()
	page, ok := r.Get("read_tool_output")
	if !ok || page.Capability() != permissions.CapRead {
		t.Fatal("missing read tool")
	}
	for name, args := range map[string]string{"shell": `{"command":"cat log"}`, "grep_search": `{"path":"log","query":"row"}`, "read_file": `{"path":"log"}`} {
		t.Run(name, func(t *testing.T) {
			tool, _ := r.Get(name)
			text, err := tool.Execute(t.Context(), []byte(args), env)
			if err != nil {
				t.Fatal(err)
			}
			m := spillMeta(t, text)
			if !m.Spilled || m.Lines != 251 || len(m.Anchors) != 1 || m.Anchors[0] != 111 || !strings.Contains(text, "L111: ") || strings.Contains(text, "row 101\n") || !strings.Contains(text, "row 251") {
				t.Fatal(text)
			}
			path := filepath.Join(env.StoreDir, "tool-outputs", env.SessionID, m.ID+".log")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "row 101") || strings.Contains(text+string(data), "never_print_me") || strings.Contains(text+string(data), "private-token") {
				t.Fatal("missing line or secret exposed")
			}
			args := fmt.Sprintf(`{"output_id":%q,"offset_line":110,"limit_lines":2}`, m.ID)
			out, err := page.Execute(t.Context(), []byte(args), env)
			if err != nil || !strings.HasPrefix(out, "L110: ") || !strings.Contains(out, "\nL111: ") || strings.Count(out, "\n") != 2 {
				t.Fatal(out, err)
			}
		})
	}
}

func TestUnsafeOutputTree(t *testing.T) {
	for _, nested := range []bool{false, true} {
		env := spillTestEnv(t)
		dir := filepath.Join(env.StoreDir, "tool-outputs")
		if nested {
			dir = filepath.Join(dir, env.SessionID)
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0755); err != nil {
			t.Fatal(err)
		}
		var b spillBuffer
		b.Write([]byte(strings.Repeat("head\n", 100) + "Error API_KEY=hidden123\n" + strings.Repeat("tail\n", 100)))
		text, _ := b.summary(env, "shell")
		m := spillMeta(t, text)
		if !m.Unavailable || m.Spilled || !strings.Contains(text, "L101: Error") || strings.Contains(text, "hidden123") || strings.Count(text, "head\n") != 40 || strings.Count(text, "tail\n") != 40 {
			t.Fatal(text)
		}
		st, err := os.Stat(dir)
		if err != nil || st.Mode().Perm() != 0755 {
			t.Fatal(st, err)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatal(entries, err)
		}
	}
}

func TestSpillThresholdsAndAnchorLimit(t *testing.T) {
	env := spillTestEnv(t)
	for _, text := range []string{strings.Repeat("x", 16384), strings.Repeat("x\n", 200)} {
		var b spillBuffer
		b.Write([]byte(text))
		if _, large := b.summary(env, "shell"); large {
			t.Fatal("spilled at threshold")
		}
		b.Write([]byte("x"))
		if summary, large := b.summary(env, "shell"); !large || !spillMeta(t, summary).Spilled {
			t.Fatal("missing spill above threshold")
		}
	}
	var b spillBuffer
	b.Write([]byte(strings.Repeat("ok\n", 40) + strings.Repeat("exception\n", 30)))
	for i := range 30 {
		fmt.Fprintf(&b, "FAILURE %d\n", i)
	}
	b.Write([]byte(strings.Repeat("ok\n", 101)))
	s, _ := b.summary(env, "shell")
	anchors := spillMeta(t, s).Anchors
	if len(anchors) != 24 || anchors[0] != 41 || anchors[1] != 71 || anchors[23] != 93 {
		t.Fatal(anchors)
	}
}

func TestSpillAnchorLines(t *testing.T) {
	for _, tc := range []struct {
		text string
		want []int
	}{
		{"ERROR head\n" + strings.Repeat("ok\n", 100) + "panic middle\n" + strings.Repeat("ok\n", 100) + "fatal tail\n", []int{1, 102, 203}},
		{"ERROR head\n" + strings.Repeat("x", 17000) + "\nfatal tail", []int{1, 3}},
	} {
		var b spillBuffer
		b.Write([]byte(tc.text))
		text, _ := b.summary(spillTestEnv(t), "shell")
		if got := spillMeta(t, text).Anchors; !slices.Equal(got, tc.want) {
			t.Errorf("anchors %v, want %v", got, tc.want)
		}
		if strings.Count(text, "ERROR head") != 1 || strings.Count(text, "fatal tail") != 1 {
			t.Fatal("missing or duplicated head/tail")
		}
	}
}

func TestRedactOutputSecretShapes(t *testing.T) {
	for _, secret := range []string{
		"-----BEGIN RSA PRIVATE KEY-----\nsecret body\n-----END RSA PRIVATE KEY-----",
		"AKIAIOSFODNN7EXAMPLE", "AIza" + strings.Repeat("a", 35),
		"ya29.abcdefghijklmnop", "hf_" + strings.Repeat("a", 30),
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature",
	} {
		if got := strings.TrimSpace(RedactOutput(secret)); got != "[REDACTED]" {
			t.Errorf("incomplete redaction for %s", secret[:4])
		}
	}
}

func TestSpillRedactsCredentials(t *testing.T) {
	for _, value := range []string{`Authorization: Bearer hidden`, `AWS_SECRET_ACCESS_KEY=hidden`, `https://user:hidden@localhost`, `"password":"a hidden value"`, `token='hidden and truncated`} {
		if got := RedactOutput(value); strings.Contains(got, "hidden") || !strings.Contains(got, "[REDACTED]") {
			t.Errorf("credential exposed: %s", got)
		}
	}
}

// TestRedactOutputAuthorizationSchemes: the credential after an Authorization header
// goes whole, whatever the scheme; `Token` used to be left as a word with the secret
// after it in place. A quoted password goes whole too, spaces and all.
func TestRedactOutputAuthorizationSchemes(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"Authorization: Token abc123secret", "Authorization: Token [REDACTED]"},
		{"Authorization: TOKEN abc123secret", "Authorization: TOKEN [REDACTED]"},
		{"Authorization:Token abc123secret", "Authorization:Token [REDACTED]"},
		{"Authorization: Bearer abc123secret", "Authorization: Bearer [REDACTED]"},
		{"Authorization: Basic abc123secret", "Authorization: Basic [REDACTED]"},
		{`curl -H "Authorization: Token abc123secret" https://api.github.com`, `curl -H "Authorization: Token [REDACTED] https://api.github.com`}, // the closing quote goes with the value
		{`proxy-authorization = token abc123secret`, `proxy-authorization = token [REDACTED]`},
		{`token: Token abc123secret`, `token: Token [REDACTED]`},
		{`password="my secret words"`, `password=[REDACTED]`},
		{`password='my secret words'`, `password=[REDACTED]`},
		{`{"password": "my secret words", "next": "value"}`, `{"password": [REDACTED], "next": "value"}`},
		{`password="never closed on this line`, `password=[REDACTED]`},
		{`password="my secret words" next=value`, `password=[REDACTED] next=value`},
		{`the token is here`, `the token is here`},
	} {
		if got := RedactOutput(tc.in); got != tc.want {
			t.Errorf("RedactOutput(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, secret := range []string{"abc123secret", "my secret words", " beta", "gamma"} {
		for _, in := range []string{"Authorization: Token abc123secret", `password="my secret words"`} {
			if got := RedactOutput(in); strings.Contains(got, secret) {
				t.Errorf("RedactOutput(%q) = %q keeps %q", in, got, secret)
			}
		}
	}
}

func TestReadToolOutputSecurity(t *testing.T) {
	env := spillTestEnv(t)
	var b spillBuffer
	b.Write([]byte(strings.Repeat("x", maxSpillBytes)))
	b.Write([]byte("\nlast line\n"))
	s, _ := b.summary(env, "shell")
	if !strings.Contains(s, "last line") {
		t.Fatal("lost tail past cap")
	}
	m := spillMeta(t, s)
	dir := filepath.Join(env.StoreDir, "tool-outputs", env.SessionID)
	path := filepath.Join(dir, m.ID+".log")
	data, err := os.ReadFile(path)
	if err != nil || len(data) > maxSpillBytes || !strings.HasSuffix(string(data), "[output truncated at 4 MiB]\n") {
		t.Fatal(len(data), err)
	}
	tool := &ReadToolOutputTool{}
	read := func(id, extra string) (string, error) {
		return tool.Execute(t.Context(), []byte(fmt.Sprintf(`{"output_id":%q%s}`, id, extra)), env)
	}
	if text, err := read(m.ID, ""); err != nil || len(text) > 16384 || !strings.HasPrefix(text, "L1: ") {
		t.Fatal(len(text), err)
	}
	for _, id := range []string{"../bad", " " + m.ID, strings.Repeat("a", 65)} {
		if _, err := read(id, ""); err == nil {
			t.Fatal(id)
		}
	}
	for _, extra := range []string{`,"offset_line":0`, `,"limit_lines":201`, `,"limit_lines":0`} {
		if _, err := read(m.ID, extra); err == nil {
			t.Fatal(extra)
		}
	}
	env.SessionID = "other"
	if _, err := read(m.ID, ""); err == nil {
		t.Fatal("other session")
	}
	env.SessionID = "session"
	if err := os.Symlink(path, filepath.Join(dir, "sym.log")); err != nil {
		t.Fatal(err)
	}
	if _, err := read("sym", ""); err == nil {
		t.Fatal("symlink")
	}
	for _, change := range []func() error{func() error { return os.Chmod(path, 0644) }, func() error { return os.Chmod(dir, 0755) }, func() error { return os.Link(path, filepath.Join(dir, "hard.log")) }} {
		if err := change(); err != nil {
			t.Fatal(err)
		}
		if _, err := read(m.ID, ""); err == nil {
			t.Fatal("unsafe read")
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEditAndPathHints(t *testing.T) {
	env := spillTestEnv(t)
	if err := os.WriteFile(filepath.Join(env.Workspace, "file"), []byte(strings.Repeat("abc\n", 41)+"configuration token=hidden123\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := (&EditFileTool{}).Execute(t.Context(), []byte(`{"path":"file","target":"configuration token=old","replacement":"x"}`), env)
	if err == nil || !strings.Contains(err.Error(), "closest match near lines 42-42") || strings.Contains(err.Error(), "hidden123") {
		t.Fatal(err)
	}
	_, err = (&ReadFileTool{}).Execute(t.Context(), []byte(`{"path":"../bad"}`), env)
	if err == nil || !strings.Contains(err.Error(), "do not retry via shell, ask user to run /add-dir <dir>") {
		t.Fatal(err)
	}
}
