package cli

import (
	"fmt"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/ui"
	"strings"
)

func copySelection(msgs []model.Message, target string, show bool) string {
	end := len(msgs) - 1
	for ; end >= 0; end-- {
		m := msgs[end]
		if m.Role == "assistant" && len(m.ToolCalls) == 0 && m.LyonInterruption == "" && strings.TrimSpace(m.Content) != "" {
			break
		}
	}
	if end < 0 {
		return ""
	}
	answer := msgs[end].Content
	switch target {
	case "", "last":
		return answer
	case "code":
		s, ok := ui.LastCodeBlock(answer)
		if ok {
			return s
		}
		return ""
	}
	start := end
	for start > 0 && msgs[start-1].Role != "user" {
		start--
	}
	var parts []string
	var last string
	for _, m := range msgs[start : end+1] {
		if m.Role != "assistant" || m.LyonInterruption != "" {
			continue
		}
		if show && strings.TrimSpace(m.LyonThinking) != "" {
			last = m.LyonThinking
			parts = append(parts, last)
		}
		if m.Content != "" {
			parts = append(parts, m.Content)
		}
	}
	if target == "thinking" {
		return last
	}
	return strings.Join(parts, "\n\n")
}
func (a *app) cmdCopy(cmd, arg string) {
	usage := "[last|code|thinking|all]"
	arg = strings.ToLower(arg)
	if cmd == "/copy-mode" {
		usage = "[on|off|status]"
		switch arg {
		case "on", "off", "status", "":
			if arg == "on" || arg == "off" {
				a.term.SetCopyMode(arg == "on")
			}
			state := "copy_mode_off"
			if a.term.CopyMode() {
				state = "copy_mode_on"
			}
			fmt.Fprintln(a.stdout, i18n.T(a.lang, state))
			return
		}
	} else {
		switch arg {
		case "", "last", "code", "thinking", "all":
			var text string
			if a.engine != nil {
				d, _ := a.term.Display()
				a.engine.LockOps()
				text = copySelection(a.engine.Messages, arg, a.showThinkingEnabled() && d != "compact" && d != "plain")
				a.engine.UnlockOps()
			}
			key := "copy_missing"
			switch arg {
			case "code":
				key = "copy_no_code"
			case "thinking":
				key = "copy_no_thinking"
			}
			if text != "" {
				copy := a.clipboard
				if copy == nil {
					copy = a.term.CopyClipboard
				}
				key = copy(text)
			}
			fmt.Fprintln(a.stdout, i18n.T(a.lang, key))
			return
		}
	}
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "copy_usage")+": "+cmd+" "+usage)
}
