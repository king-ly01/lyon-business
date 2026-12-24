package ui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

const badFD = ^uintptr(0)

var (
	decstbmRe = regexp.MustCompile(`\x1b\[[0-9;]*r`)
	altScreen = []string{"\x1b[?1049h", "\x1b[?1049l", "\x1b[?47h", "\x1b[?47l"}
)

func assertNoForbiddenSeqs(t *testing.T, out string) {
	t.Helper()
	if loc := decstbmRe.FindString(out); loc != "" {
		t.Fatalf("output contains DECSTBM sequence %q: %q", loc, out)
	}
	for _, seq := range altScreen {
		if strings.Contains(out, seq) {
			t.Fatalf("output contains alternate-screen sequence %q: %q", seq, out)
		}
	}
}

func TestRenderBanner(t *testing.T) {
	info := BannerInfo{
		Version:    "0.22.0",
		Provider:   "demo-provider",
		Model:      "demo-model",
		API:        "chat",
		Workspace:  "/workspace/sample",
		Mode:       "auto",
		Lang:       "en",
		Sandbox:    "workspace-write",
		MCPCount:   2,
		SkillCount: 5,
		Configured: false,
	}
	plain := RenderBanner(info, false)
	if strings.Contains(plain, "\x1b") {
		t.Fatalf("plain banner must not contain ANSI escapes: %q", plain)
	}
	for _, want := range []string{
		"Lyon Business 0.22.0 · Go",
		"╱╱",
		"demo-provider",
		"demo-model",
		"chat",
		"/workspace/sample",
		"auto",
		"workspace-write",
		"MCP: 2 · Skills: 5",
		"/resume",
		"No model configured yet",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("plain banner missing %q:\n%s", want, plain)
		}
	}
	assertNoForbiddenSeqs(t, plain)

	colored := RenderBanner(info, true)
	if !strings.Contains(colored, "\x1b[") {
		t.Fatalf("colored banner should contain ANSI color codes")
	}
	for _, want := range []string{"Lyon Business 0.22.0 · Go", "EDGE", "╱", "/workspace/sample"} {
		if !strings.Contains(colored, want) {
			t.Errorf("colored banner missing %q:\n%s", want, colored)
		}
	}
	assertNoForbiddenSeqs(t, colored)

	configured := BannerInfo{Lang: "en", Configured: true}
	out := RenderBanner(configured, false)
	if !strings.Contains(out, "Lyon Business 0.22.0 · Go") {
		t.Errorf("default version missing: %s", out)
	}
	if strings.Contains(out, "No model configured yet") {
		t.Errorf("configured banner should not show no-model hint: %s", out)
	}
	// Every locale names the two commands in its own language; the keys
	// themselves stay literal.
	for lang, hint := range map[string][2]string{
		"zh-CN": {"选择模型", "恢复会话"}, "zh-TW": {"選擇模型", "恢復工作階段"}, "en": {"Select model", "Resume"},
		"ja": {"モデルを選択", "セッションを再開"}, "ko": {"모델 선택", "세션 복원"},
		"es": {"seleccionar modelo", "reanudar sesión"}, "fr": {"choisir un modèle", "reprendre la session"},
		"de": {"Modell wählen", "Sitzung fortsetzen"}, "pt": {"selecionar um modelo", "retomar sessão"},
		"ru": {"выбрать модель", "возобновить сеанс"}, "ar": {"اختر نموذجًا", "استئناف الجلسة"},
		"hi": {"मॉडल चुनें", "सत्र फिर शुरू करें"},
	} {
		banner := RenderBanner(BannerInfo{Lang: lang, Configured: true}, false)
		if !strings.Contains(banner, "/model") || !strings.Contains(banner, "/resume") {
			t.Errorf("%s banner must keep the literal command keys: %s", lang, banner)
		}
		for _, want := range hint {
			if !strings.Contains(banner, want) {
				t.Errorf("%s banner missing native hint %q: %s", lang, want, banner)
			}
		}
		for _, line := range strings.Split(banner, "\n") {
			if cells(line) > 78 {
				t.Errorf("%s banner line exceeds the default grid: %q", lang, line)
			}
		}
	}
	if jaBanner := RenderBanner(BannerInfo{Lang: "ja", Configured: true}, false); strings.Contains(jaBanner, "选择模型") {
		t.Errorf("non-Chinese banner should not hardcode Chinese hint: %s", jaBanner)
	}
	twBanner := RenderBanner(BannerInfo{Lang: "zh-TW", Configured: true}, false)
	if !strings.Contains(twBanner, "選擇模型") {
		t.Errorf("zh-TW banner missing localized hint: %s", twBanner)
	}
}

func TestFuzzyMatchCommands(t *testing.T) {
	cmds := []SlashCommand{
		{Name: "connect", Aliases: []string{"conn"}, Description: "connect provider"},
		{Name: "permissions", Aliases: []string{"perm"}, Description: "permissions"},
		{Name: "language", Aliases: []string{"lang"}, Description: "language"},
		{Name: "tasks", Aliases: []string{"task"}, Description: "tasks"},
		{Name: "/help", Description: "help"},
		{Name: "/models", Aliases: []string{"/model"}, TakesArg: true},
		{Name: "/mode"},
	}
	cases := map[string]string{
		"/co":   "connect",
		"/conn": "connect",
		"/perm": "permissions",
		"/lg":   "language",
		"/lang": "language",
		"/tsk":  "tasks",
		"/help": "/help",
		"/mdl":  "/models",
	}
	for query, wantFirst := range cases {
		got := FuzzyMatchCommands(query, cmds)
		if len(got) == 0 {
			t.Fatalf("query %q returned no matches", query)
		}
		if canonicalCommandName(got[0].Name) != canonicalCommandName(wantFirst) {
			t.Errorf("query %q first match = %q, want %q", query, got[0].Name, wantFirst)
		}
	}
	if got := FuzzyMatchCommands("/m", cmds); len(got) != 3 || got[0].Name != "/mode" || got[1].Name != "/models" || got[2].Name != "permissions" {
		t.Errorf("/m should rank shorter prefixes before subsequences, got %v", got)
	}
	if got := FuzzyMatchCommands("/", cmds); len(got) != len(cmds) {
		t.Errorf("/ should return all %d commands, got %d", len(cmds), len(got))
	}
	if got := FuzzyMatchCommands("/zzzz", cmds); len(got) != 0 {
		t.Errorf("/zzzz should not match, got %v", got)
	}
}

