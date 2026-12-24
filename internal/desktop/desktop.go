// Package desktop implements the Lyonfall Native Desktop Reflex & Cross-Platform
// Screen Perception Engine for Lyon Business, pairing <10ms local colloquial voice
// commands and SHA-256 change-gated observation with an AutoSafe risk gate.
package desktop

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type IntentKind string

const (
	IntentBargeInStop   IntentKind = "barge_in_stop"
	IntentExitLiveMode  IntentKind = "exit_live_mode"
	IntentPageDown      IntentKind = "page_down"
	IntentPageUp        IntentKind = "page_up"
	IntentZoomIn        IntentKind = "zoom_in"
	IntentZoomOut       IntentKind = "zoom_out"
	IntentShortcut      IntentKind = "shortcut"
	IntentOpenApp       IntentKind = "open_app"
	IntentListWindows   IntentKind = "list_windows"
	IntentFocusWindow   IntentKind = "focus_window"
	IntentInspectScreen IntentKind = "inspect_screen"
	IntentSaveNote      IntentKind = "save_note"
	IntentRepeatLast    IntentKind = "repeat_last"
)

type ReflexIntent struct {
	Kind IntentKind
	Arg  string
}

type RiskLevel string

const (
	RiskSafe    RiskLevel = "safe"
	RiskConfirm RiskLevel = "confirm"
	RiskBlocked RiskLevel = "blocked"
)

type WindowInfo struct {
	Index   int    `json:"index"`
	Process string `json:"process"`
	Title   string `json:"title"`
	Active  bool   `json:"active"`
}

type ScreenObservation struct {
	Platform       string       `json:"platform"`
	FrameSeq       uint64       `json:"frame_seq"`
	FrameChanged   bool         `json:"frame_changed"`
	FrameHash      string       `json:"frame_hash"`
	ActiveWindow   string       `json:"active_window"`
	VisibleWindows []WindowInfo `json:"visible_windows"`
	UISummary      string       `json:"ui_summary"`
	ScreenshotPath string       `json:"screenshot_path,omitempty"`
	ElapsedMS      int          `json:"elapsed_ms"`
}

type ReflexOutcome struct {
	Summary   string
	ElapsedMS int
	Executed  bool
}

var (
	stateMu       sync.Mutex
	lastSafe      *ReflexIntent
	lastFrameHash string
	frameSeq      uint64
)

func stripPunct(s string) string {
	return strings.Trim(strings.TrimSpace(s), " \t\r\n.,!?;:，。！？；：~～…·「」\"'")
}

