package ui

import (
	"context"
	"encoding/base64"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func safeClipboard(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for i, r := range s {
		if unicode.IsControl(r) && r != '\n' && r != '\t' && !(r == '\r' && i+1 < len(s) && s[i+1] == '\n') {
			return false
		}
	}
	return true
}
func nativeClipboard(s string) bool {
	var cmds [][]string
	switch runtime.GOOS {
	case "darwin":
		cmds = [][]string{{"/usr/bin/pbcopy"}}
	case "windows":
		root := os.Getenv("SystemRoot")
		if !filepath.IsAbs(root) {
			return false
		}
		cmds = [][]string{{filepath.Join(root, `System32\WindowsPowerShell\v1.0\powershell.exe`), "-NoProfile", "-NonInteractive", "-STA", "-Command", `[Console]::InputEncoding=[Text.UTF8Encoding]::new($false);Add-Type -AssemblyName System.Windows.Forms;[Windows.Forms.Clipboard]::SetText([Console]::In.ReadToEnd())`}}
	case "linux":
		if os.Getenv("WAYLAND_DISPLAY") != "" {
			cmds = append(cmds, []string{"wl-copy"})
		}
		if os.Getenv("DISPLAY") != "" {
			cmds = append(cmds, []string{"xclip", "-selection", "clipboard"}, []string{"xsel", "--clipboard", "--input"})
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, args := range cmds {
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		cmd.Stdin = strings.NewReader(s)
		cmd.WaitDelay = 200 * time.Millisecond
		if cmd.Run() == nil {
			return true
		}
	}
	return false
}
func sendOSC(w io.Writer, s string) bool {
	if len(s) > 74000 {
		return false
	}
	msg := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(s)) + "\a"
	n, err := io.WriteString(w, msg)
	return err == nil && n == len(msg)
}
func (t *Terminal) CopyClipboard(s string) string {
	if !safeClipboard(s) {
		return "copy_unsafe"
	}
	if !t.TTY() || !IsTTY(t.outFD) {
		return "copy_failed"
	}
	remote := os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" || os.Getenv("SSH_CLIENT") != ""
	mode := strings.ToLower(os.Getenv("LYON_CLIPBOARD"))
	if mode == "" {
		mode = "auto"
	}
	if !remote && (mode == "auto" || mode == "native") && nativeClipboard(s) {
		return "copy_ok"
	}
	if (mode == "auto" || mode == "osc52") && os.Getenv("TMUX") == "" && os.Getenv("STY") == "" && os.Getenv("TERM") != "dumb" {
		if len(s) > 74000 {
			return "copy_too_large"
		}
		t.writeMu.Lock()
		ok := sendOSC(t.out, s)
		t.writeMu.Unlock()
		if ok {
			return "copy_sent"
		}
	}
	return "copy_failed"
}
