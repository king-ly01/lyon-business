package ui

import (
	"fmt"
	"io"
	"os"
	"strings"
)

var (
	errorBadge = [5]int{220, 38, 38, 203, 31}
	errorText  = [5]int{239, 68, 68, 203, 31}
	errorRail  = [5]int{185, 72, 84, 167, 31}
)

// RenderError formats a terminal diagnostic without a trailing newline.
func RenderError(message string, width int, color bool) string {
	message = strings.TrimSuffix(NormalizePastedText(message), "\n")
	prefix := styledTint("✗", errorBadge, color, "1;", "1;") + " "
	rail := "\n" + tint("  │ ", errorRail, color)
	var b strings.Builder
	for _, line := range wrapText(message, width-4) {
		b.WriteString(prefix)
		b.WriteString(tint(line, errorText, color))
		prefix = rail
	}
	return b.String()
}

// ErrorWriter styles complete diagnostics (e.g. flag parser messages) on a
// terminal. Leave redirected output untouched, including line boundaries.
func ErrorWriter(w io.Writer) io.Writer {
	if f, ok := w.(*os.File); ok && IsTTY(f.Fd()) {
		return errorWriter{f}
	}
	return w
}

type errorWriter struct{ file *os.File }

func (w errorWriter) Write(p []byte) (int, error) {
	fd := w.file.Fd()
	cols, _ := TermSize(fd)
	message := strings.TrimPrefix(string(p), "error: ")
	text := RenderError(message, cols-1, ColorEnabled(fd))
	if strings.HasSuffix(message, "\n") {
		text += "\n"
	}
	if _, err := io.WriteString(w.file, text); err != nil {
		return 0, err
	}
	return len(p), nil
}

func PrintError(w io.Writer, message string) {
	fmt.Fprintln(ErrorWriter(w), message)
}