func TestReadPromptSlashMenuAndEditing(t *testing.T) {
	cmds := []SlashCommand{
		{Name: "connect", Aliases: []string{"conn"}, TakesArg: false},
		{Name: "permissions", Aliases: []string{"perm"}},
		{Name: "language", Aliases: []string{"lang"}},
		{Name: "tasks", Aliases: []string{"task"}},
		{Name: "help"},
		{Name: "models", TakesArg: true},
		{Name: "mode"},
	}
	for input, want := range map[string]string{
		"/mdl\r":        "/models",
		"/m\r":          "/mode",
		"/m\x1b[B\t\r":  "/models ",
		"/mdl\t\r":      "/models ",
		"/mdl\tgpt-4\r": "/models gpt-4",
	} {
		term := NewTestTerminal(strings.NewReader(input), io.Discard, 80, 24, false)
		line, canceled, eof, err := term.ReadPrompt("> ", cmds, nil, "en")
		if err != nil || canceled || eof || line != want {
			t.Errorf("input %q: got %q canceled=%v eof=%v err=%v, want %q", input, line, canceled, eof, err, want)
		}
	}
	t.Run("partial prefix down enter", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("/per\x1b[B\r"), &out, 80, 24, false)
		line, canceled, eof, err := term.ReadPrompt("❯ ", cmds, nil, "en")
		if err != nil || canceled || eof {
			t.Fatalf("unexpected result: line=%q canceled=%v eof=%v err=%v", line, canceled, eof, err)
		}
		if line != "/permissions" {
			t.Fatalf("line = %q, want /permissions", line)
		}
		assertNoForbiddenSeqs(t, out.String())
	})

	t.Run("menu navigation down enter", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("/\x1b[B\r"), &out, 80, 24, false)
		line, _, _, err := term.ReadPrompt("❯ ", cmds, nil, "en")
		if err != nil {
			t.Fatal(err)
		}
		if line != "/permissions" {
			t.Fatalf("line = %q, want /permissions", line)
		}
	})

	t.Run("tab completion", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("/co\t\r"), &out, 80, 24, false)
		line, _, _, err := term.ReadPrompt("❯ ", cmds, nil, "en")
		if err != nil {
			t.Fatal(err)
		}
		if line != "/connect" {
			t.Fatalf("line = %q, want /connect", line)
		}
	})

	t.Run("utf8 backspace", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("你好\x7f世\r"), &out, 80, 24, false)
		line, canceled, eof, err := term.ReadPrompt("❯ ", cmds, nil, "zh-CN")
		if err != nil || canceled || eof {
			t.Fatalf("unexpected result: %v %v %v", canceled, eof, err)
		}
		if line != "你世" {
			t.Fatalf("line = %q, want 你世", line)
		}
	})

	t.Run("ctrl-c clears non-empty draft and double ctrl-c exits when empty", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("/\x03\x03\x03"), &out, 80, 24, false)
		_, canceled, eof, err := term.ReadPrompt("❯ ", cmds, nil, "en")
		if err != nil || !canceled || !eof {
			t.Fatalf("want canceled+eof on double empty ctrl-c, got canceled=%v eof=%v err=%v", canceled, eof, err)
		}
	})

	t.Run("history up down", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("\x1b[A\r"), &out, 80, 24, false)
		line, _, _, err := term.ReadPrompt("❯ ", cmds, []string{"first", "second"}, "en")
		if err != nil {
			t.Fatal(err)
		}
		if line != "second" {
			t.Fatalf("history line = %q, want second", line)
		}
		term2 := NewTestTerminal(bytes.NewBufferString("\x1b[A\x1b[B\r"), &out, 80, 24, false)
		line2, _, _, err := term2.ReadPrompt("❯ ", cmds, []string{"first", "second"}, "en")
		if err != nil {
			t.Fatal(err)
		}
		if line2 != "" {
			t.Fatalf("history down restore = %q, want empty", line2)
		}
	})

	t.Run("requires-arg commands complete on enter instead of submitting", func(t *testing.T) {
		cmds := []SlashCommand{
			{Name: "rename", TakesArg: true, RequiresArg: true},
			{Name: "remember", TakesArg: true, RequiresArg: true},
			{Name: "forget", TakesArg: true, RequiresArg: true},
			{Name: "pin", TakesArg: true, RequiresArg: true},
			{Name: "unpin", TakesArg: true, RequiresArg: true},
			{Name: "btw", TakesArg: true, RequiresArg: true},
			{Name: "models", TakesArg: true},
			{Name: "resume"},
			{Name: "exit"},
		}
		for input, want := range map[string]string{
			// /ren + Enter completes to "/rename " and waits; the second Enter submits.
			"/ren\r\r":       "/rename ",
			"/ren\r我的标题\r":   "/rename 我的标题",
			"/rem\r买牛奶\r":    "/remember 买牛奶",
			"/for\r旧记忆\r":    "/forget 旧记忆",
			"/pi\r\r":        "/pin ",
			"/unp\r\r":       "/unpin ",
			"/bt\r什么是装饰器？\r": "/btw 什么是装饰器？",
			// Menu pick after explicit navigation completes the picked command too.
			"/\x1b[B\r\r": "/remember ",
			// A full-width space (U+3000) closes the menu like an ASCII space.
			"/rename\u3000我的标题\r": "/rename\u3000我的标题",
			"/ren\u3000我的标题\r":    "/ren\u3000我的标题",
			// Optional-arg and no-arg commands still submit directly from the menu.
			"/mod\r": "/models",
			"/res\r": "/resume",
			"/ex\r":  "/exit",
		} {
			term := NewTestTerminal(strings.NewReader(input), io.Discard, 80, 24, false)
			line, canceled, eof, err := term.ReadPrompt("> ", cmds, nil, "en")
			if err != nil || canceled || eof || line != want {
				t.Errorf("input %q: got %q canceled=%v eof=%v err=%v, want %q", input, line, canceled, eof, err, want)
			}
		}
	})

	t.Run("non-tty fallback", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTerminal(bytes.NewBufferString("hello world\n"), &out, badFD, badFD)
		if term.TTY() {
			t.Fatal("expected non-TTY terminal")
		}
		line, canceled, eof, err := term.ReadPrompt("❯ ", cmds, nil, "en")
		if err != nil || canceled || eof {
			t.Fatalf("unexpected: canceled=%v eof=%v err=%v", canceled, eof, err)
		}
		if line != "hello world" {
			t.Fatalf("line = %q", line)
		}
	})

	t.Run("menu lines truncated to width", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewReader(nil), &out, 16, 24, true)
		lines := term.renderPromptMenu(FuzzyMatchCommands("/", cmds), 0)
		if len(lines) == 0 {
			t.Fatal("expected menu lines")
		}
		for _, l := range lines {
			if w := DisplayWidth(l); w > 15 {
				t.Errorf("menu line width %d exceeds 15: %q", w, l)
			}
		}
	})

	t.Run("slash command with arguments preserves full line", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("/help topic\r"), &out, 80, 24, false)
		line, canceled, eof, err := term.ReadPrompt("❯ ", cmds, nil, "en")
		if err != nil || canceled || eof || line != "/help topic" {
			t.Fatalf("got line=%q canceled=%v eof=%v err=%v", line, canceled, eof, err)
		}
	})

	t.Run("line editing keys and CJK horizontal scroll", func(t *testing.T) {
		var out bytes.Buffer
		// Type "hello world", Ctrl+W deletes "world", type "你", Home, Delete removes 'h', End, "a", Enter -> "ello 你a"
		seq := "hello world\x17你\x1b[H\x1b[3~\x1b[Fa\r"
		term := NewTestTerminal(bytes.NewBufferString(seq), &out, 12, 24, false)
		line, canceled, eof, err := term.ReadPrompt("❯ ", cmds, nil, "en")
		if err != nil || canceled || eof || line != "ello 你a" {
			t.Fatalf("got line=%q canceled=%v eof=%v err=%v", line, canceled, eof, err)
		}
		// Ctrl+A, Ctrl+E, Ctrl+U
		out.Reset()
		term2 := NewTestTerminal(bytes.NewBufferString("abcd\x01\x1b[C\x15\x05!\r"), &out, 80, 24, false)
		line2, _, _, err := term2.ReadPrompt("❯ ", cmds, nil, "en")
		if err != nil || line2 != "bcd!" {
			t.Fatalf("line2 = %q, err=%v", line2, err)
		}
	})
}

// The keys here arrive once the grace window is past; within it the allowing ones
// are refused, which TestUnsandboxedApprovalGraceWindow covers.
// clockAt is a time source whose every reading after its first, the opening of
// the approval, stands after past that opening: the keys arrive that late.
func clockAt(after time.Duration) func() time.Time {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	calls := 0
	return func() time.Time {
		calls++
		if calls == 1 {
			return base
		}
		return base.Add(after)
	}
}

func TestRequireUnsandboxed(t *testing.T) {
	for _, input := range []string{"1", "2", "3", "y\r", "a\r", "\r", "5", "1245", ""} {
		var out bytes.Buffer
		term := NewTestTerminal(strings.NewReader(input), &out, 80, 24, false)
		term.now = clockAt(approvalGrace)
		detail := "command: " + strings.Repeat("x", 320) + "END\njustification: write outside"
		got, err := term.SelectLocalApproval(t.Context(), "shell", permissions.CapShell, detail, "en", RequireUnsandboxed)
		want := 2
		if input == "5" || input == "1245" {
			want = 5
		}
		text := out.String()
		if err != nil || got != want || !strings.Contains(text, "END") || !strings.Contains(text, "write outside") || !strings.Contains(text, "5. Run once") || strings.Contains(text, "Allow once (") || strings.Contains(text, "Allow for this session") {
			t.Fatalf("input=%q choice=%d err=%v output=%q", input, got, err, text)
		}
	}
	term := NewTestTerminal(strings.NewReader("5\n"), nil, 80, 24, false)
	term.SetTTY(false)
	if got, err := term.SelectLocalApproval(t.Context(), "shell", permissions.CapShell, "echo", "en", RequireUnsandboxed); err != nil || got != 2 {
		t.Fatalf("noninteractive: %d %v", got, err)
	}
}

func TestSelectApproval(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  int
	}{
		{"down enter allow session", "\x1b[B\r", 1},
		{"enter allow once", "\r", 0},
		{"unconfirmed once", "y", 2},
		{"unconfirmed session", "a", 2},
		{"unconfirmed text", "hello", 2},
		{"ignored letters", "hello\r", 0},
		{"y once", "y\r", 0},
		{"a session", "a\r", 1},
		{"n deny", "n\r", 2},
		{"change selection", "NAY\r", 0},
		{"uppercase session", "A\r", 1},
		{"uppercase deny", "N\r", 2},
		{"esc deny", "\x1b", 2},
		{"ctrl-c deny", "\x03", 2},
		{"ctrl-d deny", "\x04", 2},
		{"digit 1", "1", 0},
		{"digit 2", "2", 1},
		{"digit 3", "3", 2},
		{"no local opt-in", "5", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			term := NewTestTerminal(bytes.NewBufferString(tc.input), &out, 80, 24, false)
			got, err := term.SelectApproval("shell", permissions.CapShell, "echo hello", "en")
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("choice = %d, want %d", got, tc.want)
			}
			text := out.String()
			if !strings.Contains(text, "shell") {
				t.Errorf("output missing tool name: %q", text)
			}
			if !strings.Contains(text, "capability: shell") {
				t.Errorf("output missing capability: %q", text)
			}
			assertNoForbiddenSeqs(t, text)
			lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
			if len(lines) < 2 {
				t.Errorf("expected popup plus summary lines, got %q", text)
			}
		})
	}

	t.Run("non-tty", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTerminal(bytes.NewBufferString("a\n"), &out, badFD, badFD)
		got, err := term.SelectApproval("write_file", permissions.CapWrite, "file", "en")
		if err != nil || got != 1 {
			t.Fatalf("got %d err %v", got, err)
		}
	})

	t.Run("long detail wraps within column budget", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("y\r"), &out, 20, 24, false)
		longDetail := strings.Repeat("x", 100)
		got, err := term.SelectApproval("shell", permissions.CapShell, longDetail, "en")
		if err != nil || got != 0 {
			t.Fatalf("got %d err %v", got, err)
		}
		assertNoForbiddenSeqs(t, out.String())
		// Every logical line written inside the first render block must fit <= cols-1 (19).
		for _, seg := range strings.Split(out.String(), "\r\n") {
			clean := strings.TrimLeft(seg, "\r")
			// Stop before erase sequences if combined
			if idx := strings.Index(clean, "\x1b"); idx >= 0 {
				clean = clean[:idx]
			}
			if w := DisplayWidth(clean); w > 19 {
				t.Errorf("segment width %d exceeds 19: %q", w, clean)
			}
		}
	})
}