// MatchReflex matches natural ZH/EN colloquial desktop/voice reflex commands in <0.1ms.
func MatchReflex(raw string) (ReflexIntent, bool) {
	cleaned := stripPunct(raw)
	if cleaned == "" {
		return ReflexIntent{}, false
	}
	low := strings.ToLower(cleaned)

	switch low {
	case "停止", "停", "停下", "停一下", "暂停", "取消", "取消执行",
		"先别做了", "别做了", "不要做了", "不用了", "算了", "不干了",
		"stop", "cancel", "abort", "hold on", "wait", "stop it", "/stop":
		return ReflexIntent{Kind: IntentBargeInStop}, true
	case "关闭麦克风", "退出语音", "关闭语音", "停止监听", "退出实时语音",
		"stop listening", "exit voice", "close mic", "mute mic":
		return ReflexIntent{Kind: IntentExitLiveMode}, true
	case "下一页", "下一屏", "往下翻", "往下翻页", "往下翻一页", "向下翻页",
		"向下滚动", "翻页", "帮我往下翻一页", "请往下翻一页", "再往下翻一点", "往下滚",
		"scroll down", "page down", "next page":
		return ReflexIntent{Kind: IntentPageDown}, true
	case "上一页", "上一屏", "往上翻", "往上翻页", "往上翻一页", "向上翻页",
		"向上滚动", "帮我往上翻一页", "请往上翻一页", "往上滚",
		"scroll up", "page up", "previous page":
		return ReflexIntent{Kind: IntentPageUp}, true
	case "放大", "放大一点", "放大页面", "zoom in":
		return ReflexIntent{Kind: IntentZoomIn}, true
	case "缩小", "缩小一点", "缩小页面", "zoom out":
		return ReflexIntent{Kind: IntentZoomOut}, true
	case "刷新", "刷新页面", "重新加载", "reload", "refresh":
		return ReflexIntent{Kind: IntentShortcut, Arg: "reload"}, true
	case "下一个标签", "下一个标签页", "切换标签", "next tab":
		return ReflexIntent{Kind: IntentShortcut, Arg: "next_tab"}, true
	case "上一个标签", "上一个标签页", "previous tab", "prev tab":
		return ReflexIntent{Kind: IntentShortcut, Arg: "prev_tab"}, true
	case "返回上一页", "后退", "go back":
		return ReflexIntent{Kind: IntentShortcut, Arg: "back"}, true
	case "打开查找", "页内查找", "find in page":
		return ReflexIntent{Kind: IntentShortcut, Arg: "find"}, true
	case "再来一次", "再来一下", "再翻一页", "重复一次", "重复刚才", "again", "repeat", "a little more":
		return ReflexIntent{Kind: IntentRepeatLast}, true
	case "列出窗口", "有哪些窗口", "查看窗口列表", "list windows", "show windows":
		return ReflexIntent{Kind: IntentListWindows}, true
	case "看看窗口", "看一下窗口", "看看屏幕", "看一下屏幕", "看看当前屏幕",
		"读取正文", "当前屏幕有什么", "inspect screen", "read screen", "what is on my screen":
		return ReflexIntent{Kind: IntentInspectScreen}, true
	}

	if (strings.Contains(cleaned, "打开") || strings.Contains(cleaned, "启动") || strings.HasPrefix(low, "open ")) &&
		len([]rune(cleaned)) <= 16 {
		if strings.Contains(cleaned, "记事本") || strings.Contains(low, "notepad") {
			return ReflexIntent{Kind: IntentOpenApp, Arg: "notepad"}, true
		}
		if strings.Contains(cleaned, "计算器") || strings.Contains(low, "calculator") || strings.Contains(low, "calc") {
			return ReflexIntent{Kind: IntentOpenApp, Arg: "calculator"}, true
		}
	}

	for _, p := range []string{"帮我记一下", "请记一下", "记一下", "记录一下", "记笔记", "保存笔记", "新建笔记", "note:", "note ", "take a note "} {
		if rest, ok := stripPrefixCI(cleaned, p); ok {
			note := stripPunct(rest)
			if note != "" && len([]rune(note)) <= 400 {
				return ReflexIntent{Kind: IntentSaveNote, Arg: note}, true
			}
		}
	}
	for _, p := range []string{"切换到", "切到", "聚焦到", "switch to ", "focus "} {
		if rest, ok := stripPrefixCI(cleaned, p); ok {
			target := stripPunct(rest)
			if target != "" && len([]rune(target)) <= 48 {
				return ReflexIntent{Kind: IntentFocusWindow, Arg: target}, true
			}
		}
	}
	return ReflexIntent{}, false
}

func stripPrefixCI(s, prefix string) (string, bool) {
	if len(s) < len(prefix) {
		return "", false
	}
	if strings.EqualFold(s[:len(prefix)], prefix) {
		return s[len(prefix):], true
	}
	return "", false
}

// ClassifyActionRisk implements Lyon's AutoSafe risk gate for desktop actions.
func ClassifyActionRisk(action, target string) RiskLevel {
	act := strings.ToLower(strings.TrimSpace(action))
	combined := act + " " + strings.ToLower(target)

	for _, b := range []string{"rm -rf /", "format c:", "mkfs", "shutdown /s", "reg delete"} {
		if strings.Contains(combined, b) {
			return RiskBlocked
		}
	}
	switch act {
	case "list_windows", "observe", "inspect", "scroll", "page_down", "page_up",
		"zoom_in", "zoom_out", "focus", "save_note", "reload", "next_tab", "prev_tab", "back", "find":
		return RiskSafe
	}
	if act == "open_app" {
		t := strings.ToLower(strings.TrimSpace(target))
		if t == "notepad" || t == "calculator" || t == "browser" {
			return RiskSafe
		}
	}
	for _, sens := range []string{
		"delete", "remove", "drop", "send", "submit", "pay", "purchase", "buy",
		"checkout", "transfer", "password", "passwd", "secret", "token", "confirm",
		"删除", "清空", "发送", "转账", "支付", "付款", "密码", "提交", "购买", "卸载",
	} {
		if strings.Contains(combined, sens) {
			return RiskConfirm
		}
	}
	if act == "click" || act == "type" || act == "key_raw" {
		return RiskConfirm
	}
	return RiskSafe
}

