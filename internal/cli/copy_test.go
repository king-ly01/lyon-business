package cli

import (
	"bytes"
	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/ui"
	"strings"
	"testing"
)

func TestCopyCommands(t *testing.T) {
	var out bytes.Buffer
	var got string
	term := ui.NewTestTerminal(nil, &out, 40, 24, false)
	code := "  powershell \t \r\n"
	answer := "Title\n```sh\nid\n```\n~~~~ps1\r\n" + code + "\r\n~~~~\r\n"
	thought := "  思考 \n"
	a := &app{lang: "en", term: term, stdout: &out, engine: &agent.Engine{Messages: []model.Message{{Role: "user", Content: "question"}, {Role: "assistant", Content: answer, LyonThinking: thought, ReasoningContent: "private"}, {Role: "assistant", Content: "cancelled", LyonInterruption: "cancelled"}}}, clipboard: func(s string) string { got = s; return "copy_ok" }}
	a.setShowThinking(true)
	for cmd, want := range map[string]string{"/copy": answer, "/copy last": answer, "/copy code": code, "/copy thinking": thought, "/copy all": thought + "\n\n" + answer} {
		got = ""
		a.handleSlashCommand(cmd)
		if got != want {
			t.Fatalf("%s: %q", cmd, got)
		}
	}
	a.setShowThinking(false)
	got = ""
	a.handleSlashCommand("/copy thinking")
	if got != "" {
		t.Fatal("hidden thinking copied")
	}
	a.handleSlashCommand("/copy-mode status")
	if !term.CopyMode() {
		t.Fatal("default classic")
	}
	a.handleSlashCommand("/copy-mode off")
	if term.CopyMode() {
		t.Fatal("still clean")
	}
	a.handleSlashCommand("/copy-mode classic")
	if !term.CopyMode() {
		t.Fatal("classic must map to clean")
	}
	a.handleSlashCommand("/copy-mode on")
	if !term.CopyMode() {
		t.Fatal("still classic")
	}
	if strings.Contains(out.String(), code) {
		t.Fatal("clipboard payload echoed")
	}
}
