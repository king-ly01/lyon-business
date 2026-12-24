package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/rivo/uniseg"
)

type BannerInfo struct {
	Version, Provider, Model, API, Workspace, Mode, Lang, Sandbox string
	MCPCount, SkillCount                                          int
	Configured                                                    bool
	Width                                                         int
	Theme, Density                                                string
	Docked                                                        bool
	Tools                                                         string
}

var palette = [][5]int{{70, 83, 107, 60, 90}, {149, 163, 188, 146, 90}, {243, 246, 255, 255, 97}, {101, 242, 208, 86, 96}, {130, 168, 255, 111, 94}, {167, 139, 250, 141, 95}, {244, 114, 182, 212, 95}, {112, 227, 168, 79, 92}, {255, 208, 128, 222, 93}, {255, 133, 147, 210, 91}, {181, 154, 255, 141, 95}, {98, 221, 251, 81, 96}, {210, 219, 235, 189, 37}}

func trueColor() bool {
	ct := strings.ToLower(os.Getenv("COLORTERM"))
	return ct == "truecolor" || ct == "24bit" || strings.Contains(os.Getenv("TERM"), "direct") || os.Getenv("WT_SESSION") != ""
}

func tint(s string, p [5]int, color bool) string {
	return styledTint(s, p, color, "", "")
}

func styledTint(s string, p [5]int, color bool, attributes, ansiAttributes string) string {
	if !color || s == "" {
		return s
	}
	if trueColor() {
		return fmt.Sprintf("\033[%s38;2;%d;%d;%dm%s\033[0m", attributes, p[0], p[1], p[2], s)
	}
	if strings.Contains(os.Getenv("TERM"), "256") {
		return fmt.Sprintf("\033[%s38;5;%dm%s\033[0m", attributes, p[3], s)
	}
	return fmt.Sprintf("\033[%s%dm%s\033[0m", ansiAttributes, p[4], s)
}

var paintCodes = func() [][3]string {
	codes := make([][3]string, len(palette))
	for i, p := range palette {
		codes[i] = [3]string{fmt.Sprintf("\x1b[%dm", p[4]), fmt.Sprintf("\x1b[38;5;%dm", p[3]), fmt.Sprintf("\x1b[38;2;%d;%d;%dm", p[0], p[1], p[2])}
	}
	return codes
}()

func paint(s string, i int, color bool) string { return renderStyle(color).paint(s, i) }

type colorStyle int

func renderStyle(color bool) colorStyle {
	if !color {
		return -1
	}
	mode := 0
	if trueColor() {
		mode = 2
	} else if strings.Contains(os.Getenv("TERM"), "256") {
		mode = 1
	}
	return colorStyle(mode)
}
func (mode colorStyle) paint(s string, i int) string {
	if mode < 0 || s == "" {
		return s
	}
	return paintCodes[i][mode] + s + "\x1b[0m"
}

func expandTabs(s string) string { return strings.ReplaceAll(s, "\t", "  ") }
func cells(s string) int         { return uniseg.StringWidth(expandTabs(s)) }
func fit(s string, n int) string {
	s = expandTabs(s)
	g := uniseg.NewGraphemes(s)
	for g.Next() {
		n -= g.Width()
		if n < 0 {
			i, _ := g.Positions()
			return s[:i]
		}
	}
	return s
}
func middle(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if cells(s) <= n {
		return s
	}
	a := fit(s, n/3)
	left := n - 1 - cells(a)
	g := uniseg.NewGraphemes(s)
	skip := cells(s) - left
	for g.Next() {
		skip -= g.Width()
		if skip <= 0 {
			_, i := g.Positions()
			return a + "…" + s[i:]
		}
	}
	return a + "…"
}

// ShortPath returns a single-line display path with the home directory shown as ~.
func ShortPath(path string) string {
	path = cleanText(StripANSI(path))
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if rel, err := filepath.Rel(home, path); err == nil && filepath.IsLocal(rel) {
			path = filepath.Join("~", rel)
		}
	}
	return collapseWhitespace(path)
}

func bannerText(s string) string {
	return collapseWhitespace(cleanText(StripANSI(s)))
}