// CheckFrameChange tracks SHA-256 screen frame hashes so unchanged screens are change-gated.
func CheckFrameChange(raw []byte) (uint64, bool, string) {
	sum := sha256.Sum256(raw)
	short := hex.EncodeToString(sum[:])[:16]
	stateMu.Lock()
	defer stateMu.Unlock()
	changed := lastFrameHash != short
	if changed {
		lastFrameHash = short
		frameSeq++
	}
	return frameSeq, changed, short
}

func NotesFilePath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "lyon-notes.md")
	}
	if runtime.GOOS == "windows" {
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			return filepath.Join(local, "lyon", "notes.md")
		}
	}
	return filepath.Join(home, ".local", "share", "lyon", "notes.md")
}

func SaveLocalNote(content string) (string, error) {
	p := NotesFilePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	entry := fmt.Sprintf("- [ts:%d] %s\n", time.Now().Unix(), strings.TrimSpace(content))
	if _, err := f.WriteString(entry); err != nil {
		return "", err
	}
	return p, nil
}

// ListWindows enumerates visible desktop windows on Windows, macOS, and Linux.
func ListWindows() []WindowInfo {
	switch runtime.GOOS {
	case "windows":
		ps := `Get-Process | Where-Object { $_.MainWindowTitle -ne '' } | Select-Object -First 25 ProcessName, MainWindowTitle | ConvertTo-Json -Compress`
		out, err := exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", ps).Output()
		if err != nil {
			return nil
		}
		txt := strings.TrimSpace(string(out))
		if txt == "" {
			return nil
		}
		var rows []struct {
			ProcessName     string `json:"ProcessName"`
			MainWindowTitle string `json:"MainWindowTitle"`
		}
		if strings.HasPrefix(txt, "{") {
			var single struct {
				ProcessName     string `json:"ProcessName"`
				MainWindowTitle string `json:"MainWindowTitle"`
			}
			if json.Unmarshal([]byte(txt), &single) == nil {
				rows = append(rows, single)
			}
		} else {
			_ = json.Unmarshal([]byte(txt), &rows)
		}
		res := make([]WindowInfo, 0, len(rows))
		for i, r := range rows {
			res = append(res, WindowInfo{Index: i + 1, Process: r.ProcessName, Title: r.MainWindowTitle, Active: i == 0})
		}
		return res
	case "darwin":
		script := `tell application "System Events" to get {name, title of front window} of (every process whose visible is true and (count of windows) > 0)`
		out, err := exec.Command("osascript", "-e", script).Output()
		if err != nil {
			return nil
		}
		s := strings.TrimSpace(string(out))
		if s == "" {
			return nil
		}
		parts := strings.Split(s, ", ")
		res := make([]WindowInfo, 0, min(20, len(parts)))
		for i, p := range parts {
			if i >= 20 {
				break
			}
			res = append(res, WindowInfo{Index: i + 1, Process: "app", Title: strings.TrimSpace(p), Active: i == 0})
		}
		return res
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return nil
		}
		out, err := exec.Command("wmctrl", "-lp").Output()
		if err != nil {
			return nil
		}
		var res []WindowInfo
		for i, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if i >= 25 || strings.TrimSpace(line) == "" {
				continue
			}
			parts := strings.SplitN(line, " ", 5)
			if len(parts) < 5 {
				continue
			}
			title := strings.TrimSpace(parts[4])
			if title == "" {
				continue
			}
			res = append(res, WindowInfo{Index: len(res) + 1, Process: parts[2], Title: title, Active: len(res) == 0})
		}
		return res
	}
}

