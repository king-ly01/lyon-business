package cli

import (
	"bytes"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
)

func TestCLIParityAliases(t *testing.T) {
	setupEnv(t, "en")
	for _, args := range [][]string{
		{"-s", "abc", "-C", "dir", "--dangerously-skip-permissions"},
		{"--session", "abc", "--cd", "dir", "--auto"},
		{"-r", "abc", "--workdir", "dir", "--yolo"},
		{"--resume", "abc", "--cd=dir", "--dangerously-skip-permissions"},
	} {
		var stderr bytes.Buffer
		opts, code, done := parseFlags(args, io.Discard, &stderr)
		if done || code != 0 || opts.Resume != "abc" || opts.Workdir != "dir" || !opts.Auto || opts.SandboxSet {
			t.Errorf("%v: opts=%+v code=%d done=%v stderr=%s", args, opts, code, done, &stderr)
		}
	}
	opts, code, done := parseFlags([]string{"--dangerously-skip-permissions", "--auto=false", "--plan", "--sandbox", "read-only"}, io.Discard, io.Discard)
	if done || code != 0 || opts.Auto || !opts.Plan || !opts.SandboxSet || opts.Sandbox != "read-only" {
		t.Fatalf("permission override: opts=%+v code=%d done=%v", opts, code, done)
	}
}

func TestCLIParityMode(t *testing.T) {
	setupEnv(t, "en")
	for _, tc := range []struct {
		args   []string
		inline bool
	}{
		{[]string{"inline", "-s", "abc"}, true},
		{[]string{"alternate", "-s", "abc"}, false},
		{[]string{"-s", "abc"}, true},
		{[]string{"-s", "abc", "inline"}, true},
		{[]string{"-s", "abc", "alternate"}, false},
	} {
		opts, code, done := parseFlags(tc.args, io.Discard, io.Discard)
		if done || code != 0 || opts.Inline != tc.inline || opts.Resume != "abc" {
			t.Errorf("%v: opts=%+v code=%d done=%v", tc.args, opts, code, done)
		}
	}
	for _, args := range [][]string{
		{"--sandbox", "read-only", "inline", "--plan"},
		{"--plan", "inline", "--sandbox", "read-only"},
	} {
		opts, code, done := parseFlags(args, io.Discard, io.Discard)
		if done || code != 0 || !opts.Inline || !opts.Plan || !opts.SandboxSet || opts.Sandbox != "read-only" {
			t.Errorf("%v: opts=%+v code=%d done=%v", args, opts, code, done)
		}
	}
	opts, code, done := parseFlags([]string{"-p", "alternate"}, io.Discard, io.Discard)
	if done || code != 0 || !opts.Inline || opts.Prompt != "alternate" {
		t.Errorf("-p alternate: opts=%+v code=%d done=%v", opts, code, done)
	}
	for _, args := range [][]string{
		{"inline", "alternate"}, {"alternate", "extra"},
		{"-s", "abc", "inline", "--plan", "inline"},
		{"--plan", "alternate", "--unknown"},
	} {
		_, code, done := parseFlags(args, io.Discard, io.Discard)
		if !done || code != 2 {
			t.Errorf("%v: code=%d done=%v", args, code, done)
		}
	}
}

func TestCLIParityExecutionPermissions(t *testing.T) {
	setupEnv(t, "en")
	type permissions struct {
		plan, auto, write, shell, web, mcp bool
	}
	for _, tc := range []struct {
		args []string
		want permissions
	}{
		{[]string{"--mode", "auto"}, permissions{}},
		{[]string{"--plan", "--mode=auto"}, permissions{plan: true}},
		{[]string{"--auto", "--mode", "auto"}, permissions{auto: true}},
		{[]string{"--allow-write", "--mode=auto", "--allow-web"}, permissions{write: true, web: true}},
		{[]string{"--mode", "plan"}, permissions{plan: true}},
		{[]string{"--mode=plan", "--plan"}, permissions{plan: true}},
		{[]string{"--mode", "accept-edits"}, permissions{write: true}},
		{[]string{"--allow-shell", "--mode=accept-edits", "--allow-mcp"}, permissions{write: true, shell: true, mcp: true}},
	} {
		var stderr bytes.Buffer
		opts, code, done := parseFlags(tc.args, io.Discard, &stderr)
		got := permissions{opts.Plan, opts.Auto, opts.AllowWrite || opts.AcceptEdits, opts.AllowShell, opts.AllowWeb, opts.AllowMCP}
		if done || code != 0 || got != tc.want {
			t.Errorf("%v: got %+v, want %+v; code=%d done=%v stderr=%s", tc.args, got, tc.want, code, done, &stderr)
		}
	}
}