func RenderBanner(info BannerInfo, color bool) string {
	w := info.Width
	if w == 0 {
		w = 80
	}
	if info.Density == "plain" {
		return ""
	}
	if w < 24 {
		return fit("LYON", w) + "\n"
	}
	var path, model string
	if info.Docked {
		path = ShortPath(info.Workspace)
		model = bannerText(info.Model)
	} else {
		path = collapseWhitespace(StripANSI(info.Workspace))
		model = strings.Trim(collapseWhitespace(StripANSI(info.Provider+" / "+info.Model)), " /")
	}
	if w < 40 {
		return strings.TrimRight(fit("LYON  "+middle(path, w-6), w), " ") + "\n"
	}
	sigil := info.Theme == "sigil"
	mini := w < 76 || info.Density == "compact"
	version := info.Version
	if version == "" {
		version = "0.22.0"
	}
	// The frame follows the grid, leaving a column of margin on each side.
	n := w - 2
	title := "Lyon Business " + version + " · Go / "
	if info.Docked {
		title = "Lyon Business " + bannerText(version) + " / "
	}
	if sigil {
		title += "SIGIL"
	} else {
		title += "EDGE"
	}
	if mini {
		n = 40
		title = "╱╱ LYON"
		if sigil {
			title = "◥ ◤  L Y O N"
		}
	}
	rail := func(s string) string { return paint(s, 0, color) }
	var b strings.Builder
	title = fit(title, n-5)
	b.WriteString(rail("╭─ ") + paint(title, 3, color) + rail(" "+strings.Repeat("─", n-5-cells(title))+"╮\n"))
	row := func(art, body string, ready bool) {
		room := n - 2 - cells(art)
		if ready {
			room -= 8
		}
		body = fit(body, room)
		b.WriteString(rail("│"))
		for x, c := range []rune(art) {
			if c == ' ' {
				b.WriteRune(c)
				continue
			}
			p := palette[4]
			if sigil {
				if c == '◥' || c == '◤' {
					p = palette[3]
				}
			} else {
				p = palette[3+(x*3+20)/41]
				i := min(x*3/41, 2)
				t := x*3 - i*41
				for j := 0; j < 3; j++ {
					p[j] = (palette[3+i][j]*(41-t) + palette[4+i][j]*t + 20) / 41
				}
			}
			b.WriteString(tint(string(c), p, color))
		}
		b.WriteString(body + strings.Repeat(" ", room-cells(body)))
		if ready {
			b.WriteString(paint("● ready ", 7, color))
		}
		b.WriteString(rail("│\n"))
	}
	if mini {
		v := middle(path, 36)
		if w >= 56 {
			v = middle(path, 19) + " · " + middle(model, 14)
		}
		row("", " "+v, false)
		row("", " /model    /resume", true)
	} else {
		row("", "", false)
		if sigil {
			for i, a := range []string{"     ╱╲    ╱╲     ", "    ╱  ╲──╱  ╲    ", "    ╲  ◥  ◤  ╱    ", "     ╲  ┬┬  ╱     ", "      ╲─┴┴─╱      "} {
				row(a, []string{"L Y O N      /   AI Coding Agent", model, middle(path, 53), "/model           /resume", ""}[i], i == 4)
			}
		} else {
			art := [...]string{"    ╱╱       ╲╲    ╱╱   ╱─────╲   ╷╲     ╷", "   ╱╱         ╲╲  ╱╱   ╱╱     ╱╱  │ ╲╲   │", "  ╱╱           ╲╲╱╱   ╱╱     ╱╱   │  ╲╲  │", " ╱╱             ╱╱   ╱╱     ╱╱    │   ╲╲ │", " ╰───────╱     ╱╱    ╲─────╱      ╵     ╲╵"}
			const gap = "     "
			var lines [5]string
			if info.Docked {
				lines = [5]string{"AI Coding Agent", model, middle(path, 26), "mode: " + bannerText(info.Mode) + " · tools: " + bannerText(info.Tools), ""}
			} else {
				lines = [5]string{"AI Coding Agent", model, middle(path, 26), "Lyon Business · Go", fmt.Sprintf("%s · MCP: %d · Skills: %d", info.API, info.MCPCount, info.SkillCount)}
			}
			for i, a := range art {
				row(a, gap+lines[i], false)
			}
		}
		if info.Docked {
			row("", "", false)
		} else {
			details := fmt.Sprintf("   Mode: %s · Sandbox: %s   Language: %s (%s)", info.Mode, info.Sandbox, info.Lang, i18n.Lookup(info.Lang).NativeName)
			row("", cleanText(details), false)
		}
		if !sigil {
			row("", i18n.T(info.Lang, "banner_hint"), true)
		}
	}
	b.WriteString(rail("╰" + strings.Repeat("─", n-2) + "╯\n"))
	if !info.Configured {
		b.WriteString(i18n.T(info.Lang, "no_model_hint") + "\n")
	}
	return b.String()
}
