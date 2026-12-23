package hooks_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/hooks"
)

func setup(t *testing.T) (workspace, global, project string) {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	workspace = t.TempDir()
	return workspace, filepath.Join(xdg, "lyon-business", "hooks.json"), filepath.Join(workspace, ".lyon-business", "hooks.json")
}

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func load(t *testing.T, workspace string) *hooks.Manager {
	t.Helper()
	m, err := hooks.Load(workspace)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestLoadWithTrustGlobalOnly(t *testing.T) {
	ws, global, project := setup(t)
	if hooks.HasProjectFile(ws) || hooks.HasProjectFile(" ") {
		t.Fatal("unexpected project file")
	}
	write(t, global, `{"pre_tool":[{"command":"echo global > ran"}]}`)
	for _, data := range []string{`{"pre_tool":[{"command":"echo project > ran"}]}`, `{`} {
		write(t, project, data)
		m, err := hooks.LoadWithTrust(ws, false)
		if err != nil {
			t.Fatal(err)
		}
		if pre, _ := m.Rules(); !hooks.HasProjectFile(ws) || m.ProjectAllowed() || len(pre) != 1 || pre[0].Scope != hooks.ScopeGlobal {
			t.Fatalf("unexpected project access: %v", pre)
		}
		if err := m.RunPreTool(t.Context(), "tool", nil, ""); err != nil || read(t, filepath.Join(ws, "ran")) != "global\n" {
			t.Fatalf("expected only global hook: %v", err)
		}
	}
}

func TestLiveProjectTrust(t *testing.T) {
	ws, global, project := setup(t)
	write(t, global, `{"pre_tool":[{"command":"printf global_pre >> global_ran"}],"post_tool":[{"command":"echo global_post"}]}`)
	write(t, project, `{"pre_tool":[{"command":"printf pre >> ran"}],"post_tool":[{"command":"printf post >> ran"}]}`)
	m := load(t, ws)
	trusted := false
	m.SetTrustCheck(func() bool {
		m.SetWorkspace(ws)
		return trusted
	})
	ctx := t.Context()
	if err := m.RunPreTool(ctx, "tool", nil, ""); !errors.Is(err, hooks.ErrUntrustedProjectHook) || !strings.Contains(err.Error(), project) {
		t.Fatalf("pre hook refusal: %v", err)
	}
	if read(t, filepath.Join(ws, "global_ran")) != "global_pre" {
		t.Fatalf("expected global pre hook to still run before project refusal")
	}
	if got := m.RunPostTool(ctx, "tool", nil, "", nil, ""); len(got) != 2 || got[0] != "global_post" || !strings.Contains(got[1], hooks.ErrUntrustedProjectHook.Error()) {
		t.Fatalf("post hook results: %v", got)
	}
	marker := filepath.Join(ws, "ran")
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) || m.ProjectAllowed() {
		t.Fatalf("project hook allowed: %v", err)
	}
	if err := m.Reload(ws); err != nil || m.ProjectAllowed() {
		t.Fatalf("untrusted reload: %v", err)
	}
	if pre, _ := m.Rules(); len(pre) != 1 || pre[0].Scope != hooks.ScopeGlobal {
		t.Fatalf("untrusted reload did not drop project rules: %+v", pre)
	}
	other := t.TempDir()
	write(t, filepath.Join(other, ".lyon-business", "hooks.json"), `{`)
	trusted = true
	if err := m.ReloadWithTrust(other, true); err == nil || m.Workspace() != ws || m.ProjectAllowed() {
		t.Fatal("failed reload changed manager state")
	}
	if err := m.ReloadWithTrust(ws, true); err != nil || !m.ProjectAllowed() {
		t.Fatalf("trusted reload: %v", err)
	}
	if err := m.RunPreTool(ctx, "tool", nil, ""); err != nil {
		t.Fatal(err)
	}
	trusted = false
	if m.ProjectAllowed() {
		t.Fatal("reload lost live trust check")
	}
	trusted = true
	if err := m.Reload(ws); err != nil {
		t.Fatal(err)
	}
	if got := m.RunPostTool(ctx, "tool", nil, "", nil, ""); len(got) != 1 || got[0] != "global_post" || read(t, marker) != "prepost" {
		t.Fatalf("trusted hooks: %v", got)
	}
}

