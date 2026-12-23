package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/ui"
)

func TestSlashCommandsRequireArgMarkers(t *testing.T) {
	a := &app{lang: "en"}
	byName := map[string]ui.SlashCommand{}
	for _, cmd := range a.slashCommands() {
		byName[cmd.Name] = cmd
	}
	for _, name := range []string{"/rename", "/btw", "/remember", "/forget", "/pin", "/unpin"} {
		cmd, ok := byName[name]
		if !ok {
			t.Fatalf("%s missing from slash commands", name)
		}
		if !cmd.RequiresArg || !cmd.TakesArg {
			t.Errorf("%s must set TakesArg and RequiresArg, got %+v", name, cmd)
		}
	}
	// /models has a picker panel, /resume and /status take none, /exit quits.
	for _, name := range []string{"/models", "/resume", "/status", "/exit"} {
		cmd, ok := byName[name]
		if !ok {
			t.Fatalf("%s missing from slash commands", name)
		}
		if cmd.RequiresArg {
			t.Errorf("%s must not require an argument: %+v", name, cmd)
		}
	}
}

// A prompt that yields "/rename　标题" (full-width space, as produced by a
// Chinese IME) must reach cmdRename with the title intact.
func TestRenameAcceptsFullWidthSpaceSeparator(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "orig")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	a := &app{
		stdout:    &out,
		stderr:    bytes.NewBuffer(nil),
		lang:      "en",
		workspace: ws,
		store:     st,
		signals:   &turnSignalState{},
		engine:    &agent.Engine{Store: st, SessionID: meta.ID, Model: "mock-model"},
	}
	if a.handleSlashCommand("/rename\u3000我的标题") {
		t.Fatal("unexpected exit")
	}
	got, err := st.Get(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "我的标题" {
		t.Fatalf("title = %q, want 我的标题 (output: %s)", got.Title, out.String())
	}
	if !strings.Contains(out.String(), i18n.T("en", "rename_saved", "我的标题")) {
		t.Fatalf("missing rename confirmation in: %s", out.String())
	}
}

// Drives the real REPL with the user's exact keystrokes: menu Enter on /ren
// must only complete, the title + Enter renames, and a full-width space
// typed directly must also rename. /status (no arg) must still submit bare.
func TestInteractiveRenameMenuEnterAndFullWidthSpace(t *testing.T) {
	ws, _, _ := setupEnv(t, "zh")
	script := "/ren\r我的标题\r" +
		"/rename\u3000全角标题\r" +
		"/stat\r" +
		"/exit\r"
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q\n%s", code, stderr, out)
	}
	for _, want := range []string{
		i18n.T("zh", "rename_saved", "我的标题"),
		i18n.T("zh", "rename_saved", "全角标题"),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	// The first Enter on "/ren" must not have submitted anything: exactly
	// two renames happened, and no third (empty) one.
	if n := strings.Count(out, "已重命名会话为"); n != 2 {
		t.Fatalf("rename confirmations = %d, want 2:\n%s", n, out)
	}
	if n := strings.Count(out, "rename_saved"); n != 0 {
		t.Fatalf("unformatted rename key leaked %d times", n)
	}
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	list, err := st.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("sessions = %v %v, want 1", list, err)
	}
	if list[0].Title != "全角标题" {
		t.Fatalf("final title = %q, want 全角标题", list[0].Title)
	}
}