func TestAskQuestion(t *testing.T) {
	t.Run("single select", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("\x1b[B\r"), &out, 80, 24, false)
		resp, err := term.AskQuestion(tools.QuestionRequest{Question: "Pick", Options: []string{"Alpha", "Beta"}}, "en")
		if err != nil {
			t.Fatal(err)
		}
		if resp.Canceled || len(resp.Selected) != 1 || resp.Selected[0] != "Beta" {
			t.Fatalf("resp = %+v", resp)
		}
		assertNoForbiddenSeqs(t, out.String())
	})

	t.Run("multi select click toggles and enter submits checked", func(t *testing.T) {
		var out bytes.Buffer
		// Space toggles Alpha, Down to Beta, Space toggles Beta, Enter submits both.
		term := NewTestTerminal(bytes.NewBufferString(" \x1b[B \r"), &out, 80, 24, false)
		resp, err := term.AskQuestion(tools.QuestionRequest{Question: "Pick", Options: []string{"A", "B", "C"}, MultiSelect: true}, "en")
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Selected) != 2 || resp.Selected[0] != "A" || resp.Selected[1] != "B" {
			t.Fatalf("resp = %+v", resp)
		}
		if !strings.Contains(out.String(), "[x]") {
			t.Errorf("expected checked marker in output: %q", out.String())
		}
	})

	t.Run("multi select submit item", func(t *testing.T) {
		var out bytes.Buffer
		// Space toggles A, Down x2 to "Submit selection", Enter.
		term := NewTestTerminal(bytes.NewBufferString(" \x1b[B\x1b[B\r"), &out, 80, 24, false)
		resp, err := term.AskQuestion(tools.QuestionRequest{Question: "Pick", Options: []string{"A", "B"}, MultiSelect: true}, "en")
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Selected) != 1 || resp.Selected[0] != "A" {
			t.Fatalf("resp = %+v", resp)
		}
	})

	t.Run("single select enter picks current when none checked", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("\x1b[B\x1b[B\r"), &out, 80, 24, false)
		resp, err := term.AskQuestion(tools.QuestionRequest{Question: "Pick", Options: []string{"A", "B", "C"}, MultiSelect: true}, "en")
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Selected) != 1 || resp.Selected[0] != "C" {
			t.Fatalf("resp = %+v", resp)
		}
	})

	t.Run("custom input", func(t *testing.T) {
		var out bytes.Buffer
		// Options A, B then Custom input is index 2 for single-select.
		term := NewTestTerminal(bytes.NewBufferString("\x1b[B\x1b[B\rmy answer\r"), &out, 80, 24, false)
		resp, err := term.AskQuestion(tools.QuestionRequest{Question: "Pick", Options: []string{"A", "B"}}, "en")
		if err != nil {
			t.Fatal(err)
		}
		if resp.Canceled || resp.Custom != "my answer" || len(resp.Selected) != 0 {
			t.Fatalf("resp = %+v", resp)
		}
		if !strings.Contains(out.String(), "Enter custom response") {
			t.Errorf("expected custom prompt in output: %q", out.String())
		}
		assertNoForbiddenSeqs(t, out.String())
	})

	t.Run("cancel", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("\x1b"), &out, 80, 24, false)
		resp, err := term.AskQuestion(tools.QuestionRequest{Question: "Pick", Options: []string{"A"}}, "en")
		if err != nil {
			t.Fatal(err)
		}
		if !resp.Canceled {
			t.Fatalf("expected canceled, got %+v", resp)
		}
		assertNoForbiddenSeqs(t, out.String())
	})

	t.Run("windowing on short terminal", func(t *testing.T) {
		var in bytes.Buffer
		for i := 0; i < 6; i++ {
			in.WriteString("\x1b[B")
		}
		in.WriteString("\r")
		var out bytes.Buffer
		term := NewTestTerminal(&in, &out, 80, 6, false)
		opts := []string{"o0", "o1", "o2", "o3", "o4", "o5", "o6", "o7"}
		resp, err := term.AskQuestion(tools.QuestionRequest{Question: "Pick", Options: opts}, "en")
		if err != nil || resp.Canceled || len(resp.Selected) != 1 || resp.Selected[0] != "o6" {
			t.Fatalf("resp=%+v err=%v", resp, err)
		}
	})
}

func TestSelectOne(t *testing.T) {
	items := []SelectItem{
		{Label: "alpha", Value: "a"},
		{Label: "gamma", Description: "third", Value: "g", Selected: true},
		{Label: "beta", Value: "b"},
	}

	t.Run("initial selection and navigation", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("\x1b[B\r"), &out, 80, 24, false)
		idx, item, canceled, err := term.SelectOne("Pick", items, false)
		if err != nil || canceled {
			t.Fatalf("err=%v canceled=%v", err, canceled)
		}
		if idx != 2 || item.Label != "beta" {
			t.Fatalf("got idx=%d item=%+v", idx, item)
		}
		assertNoForbiddenSeqs(t, out.String())
	})

	t.Run("filtering", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("ga\r"), &out, 80, 24, false)
		idx, item, canceled, err := term.SelectOne("Pick", items, true)
		if err != nil || canceled {
			t.Fatalf("err=%v canceled=%v", err, canceled)
		}
		if idx != 1 || item.Label != "gamma" {
			t.Fatalf("got idx=%d item=%+v", idx, item)
		}
		assertNoForbiddenSeqs(t, out.String())
	})

	t.Run("filter then backspace", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("zz\x7f\x7fbe\r"), &out, 80, 24, false)
		idx, item, _, err := term.SelectOne("Pick", items, true)
		if err != nil {
			t.Fatal(err)
		}
		if idx != 2 || item.Label != "beta" {
			t.Fatalf("got idx=%d item=%+v", idx, item)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("\x1b"), &out, 80, 24, false)
		idx, _, canceled, err := term.SelectOne("Pick", items, true)
		if err != nil {
			t.Fatal(err)
		}
		if !canceled || idx != -1 {
			t.Fatalf("idx=%d canceled=%v", idx, canceled)
		}
	})

	t.Run("windowed scrolling", func(t *testing.T) {
		many := make([]SelectItem, 15)
		for i := range many {
			many[i] = SelectItem{Label: string(rune('a' + i))}
		}
		var input bytes.Buffer
		for i := 0; i < 11; i++ {
			input.WriteString("\x1b[B")
		}
		input.WriteString("\r")
		var out bytes.Buffer
		term := NewTestTerminal(&input, &out, 80, 24, false)
		idx, item, canceled, err := term.SelectOne("Pick", many, false)
		if err != nil || canceled || idx != 11 || item.Label != "l" {
			t.Fatalf("idx=%d item=%+v canceled=%v err=%v", idx, item, canceled, err)
		}
	})

	t.Run("non-tty", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTerminal(bytes.NewBufferString("2\n"), &out, badFD, badFD)
		idx, item, canceled, err := term.SelectOne("Pick", items, false)
		if err != nil || canceled || idx != 1 || item.Label != "gamma" {
			t.Fatalf("idx=%d item=%+v canceled=%v err=%v", idx, item, canceled, err)
		}
	})

	t.Run("empty items", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewReader(nil), &out, 80, 24, false)
		idx, _, canceled, err := term.SelectOne("Pick", nil, true)
		if err != nil || !canceled || idx != -1 {
			t.Fatalf("idx=%d canceled=%v err=%v", idx, canceled, err)
		}
	})
}