func TestCLIParityExecutionArgs(t *testing.T) {
	setupEnv(t, "en")
	opts, code, done := parseFlags([]string{"inline", "--mode", "plan", "-p", "accept-edits"}, io.Discard, io.Discard)
	if done || code != 0 || !opts.Inline || !opts.Plan || opts.Prompt != "accept-edits" || opts.AllowWrite {
		t.Errorf("execution mode with inline and prompt: opts=%+v code=%d done=%v", opts, code, done)
	}
	for _, args := range [][]string{
		{"--mode"}, {"--mode="}, {"--mode", "unknown"}, {"--mode", "inline"},
		{"--plan", "--mode", "accept-edits"}, {"--mode=accept-edits", "--plan"},
	} {
		var stderr bytes.Buffer
		opts, code, done := parseFlags(args, io.Discard, &stderr)
		if !done || code != 2 || opts.AllowWrite || stderr.Len() == 0 {
			t.Errorf("%v: opts=%+v code=%d done=%v stderr=%s", args, opts, code, done, &stderr)
		}
	}
}

func TestCLIParityVersion(t *testing.T) {
	setupEnv(t, "zh-CN")
	want := fmt.Sprintf("Lyon Business %s (%s/%s)\n", Version, runtime.GOOS, runtime.GOARCH)
	for _, flag := range []string{"-V", "-v", "--version"} {
		var out, stderr bytes.Buffer
		opts, code, done := parseFlags([]string{flag}, &out, &stderr)
		if !done || code != 0 || !opts.Version || out.String() != want || stderr.Len() != 0 {
			t.Errorf("%s: code=%d done=%v out=%q stderr=%q", flag, code, done, out.String(), stderr.String())
		}
	}
}

func TestCLIParityHelp(t *testing.T) {
	for _, tc := range []struct{ lang, flag, title, session, warning, sandbox, mode string }{
		{
			"zh-CN", "--help", "Lyon Business · Go 终端与编程助手", "按 ID 或前缀恢复会话",
			"仅在当前进程中自动允许写入、Shell、网络和 MCP 工具。不禁用沙箱，也不覆盖 --plan。", "设置文件系统沙箱策略",
			"accept-edits 自动批准待询问的写入，不覆盖拒绝",
		},
		{
			"en", "-h", "Lyon Business " + Version + " - AI coding agent CLI", "Resume a session by ID or prefix",
			"for this process only. Does not disable the sandbox or override --plan.", "Set the filesystem sandbox policy",
			"accept-edits approves writes unless denied",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			setupEnv(t, tc.lang)
			var out, stderr bytes.Buffer
			_, code, done := parseFlags([]string{tc.flag}, &out, &stderr)
			if !done || code != 0 || stderr.Len() != 0 {
				t.Fatalf("%s: code=%d done=%v stderr=%s", tc.flag, code, done, &stderr)
			}
			help := out.String()
			prefix := tc.title + "\n\nUsage: lyon-business [OPTIONS] [MODE]\n\n"
			if !strings.HasPrefix(help, prefix) {
				t.Fatalf("unexpected help header:\n%s", help)
			}
			for _, want := range []string{
				"\n\nArguments:\n  [MODE]  ",
				" [default: inline] [possible values: inline, alternate]\n",
				"\n\nOptions:\n  -s, --session <SESSION>\n          " + tc.session + " [aliases: -r, --resume]\n",
				"\n      --base-url <BASE_URL>\n          ", "\n      --dangerously-skip-permissions\n          ",
				tc.warning + " [aliases: --auto, --yolo]", tc.sandbox,
				"\n      --mode <EXECUTION>\n          ", tc.mode, "\n      --plan\n          ",
				"\n  -C, --cd <WORKDIR>\n          ", "[aliases: --workdir]", "\n  -V, --version\n          ", "[aliases: -v]",
				"/models [refresh | default [<profile>/<model> | <model>] | <profile>/<model> | <model>]", "model-cache.json",
			} {
				if !strings.Contains(help, want) {
					t.Errorf("help missing %q", want)
				}
			}
			for _, flag := range []string{"--alternate", "--inline"} {
				_, code, done := parseFlags([]string{flag}, io.Discard, io.Discard)
				if !done || code != 2 || strings.Contains(help, flag) {
					t.Errorf("unsupported mode %s accepted or advertised", flag)
				}
			}
		})
	}
}
