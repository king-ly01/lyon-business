package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/king-ly01/lyonex/internal/i18n"
	"github.com/king-ly01/lyonex/internal/model"
)

// marshalCompactJSON encodes v as compact single-line JSON without escaping
// HTML characters (<, >, &), so shell operators like && stay readable.
func marshalCompactJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func renderSessionReplay(out io.Writer, lang string, msgs []model.Message, color bool) {
	if out == nil || len(msgs) == 0 {
		return
	}
	var visible []model.Message
	for _, m := range msgs {
		if strings.EqualFold(strings.TrimSpace(m.Role), "system") {
			continue
		}
		visible = append(visible, m)
	}
	if len(visible) == 0 {
		return
	}

	fmt.Fprintln(out, i18n.T(lang, "session_replay_header", len(visible)))
	for _, m := range visible {
		switch m.Role {
		case "user":
			text := summarizeReplayUser(m)
			if color {
				fmt.Fprintf(out, "\x1b[1;36myou>\x1b[0m %s\n", text)
			} else {
				fmt.Fprintf(out, "you> %s\n", text)
			}
		case "assistant":
			thinking := m.LyonThinking
			if strings.TrimSpace(thinking) == "" {
				thinking = m.ReasoningContent
			}
			if strings.TrimSpace(thinking) != "" {
				header := "  thinking:"
				if color {
					header = "\x1b[2m  thinking:\x1b[0m"
				}
				fmt.Fprintln(out, header)
				for _, line := range strings.Split(strings.TrimRight(thinking, "\n"), "\n") {
					if color {
						fmt.Fprintf(out, "\x1b[2m    %s\x1b[0m\n", line)
					} else {
						fmt.Fprintf(out, "    %s\n", line)
					}
				}
			}
			for _, tc := range m.ToolCalls {
				args := formatReplayArgs(tc.Function.Arguments)
				if color {
					fmt.Fprintf(out, "  \x1b[33m[tool]\x1b[0m %s(%s)\n", tc.Function.Name, args)
				} else {
					fmt.Fprintf(out, "  [tool] %s(%s)\n", tc.Function.Name, args)
				}
			}
			if strings.TrimSpace(m.Content) != "" {
				if color {
					fmt.Fprintf(out, "\x1b[1massistant>\x1b[0m %s\n", m.Content)
				} else {
					fmt.Fprintf(out, "assistant> %s\n", m.Content)
				}
			}
		case "tool":
			name := strings.TrimSpace(m.Name)
			if name == "" {
				name = strings.TrimSpace(m.ToolCallID)
			}
			if name == "" {
				name = "tool"
			}
			preview := previewToolOutput(m.Content)
			if color {
				fmt.Fprintf(out, "  \x1b[2m-> %s:\x1b[0m %s\n", name, preview)
			} else {
				fmt.Fprintf(out, "  -> %s: %s\n", name, preview)
			}
		default:
			if strings.TrimSpace(m.Content) != "" {
				fmt.Fprintf(out, "%s> %s\n", m.Role, m.Content)
			}
		}
	}
	fmt.Fprintln(out, i18n.T(lang, "session_replay_end"))
}

func summarizeReplayUser(m model.Message) string {
	var parts []string
	if strings.TrimSpace(m.Content) != "" {
		parts = append(parts, m.Content)
	}
	for _, cp := range m.ContentParts {
		switch cp.Type {
		case "text":
			if strings.TrimSpace(cp.Text) != "" {
				parts = append(parts, cp.Text)
			}
		case "image_url":
			parts = append(parts, "[image]")
		}
	}
	return strings.Join(parts, " ")
}

func formatReplayArgs(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return ""
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
		if compact, err := marshalCompactJSON(parsed); err == nil {
			trimmed = string(compact)
		}
	} else {
		trimmed = strings.Join(strings.Fields(trimmed), " ")
	}
	const maxRunes = 240
	if utf8.RuneCountInString(trimmed) <= maxRunes {
		return trimmed
	}
	runes := []rune(trimmed)
	return string(runes[:maxRunes]) + "…"
}

func previewToolOutput(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "(empty)"
	}
	const (
		maxLines = 6
		maxRunes = 360
	)
	lines := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
	truncated := false
	if len(lines) > maxLines {
		lines = lines[:maxLines]
		truncated = true
	}
	joined := strings.Join(lines, " | ")
	if utf8.RuneCountInString(joined) > maxRunes {
		runes := []rune(joined)
		joined = string(runes[:maxRunes])
		truncated = true
	}
	if truncated {
		return joined + "…"
	}
	return joined
}