func captureScreenshot(dest string) bool {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("screencapture", "-x", "-t", "png", dest).Run() == nil
	case "windows":
		escaped := strings.ReplaceAll(dest, "'", "''")
		ps := fmt.Sprintf("Add-Type -AssemblyName System.Windows.Forms,System.Drawing; $b=[System.Windows.Forms.Screen]::PrimaryScreen.Bounds; $bmp=New-Object System.Drawing.Bitmap($b.Width,$b.Height); $g=[System.Drawing.Graphics]::FromImage($bmp); $g.CopyFromScreen($b.Location,[System.Drawing.Point]::Empty,$b.Size); $bmp.Save('%s'); $g.Dispose(); $bmp.Dispose()", escaped)
		return exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", ps).Run() == nil
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return false
		}
		if exec.Command("scrot", "-o", dest).Run() == nil {
			return true
		}
		return exec.Command("import", "-window", "root", dest).Run() == nil
	}
}

// ObserveScreen captures change-gated desktop state and optional screenshot.
func ObserveScreen(includeImage bool) ScreenObservation {
	started := time.Now()
	wins := ListWindows()
	active := "active-desktop"
	if len(wins) > 0 {
		active = fmt.Sprintf("%s · %s", wins[0].Process, wins[0].Title)
	} else if runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		active = "headless-ssh (无图形桌面 DISPLAY)"
	}

	var b strings.Builder
	b.WriteString(active)
	for _, w := range wins {
		b.WriteString(fmt.Sprintf("|%s:%s", w.Process, w.Title))
	}
	hashInput := []byte(b.String())
	shotPath := ""
	if includeImage {
		cand := filepath.Join(os.TempDir(), fmt.Sprintf("lyon-biz-screen-%d.png", os.Getpid()))
		if captureScreenshot(cand) {
			if raw, err := os.ReadFile(cand); err == nil && len(raw) > 0 {
				hashInput = raw
				shotPath = cand
			}
		}
	}
	seq, changed, hash := CheckFrameChange(hashInput)
	var summary string
	if len(wins) == 0 {
		summary = fmt.Sprintf("当前环境：%s（未检测到可见桌面窗口）", active)
	} else {
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("可见窗口（共 %d 个）：\n", len(wins)))
		for i, w := range wins {
			if i >= 8 {
				break
			}
			sb.WriteString(fmt.Sprintf("%d. [%s] %s\n", w.Index, w.Process, w.Title))
		}
		summary = strings.TrimRight(sb.String(), "\n")
	}
	return ScreenObservation{
		Platform:       runtime.GOOS,
		FrameSeq:       seq,
		FrameChanged:   changed,
		FrameHash:      hash,
		ActiveWindow:   active,
		VisibleWindows: wins,
		UISummary:      summary,
		ScreenshotPath: shotPath,
		ElapsedMS:      int(time.Since(started).Milliseconds()),
	}
}

func sendKeyShortcut(name string) (string, error) {
	switch runtime.GOOS {
	case "windows":
		keyMap := map[string]string{
			"page_down": "{PGDN}", "page_up": "{PGUP}",
			"zoom_in": "^{+}", "zoom_out": "^-",
			"reload": "^r", "next_tab": "^{TAB}", "prev_tab": "^+{TAB}",
			"back": "%{LEFT}", "find": "^f",
		}
		k, ok := keyMap[name]
		if !ok {
			return "", fmt.Errorf("不支持的快捷键：%s", name)
		}
		ps := fmt.Sprintf("$ws = New-Object -ComObject WScript.Shell; $ws.SendKeys('%s')", k)
		if err := exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", ps).Run(); err != nil {
			return "", fmt.Errorf("Windows 快捷键发送失败：%w", err)
		}
		return "已发送快捷键：" + name, nil
	case "darwin":
		scriptMap := map[string]string{
			"page_down": `tell application "System Events" to key code 121`,
			"page_up":   `tell application "System Events" to key code 116`,
			"zoom_in":   `tell application "System Events" to keystroke "+" using command down`,
			"zoom_out":  `tell application "System Events" to keystroke "-" using command down`,
			"reload":    `tell application "System Events" to keystroke "r" using command down`,
			"next_tab":  `tell application "System Events" to keystroke tab using control down`,
			"prev_tab":  `tell application "System Events" to keystroke tab using {control down, shift down}`,
			"back":      `tell application "System Events" to keystroke "[" using command down`,
			"find":      `tell application "System Events" to keystroke "f" using command down`,
		}
		sc, ok := scriptMap[name]
		if !ok {
			return "", fmt.Errorf("不支持的快捷键：%s", name)
		}
		if err := exec.Command("osascript", "-e", sc).Run(); err != nil {
			return "", fmt.Errorf("macOS 快捷键发送失败：%w", err)
		}
		return "已发送快捷键：" + name, nil
	default:
		if os.Getenv("DISPLAY") == "" {
			return "", errors.New("当前为无图形界面 SSH 会话（无 DISPLAY），无法向桌面窗口发送快捷键")
		}
		xMap := map[string]string{
			"page_down": "Page_Down", "page_up": "Page_Up",
			"zoom_in": "ctrl+plus", "zoom_out": "ctrl+minus",
			"reload": "ctrl+r", "next_tab": "ctrl+Tab", "prev_tab": "ctrl+Shift+Tab",
			"back": "Alt+Left", "find": "ctrl+f",
		}
		k, ok := xMap[name]
		if !ok {
			return "", fmt.Errorf("不支持的快捷键：%s", name)
		}
		if err := exec.Command("xdotool", "key", k).Run(); err != nil {
			return "", fmt.Errorf("Linux xdotool 发送快捷键失败：%w", err)
		}
		return "已发送快捷键：" + name, nil
	}
}