func TestSelectOneWithAction(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	items := []SelectItem{
		{Label: "alpha", Value: "alpha"},
		{Label: "deepseek-chat", Value: "deepseek-chat"},
		{Label: "m-delta", Value: "m-delta"},
	}
	type want struct {
		idx      int
		label    string
		action   rune
		canceled bool
	}
	ttyCases := []struct {
		name     string
		input    string
		keys     []rune
		filter   bool
		selected int
		want     want
		wantOut  string
	}{
		{name: "down then d acts on item 1", input: "\x1b[Bd", keys: []rune{'d'}, filter: true, selected: -1,
			want: want{1, "deepseek-chat", 'd', false}},
		{name: "uppercase key matches lowercase binding", input: "\x1b[BD", keys: []rune{'d'}, filter: true, selected: -1,
			want: want{1, "deepseek-chat", 'd', false}},
		{name: "lowercase key matches uppercase binding and reports lowercase", input: "d", keys: []rune{'D'}, filter: true, selected: -1,
			want: want{0, "alpha", 'd', false}},
		{name: "bound key acts on the preselected item", input: "d", keys: []rune{'d'}, filter: true, selected: 2,
			want: want{2, "m-delta", 'd', false}},
		{name: "bound key acts without a filter", input: "\x1b[Bd", keys: []rune{'d'}, filter: false, selected: -1,
			want: want{1, "deepseek-chat", 'd', false}},
		{name: "unbound key does nothing without a filter", input: "\x1b[Bq\r", keys: []rune{'d'}, filter: false, selected: -1,
			want: want{1, "deepseek-chat", 0, false}},
		{name: "ctrl-d fires bound d on an empty filter", input: "\x04", keys: []rune{'d'}, filter: true, selected: -1,
			want: want{0, "alpha", 'd', false}},
		{name: "ctrl-d fires bound d after down", input: "\x1b[B\x04", keys: []rune{'d'}, filter: true, selected: -1,
			want: want{1, "deepseek-chat", 'd', false}},
		{name: "explicit ctrl-d binding", input: "\x04", keys: []rune{'\x04'}, filter: true, selected: -1,
			want: want{0, "alpha", '\x04', false}},
		{name: "ctrl-d uses d when both are bound", input: "\x04", keys: []rune{'d', '\x04'}, filter: true, selected: -1,
			want: want{0, "alpha", 'd', false}},
		{name: "unicode shortcut", input: "É", keys: []rune{'é'}, filter: true, selected: -1,
			want: want{0, "alpha", 'é', false}},
		{name: "d still fires when ctrl-d is bound too", input: "d", keys: []rune{'d', '\x04'}, filter: true, selected: -1,
			want: want{0, "alpha", 'd', false}},
		{name: "ctrl-d with only an explicit binding does not fire on d", input: "d\r", keys: []rune{'\x04'}, filter: true, selected: -1,
			want: want{1, "deepseek-chat", 0, false}, wantOut: "Filter: d"},
		{name: "slash filter then ctrl-d", input: "/deepseek\x04", keys: []rune{'d'}, filter: true, selected: -1,
			want: want{1, "deepseek-chat", 'd', false}, wantOut: "Filter: /deepseek"},
		{name: "slash filter then enter is a plain selection", input: "/m-delta\r", keys: []rune{'d'}, filter: true, selected: -1,
			want: want{2, "m-delta", 0, false}},
		{name: "typed filter ending in d then enter", input: "m-delta\r", keys: []rune{'d'}, filter: true, selected: -1,
			want: want{2, "m-delta", 0, false}, wantOut: "Filter: m-delta"},
		{name: "bound key types into a non-empty filter", input: "/d\r", keys: []rune{'d'}, filter: true, selected: -1,
			want: want{1, "deepseek-chat", 0, false}, wantOut: "Filter: /d"},
		{name: "enter stays a plain selection", input: "\x1b[B\r", keys: []rune{'d'}, filter: true, selected: -1,
			want: want{1, "deepseek-chat", 0, false}},
		{name: "ctrl-d with no match does nothing", input: "/zz\x04\x7f\x7f\r", keys: []rune{'d'}, filter: true, selected: -1,
			want: want{0, "alpha", 0, false}},
		{name: "ctrl-d cancels an empty filter without binding", input: "\x04", keys: nil, filter: true, selected: -1,
			want: want{-1, "", 0, true}},
		{name: "ctrl-d is a no-op on a non-empty filter without binding", input: "/\x04\r", keys: nil, filter: true, selected: -1,
			want: want{0, "alpha", 0, false}},
		{name: "esc cancels with a binding", input: "\x1b", keys: []rune{'d'}, filter: true, selected: -1,
			want: want{-1, "", 0, true}},
		{name: "ctrl-c cancels a filtered picker with a binding", input: "/x\x03", keys: []rune{'d'}, filter: true, selected: -1,
			want: want{-1, "", 0, true}},
	}
	for _, tc := range ttyCases {
		t.Run("tty "+tc.name, func(t *testing.T) {
			list := append([]SelectItem(nil), items...)
			if tc.selected >= 0 {
				list[tc.selected].Selected = true
			}
			var out bytes.Buffer
			term := NewTestTerminal(bytes.NewBufferString(tc.input), &out, 80, 24, false)
			idx, item, action, canceled, err := term.SelectOneWithAction("Pick", list, tc.filter, tc.keys...)
			if err != nil {
				t.Fatalf("err=%v", err)
			}
			if idx != tc.want.idx || item.Label != tc.want.label || action != tc.want.action || canceled != tc.want.canceled {
				t.Fatalf("got idx=%d item=%+v action=%q canceled=%v, want %+v", idx, item, action, canceled, tc.want)
			}
			if tc.wantOut != "" && !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("output missing %q: %q", tc.wantOut, out.String())
			}
			assertNoForbiddenSeqs(t, out.String())
		})
	}

	term := NewTestTerminal(strings.NewReader("\x04"), nil, 80, 24, false)
	if idx, _, canceled, err := term.SelectOne("Pick", items, true); err != nil || !canceled || idx != -1 {
		t.Fatalf("SelectOne Ctrl+D: idx=%d canceled=%v err=%v", idx, canceled, err)
	}
	plainCases := []struct {
		name     string
		input    string
		keys     []rune
		selected int
		want     want
	}{
		{name: "short prefix", input: "d 2\n", keys: []rune{'d'}, selected: -1, want: want{1, "deepseek-chat", 'd', false}},
		{name: "default prefix", input: "default 2\n", keys: []rune{'d'}, selected: -1, want: want{1, "deepseek-chat", 'd', false}},
		{name: "mixed case prefix", input: "DeFaUlt 2\n", keys: []rune{'D'}, selected: -1, want: want{1, "deepseek-chat", 'd', false}},
		{name: "number alone is a plain selection", input: "2\n", keys: []rune{'d'}, selected: -1, want: want{1, "deepseek-chat", 0, false}},
		{name: "number then action", input: "2d\n", keys: []rune{'d'}, selected: -1, want: want{1, "deepseek-chat", 'd', false}},
		{name: "number space action", input: "2 d\n", keys: []rune{'d'}, selected: -1, want: want{1, "deepseek-chat", 'd', false}},
		{name: "number space uppercase action", input: "3 D\n", keys: []rune{'d'}, selected: -1, want: want{2, "m-delta", 'd', false}},
		{name: "last item is in bounds", input: "3d\n", keys: []rune{'d'}, selected: -1, want: want{2, "m-delta", 'd', false}},
		{name: "zero is out of bounds", input: "0d\n", keys: []rune{'d'}, selected: -1, want: want{0, "alpha", 0, false}},
		{name: "past the end is out of bounds", input: "9d\n", keys: []rune{'d'}, selected: -1, want: want{0, "alpha", 0, false}},
		{name: "action on a number out of bounds keeps the default", input: "9d\n", keys: []rune{'d'}, selected: 2, want: want{2, "m-delta", 0, false}},
		{name: "empty line selects the default", input: "\n", keys: []rune{'d'}, selected: 2, want: want{2, "m-delta", 0, false}},
		{name: "exact label is a plain selection", input: "m-delta\n", keys: []rune{'d'}, selected: -1, want: want{2, "m-delta", 0, false}},
		{name: "unbound letter falls back to the default", input: "d\n", keys: nil, selected: -1, want: want{0, "alpha", 0, false}},
		{name: "eof cancels", input: "", keys: []rune{'d'}, selected: -1, want: want{-1, "", 0, true}},
	}
	for _, tc := range plainCases {
		t.Run("non-tty "+tc.name, func(t *testing.T) {
			list := append([]SelectItem(nil), items...)
			if tc.selected >= 0 {
				list[tc.selected].Selected = true
			}
			var out bytes.Buffer
			term := NewTerminal(bytes.NewBufferString(tc.input), &out, badFD, badFD)
			idx, item, action, canceled, err := term.SelectOneWithAction("Pick", list, true, tc.keys...)
			if err != nil {
				t.Fatalf("err=%v", err)
			}
			if idx != tc.want.idx || item.Label != tc.want.label || action != tc.want.action || canceled != tc.want.canceled {
				t.Fatalf("got idx=%d item=%+v action=%q canceled=%v, want %+v", idx, item, action, canceled, tc.want)
			}
			for _, line := range []string{"Pick\n", "1. alpha\n", "2. deepseek-chat\n", "3. m-delta\n"} {
				if !strings.Contains(out.String(), line) {
					t.Errorf("listing missing %q: %q", line, out.String())
				}
			}
		})
	}
}

func TestReadLine(t *testing.T) {
	t.Run("plain", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("hello\r"), &out, 80, 24, false)
		val, canceled, err := term.ReadLine("Name: ", "", false)
		if err != nil || canceled || val != "hello" {
			t.Fatalf("val=%q canceled=%v err=%v", val, canceled, err)
		}
		if !strings.Contains(out.String(), "Name: ") || !strings.Contains(out.String(), "hello") {
			t.Errorf("output missing prompt/value: %q", out.String())
		}
		assertNoForbiddenSeqs(t, out.String())
	})

	t.Run("secret masking", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("topsecret\r"), &out, 80, 24, false)
		val, canceled, err := term.ReadLine("Key: ", "", true)
		if err != nil || canceled || val != "topsecret" {
			t.Fatalf("val=%q canceled=%v err=%v", val, canceled, err)
		}
		if strings.Contains(out.String(), "topsecret") {
			t.Fatalf("secret leaked into output: %q", out.String())
		}
		if !strings.Contains(out.String(), "*") {
			t.Errorf("expected masked echo in output: %q", out.String())
		}
	})

	t.Run("default value", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("\r"), &out, 80, 24, false)
		val, canceled, err := term.ReadLine("Name: ", "fallback", false)
		if err != nil || canceled || val != "fallback" {
			t.Fatalf("val=%q canceled=%v err=%v", val, canceled, err)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewBufferString("abc\x03"), &out, 80, 24, false)
		val, canceled, err := term.ReadLine("Name: ", "", false)
		if err != nil || !canceled || val != "" {
			t.Fatalf("val=%q canceled=%v err=%v", val, canceled, err)
		}
	})

	t.Run("non-tty", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTerminal(bytes.NewBufferString("\n"), &out, badFD, badFD)
		val, canceled, err := term.ReadLine("Name: ", "fallback", false)
		if err != nil || canceled || val != "fallback" {
			t.Fatalf("val=%q canceled=%v err=%v", val, canceled, err)
		}
	})
}