func TestLoadAndReload(t *testing.T) {
	ws, global, project := setup(t)
	m := load(t, ws)
	if pre, post := m.Rules(); len(pre)+len(post) != 0 {
		t.Fatal("missing files should yield no rules")
	}
	write(t, global, `{"pre_tool":[{"command":"printf global >> order"},{"command":"exit 9","disabled":true}],"post_tool":[{"command":"echo first"}]}`)
	write(t, project, `{"pre_tool":[{"command":"  "},{"command":"printf project >> order"}],"post_tool":[{"command":"echo skipped","disabled":true},{"command":"echo last"}]}`)
	if err := m.Reload(ws); err != nil {
		t.Fatal(err)
	}
	pre, post := m.Rules()
	if len(pre) != 4 || len(post) != 3 || !pre[1].Disabled || pre[2].Command != "  " || !post[1].Disabled {
		t.Fatalf("missing rules: pre=%+v post=%+v", pre, post)
	}
	if pre[0].Scope != hooks.ScopeGlobal || pre[0].SourcePath != global || pre[3].Scope != hooks.ScopeProject || pre[3].SourcePath != project {
		t.Fatalf("wrong sources: %+v", pre)
	}
	pre[0].Command, post[0].Command = "exit 8", "exit 8"
	if err := m.RunPreTool(t.Context(), "read", nil, ""); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(ws, "order")); got != "globalproject" {
		t.Fatalf("execution order: %q", got)
	}
	if got := m.RunPostTool(t.Context(), "read", nil, "", nil, ""); !reflect.DeepEqual(got, []string{"first", "last"}) {
		t.Fatalf("post results: %q", got)
	}
	pre, post = m.Rules()
	next := t.TempDir()
	bad := filepath.Join(next, ".lyon-business", "hooks.json")
	write(t, global, `{}`)
	write(t, bad, `{`)
	if _, err := hooks.Load(next); err == nil || !strings.Contains(err.Error(), "parse "+bad+":") {
		t.Fatalf("expected parse error with path, got %v", err)
	}
	if err := m.Reload(next); err == nil {
		t.Fatal("malformed reload succeeded")
	}
	if p, q := m.Rules(); !reflect.DeepEqual(p, pre) || !reflect.DeepEqual(q, post) || m.Workspace() != ws {
		t.Fatal("failed reload changed the snapshot")
	}
	write(t, bad, `{"post_tool":[{"command":"echo new"}]}`)
	if err := m.Reload(next); err != nil {
		t.Fatal(err)
	}
	if p, q := m.Rules(); len(p) != 0 || len(q) != 1 || q[0].Command != "echo new" || m.Workspace() != next {
		t.Fatal("reload did not replace the snapshot")
	}
}

func TestGlobalHookWorkspace(t *testing.T) {
	ws, global, _ := setup(t)
	write(t, global, `{
		"pre_tool":[{"command":"printf '%s' \"$LYON_BUSINESS_WORKSPACE\" > pre"}],
		"post_tool":[{"command":"pwd -P; echo \"$LYON_BUSINESS_WORKSPACE\""}]
	}`)
	check := func(m *hooks.Manager, dir string) {
		t.Helper()
		if m.Workspace() != dir {
			t.Fatalf("workspace = %q, want %q", m.Workspace(), dir)
		}
		if err := m.RunPreTool(t.Context(), "read", nil, ""); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "pre")
		if got := read(t, path); got != dir {
			t.Fatalf("pre_tool workspace = %q, want %q", got, dir)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if got := m.RunPostTool(t.Context(), "read", nil, "", nil, ""); !reflect.DeepEqual(got, []string{dir + "\n" + dir}) {
			t.Fatalf("post_tool directory and environment = %q, want %q twice", got, dir)
		}
	}
	m := load(t, ws)
	next := t.TempDir()
	if err := m.Reload(next); err != nil {
		t.Fatal(err)
	}
	check(m, next)
	bad := t.TempDir()
	write(t, filepath.Join(bad, ".lyon-business", "hooks.json"), `{`)
	if err := m.Reload(bad); err == nil {
		t.Fatal("expected project parse error")
	}
	check(m, next)
	m.SetWorkspace(bad)
	check(m, bad)
	g, err := hooks.LoadGlobal(bad)
	if err != nil {
		t.Fatal(err)
	}
	check(g, bad)
	(*hooks.Manager)(nil).SetWorkspace(ws)
}