func openBenignApp(app string) (string, error) {
	switch runtime.GOOS {
	case "windows":
		bins := map[string]string{"notepad": "notepad.exe", "calculator": "calc.exe"}
		b, ok := bins[app]
		if !ok {
			return "", fmt.Errorf("不支持自动打开的应用：%s", app)
		}
		if err := exec.Command(b).Start(); err != nil {
			return "", err
		}
		return "已打开 " + app, nil
	case "darwin":
		apps := map[string]string{"notepad": "TextEdit", "calculator": "Calculator"}
		t, ok := apps[app]
		if !ok {
			return "", fmt.Errorf("不支持自动打开的应用：%s", app)
		}
		if err := exec.Command("open", "-a", t).Start(); err != nil {
			return "", err
		}
		return "已打开 " + t, nil
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return "", errors.New("当前为无图形界面 SSH 会话，无法启动桌面应用")
		}
		bins := map[string]string{"notepad": "gedit", "calculator": "gnome-calculator"}
		b, ok := bins[app]
		if !ok {
			return "", fmt.Errorf("不支持自动打开的应用：%s", app)
		}
		if err := exec.Command(b).Start(); err != nil {
			return "", err
		}
		return "已打开 " + b, nil
	}
}

func focusWindow(query string) (string, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return "", errors.New("窗口名称不能为空")
	}
	switch runtime.GOOS {
	case "windows":
		escaped := strings.ReplaceAll(q, "'", "''")
		ps := fmt.Sprintf("$ws = New-Object -ComObject WScript.Shell; if ($ws.AppActivate('%s')) { 'OK' } else { exit 1 }", escaped)
		if err := exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", ps).Run(); err != nil {
			return "", fmt.Errorf("未找到匹配「%s」的可见窗口", q)
		}
		return "已切换到窗口：" + q, nil
	case "darwin":
		escaped := strings.ReplaceAll(q, `"`, `\"`)
		if err := exec.Command("osascript", "-e", fmt.Sprintf(`tell application "%s" to activate`, escaped)).Run(); err != nil {
			return "", fmt.Errorf("未能切换到应用「%s」", q)
		}
		return "已切换到应用：" + q, nil
	default:
		if os.Getenv("DISPLAY") == "" {
			return "", errors.New("当前无图形桌面 DISPLAY，无法切换窗口")
		}
		if err := exec.Command("wmctrl", "-a", q).Run(); err != nil {
			return "", fmt.Errorf("未找到匹配「%s」的窗口（需要 wmctrl）", q)
		}
		return "已切换到窗口：" + q, nil
	}
}

