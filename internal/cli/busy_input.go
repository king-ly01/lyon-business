package cli

import (
	"context"
	"strings"
	"time"

	"github.com/king-ly01/lyon-business/internal/ui"
)

// busyInputPoll is how long the busy key reader waits for a key before it
// lets an approval or question waiting for the same input take it.
const busyInputPoll = 100 * time.Millisecond

// busyCommand reports whether a typed line acts while a turn is still running.
func busyCommand(line string) bool {
	fields := strings.Fields(line)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return false
	}
	switch normalizeCommandName(fields[0]) {
	case "/new", "/resume", "/sessions", "/fork", "/model", "/models":
		return true
	}
	return false
}

// watchBusyInput reads keys while a local turn runs so /new, /resume, /fork and
// /model act without waiting for the turn to end.
//
// The turn runs on its own goroutine but the interactive loop only resumes
// once it ends or is parked, so the typed command runs right here. This reader
// is the single owner of the terminal's input while the turn runs: it holds
// the input only between keys, a tool approval or question in the turn takes
// it for as long as it prompts, and the dispatched command holds it for as
// long as it reads. Text that is not one of those commands is returned by the
// stop function, to be typed into the next prompt as if just entered. stop
// waits for the reader and for any command it dispatched, so nothing it
// started outlives the turn's bookkeeping.
func (a *app) watchBusyInput(ctx context.Context, cancelTurn func()) (stop func() string) {
	t := a.term
	if t == nil || !a.fgLoopActive.Load() || !t.CanReadKeys() {
		return func() string { return "" }
	}
	// A fullscreen dock shows the draft in its input row; an inline terminal
	// has no spare row, so keys are echoed as they come instead.
	inline := !t.FullScreen()
	echo := func(text string) {
		if inline {
			_ = t.Echo(text)
		}
	}
	restore := t.HoldRaw()
	watchCtx, cancelWatch := context.WithCancel(ctx)
	done := make(chan struct{})
	var typed string
	go func() {
		defer close(done)
		defer restore()
		var line []rune
		var completed []string
		for {
			a.keysMu.Lock()
			if watchCtx.Err() != nil {
				a.keysMu.Unlock()
				typed = joinTyped(completed, line)
				return
			}
			ke, err, _ := t.ReadKeyContextWait(watchCtx, busyInputPoll)
			a.keysMu.Unlock()
			if err != nil {
				typed = joinTyped(completed, line)
				return
			}
			board := a.currentBoard()
			if board.key(ke) {
				board.draw(t, false)
				continue
			}
			switch ke.Kind {
			case ui.KeyCtrlC:
				t.ShowBusyInput("")
				echo("\r\n")
				cancelTurn()
				typed = joinTyped(completed, line)
				return
			case ui.KeyEsc:
				line = nil
			case ui.KeyEnter:
				text := string(line)
				line = nil
				t.ShowBusyInput("")
				if strings.TrimSpace(text) == "/agents" && board.key(ui.KeyEvent{Kind: ui.KeyCtrlA}) {
					board.draw(t, false)
					continue
				}
				if busyCommand(text) {
					if watchCtx.Err() != nil {
						typed = joinTyped(completed, []rune(text))
						return
					}
					echo("\r\n")
					// The command owns the input for as long as it reads, so
					// an approval or question in the turn waits for it.
					a.keysMu.Lock()
					if watchCtx.Err() == nil {
						a.handleSlashCommand(text)
					}
					a.keysMu.Unlock()
					if watchCtx.Err() != nil {
						return
					}
					continue
				}
				echo(text + "\r\n")
				completed = append(completed, text)
				continue
			case ui.KeyBackspace:
				if len(line) > 0 {
					line = line[:len(line)-1]
					echo("\b \b")
				}
			case ui.KeyCtrlU:
				line = nil
			case ui.KeyRune:
				if ke.Rune != 0 {
					line = append(line, ke.Rune)
					echo(string(ke.Rune))
				}
			case ui.KeySpace:
				line = append(line, ' ')
				echo(" ")
			case ui.KeyPaste:
				ins := []rune(pasteSingleLine(ke.Text))
				line = append(line, ins...)
				echo(string(ins))
			default:
				continue
			}
			t.ShowBusyInput(string(line))
		}
	}()
	return func() string {
		cancelWatch()
		<-done
		t.ShowBusyInput("")
		return typed
	}
}

// joinTyped keeps what the user typed for the next prompt: every completed
// line followed by the line still being typed.
func joinTyped(completed []string, partial []rune) string {
	var b strings.Builder
	for _, line := range completed {
		b.WriteString(line)
		b.WriteByte('\r')
	}
	b.WriteString(string(partial))
	return b.String()
}

func pasteSingleLine(text string) string {
	return strings.Join(strings.FieldsFunc(text, func(r rune) bool {
		return r == '\n' || r == '\r'
	}), " ")
}