func TestConcurrentReload(t *testing.T) {
	ws, _, project := setup(t)
	other := t.TempDir()
	write(t, project, `{"pre_tool":[{"command":"a"}],"post_tool":[{"command":"a"}]}`)
	write(t, filepath.Join(other, ".lyon-business", "hooks.json"), `{"pre_tool":[{"command":"b"}],"post_tool":[{"command":"b"}]}`)
	m := load(t, ws)
	for name, dir := range map[string]string{"a": ws, "b": other} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for range 25 {
				if err := m.Reload(dir); err != nil {
					t.Fatal(err)
				}
				m.SetWorkspace(dir)
				if got := m.Workspace(); got != ws && got != other {
					t.Fatalf("unexpected workspace %q", got)
				}
				pre, post := m.Rules()
				if len(pre) != 1 || len(post) != 1 || pre[0].Command != post[0].Command {
					t.Fatalf("inconsistent snapshot: %+v %+v", pre, post)
				}
			}
		})
	}
}

func TestLoadReadError(t *testing.T) {
	ws, global, _ := setup(t)
	if err := os.MkdirAll(global, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := hooks.Load(ws); err == nil {
		t.Fatal("expected an error reading a directory")
	}
}

func TestReloadEmptyWorkspace(t *testing.T) {
	ws, global, project := setup(t)
	write(t, global, `{"pre_tool":[{"command":"echo global"}]}`)
	write(t, project, `{"pre_tool":[{"command":"echo project"}]}`)
	t.Chdir(t.TempDir())
	write(t, filepath.Join(".lyon-business", "hooks.json"), `{"pre_tool":[{"command":"echo cwd"}]}`)
	m := load(t, ws)
	if pre, _ := m.Rules(); len(pre) != 2 {
		t.Fatalf("expected global+project rules, got %+v", pre)
	}
	if err := m.Reload(""); err != nil {
		t.Fatal(err)
	}
	pre, _ := m.Rules()
	if m.Workspace() != "" || len(pre) != 1 || pre[0].Scope != hooks.ScopeGlobal || pre[0].Command != "echo global" {
		t.Fatalf("empty workspace reload should keep only global rules: ws=%q rules=%+v", m.Workspace(), pre)
	}
	if err := (*hooks.Manager)(nil).Reload(ws); err == nil {
		t.Fatal("nil manager reload succeeded")
	}
}

func TestLoadWithoutConfigDir(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	write(t, filepath.Join(ws, ".lyon-business", "hooks.json"), `{"pre_tool":[{"command":"echo local"}]}`)
	m := load(t, ws)
	pre, _ := m.Rules()
	if len(pre) != 1 || pre[0].Scope != hooks.ScopeProject || pre[0].Command != "echo local" {
		t.Fatalf("expected project rule when ConfigDir unavailable, got %+v", pre)
	}
}

func TestMatchTool(t *testing.T) {
	setup(t)
	for _, tc := range []struct {
		pattern, tool string
		want          bool
	}{
		{"*", "read", true}, {"", "read", true}, {"  ", "read", true},
		{"write_file|edit_file", "edit_file", true}, {"write_file|edit_file", "write_file", true},
		{"write_file|edit_file", "rewrite_file", false}, {"write_file|edit_file", "edit_files", false},
		{"^mcp__.*", "mcp__list", true}, {"^mcp__.*", "MCP__list", false},
		{" READ ", "read", true}, {"read", "write", false}, {"*FILE", "write_file", true},
		{"[", "read", false}, {"[", "[", true},
	} {
		if got := hooks.MatchTool(tc.pattern, tc.tool); got != tc.want {
			t.Errorf("MatchTool(%q, %q) = %v, want %v", tc.pattern, tc.tool, got, tc.want)
		}
	}
}

func checkInput(t *testing.T, ws string, want map[string]any) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal([]byte(read(t, filepath.Join(ws, "input"))), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("hook input = %#v, want %#v", got, want)
	}
}