// ExecuteReflex runs a safe local colloquial intent in milliseconds (zero LLM round-trip).
func ExecuteReflex(intent ReflexIntent) (ReflexOutcome, error) {
	started := time.Now()
	eff := intent
	if eff.Kind == IntentRepeatLast {
		stateMu.Lock()
		prev := lastSafe
		stateMu.Unlock()
		if prev == nil {
			return ReflexOutcome{}, errors.New("暂无可重复的最近安全操作（例如翻页/缩放）。")
		}
		eff = *prev
	}
	remember := func(i ReflexIntent) {
		cp := i
		stateMu.Lock()
		lastSafe = &cp
		stateMu.Unlock()
	}

	var summary string
	var err error
	switch eff.Kind {
	case IntentPageDown:
		remember(eff)
		summary, err = sendKeyShortcut("page_down")
	case IntentPageUp:
		remember(eff)
		summary, err = sendKeyShortcut("page_up")
	case IntentZoomIn:
		remember(eff)
		summary, err = sendKeyShortcut("zoom_in")
	case IntentZoomOut:
		remember(eff)
		summary, err = sendKeyShortcut("zoom_out")
	case IntentShortcut:
		remember(eff)
		summary, err = sendKeyShortcut(eff.Arg)
	case IntentOpenApp:
		summary, err = openBenignApp(eff.Arg)
	case IntentFocusWindow:
		summary, err = focusWindow(eff.Arg)
	case IntentListWindows:
		wins := ListWindows()
		if len(wins) == 0 {
			summary = "未检测到可见图形桌面窗口（若在无头 SSH 中可忽略）。"
		} else {
			var sb strings.Builder
			for i, w := range wins {
				if i >= 12 {
					break
				}
				sb.WriteString(fmt.Sprintf("%d. [%s] %s\n", w.Index, w.Process, w.Title))
			}
			summary = strings.TrimRight(sb.String(), "\n")
		}
	case IntentInspectScreen:
		obs := ObserveScreen(false)
		chg := "画面无变化"
		if obs.FrameChanged {
			chg = "画面已更新"
		}
		summary = fmt.Sprintf("屏幕状态 [frame #%d · %s · %dms]\n%s", obs.FrameSeq, chg, obs.ElapsedMS, obs.UISummary)
	case IntentSaveNote:
		p, nerr := SaveLocalNote(eff.Arg)
		if nerr != nil {
			return ReflexOutcome{}, nerr
		}
		summary = fmt.Sprintf("已保存本地笔记到 %s：%s", p, eff.Arg)
	default:
		summary = "控制指令已处理"
	}
	if err != nil {
		return ReflexOutcome{}, err
	}
	return ReflexOutcome{
		Summary:   summary,
		ElapsedMS: int(time.Since(started).Milliseconds()),
		Executed:  true,
	}, nil
}

// RunToolAction executes a desktop_act tool call through Lyon's AutoSafe risk gate.
func RunToolAction(action, target string, confirmed bool) (map[string]any, error) {
	risk := ClassifyActionRisk(action, target)
	if risk == RiskBlocked {
		return nil, fmt.Errorf("安全门已拦截高危桌面操作：%s (%s)", action, target)
	}
	if risk == RiskConfirm && !confirmed {
		return map[string]any{
			"executed": false,
			"risk":     "confirm_required",
			"message":  fmt.Sprintf("操作 `%s` (`%s`) 涉及敏感/不可逆修改，请先向用户确认并传 confirmed=true。", action, target),
		}, nil
	}
	started := time.Now()
	var res string
	var err error
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "page_down", "scroll_down":
		res, err = sendKeyShortcut("page_down")
	case "page_up", "scroll_up":
		res, err = sendKeyShortcut("page_up")
	case "zoom_in":
		res, err = sendKeyShortcut("zoom_in")
	case "zoom_out":
		res, err = sendKeyShortcut("zoom_out")
	case "reload", "next_tab", "prev_tab", "back", "find":
		res, err = sendKeyShortcut(strings.ToLower(strings.TrimSpace(action)))
	case "open_app":
		res, err = openBenignApp(target)
	case "focus":
		res, err = focusWindow(target)
	case "save_note":
		var p string
		p, err = SaveLocalNote(target)
		if err == nil {
			res = "已保存笔记到 " + p
		}
	default:
		return nil, fmt.Errorf("不支持的桌面动作：%s", action)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"executed":   true,
		"risk":       string(risk),
		"elapsed_ms": int(time.Since(started).Milliseconds()),
		"result":     res,
	}, nil
}
