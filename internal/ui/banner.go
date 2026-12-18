package ui

import (
	"fmt"
	"strings"

	"github.com/king-ly01/lyonex/internal/i18n"
)

type BannerInfo struct {
	Version    string
	Provider   string
	Model      string
	API        string
	Workspace  string
	Mode       string
	Lang       string
	Sandbox    string
	MCPCount   int
	SkillCount int
	Configured bool
}

const defaultBannerVersion = "0.4.8"

var logoLines = []string{
	"██   ██",
	"██  ██ ",
	"█████  ",
	"██  ██ ",
	"██   ██",
}

var logoColors = []int{39, 45, 51, 45, 39}

func ansi256(code int, s string) string {
	return "\x1b[38;5;" + itoa(code) + "m" + s + "\x1b[0m"
}

// RenderBanner renders the startup banner. When color is false the result
// contains no ANSI escape sequences at all.
func RenderBanner(info BannerInfo, color bool) string {
	version := strings.TrimSpace(info.Version)
	if version == "" {
		version = defaultBannerVersion
	}
	lang := info.Lang
	if strings.TrimSpace(lang) == "" {
		lang = i18n.DefaultLang
	}

	title := "Lyonex " + version + " · Go"
	title = "▀▄ " + title
	logoCol := make([]string, len(logoLines))
	for i, line := range logoLines {
		if color {
			logoCol[i] = ansi256(logoColors[i], line)
		} else {
			logoCol[i] = line
		}
	}

	var infoLines []string
	add := func(format string, args ...any) {
		infoLines = append(infoLines, fmt.Sprintf(format, args...))
	}
	add("%s", title)
	provider := strings.TrimSpace(info.Provider)
	model := strings.TrimSpace(info.Model)
	switch {
	case provider != "" && model != "":
		add("Model: %s / %s", provider, model)
	case model != "":
		add("Model: %s", model)
	case provider != "":
		add("Provider: %s", provider)
	default:
		add("Model: (not configured)")
	}
	if api := strings.TrimSpace(info.API); api != "" {
		add("API: %s", api)
	}
	if ws := strings.TrimSpace(info.Workspace); ws != "" {
		add("Workspace: %s", ws)
	}
	if mode := strings.TrimSpace(info.Mode); mode != "" {
		if sb := strings.TrimSpace(info.Sandbox); sb != "" {
			add("Mode: %s · Sandbox: %s", mode, sb)
		} else {
			add("Mode: %s", mode)
		}
	}
	lookup := i18n.Lookup(lang)
	langLabel := i18n.NormalizeLang(lang)
	if lookup.NativeName != "" {
		langLabel = fmt.Sprintf("%s (%s)", i18n.NormalizeLang(lang), lookup.NativeName)
	}
	add("Language: %s", langLabel)
	add("MCP: %d · Skills: %d", info.MCPCount, info.SkillCount)

	rows := len(logoCol)
	if len(infoLines) > rows {
		rows = len(infoLines)
	}
	var b strings.Builder
	logoWidth := DisplayWidth(logoLines[0])
	for i := 0; i < rows; i++ {
		logo := strings.Repeat(" ", logoWidth)
		if i < len(logoCol) {
			logo = logoCol[i]
		}
		line := ""
		if i < len(infoLines) {
			line = infoLines[i]
			if color && i == 0 {
				line = "\x1b[1;36m" + line + "\x1b[0m"
			}
		}
		b.WriteString(logo)
		b.WriteString("   ")
		b.WriteString(line)
		b.WriteString("\n")
	}

	b.WriteString("\n")
	welcome := i18n.T(lang, "welcome_hint")
	if color {
		b.WriteString("  \x1b[2m" + welcome + "\x1b[0m\n")
	} else {
		b.WriteString("  " + welcome + "\n")
	}
	if !info.Configured {
		hint := i18n.T(lang, "no_model_hint")
		if color {
			b.WriteString("  \x1b[33m" + hint + "\x1b[0m\n")
		} else {
			b.WriteString("  " + hint + "\n")
		}
	}
	return b.String()
}