// Replay the inline renderer's row moves and erases, retaining reverse video on visible rows.
func assertColoredCleanup(t *testing.T, output, summary string) {
	t.Helper()
	erase := "\r\x1b[J\x1b[0m"
	if !strings.Contains(output, erase) {
		erase = "\r\x1b[2K\x1b[0m" // one-line spinner
	}
	end := strings.LastIndex(output, erase)
	if end < 0 || StripANSI(output[end+len(erase):]) != summary {
		t.Fatalf("expected colored erase followed by %q, got %q", summary, output)
	}
	rows := map[int]string{}
	row := 0
	inverse := false
	tokens := regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]|\n|[^\r\n\x1b]+`)
	for _, token := range tokens.FindAllString(output, -1) {
		switch {
		case token == "\n":
			row++
		case token == "\x1b[J":
			for r := range rows {
				if r >= row {
					delete(rows, r)
				}
			}
		case token == "\x1b[2K" || token == "\x1b[K":
			delete(rows, row)
		case strings.HasPrefix(token, "\x1b["):
			n, _ := strconv.Atoi(token[2 : len(token)-1])
			switch token[len(token)-1] {
			case 'A':
				row -= n
			case 'B':
				row += n
			case 'm':
				if n == 7 {
					inverse = true
					rows[row] += token
				} else if n == 0 || n == 27 {
					inverse = false
				}
			}
		default:
			rows[row] += token
		}
	}
	if inverse {
		t.Fatalf("inverse attribute remained active after cleanup in %q", output)
	}
	if rows[0] != strings.TrimSuffix(summary, "\n") || len(rows) > 1 {
		t.Fatalf("unexpected visible rows after cleanup: %q", rows)
	}
}

type failAfterReader struct {
	data []byte
	err  error
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

func TestColoredCancelCleanup(t *testing.T) {
	for name, key := range map[string]string{"Esc": "\x1b", "CtrlC": "\x03", "CtrlD": "\x04\r", "EOF": ""} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			terminal := func(prefix string) *Terminal {
				out.Reset()
				return NewTestTerminal(strings.NewReader(prefix+key), &out, 80, 24, true)
			}
			clearInput := ""
			if name == "CtrlD" {
				clearInput = "\x15"
			}
			items := []SelectItem{{Label: "alpha"}, {Label: "beta"}}
			idx, item, cancel, err := terminal("b"+clearInput).SelectOne("Pick", items, true)
			if err != nil || !cancel || idx != -1 || item != (SelectItem{}) || !strings.Contains(out.String(), "Filter: b") {
				t.Fatalf("SelectOne: %d %+v %v %v", idx, item, cancel, err)
			}
			assertColoredCleanup(t, out.String(), "")

			choice, err := terminal("a").SelectApproval("shell", permissions.CapShell, "detail", "en")
			if err != nil || choice != 2 {
				t.Fatalf("SelectApproval: %d %v", choice, err)
			}
			assertColoredCleanup(t, out.String(), "✗ deny: shell\n")

			req := tools.QuestionRequest{Question: "Pick", Options: []string{"one", "two"}, MultiSelect: true}
			resp, err := terminal(" \x1b[B").AskQuestion(req, "en")
			if err != nil || !resp.Canceled || len(resp.Selected) != 0 {
				t.Fatalf("AskQuestion: %+v %v", resp, err)
			}
			assertColoredCleanup(t, out.String(), "")

			line, cancel, err := terminal("draft"+clearInput).ReadLine("Value: ", "", false)
			if err != nil || !cancel || line != "" {
				t.Fatalf("ReadLine: %q %v %v", line, cancel, err)
			}
			assertColoredCleanup(t, out.String(), "")

			cmds := []SlashCommand{{Name: "mode"}, {Name: "models"}}
			promptKey := key
			switch name {
			case "CtrlC":
				// 1st Ctrl+C clears "/m", 2nd warns, 3rd exits cleanly.
				promptKey = "\x03\x03\x03"
			case "Esc":
				// 1st Esc closes menu, 2nd clears "/m", then Ctrl+D exits cleanly.
				promptKey = "\x1b\x1b\x04"
			}
			out.Reset()
			promptTerm := NewTestTerminal(strings.NewReader("/m\x1b[B"+clearInput+promptKey), &out, 80, 24, true)
			line, cancel, eof, err := promptTerm.ReadPrompt("> ", cmds, nil, "en")
			wantEOF := true
			if err != nil || line != "" || eof != wantEOF || !strings.Contains(out.String(), "\x1b[7m› /models") {
				t.Fatalf("ReadPrompt(%s): %q %v %v %v", name, line, cancel, eof, err)
			}
			assertColoredCleanup(t, out.String(), "")
		})
	}

	t.Run("read error cleans up all interactive widgets", func(t *testing.T) {
		readBoom := errors.New("read failed")
		items := []SelectItem{{Label: "alpha"}, {Label: "beta"}}
		var out bytes.Buffer
		term := NewTestTerminal(&failAfterReader{data: []byte("a"), err: readBoom}, &out, 80, 24, true)
		if _, _, _, err := term.SelectOne("Pick", items, true); !errors.Is(err, readBoom) {
			t.Fatalf("SelectOne err = %v", err)
		}
		assertColoredCleanup(t, out.String(), "")

		out.Reset()
		term = NewTestTerminal(&failAfterReader{data: []byte("a"), err: readBoom}, &out, 80, 24, true)
		if choice, err := term.SelectApproval("shell", permissions.CapShell, "detail", "en"); choice != 2 || !errors.Is(err, readBoom) {
			t.Fatalf("SelectApproval choice=%d err=%v", choice, err)
		}
		assertColoredCleanup(t, out.String(), "")

		out.Reset()
		term = NewTestTerminal(&failAfterReader{data: []byte("\x1b[B"), err: readBoom}, &out, 80, 24, true)
		if resp, err := term.AskQuestion(tools.QuestionRequest{Question: "Pick", Options: []string{"one", "two"}}, "en"); !resp.Canceled || !errors.Is(err, readBoom) {
			t.Fatalf("AskQuestion resp=%+v err=%v", resp, err)
		}
		assertColoredCleanup(t, out.String(), "")

		out.Reset()
		term = NewTestTerminal(&failAfterReader{data: []byte("draft"), err: readBoom}, &out, 80, 24, true)
		if _, _, err := term.ReadLine("Value: ", "", false); !errors.Is(err, readBoom) {
			t.Fatalf("ReadLine err = %v", err)
		}
		assertColoredCleanup(t, out.String(), "")

		out.Reset()
		cmds := []SlashCommand{{Name: "mode"}, {Name: "models"}}
		term = NewTestTerminal(&failAfterReader{data: []byte("/m"), err: readBoom}, &out, 80, 24, true)
		if _, _, _, err := term.ReadPrompt("> ", cmds, nil, "en"); !errors.Is(err, readBoom) {
			t.Fatalf("ReadPrompt err = %v", err)
		}
		assertColoredCleanup(t, out.String(), "")
	})

	t.Run("next prompt stays clean after cancel", func(t *testing.T) {
		var out bytes.Buffer
		cmds := []SlashCommand{{Name: "mode"}, {Name: "models"}}
		// 1st Ctrl+C clears "/m" in place without exiting, then "ok\r" submits cleanly.
		term := NewTestTerminal(strings.NewReader("/m\x1b[B\x03ok\r"), &out, 80, 24, true)
		line, canceled, eof, err := term.ReadPrompt("> ", cmds, nil, "en")
		if err != nil || canceled || eof || line != "ok" {
			t.Fatalf("prompt after ctrl-c clear = %q %v %v %v", line, canceled, eof, err)
		}
		assertColoredCleanup(t, out.String(), "▎ You   ok\n")
	})
}

func TestStreamPrinter(t *testing.T) {
	t.Run("colored indicator cleanup", func(t *testing.T) {
		var out bytes.Buffer
		sp := NewStreamPrinter(NewTestTerminal(nil, &out, 80, 24, true), "en", false)
		sp.OnThinkingDelta("draft")
		sp.Clear()
		assertColoredCleanup(t, out.String(), "")
		out.Reset()
		sp.OnThinkingDelta("abc")
		sp.OnThinkingDone(0, time.Second)
		assertColoredCleanup(t, out.String(), "▸ Thought for 1.0s, 1 tokens\n")
	})
	t.Run("thinking folded", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewReader(nil), &out, 80, 24, false)
		sp := NewStreamPrinter(term, "en", false)
		sp.OnThinkingDelta("abcdef")
		sp.OnThinkingDone(6, 1500*time.Millisecond)
		text := out.String()
		if !strings.Contains(text, "▸ Thought for 1.5s, 2 tokens") {
			t.Fatalf("missing folded summary: %q", text)
		}
		if strings.Contains(text, "abcdef") {
			t.Fatalf("folded thinking should not print raw text: %q", text)
		}
		assertNoForbiddenSeqs(t, text)
	})

	t.Run("interactive spinner updates single line and auto fills counts", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewReader(nil), &out, 80, 24, false)
		sp := NewStreamPrinter(term, "en", false)
		sp.OnThinkingDelta("a")
		sp.OnThinkingDelta("b")
		sp.OnThinkingDelta("c")
		if strings.Count(out.String(), "\r\x1b[K") != 1 {
			t.Fatalf("rapid deltas should draw once: %q", out.String())
		}
		time.Sleep(90 * time.Millisecond)
		sp.OnThinkingDelta("defg")
		beforeDone := out.String()
		if strings.Contains(beforeDone, "\n") {
			t.Fatalf("spinner updates must not emit newlines: %q", beforeDone)
		}
		if strings.Count(beforeDone, "\r\x1b[K") != 2 || !strings.Contains(beforeDone, "(7 chars)") {
			t.Fatalf("expected two single-line spinner updates, got: %q", beforeDone)
		}
		sp.OnThinkingDone(0, 0)
		afterDone := out.String()
		if !strings.Contains(afterDone, "7 chars") {
			t.Fatalf("expected auto char count 7, got: %q", afterDone)
		}
		assertNoForbiddenSeqs(t, afterDone)
	})

	t.Run("show thinking prints full text", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewReader(nil), &out, 80, 24, false)
		sp := NewStreamPrinter(term, "en", true)
		sp.OnThinkingDelta("step one ")
		sp.OnThinkingDelta("step two")
		sp.OnThinkingDone(16, time.Second)
		text := out.String()
		if !strings.Contains(text, "step one step two") {
			t.Fatalf("expected full thinking: %q", text)
		}
	})

	t.Run("text streaming folds active thinking", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewReader(nil), &out, 80, 24, false)
		sp := NewStreamPrinter(term, "en", false)
		sp.OnThinkingDelta("hidden thought")
		sp.OnTextDelta("Hello ")
		sp.OnTextDelta("world")
		sp.Finish(0)
		text := out.String()
		if strings.Contains(text, "hidden thought") {
			t.Fatalf("thinking leaked: %q", text)
		}
		if !strings.Contains(text, "▸") || !strings.Contains(text, "Hello world") {
			t.Fatalf("unexpected text output: %q", text)
		}
		assertNoForbiddenSeqs(t, text)
	})

	t.Run("tool start and end", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewReader(nil), &out, 80, 24, false)
		sp := NewStreamPrinter(term, "en", false)
		sp.OnToolStart("read_file", `{"path":"a.go"}`)
		sp.OnToolEnd("read_file", "file contents here", nil)
		sp.OnToolEnd("shell", "", errors.New("boom"))
		text := out.String()
		for _, want := range []string{"read_file", "file contents here", "shell", "boom"} {
			if !strings.Contains(text, want) {
				t.Errorf("tool output missing %q: %q", want, text)
			}
		}
		assertNoForbiddenSeqs(t, text)
	})

	t.Run("usage", func(t *testing.T) {
		var out bytes.Buffer
		term := NewTestTerminal(bytes.NewReader(nil), &out, 80, 24, false)
		sp := NewStreamPrinter(term, "en", false)
		u := model.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}
		sp.OnUsage(u)
		sp.Finish(0)
		if got := sp.Usage(); got != u {
			t.Fatalf("Usage() = %+v, want %+v", got, u)
		}
		formatted := sp.FormatUsage()
		for _, want := range []string{"10", "5", "15", "Tokens"} {
			if !strings.Contains(formatted, want) {
				t.Errorf("FormatUsage missing %q: %q", want, formatted)
			}
		}
		if !strings.Contains(out.String(), "15") {
			t.Errorf("usage output missing total: %q", out.String())
		}
		assertNoForbiddenSeqs(t, out.String())

		sp2 := NewStreamPrinter(NewTestTerminal(bytes.NewReader(nil), io.Discard, 80, 24, false), "en", false)
		sp2.OnUsage(model.Usage{PromptTokens: 2, CompletionTokens: 3})
		if f := sp2.FormatUsage(); !strings.Contains(f, "5 total") {
			t.Errorf("FormatUsage should compute total: %q", f)
		}
	})
}

func TestDisplayWidthAndRuneWidth(t *testing.T) {
	cases := []struct {
		s    string
		want int
	}{
		{"abc", 3},
		{"你好", 4},
		{"こんにちは", 10},
		{"カナ", 4},
		{"한글", 4},
		{"ＡＢ", 4},
		{"┌─┐", 3},
		{"⣿⣿", 2},
		{"e\u0301", 1},
		{"a你b", 4},
		{"\x1b[31mred\x1b[0m", 3},
		{"\x1b[1;36m错误\x1b[0m", 4},
	}
	for _, tc := range cases {
		if got := DisplayWidth(tc.s); got != tc.want {
			t.Errorf("DisplayWidth(%q) = %d, want %d", tc.s, got, tc.want)
		}
	}
	if RuneWidth('你') != 2 || RuneWidth('a') != 1 || RuneWidth('\n') != 0 || RuneWidth('\u0301') != 0 {
		t.Errorf("RuneWidth unexpected values")
	}
	if got := RuneWidth('\u200d'); got != 0 {
		t.Errorf("RuneWidth(ZWJ) = %d, want 0", got)
	}
}

func TestNormalizePastedText(t *testing.T) {
	input := "a\tb\r\nc\rd\n\x1b[31m红\x1b[0m\x00\x03\x08\x1f\x7f!"
	if got := NormalizePastedText(input); got != "a\tb\nc\nd\n红!" {
		t.Fatalf("normalized paste = %q", got)
	}
}

func bracketedPaste(text string) string {
	return "\x1b[200~" + text + "\x1b[201~"
}

func TestBracketedPaste(t *testing.T) {
	const raw = "你好\t\r\n\x1b[31m!\x1b[0m\x03"
	const partialEnd = "pre\x1b[20post"
	full := strings.Repeat("x", 1<<20)
	input := bracketedPaste(raw) + bracketedPaste(partialEnd) + bracketedPaste(full+"overflow\r\x03") + "z\x1b[201~\r"
	term := NewTestTerminal(strings.NewReader(input), nil, 80, 24, false)
	for i, want := range []KeyEvent{
		{Kind: KeyPaste, Text: raw},
		{Kind: KeyPaste, Text: partialEnd},
		{Kind: KeyPaste, Text: full},
		{Kind: KeyRune, Rune: 'z'},
		{Kind: KeyUnknown},
		{Kind: KeyEnter},
	} {
		got, err := term.ReadKey()
		if err != nil || got != want {
			t.Fatalf("event %d: kind=%v rune=%q text=%.40q (%d bytes) err=%v", i, got.Kind, got.Rune, got.Text, len(got.Text), err)
		}
	}
}

func TestInteractivePaste(t *testing.T) {
	t.Run("prompt treats pasted tabs and newlines as text", func(t *testing.T) {
		cmds := []SlashCommand{{Name: "models", TakesArg: true}}
		for input, want := range map[string]string{
			"/mdl" + bracketedPaste("\t") + "\r":                     "/mdl\t",
			"/mdl" + bracketedPaste("\t中\r\nnext\rlast\x03") + "!\r": "/mdl\t中 next last!",
			"/mdl" + bracketedPaste("\n") + "\r":                     "/mdl ",
		} {
			term := NewTestTerminal(strings.NewReader(input), nil, 80, 24, true)
			line, canceled, eof, err := term.ReadPrompt("> ", cmds, nil, "en")
			if err != nil || canceled || eof || line != want {
				t.Errorf("got %q canceled=%v eof=%v err=%v, want %q", line, canceled, eof, err, want)
			}
		}
	})
	t.Run("line inserts at rune cursor", func(t *testing.T) {
		input := "ab\x1b[D" + bracketedPaste("\x1b[31m你\t\nx\x1b[0m") + bracketedPaste("\x00") + "!\r"
		term := NewTestTerminal(strings.NewReader(input), nil, 80, 24, false)
		line, canceled, err := term.ReadLine("Value: ", "", false)
		if err != nil || canceled || line != "a你\t x!b" {
			t.Fatalf("ReadLine: %q %v %v", line, canceled, err)
		}
	})
	t.Run("filter appends and resets selection", func(t *testing.T) {
		var out bytes.Buffer
		items := []SelectItem{{Label: "foo"}, {Label: "first", Value: "foo\tbar baz"}, {Label: "second", Value: "foo\tbar baz"}}
		input := "f\x1b[B" + bracketedPaste("oo\tbar\r\nbaz") + "\x04\r"
		term := NewTestTerminal(strings.NewReader(input), &out, 80, 24, true)
		idx, _, canceled, err := term.SelectOne("Pick", items, true)
		if err != nil || canceled || idx != 1 || !strings.Contains(out.String(), "Filter: foo    bar baz") {
			t.Fatalf("SelectOne: %d %v %v output=%q", idx, canceled, err, out.String())
		}
	})
}

func TestBuildInputLineTabs(t *testing.T) {
	for _, tc := range []struct {
		cols, cursor int
		secret       bool
		line         string
		col          int
	}{
		{20, 1, false, "> 你    abc", 4},
		{20, 2, false, "> 你    abc", 8},
		{20, 2, true, "> *****", 4},
		{9, 2, false, ">     ab", 6},
		{9, 5, false, ">   abc", 7},
	} {
		term := NewTestTerminal(nil, nil, tc.cols, 24, false)
		line, col := term.buildInputLine("> ", []rune("你\tabc"), tc.cursor, tc.secret)
		if line != tc.line || col != tc.col {
			t.Errorf("%+v: got %q column %d", tc, line, col)
		}
	}
}

func TestKeyDecoding(t *testing.T) {
	input := "\x1b[A\x1b[B\x1b[C\x1b[D\x1bOA\x1bOB\x1bOC\x1bOD" +
		"\x1b[H\x1bOH\x1b[1~\x1b[7~\x1b[F\x1bOF\x1b[4~\x1b[8~" +
		"\x1b[5~\x1b[6~\x1b[3~\r\n\t\x7f\x08\x03\x04\x01\x05\x15\x17 " +
		"你a\x1b[99Zx"
	want := []KeyKind{
		KeyUp, KeyDown, KeyRight, KeyLeft, KeyUp, KeyDown, KeyRight, KeyLeft,
		KeyHome, KeyHome, KeyHome, KeyHome, KeyEnd, KeyEnd, KeyEnd, KeyEnd,
		KeyPageUp, KeyPageDown, KeyDelete, KeyEnter, KeyEnter, KeyTab,
		KeyBackspace, KeyBackspace, KeyCtrlC, KeyCtrlD, KeyCtrlA, KeyCtrlE,
		KeyCtrlU, KeyCtrlW, KeySpace, KeyRune, KeyRune, KeyUnknown, KeyRune,
	}
	var out bytes.Buffer
	term := NewTestTerminal(bytes.NewBufferString(input), &out, 80, 24, false)
	for i, wk := range want {
		ke, err := term.ReadKey()
		if err != nil {
			t.Fatalf("key %d: %v", i, err)
		}
		if ke.Kind != wk {
			t.Fatalf("key %d kind = %v, want %v (rune %q)", i, ke.Kind, wk, ke.Rune)
		}
		if wk == KeyRune && i == 31 && ke.Rune != '你' {
			t.Fatalf("expected CJK rune 你, got %q", ke.Rune)
		}
		if wk == KeyRune && i == 32 && ke.Rune != 'a' {
			t.Fatalf("expected rune a, got %q", ke.Rune)
		}
		if wk == KeyRune && i == 34 && ke.Rune != 'x' {
			t.Fatalf("expected stray byte consumed and x returned, got %q", ke.Rune)
		}
	}
	if _, err := term.ReadKey(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}
}

func TestEscTimeoutAndTerminalHelpers(t *testing.T) {
	pr, pw := io.Pipe()
	var out bytes.Buffer
	term := NewTestTerminal(pr, &out, 80, 24, false)
	go func() {
		_, _ = pw.Write([]byte{0x1b})
	}()
	start := time.Now()
	ke, err := term.ReadKey()
	elapsed := time.Since(start)
	_ = pw.Close()
	if err != nil {
		t.Fatal(err)
	}
	if ke.Kind != KeyEsc {
		t.Fatalf("kind = %v, want KeyEsc", ke.Kind)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("standalone Esc took too long: %v", elapsed)
	}

	// ESC followed by a regular key reports Esc and keeps the key.
	term2 := NewTestTerminal(bytes.NewBufferString("\x1bA"), io.Discard, 80, 24, false)
	if ke, err := term2.ReadKey(); err != nil || ke.Kind != KeyEsc {
		t.Fatalf("first = %+v err %v", ke, err)
	}
	if ke, err := term2.ReadKey(); err != nil || ke.Kind != KeyRune || ke.Rune != 'A' {
		t.Fatalf("second = %+v err %v", ke, err)
	}

	if IsTTY(badFD) {
		t.Fatal("invalid fd must not be a TTY")
	}
	if _, ok := MakeRaw(badFD); ok == nil {
		t.Fatal("MakeRaw on invalid fd should fail")
	}
	cols, rows := TermSize(badFD)
	if cols != 80 || rows != 24 {
		t.Fatalf("TermSize fallback = %dx%d", cols, rows)
	}
	t.Setenv("NO_COLOR", "1")
	if ColorEnabled(badFD) {
		t.Fatal("NO_COLOR should disable color")
	}
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	if ColorEnabled(badFD) {
		t.Fatal("TERM=dumb should disable color")
	}
}

func TestRenderStateInlineErase(t *testing.T) {
	var out bytes.Buffer
	term := NewTestTerminal(bytes.NewReader(nil), &out, 80, 24, false)
	rs := NewRenderState(term)
	if err := rs.Render("line one\nline two"); err != nil {
		t.Fatal(err)
	}
	if rs.Lines() != 2 {
		t.Fatalf("lines = %d, want 2", rs.Lines())
	}
	if err := rs.Render("replacement"); err != nil {
		t.Fatal(err)
	}
	if rs.Lines() != 1 {
		t.Fatalf("lines = %d, want 1", rs.Lines())
	}
	if err := rs.Clear(); err != nil {
		t.Fatal(err)
	}
	if rs.Lines() != 0 {
		t.Fatalf("lines = %d, want 0", rs.Lines())
	}
	text := out.String()
	if !strings.Contains(text, "\x1b[1A\r\x1b[J") {
		t.Errorf("expected inline erase sequences: %q", text)
	}
	assertNoForbiddenSeqs(t, text)
}

func TestFDKeyDecoderAndUTF8Recovery(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()

	dec := newFDKeyDecoder(pr, pr.Fd())
	if _, err := pw.Write([]byte{0x1b}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	ke, err := dec.readKey()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if ke.Kind != KeyEsc {
		t.Fatalf("got %v, want KeyEsc", ke.Kind)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("FD Esc timeout took too long: %v", elapsed)
	}

	if _, err := pw.Write([]byte("\x1b[3;5~\xe4a")); err != nil {
		t.Fatal(err)
	}
	keDel, err := dec.readKey()
	if err != nil || keDel.Kind != KeyDelete {
		t.Fatalf("modified delete = %+v err %v", keDel, err)
	}
	keBad, err := dec.readKey()
	if err != nil || keBad.Kind != KeyRune || keBad.Rune != utf8.RuneError {
		t.Fatalf("bad utf8 = %+v err %v", keBad, err)
	}
	keA, err := dec.readKey()
	if err != nil || keA.Kind != KeyRune || keA.Rune != 'a' {
		t.Fatalf("recovered rune = %+v err %v", keA, err)
	}
}

func TestContextCancelWidgets(t *testing.T) {
	t.Run("SelectApprovalContext cancels cleanly without losing next byte", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pr.Close()
		defer pw.Close()

		var out bytes.Buffer
		term := NewTestTerminal(pr, &out, 80, 24, true)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(25*time.Millisecond, cancel)

		choice, err := term.SelectApprovalContext(ctx, "shell", permissions.CapShell, "ls", "en")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if choice != 2 {
			t.Fatalf("choice = %d, want 2", choice)
		}
		if strings.Contains(out.String(), "deny: shell") {
			t.Fatalf("canceled approval should not print local deny summary: %q", out.String())
		}
		assertNoForbiddenSeqs(t, out.String())

		go func() {
			_, _ = pw.Write([]byte("x"))
		}()
		ke, err := term.ReadKey()
		if err != nil || ke.Kind != KeyRune || ke.Rune != 'x' {
			t.Fatalf("following ReadKey = (%+v, %v), want 'x'", ke, err)
		}
	})

	t.Run("ReadPromptDraft preserves draft on FD cancel", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		defer pw.Close()

		var out bytes.Buffer
		term := NewTestTerminal(pr, &out, 80, 24, false)
		term.inFD = pr.Fd()
		term.dec = newFDKeyDecoder(pr, pr.Fd())

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			_, _ = pw.Write([]byte("hel"))
			time.Sleep(25 * time.Millisecond)
			cancel()
		}()
		draft, canceled, eof, rerr := term.ReadPromptDraft(ctx, "lyon-business> ", "", nil, nil, "en")
		if !errors.Is(rerr, context.Canceled) || !canceled || eof {
			t.Fatalf("got (%q, canceled=%v, eof=%v, err=%v)", draft, canceled, eof, rerr)
		}
		if draft != "hel" {
			t.Fatalf("draft = %q, want %q", draft, "hel")
		}

		go func() {
			_, _ = pw.Write([]byte("lo\r"))
		}()
		finalLine, c2, e2, rerr2 := term.ReadPromptDraft(context.Background(), "lyon-business> ", draft, nil, nil, "en")
		if rerr2 != nil || c2 || e2 || finalLine != "hello" {
			t.Fatalf("resumed prompt = (%q, %v, %v, %v), want %q", finalLine, c2, e2, rerr2, "hello")
		}
	})
}

func TestWatchCancelKey(t *testing.T) {
	t.Run("non-tty and buffered inputs return no-op without consuming bytes", func(t *testing.T) {
		nonTTY := NewTerminal(strings.NewReader("\x1bnext\n"), io.Discard, badFD, badFD)
		var called atomic.Bool
		wait := nonTTY.WatchCancelKey(context.Background(), func() { called.Store(true) })
		wait()
		if called.Load() {
			t.Fatal("non-TTY WatchCancelKey invoked onCancel")
		}
		line, _, err := nonTTY.ReadLine("Prompt: ", "", false)
		if err != nil || line != "\x1bnext" {
			t.Fatalf("non-TTY input was consumed: line=%q err=%v", line, err)
		}

		scripted := NewTestTerminal(strings.NewReader("\x1b[B\r"), io.Discard, 80, 24, false)
		wait2 := scripted.WatchCancelKey(context.Background(), func() { called.Store(true) })
		wait2()
		if called.Load() {
			t.Fatal("buffered WatchCancelKey invoked onCancel")
		}
		idx, _, canceled, err := scripted.SelectOne("Pick", []SelectItem{{Label: "a"}, {Label: "b"}}, false)
		if err != nil || canceled || idx != 1 {
			t.Fatalf("buffered input consumed: idx=%d canceled=%v err=%v", idx, canceled, err)
		}
	})

	t.Run("pipe Esc cancels and leaves zero leaked bytes for ReadPrompt and ReadLine", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pr.Close()
		defer pw.Close()

		var out bytes.Buffer
		term := NewTestTerminal(pr, &out, 80, 24, false)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var cancelCount atomic.Int32
		wait := term.WatchCancelKey(ctx, func() {
			cancelCount.Add(1)
			cancel()
		})

		// Send an arrow sequence (consumed cleanly) then Esc followed immediately by prompt text.
		go func() {
			_, _ = pw.Write([]byte("\x1b[A\x1bhello\r"))
		}()

		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("Esc did not trigger onCancel")
		}
		wait()
		wait() // idempotent
		if cancelCount.Load() != 1 {
			t.Fatalf("cancelCount = %d, want 1", cancelCount.Load())
		}

		line, canceled, eof, err := term.ReadPrompt("> ", nil, nil, "en")
		if err != nil || canceled || eof || line != "hello" {
			t.Fatalf("ReadPrompt after Esc = (%q, canceled=%v, eof=%v, err=%v), want %q", line, canceled, eof, err, "hello")
		}

		// Standalone Esc followed later by ReadLine input.
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		wait2 := term.WatchCancelKey(ctx2, cancel2)
		go func() {
			_, _ = pw.Write([]byte{0x1b})
		}()
		select {
		case <-ctx2.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("standalone Esc did not trigger onCancel")
		}
		wait2()

		go func() {
			_, _ = pw.Write([]byte("clean\r"))
		}()
		gotLine, c2, err := term.ReadLine("Value: ", "", false)
		if err != nil || c2 || gotLine != "clean" {
			t.Fatalf("ReadLine after standalone Esc = (%q, canceled=%v, err=%v), want %q", gotLine, c2, err, "clean")
		}
	})

	t.Run("os pipe poll decoder exits promptly on wait without key press", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		defer pw.Close()

		var out bytes.Buffer
		term := NewTestTerminal(pr, &out, 80, 24, false)
		term.inFD = pr.Fd()
		term.dec = newFDKeyDecoder(pr, pr.Fd())

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var invoked atomic.Bool
		wait := term.WatchCancelKey(ctx, func() {
			invoked.Store(true)
			cancel()
		})

		// Call wait BEFORE cancel (like defer wait() before defer cancel()) with no input written.
		start := time.Now()
		wait()
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("wait() stalled without input: %v", elapsed)
		}
		if invoked.Load() {
			t.Fatal("onCancel invoked when no key was pressed")
		}

		// Ctrl+C also invokes onCancel cleanly.
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		wait2 := term.WatchCancelKey(ctx2, cancel2)
		if _, err := pw.Write([]byte{0x03}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx2.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("Ctrl+C did not trigger onCancel")
		}
		wait2()

		if _, err := pw.Write([]byte("after\r")); err != nil {
			t.Fatal(err)
		}
		line, canceled, eof, err := term.ReadPrompt("> ", nil, nil, "en")
		if err != nil || canceled || eof || line != "after" {
			t.Fatalf("ReadPrompt after Ctrl+C = (%q, %v, %v, %v)", line, canceled, eof, err)
		}
	})

	// The real-PTY case needs Linux ioctls and lives in pty_linux_test.go as
	// TestWatchCancelKeyPTY.
}

// An unsandboxed approval opens on Deny and for approvalGrace takes no key that
// allows anything: Enter on every row, 1, 2, 4, 5, 6 and y, the arrow keys
// included, leave it open, and the keys that deny answer at once. Once the
// window is past the same keys count. An approval without the unsandboxed choice
// is not guarded: Enter on its first row allows at once, as before.
func TestUnsandboxedApprovalGraceWindow(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		mode  ApprovalMode
		input string
		after time.Duration
		want  int
	}{
		{"5 within the window", RequireUnsandboxed, "5", 0, 2},
		{"6 within the window", RequireUnsandboxedWithSession, "6", 0, 2},
		{"Enter on 5 within the window", RequireUnsandboxed, "\x1b[A\r", 0, 2},
		{"Enter on 6 within the window", RequireUnsandboxedWithSession, "\x1b[A\r", 0, 2},
		{"124y and Enter within the window", RequireUnsandboxed, "124y\r", 0, 2},
		{"the last moment of the window", RequireUnsandboxedWithSession, "6", approvalGrace - time.Millisecond, 2},
		{"5 once the window is past", RequireUnsandboxed, "5", approvalGrace, 5},
		{"6 once the window is past", RequireUnsandboxedWithSession, "6", approvalGrace, 6},
		{"Enter once the window is past", RequireUnsandboxedWithSession, "\x1b[A\r", approvalGrace, 6},
		{"Enter on Deny once the window is past", RequireUnsandboxed, "\r", approvalGrace, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			term := NewTestTerminal(strings.NewReader(tc.input), &out, 80, 24, false)
			term.now = clockAt(tc.after)
			got, err := term.SelectLocalApproval(t.Context(), "shell", permissions.CapShell, "echo hi", "en", tc.mode)
			if err != nil || got != tc.want {
				t.Fatalf("choice %d, %v; want %d", got, err, tc.want)
			}
		})
	}

	// With input that never ends, a key that counts ends the approval at once, so
	// one that leaves it open is seen to have been ignored.
	run := func(t *testing.T, mode ApprovalMode, now func() time.Time) (*io.PipeWriter, chan int) {
		t.Helper()
		pr, pw := io.Pipe()
		t.Cleanup(func() { pw.Close() })
		term := NewTestTerminal(pr, io.Discard, 80, 24, false)
		term.now = now
		done := make(chan int, 1)
		go func() {
			choice, err := term.SelectLocalApproval(context.Background(), "shell", permissions.CapShell, "echo hi", "en", mode)
			if err != nil {
				t.Errorf("approval: %v", err)
			}
			done <- choice
		}()
		return pw, done
	}
	// stillOpen gives the approval time to end on the key just written and fails
	// if it did.
	stillOpen := func(t *testing.T, done chan int) {
		t.Helper()
		select {
		case choice := <-done:
			t.Fatalf("the approval ended with %d while keys were still arriving", choice)
		case <-time.After(80 * time.Millisecond):
		}
	}
	t.Run("within the window nothing allows and deny answers at once", func(t *testing.T) {
		pw, done := run(t, RequireUnsandboxedWithSession, func() time.Time { return base })
		for _, key := range []string{"5", "6", "\r", "\x1b[A", "\r", "1", "2", "4", "y"} {
			if _, err := io.WriteString(pw, key); err != nil {
				t.Fatal(err)
			}
			stillOpen(t, done)
		}
		if _, err := io.WriteString(pw, "3"); err != nil {
			t.Fatal(err)
		}
		select {
		case choice := <-done:
			if choice != 2 {
				t.Fatalf("3 within the window: %d, want deny", choice)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("3 within the window did not deny")
		}
	})
	t.Run("Esc and n deny within the window", func(t *testing.T) {
		for _, key := range []string{"\x1b", "n"} {
			pw, done := run(t, RequireUnsandboxed, func() time.Time { return base })
			if _, err := io.WriteString(pw, key); err != nil {
				t.Fatal(err)
			}
			select {
			case choice := <-done:
				if choice != 2 {
					t.Fatalf("%q within the window: %d, want deny", key, choice)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%q within the window did not deny", key)
			}
			pw.Close()
		}
	})
	t.Run("the window ends and the next key counts", func(t *testing.T) {
		var clockMu sync.Mutex
		current := base
		pw, done := run(t, RequireUnsandboxedWithSession, func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return current
		})
		for _, key := range []string{"6", "\r"} {
			if _, err := io.WriteString(pw, key); err != nil {
				t.Fatal(err)
			}
			stillOpen(t, done)
		}
		clockMu.Lock()
		current = base.Add(approvalGrace)
		clockMu.Unlock()
		if _, err := io.WriteString(pw, "6"); err != nil {
			t.Fatal(err)
		}
		select {
		case choice := <-done:
			if choice != 6 {
				t.Fatalf("6 once the window is past: %d, want 6", choice)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("6 once the window is past did not count")
		}
	})
	t.Run("an approval without the unsandboxed choice is not guarded", func(t *testing.T) {
		for _, mode := range []ApprovalMode{StandardApproval, RememberApproval, RememberUnsandboxedApproval, OptionalUnsandboxed} {
			for _, tc := range []struct {
				input string
				want  int
			}{{"\r", 0}, {"1", 0}, {"2", 1}, {"5", 5}} {
				if mode == StandardApproval || mode == RememberApproval {
					if tc.want == 5 {
						continue
					}
				}
				term := NewTestTerminal(strings.NewReader(tc.input), io.Discard, 80, 24, false)
				term.now = func() time.Time { return base }
				got, err := term.SelectLocalApproval(t.Context(), "shell", permissions.CapShell, "echo hi", "en", mode)
				if err != nil || got != tc.want {
					t.Fatalf("mode %d input %q: %d, %v; want %d at once", mode, tc.input, got, err, tc.want)
				}
			}
		}
	})
}

func TestUnsandboxedKeys(t *testing.T) {
	for _, tc := range []struct {
		mode  ApprovalMode
		input string
		want  int
	}{
		{RequireUnsandboxed, "\r", 2}, {RequireUnsandboxed, "\x1b[A\r", 5}, {RequireUnsandboxed, "6\r", 2},
		{RequireUnsandboxedWithSession, "\r", 2}, {RequireUnsandboxedWithSession, "\x1b[A\r", 6}, {RequireUnsandboxedWithSession, "\x1b[B\r", 5}, {RequireUnsandboxedWithSession, "6", 6}, {RequireUnsandboxedWithSession, "\x1b[AN", 2},
	} {
		var buf bytes.Buffer
		term := NewTestTerminal(strings.NewReader(tc.input), &buf, 80, 24, false)
		term.now = clockAt(approvalGrace)
		got, err := term.SelectLocalApproval(t.Context(), "background_run", permissions.CapShell, "echo ok", "zh-CN", tc.mode)
		if err != nil || got != tc.want || strings.Contains(buf.String(), "6. 本会话无沙箱自动允许") != (tc.mode == RequireUnsandboxedWithSession) || !strings.Contains(buf.String(), "› 3. 拒绝") {
			t.Fatalf("%+v: %d %v %q", tc, got, err, buf.String())
		}
	}
}

// "4. Always allow globally" is offered only when the engine says the command
// can be remembered; it answers the key, the arrow keys and Enter, and leaves
// the other choices as they were. A one-time review of any tool offers once or
// deny only.
func TestRememberAlwaysAndOnceOnlyKeys(t *testing.T) {
	run := func(mode ApprovalMode, tool string, cap permissions.Capability, input string) (int, string) {
		t.Helper()
		var out bytes.Buffer
		term := NewTestTerminal(strings.NewReader(input), &out, 80, 24, false)
		got, err := term.SelectLocalApproval(t.Context(), tool, cap, "make build", "en", mode)
		if err != nil {
			t.Fatalf("%v %q: %v", mode, input, err)
		}
		return got, out.String()
	}
	for _, tc := range []struct {
		mode  ApprovalMode
		input string
		want  int
	}{
		{RememberApproval, "4", 4}, {RememberApproval, "\x1b[B\x1b[B\x1b[B\r", 4},
		{RememberApproval, "\x1b[A\r", 4}, {RememberApproval, "2", 1}, {RememberApproval, "\r", 0}, {RememberApproval, "5\r", 0},
		{RememberUnsandboxedApproval, "4", 4}, {RememberUnsandboxedApproval, "5", 5},
		// The unsandboxed choice is a key alone; the cursor wraps over the four rows.
		{RememberUnsandboxedApproval, "\x1b[B\x1b[B\x1b[B\x1b[B\r", 0}, {RememberUnsandboxedApproval, "\x1b[A\r", 4},
	} {
		tool, cap := "shell", permissions.CapShell
		if tc.mode == RememberUnsandboxedApproval {
			tool = "background_run"
		}
		got, text := run(tc.mode, tool, cap, tc.input)
		// Every frame stays in the capture; only the closing summary tells
		// which row the keys finally picked.
		if got != tc.want || !strings.Contains(text, "4. Always allow this exact command globally (4)") || !strings.Contains(text, approvalSummary(tc.want, tool)) {
			t.Fatalf("%+v: got %d, output %q", tc, got, text)
		}
	}
	for _, mode := range []ApprovalMode{StandardApproval, OptionalUnsandboxed, OnceOnly, OnceOrUnsandboxed} {
		got, text := run(mode, "shell", permissions.CapShell, "4\r")
		// Without the row the key is nothing; Enter then takes the cursor, which
		// a one-time review parks on Deny.
		want := 0
		if mode == OnceOnly || mode == OnceOrUnsandboxed {
			want = 2
		}
		if got != want || strings.Contains(text, "Always allow") {
			t.Fatalf("mode %v offered the save: got %d, output %q", mode, got, text)
		}
	}
	// The cursor is parked on Deny; the session key is swallowed and Enter takes
	// the cursor, while either arrow moves to the single other row.
	for _, tc := range []struct {
		input string
		want  int
	}{{"2\r", 2}, {"a\r", 2}, {"\r", 2}, {"\x1b[A\r", 0}, {"\x1b[B\r", 0}, {"4", 2}, {"\x1b[B2\r", 0}} {
		got, text := run(OnceOnly, "read_file", permissions.CapRead, tc.input)
		if got != tc.want || strings.Contains(text, "Allow for this session") || strings.Contains(text, "Always allow") || strings.Contains(text, "› Allow once") != (tc.want == 0) {
			t.Fatalf("once-only %q: got %d, output %q", tc.input, got, text)
		}
	}
}