func TestRunPreTool(t *testing.T) {
	ws, _, project := setup(t)
	for _, key := range []string{"LYON_BUSINESS_HOOK_EVENT", "LYON_BUSINESS_TOOL_NAME", "LYON_BUSINESS_WORKSPACE"} {
		t.Setenv(key, "stale")
	}
	write(t, project, `{"pre_tool":[
		{"command":"cat > input; echo \"$LYON_BUSINESS_HOOK_EVENT $LYON_BUSINESS_TOOL_NAME $LYON_BUSINESS_WORKSPACE\" > env"},
		{"matcher":"write","command":"echo '  denied  ' >&2; exit 2"},
		{"matcher":"write","command":"touch unexpected"}
	]}`)
	m := load(t, ws)
	dir := t.TempDir()
	if err := m.RunPreTool(t.Context(), "read", json.RawMessage(`{"file":"a"}`), dir); err != nil {
		t.Fatal(err)
	}
	checkInput(t, dir, map[string]any{"event": "pre_tool", "tool": "read", "arguments": map[string]any{"file": "a"}, "workspace": dir})
	if got := read(t, filepath.Join(dir, "env")); got != "pre_tool read "+dir+"\n" {
		t.Fatalf("wrong environment: %q", got)
	}
	err := m.RunPreTool(t.Context(), "write", json.RawMessage(`{`), "")
	if err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("expected denial with stderr, got %v", err)
	}
	checkInput(t, ws, map[string]any{"event": "pre_tool", "tool": "write", "arguments": nil, "workspace": ws})
	if _, err := os.Stat(filepath.Join(ws, "unexpected")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hook after denial ran: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.RunPreTool(ctx, "read", nil, ""); err == nil {
		t.Fatal("canceled call succeeded")
	}
	if err := m.RunPreTool(t.Context(), "read", nil, filepath.Join(ws, "missing")); err == nil {
		t.Fatal("hook start in missing workspace succeeded")
	}
}

func TestInactiveHooksDoNotStartShell(t *testing.T) {
	ws, _, project := setup(t)
	write(t, project, `{
		"pre_tool":[{"command":"  "},{"command":"exit 1","disabled":true}],
		"post_tool":[{"command":""},{"command":"exit 1","disabled":true}]
	}`)
	m := load(t, ws)
	missing := filepath.Join(ws, "missing")
	if err := m.RunPreTool(t.Context(), "read", nil, missing); err != nil {
		t.Fatal(err)
	}
	if warnings := m.RunPostTool(t.Context(), "read", nil, "", nil, missing); len(warnings) != 0 {
		t.Fatalf("inactive hooks attempted to run: %q", warnings)
	}
}

