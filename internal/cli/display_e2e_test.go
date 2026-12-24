//go:build linux

package cli

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/ui"
	"golang.org/x/sys/unix"
)

// Run the normal CLI entry point with real tty file descriptors in a child.
func TestDisplayPTY(t *testing.T) {
	if os.Getenv("LYON_TEST_DISPLAY_CHILD") == "yes" {
		os.Exit(Main(nil))
	}
	for _, cols := range []int{112, 42} {
		t.Run(fmt.Sprint(cols), func(t *testing.T) {
			ws, _, _ := setupEnv(t, "en")
			if err := os.WriteFile(ws+"/note.txt", []byte("permission denied: incomplete check"), 0600); err != nil {
				t.Fatal(err)
			}
			tools := []model.ToolCall{toolCall("a", "read_file", `{"path":"note.txt"}`), toolCall("b", "list_dir", `{"path":"."}`)}
			parts := []string{"# First reply\n\n", "| Col | Value |\n|---|---|\n| `a|b` | 中文 |\n\n", "```go\n\tprintln(42)\n```\n\n", "> [!NOTE]\n> Important\n\n[note](file:///tmp/note.txt)\n\n"}
			for i := range 60 {
				parts = append(parts, fmt.Sprintf("Row%02d %s end%02d\n\n", i, strings.Repeat("alpha ", 15), i))
			}
			parts = append(parts, "FINISHED")
			srv := newCLIChatServer(t, sseHandler("", "", tools), func(w http.ResponseWriter, _ *http.Request) { writeSSEStream(w, nil, parts, nil, nil) }, sseHandler("", "", tools), sseHandler("EXPANDED", "", nil))
			configureProfile(t, srv.URL(), "gpt-4o")
			master := startDisplayPTY(t, ws, "TestDisplayPTY", cols)
			fd := int(master.Fd())
			var transcript strings.Builder
			defer func() {
				if dir := os.Getenv("LYON_TEST_CAPTURE"); dir != "" {
					os.WriteFile(fmt.Sprintf("%s/%d.ansi", dir, cols), []byte(transcript.String()), 0600)
				}
			}()
			send := func(input, until string) string {
				t.Helper()
				start := transcript.Len()
				if _, err := master.WriteString(input); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(8 * time.Second)
				buf := make([]byte, 16384)
				for time.Now().Before(deadline) {
					data := transcript.String()[start:]
					done := strings.Contains(ui.StripANSI(data), until)
					timeout := 200
					if done {
						timeout = 60
					}
					ready, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, timeout)
					if err == unix.EINTR {
						continue
					}
					if err != nil {
						t.Fatal(err)
					}
					if ready == 0 {
						if done {
							return data
						}
						continue
					}
					n, err := master.Read(buf)
					if err != nil {
						break
					}
					transcript.Write(buf[:n])
				}
				data := transcript.String()[start:]
				t.Fatalf("waiting for %q: %q", until, data[max(0, len(data)-750):])
				return ""
			}
			send("", "› ")
			for _, q := range []struct{ query, name string }{{"/auto", "/permissions mode autosafe"}, {"/verb", "/verbose"}, {"/mcp", "/mcps"}, {"/mod", "/mode"}} {
				raw := send(q.query, "["+q.name+"]")
				col := ui.DisplayWidth("› " + q.query)
				relCursor := fmt.Sprintf("\r\x1b[%dC", col)
				pinnedCursor := fmt.Sprintf("\x1b[31;%dH\x1b[?2026l", col+1)
				if (!strings.HasSuffix(raw, relCursor) && !strings.HasSuffix(raw, pinnedCursor)) || !strings.Contains(ui.StripANSI(raw), "› "+q.query) {
					t.Errorf("prompt %q", raw)
				}
				send(strings.Repeat("\x7f", len(q.query)), "› ")
			}
			raw := send("inspect\r", "FINISHED")
			for _, key := range []string{"First reply", "a|b", "中文", "println(42)", "Important", "\x1b]8;;file:///tmp/note.txt", "Checks completed: 2", "1 partial", "\x1b[38;5;222m!"} {
				if !strings.Contains(raw, key) && !strings.Contains(ui.StripANSI(raw), key) {
					t.Errorf("missing %q", key)
				}
			}
			plain := ui.StripANSI(raw)
			start, end := strings.Index(plain, "Checks completed"), strings.Index(plain, "FINISHED")
			if start < 0 || end < start {
				t.Fatal("missing stream bounds")
			}
			answer := plain[start : end+len("FINISHED")]
			for _, line := range strings.Split(strings.ReplaceAll(answer, "\r", ""), "\n") {
				if strings.TrimRight(line, " \t") != line || strings.Contains(line, "\t") {
					t.Fatalf("invalid display row %q", line)
				}
			}
			if !strings.Contains(answer, "  println(42)") || strings.Contains(answer, "read_file") {
				t.Fatalf("indentation or tool collapse")
			}
			got := strings.Join(strings.Fields(answer[strings.Index(answer, "Row00"):]), "")
			want := strings.Join(strings.Fields(strings.Join(parts[4:], "")), "")
			if got != want {
				t.Errorf("reply mismatch: %d / %d", len(got), len(want))
			}
			send("/verbose\r", "Tool details expanded")
			details := send("again\r", "EXPANDED")
			plainDetails := ui.StripANSI(details)
			for _, line := range strings.Split(strings.ReplaceAll(plainDetails, "\r", ""), "\n") {
				if strings.Contains(line, "read_file") && strings.TrimRight(line, " \t") != line {
					t.Errorf("verbose trailing space: %q", line)
				}
			}
			if !strings.Contains(strings.Join(strings.Fields(plainDetails), ""), "permissiondenied:incompletecheck") || !strings.Contains(details, "read_file") || !strings.Contains(details, "list_dir") {
				t.Errorf("no details: %q", details)
			}
		})
	}
}

func startDisplayPTY(t *testing.T, ws, test string, cols int) *os.File {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { master.Close() })
	fd := int(master.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slave.Close() })
	if err := unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(cols), Row: 32}); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^"+test+"$")
	cmd.Dir = ws
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.Env = append(os.Environ(), "LYON_TEST_DISPLAY_CHILD=yes", "TERM=xterm-256color", "COLORTERM=")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	slave.Close()
	return master
}
