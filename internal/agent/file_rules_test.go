package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func fileRuleEngine(t *testing.T, rules string) *Engine {
	t.Helper()
	isolateAgentTest(t)
	ws := t.TempDir()
	p, err := permissions.NewManager(ws, permissions.CLIOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if rules != "" {
		if err := os.MkdirAll(filepath.Join(ws, ".lyon-business"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, ".lyon-business", "permission-rules.json"), []byte(rules), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reg := tools.NewRegistry()
	for _, tool := range []tools.Tool{&tools.ReadFileTool{}, &tools.ViewImageTool{}, &tools.ListDirTool{}, &tools.FindFilesTool{}, &tools.GrepSearchTool{}, &tools.WriteFileTool{}, &tools.EditFileTool{}, &tools.ApplyPatchTool{}} {
		reg.Register(tool)
	}
	return &Engine{Workspace: ws, Perms: p, Registry: reg}
}

func fileArgs(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func fileCall(t *testing.T, e *Engine, name, args string) ToolOutcome {
	t.Helper()
	tool, ok := e.lookupTool(name)
	if !ok {
		t.Fatalf("tool %s not registered", name)
	}
	var out ToolOutcome
	_, err := e.runSequentialToolCall(t.Context(), makeToolCall("call", name, args), tool, json.RawMessage(args), Hooks{OnToolResult: func(o ToolOutcome) { out = o }}, &[]model.Message{})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func putFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestScreenshotPathRules(t *testing.T) {
	e := fileRuleEngine(t, `{"deny":["write_file(screenshot.png)","edit_file(private)"]}`)
	for _, raw := range []string{`{"action":"screenshot"}`, `{"action":" SCREENSHOT ","path":"private/a.png"}`} {
		if d, _, err := e.fileRuleDecision("browser", json.RawMessage(raw)); err != nil || d != permissions.Deny {
			t.Fatalf("%s: %v %v", raw, d, err)
		}
	}
}

func TestFileRuleDenyAcrossTools(t *testing.T) {
	e := fileRuleEngine(t, `{"deny":["read_file(secret.txt)","list_dir(secrets)"],"ask":["command_prefix(git push)"]}`)
	ws := e.Workspace
	putFile(t, filepath.Join(ws, "secret.txt"), "TOPSECRET\n")
	putFile(t, filepath.Join(ws, "public.txt"), "public\n")
	putFile(t, filepath.Join(ws, "docs", "readme.txt"), "readme\n")
	putFile(t, filepath.Join(ws, "secrets", "key.txt"), "TOPSECRET\n")
	path := func(p string) string { return fileArgs(t, map[string]string{"path": p}) }
	blocked := func(name, args string) {
		t.Helper()
		out := fileCall(t, e, name, args)
		if out.Status != ToolBlocked || strings.Contains(out.Output, "TOPSECRET") {
			t.Fatalf("%s %s: %+v", name, args, out)
		}
	}
	blocked("read_file", path("secret.txt"))
	blocked("read_file", path("./sub/../secret.txt"))
	blocked("read_file", `{"path":"secret.txt","action":1}`)
	blocked("read_file", path(filepath.Join(ws, "secret.txt")))
	blocked("view_image", path("secret.txt"))
	blocked("grep_search", fileArgs(t, map[string]string{"path": "secret.txt", "query": "TOPSECRET"}))
	blocked("grep_search", fileArgs(t, map[string]string{"path": ".", "query": "TOPSECRET"}))
	blocked("grep_search", fileArgs(t, map[string]string{"path": "secrets/key.txt", "query": "TOPSECRET"}))
	blocked("find_files", path("secrets"))
	blocked("find_files", path("."))
	blocked("list_dir", path("secrets/key.txt"))
	for name, args := range map[string]string{
		"read_file":   path("public.txt"),
		"list_dir":    path("."),
		"find_files":  path("docs"),
		"grep_search": fileArgs(t, map[string]string{"path": "docs", "query": "readme"}),
	} {
		if out := fileCall(t, e, name, args); out.Status != ToolSucceeded {
			t.Fatalf("%s %s: %+v", name, args, out)
		}
	}
	if d, _, err := e.Perms.EvaluateCommand("shell", "git push origin"); err != nil || d != permissions.Ask {
		t.Fatalf("command rules: %q %v", d, err)
	}
	// A rule added while the turn runs is honored by the next call.
	if err := os.WriteFile(filepath.Join(ws, ".lyon-business", "permission-rules.json"), []byte(`{"deny":["read_file(public.txt)"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	blocked("read_file", path("public.txt"))
	// A broken rule file blocks file access like it blocks the shell.
	if err := os.WriteFile(filepath.Join(ws, ".lyon-business", "permission-rules.json"), []byte(`{"deny":["read_file(]}`), 0600); err != nil {
		t.Fatal(err)
	}
	blocked("read_file", path("docs/readme.txt"))
	if out := fileCall(t, e, "read_file", path("docs/readme.txt")); out.Status != ToolBlocked || !strings.Contains(out.Output, "permission-rules.json") {
		t.Fatalf("invalid file: %+v", out)
	}
}

func TestFileRuleMandatoryAsk(t *testing.T) {
	e := fileRuleEngine(t, `{"ask":["write_file(out.txt)"]}`)
	if err := e.Perms.SetGlobalAutoApprove(true); err != nil {
		t.Fatal(err)
	}
	e.Perms.GrantSession(permissions.CapWrite, "write_file")
	if d, _ := e.Perms.EvaluateTool(permissions.CapWrite, "write_file"); d != permissions.Allow {
		t.Fatalf("expected auto approval to allow writes: %q", d)
	}
	out := filepath.Join(e.Workspace, "out.txt")
	prompts := 0
	choice := ApproveSession
	e.Approve = func(ctx context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
		prompts++
		if !MandatoryFileReview(ctx) || MandatoryShellReview(ctx) {
			t.Fatal("expected a file review that the shell review does not claim")
		}
		return choice, nil
	}
	write := func(content string) ToolOutcome {
		return fileCall(t, e, "write_file", fileArgs(t, map[string]string{"path": "out.txt", "content": content}))
	}
	if got := write("x"); got.Status != ToolBlocked {
		t.Fatalf("session approval: %+v", got)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("side effect")
	}
	choice = ApproveOnce
	if got := write("x"); got.Status != ToolSucceeded {
		t.Fatalf("once: %+v", got)
	}
	// One approval covers one call; the next call asks again.
	choice = ApproveDeny
	if got := write("y"); got.Status != ToolBlocked || prompts != 3 {
		t.Fatalf("second call: %+v prompts=%d", got, prompts)
	}
	// Rules are rechecked after the review and before execution.
	e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
		if err := os.WriteFile(filepath.Join(e.Workspace, ".lyon-business", "permission-rules.json"), []byte(`{"deny":["write_file(out.txt)"]}`), 0600); err != nil {
			t.Fatal(err)
		}
		return ApproveOnce, nil
	}
	if got := write("z"); got.Status != ToolBlocked || !strings.Contains(got.Output, "authorization changed") {
		t.Fatalf("changed rule: %+v", got)
	}
	if data, err := os.ReadFile(out); err != nil || strings.TrimSpace(string(data)) != "x" {
		t.Fatalf("out.txt=%q err=%v", data, err)
	}
	// An ordinary ask without a path rule still accepts a session approval.
	if err := e.Perms.SetGlobalAutoApprove(false); err != nil {
		t.Fatal(err)
	}
	e.Perms.SetSessionID("fresh")
	e.Approve = func(ctx context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
		if MandatoryFileReview(ctx) {
			t.Fatal("plain ask marked mandatory")
		}
		return ApproveSession, nil
	}
	if got := fileCall(t, e, "write_file", fileArgs(t, map[string]string{"path": "other.txt", "content": "x"})); got.Status != ToolSucceeded {
		t.Fatalf("plain ask: %+v", got)
	}
}

func TestFileRuleWaveAndRecheck(t *testing.T) {
	e := fileRuleEngine(t, `{"deny":["read_file(secret.txt)"]}`)
	putFile(t, filepath.Join(e.Workspace, "public.txt"), "public\n")
	putFile(t, filepath.Join(e.Workspace, "secret.txt"), "TOPSECRET\n")
	calls := func(paths ...string) []model.ToolCall {
		var out []model.ToolCall
		for _, p := range paths {
			out = append(out, makeToolCall("call", "read_file", fileArgs(t, map[string]string{"path": p})))
		}
		return out
	}
	if wave := e.toolWave(calls("public.txt", "secret.txt", "public.txt")); len(wave) != 1 {
		t.Fatalf("wave after a restricted read: %d", len(wave))
	}
	if wave := e.toolWave(calls("secret.txt", "public.txt")); len(wave) != 0 {
		t.Fatalf("wave starting with a restricted read: %d", len(wave))
	}
	if wave := e.toolWave(calls("public.txt", "public.txt")); len(wave) != 2 {
		t.Fatalf("wave of unrestricted reads: %d", len(wave))
	}
	// A call that joined a parallel batch is rechecked right before it runs.
	tool, _ := e.lookupTool("read_file")
	args := json.RawMessage(fileArgs(t, map[string]string{"path": "secret.txt"}))
	result := e.runApprovedTool(t.Context(), makeToolCall("call", "read_file", string(args)), tool, args)
	if result.Status != ToolBlocked || !strings.Contains(result.Output, "authorization changed") {
		t.Fatalf("recheck: %+v", result)
	}
	if err := os.WriteFile(filepath.Join(e.Workspace, ".lyon-business", "permission-rules.json"), []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if result := e.runApprovedTool(t.Context(), makeToolCall("call", "read_file", string(args)), tool, args); result.Status != ToolSucceeded {
		t.Fatalf("after removal: %+v", result)
	}
}

func TestFileRuleApplyPatch(t *testing.T) {
	e := fileRuleEngine(t, `{"deny":["edit_file(lock.txt)"],"ask":["write_file(src/generated)"]}`)
	putFile(t, filepath.Join(e.Workspace, "lock.txt"), "old\n")
	putFile(t, filepath.Join(e.Workspace, "free.txt"), "old\n")
	codex := "*** Begin Patch\n*** Update File: %s\n@@\n-old\n+new\n*** End Patch"
	patch := func(text string) string { return fileArgs(t, map[string]string{"patch": text}) }
	if out := fileCall(t, e, "apply_patch", patch(fmt.Sprintf(codex, "lock.txt"))); out.Status != ToolBlocked {
		t.Fatalf("codex lock: %+v", out)
	}
	unified := "--- a/free.txt\n+++ b/lock.txt\n@@ -1 +1 @@\n-old\n+new\n"
	if out := fileCall(t, e, "apply_patch", patch(unified)); out.Status != ToolBlocked {
		t.Fatalf("unified lock: %+v", out)
	}
	e.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (ApprovalChoice, error) {
		return ApproveDeny, nil
	}
	if out := fileCall(t, e, "apply_patch", patch(fmt.Sprintf(codex, "src/generated/x.txt"))); out.Status != ToolBlocked {
		t.Fatalf("codex ask: %+v", out)
	}
	e.Approve = func(ctx context.Context, _ string, _ permissions.Capability, _ json.RawMessage) (ApprovalChoice, error) {
		if MandatoryFileReview(ctx) {
			t.Fatal("plain write ask marked mandatory")
		}
		return ApproveOnce, nil
	}
	if out := fileCall(t, e, "apply_patch", patch(fmt.Sprintf(codex, "free.txt"))); out.Status != ToolSucceeded {
		t.Fatalf("codex free: %+v", out)
	}
	if data, err := os.ReadFile(filepath.Join(e.Workspace, "free.txt")); err != nil || strings.TrimSpace(string(data)) != "new" {
		t.Fatalf("free.txt=%q err=%v", data, err)
	}
}

func TestFileRuleAttachedAndHomePaths(t *testing.T) {
	e := fileRuleEngine(t, "")
	attached := t.TempDir()
	info, err := os.Stat(attached)
	if err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(attached, "secret.txt"), "TOPSECRET\n")
	putFile(t, filepath.Join(attached, "real", "secret.txt"), "TOPSECRET\n")
	if err := os.Symlink("real", filepath.Join(attached, "shortcut")); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(e.Workspace, "@docs", "note.txt"), "note\n")
	e.SetExtraDirs([]ExtraDir{{Alias: "docs", Path: attached, Identity: info}})
	read := func(target string) ToolOutcome {
		return fileCall(t, e, "read_file", fileArgs(t, map[string]string{"path": target}))
	}
	for _, target := range []string{"@docs/secret.txt", "@docs/shortcut/secret.txt"} {
		if out := read(target); out.Status != ToolSucceeded {
			t.Fatalf("attached read %s: %+v", target, out)
		}
	}
	cfg := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "lyon-business")
	if err := os.MkdirAll(cfg, 0700); err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	ruleFile := filepath.Join(cfg, "permission-rules.json")
	setRules := func(rules string) {
		t.Helper()
		if err := os.WriteFile(ruleFile, []byte(rules), 0600); err != nil {
			t.Fatal(err)
		}
	}
	setRules(`{"deny":["read_file(` + filepath.Join(attached, "secret.txt") + `)","read_file(~/.lyon-business-test-secret)"]}`)
	putFile(t, filepath.Join(home, ".lyon-business-test-secret"), "TOPSECRET\n")
	for _, target := range []string{"@docs/secret.txt", "@docs/./secret.txt", "~/.lyon-business-test-secret", filepath.Join(home, ".lyon-business-test-secret")} {
		if out := read(target); out.Status != ToolBlocked || strings.Contains(out.Output, "TOPSECRET") {
			t.Fatalf("%s: %+v", target, out)
		}
	}
	// A rule written through the symlink and one written through the real name block the same read.
	for _, rule := range []string{filepath.Join(attached, "shortcut", "secret.txt"), filepath.Join(attached, "real", "secret.txt")} {
		setRules(`{"deny":["read_file(` + rule + `)"]}`)
		if out := read("@docs/shortcut/secret.txt"); out.Status != ToolBlocked || strings.Contains(out.Output, "TOPSECRET") {
			t.Fatalf("rule %s: %+v", rule, out)
		}
	}
	// Only the read tools follow an alias; list_dir resolves "@docs" inside the workspace.
	setRules(`{"deny":["list_dir(` + attached + `)"]}`)
	if out := fileCall(t, e, "list_dir", fileArgs(t, map[string]string{"path": "@docs"})); out.Status != ToolSucceeded || !strings.Contains(out.Output, "note.txt") {
		t.Fatalf("list_dir through an alias: %+v", out)
	}
}