func waitProcessExited(t *testing.T, pidFile string) {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(read(t, pidFile)))
	if err != nil || pid <= 0 {
		t.Fatalf("bad child PID %d: %v", pid, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
		// An exited orphan can remain a zombie until PID 1 reaps it.
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) || strings.Contains(string(stat), ") Z ") {
			return
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("child %d did not exit: %s (%v)", pid, stat, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPreToolTimeoutKillsChild(t *testing.T) {
	ws, _, project := setup(t)
	write(t, project, `{"pre_tool":[{"timeout_ms":300,"command":"sleep 10 & echo $! > pid; echo started >&2; wait"}]}`)
	start := time.Now()
	err := load(t, ws).RunPreTool(t.Context(), "read", nil, "")
	if err == nil || !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), "started") || time.Since(start) >= hooks.DefaultTimeout {
		t.Fatalf("expected configured timeout with hook output, got %v", err)
	}
	waitProcessExited(t, filepath.Join(ws, "pid"))
}

func TestPreToolCancelKillsChild(t *testing.T) {
	ws, _, project := setup(t)
	pidFile := filepath.Join(ws, "cancel.pid")
	write(t, project, `{"pre_tool":[{"timeout_ms":5000,"command":"sleep 10 & echo $! > cancel.pid; wait"}]}`)
	m := load(t, ws)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- m.RunPreTool(ctx, "read", nil, "")
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if b, err := os.ReadFile(pidFile); err == nil && strings.TrimSpace(string(b)) != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for child pid file")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()

	err := <-errCh
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("expected cancelled error, got %v", err)
	}
	waitProcessExited(t, pidFile)
}

func TestRunPostTool(t *testing.T) {
	ws, _, project := setup(t)
	write(t, project, `{"post_tool":[
		{"command":"cat > input; echo \"  $LYON_BUSINESS_HOOK_EVENT $LYON_BUSINESS_TOOL_NAME $LYON_BUSINESS_WORKSPACE  \""},
		{"command":"echo problem >&2; exit 2"},
		{"command":"echo '  '"},
		{"command":"echo after >&2"}
	]}`)
	m := load(t, ws)
	got := m.RunPostTool(t.Context(), "read", json.RawMessage(`[1]`), "result", errors.New("failed"), "")
	checkInput(t, ws, map[string]any{"event": "post_tool", "tool": "read", "arguments": []any{float64(1)}, "output": "result", "error": "failed", "workspace": ws})
	if len(got) < 3 || got[0] != "post_tool read "+ws || got[len(got)-1] != "after" {
		t.Fatalf("wrong output order: %q", got)
	}
	middle := strings.Join(got[1:len(got)-1], " ")
	if !strings.Contains(middle, "problem") || !strings.Contains(middle, "exited with code 2") {
		t.Fatalf("missing stderr or exit warning: %q", got)
	}
	for _, msg := range got {
		if msg == "" || msg != strings.TrimSpace(msg) {
			t.Fatalf("untrimmed or empty message: %q", msg)
		}
	}
	m.RunPostTool(t.Context(), "read", nil, "", nil, "")
	checkInput(t, ws, map[string]any{"event": "post_tool", "tool": "read", "arguments": nil, "output": "", "error": "", "workspace": ws})
}

func TestPostToolTimeoutContinues(t *testing.T) {
	ws, _, project := setup(t)
	write(t, project, `{"post_tool":[{"command":"sleep 10","timeout_ms":100},{"command":"echo done"}]}`)
	got := load(t, ws).RunPostTool(t.Context(), "read", nil, "", nil, "")
	if len(got) != 2 || (!strings.Contains(got[0], "time") && !strings.Contains(got[0], "deadline")) || got[1] != "done" {
		t.Fatalf("expected timeout warning followed by output, got %q", got)
	}
}

func TestPostToolBoundsOutput(t *testing.T) {
	ws, _, project := setup(t)
	write(t, project, `{"post_tool":[{"command":"printf '%01048576d' 1"}]}`)
	got := load(t, ws).RunPostTool(t.Context(), "read", nil, "", nil, "")
	if len(got) != 1 || len(got[0]) == 0 || len(got[0]) >= 1<<20 {
		t.Fatalf("expected one bounded message, got %d messages with %d total bytes", len(got), len(strings.Join(got, "")))
	}
}
