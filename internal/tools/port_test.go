package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/sandbox"
)

func TestPortOutlineAndRange(t *testing.T) {
	dir := t.TempDir()
	env := &Env{Workspace: dir}
	ctx := context.Background()
	p := filepath.Join(dir, "x")
	if err := os.WriteFile(p, []byte(strings.Repeat("body\n", 200)+strings.Repeat("func name()\n", 201)), 0644); err != nil {
		t.Fatal(err)
	}
	for args, want := range map[string]string{`{"path":"x"}`: "401 lines", `{"path":"x","full":true}`: "401: func", `{"path":"x","start_line":401}`: "401: func"} {
		out, err := (&ReadFileTool{}).Execute(ctx, []byte(args), env)
		if err != nil || !strings.Contains(out, want) || strings.Contains(out, "Outline:") && (strings.Contains(out, "61: body") || strings.Count(out, "func name") != 200) {
			t.Fatal(out, err)
		}
	}
	edit := func(args string) error { _, err := (&EditFileTool{}).Execute(ctx, []byte(args), env); return err }
	if err := edit(`{"path":"x","start_line":1,"end_line":2,"target":"body\nbody","replacement":"hello   world"}`); err != nil {
		t.Fatal(err)
	}
	if err := edit(`{"path":"x","start_line":1,"target":"wrong","replacement":"oops"}`); err == nil {
		t.Fatal("stale target accepted")
	}
	if err := edit(`{"path":"x","target":"hello world","replacement":"ok"}`); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(p)
	if !strings.HasPrefix(string(data), "ok\nbody\n") {
		t.Fatal("wrong replacement")
	}
}

func TestPortWhitespacePatch(t *testing.T) {
	h := []patchHunk{{lines: []hunkLine{{'-', "hello world"}, {'+', "done"}}}}
	if got, err := applyHunks("\thello  world\n", h); err != nil || got != "\tdone\n" {
		t.Fatal(got, err)
	}
	if _, err := applyHunks("hello  world\n hello world\n", h); err == nil || !strings.Contains(err.Error(), "1: hello") {
		t.Fatal(err)
	}
}

func TestPortGrepStats(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 51; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), []byte(strings.Repeat(strings.Repeat("字", 301)+"\n", 4)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	out, err := (&GrepSearchTool{}).Execute(context.Background(), []byte(`{"query":"字"}`), &Env{Workspace: dir})
	if err != nil || !strings.Contains(out, "omitted 4") || strings.Count(out, "…") != 200 || !strings.Contains(out, "Top 20") {
		t.Fatal(err, "bad grep limits")
	}
}

func TestPortProfileAndTemp(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws, home := t.TempDir(), t.TempDir()
	pf := config.ProfilesFile{
		Env: map[string]string{
			"FOO": "global", "ROOT": "{workspace}", "HOME": "bad", "API_KEY": "bad", "TMPDIR": "bad",
		},
		TmpDir: "{workspace}/global",
		Active: "selected",
		Profiles: []config.Profile{
			{Name: "other", Env: map[string]string{"OTHER": "bad"}},
			{Name: "selected", Env: map[string]string{
				"FOO": "~/local", "Path": "bad", "LYONEX_MODE": "bad", "app_token": "bad",
				"LD_PRELOAD": "bad", "TMP": "bad", "TEMP": "bad", "BAD-NAME": "bad", "NUL": "a\x00b",
			}},
		},
	}
	tm := NewTaskManager()
	t.Cleanup(tm.KillAll)
	for _, tc := range []struct {
		name, tmpDir, wantBase string
		mode                   sandbox.Mode
	}{
		{"active", "local", filepath.Join(ws, "local"), sandbox.ModeWorkspaceWrite},
		{"global", "  ", filepath.Join(ws, "global"), sandbox.ModeOff},
		{"read-only", "blocked", os.TempDir(), sandbox.ModeReadOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pf.Profiles[1].TmpDir = tc.tmpDir
			if err := config.SaveProfiles(&pf); err != nil {
				t.Fatal(err)
			}
			cmd := &exec.Cmd{Dir: ws, Env: []string{"HOME=" + home, "PATH=safe", "ROOT=base", "FOO=base"}}
			if err := tm.configureShell(cmd, "session", tc.mode); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{}
			for _, entry := range cmd.Env {
				k, v, _ := strings.Cut(entry, "=")
				env[k] = v
			}
			if len(env) != 7 || env["HOME"] != home || env["PATH"] != "safe" || env["ROOT"] != ws || env["FOO"] != filepath.Join(home, "local") {
				t.Fatalf("unexpected shell environment: %v", env)
			}
			base, err := filepath.EvalSymlinks(tc.wantBase)
			if err != nil {
				t.Fatal(err)
			}
			tmp := env["TMPDIR"]
			if filepath.Dir(tmp) != base || env["TEMP"] != tmp || env["TMP"] != tmp {
				t.Fatalf("want session temp under %q, got %v", base, env)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(ws, "blocked")); !os.IsNotExist(err) {
		t.Fatalf("read-only mode touched configured temp base: %v", err)
	}
}

func TestPortSessionTemp(t *testing.T) {
	dir := t.TempDir()
	tm := NewTaskManager()
	t.Cleanup(tm.KillAll)
	key := tempKey{dir, "../unsafe", dir}
	p, err := tm.sessionTemp(key)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || (runtime.GOOS != "windows" && info.Mode().Perm() != 0700) {
		t.Fatalf("unexpected session directory mode: %v", info.Mode())
	}
	if err := os.WriteFile(filepath.Join(p, "child"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if same, err := tm.sessionTemp(key); err != nil || same != p {
		t.Fatal(same, err)
	}
	tm.KillAll()
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("not cleaned")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}
