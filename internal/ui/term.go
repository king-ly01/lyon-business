package ui

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"

	"time"
	"unicode"
	"unicode/utf8"
)

// ColorEnabled reports whether ANSI color should be emitted on outFD.
func ColorEnabled(outFD uintptr) bool {
	if _, off := os.LookupEnv("NO_COLOR"); off {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb") {
		return false
	}
	return IsTTY(outFD)
}

type KeyKind int

const (
	KeyUnknown KeyKind = iota
	KeyRune
	KeySpace
	KeyEnter
	KeyTab
	KeyBackspace
	KeyDelete
	KeyEsc
	KeyCtrlC
	KeyCtrlD
	KeyCtrlA
	KeyCtrlE
	KeyCtrlU
	KeyCtrlW
	KeyUp
	KeyDown
	KeyLeft
	KeyRight
	KeyHome
	KeyEnd
	KeyPageUp
	KeyPageDown
	KeyScrollUp
	KeyScrollDown
	KeyMouseDown
	KeyMouseDrag
	KeyMouseUp
	KeyPaste
)

const maxBracketedPasteBytes = 1 << 20

type KeyEvent struct {
	Kind KeyKind
	Rune rune
	Text string
	Col  int
	Row  int
}

type readChunk struct {
	data []byte
	err  error
}

type keyDecoder struct {
	mu         sync.Mutex
	in         io.Reader
	pollFD     uintptr
	usePoll    bool
	startOnce  sync.Once
	chunks     chan readChunk
	pending    []byte
	pendingErr error
	closed     bool
}

func newKeyDecoder(in io.Reader) *keyDecoder {
	if in == nil {
		in = strings.NewReader("")
	}
	return &keyDecoder{in: in, pollFD: ^uintptr(0), chunks: make(chan readChunk, 8)}
}

func newFDKeyDecoder(in io.Reader, fd uintptr) *keyDecoder {
	d := newKeyDecoder(in)
	d.pollFD = fd
	d.usePoll = true
	return d
}

func (d *keyDecoder) start() {
	d.startOnce.Do(func() {
		go func() {
			buf := make([]byte, 128)
			for {
				n, err := d.in.Read(buf)
				if n > 0 {
					cp := make([]byte, n)
					copy(cp, buf[:n])
					d.chunks <- readChunk{data: cp}
				}
				if err != nil {
					d.chunks <- readChunk{err: err}
					close(d.chunks)
					return
				}
			}
		}()
	})
}

func (d *keyDecoder) readByte(timeout time.Duration, useTimeout bool) (byte, bool, error) {
	return d.readByteContext(context.Background(), timeout, useTimeout)
}

func (d *keyDecoder) readByteContext(ctx context.Context, timeout time.Duration, useTimeout bool) (byte, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if d.usePoll {
		return d.readBytePollContext(ctx, timeout, useTimeout)
	}
	d.start()
	for {
		if len(d.pending) > 0 {
			b := d.pending[0]
			d.pending = d.pending[1:]
			return b, true, nil
		}
		if d.pendingErr != nil {
			err := d.pendingErr
			d.pendingErr = nil
			if errors.Is(err, io.EOF) {
				d.closed = true
			}
			return 0, false, err
		}
		if d.closed {
			return 0, false, io.EOF
		}
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		var chunk readChunk
		var ok bool
		if useTimeout {
			timer := time.NewTimer(timeout)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return 0, false, ctx.Err()
			case chunk, ok = <-d.chunks:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
			case <-timer.C:
				return 0, false, nil
			}
		} else {
			select {
			case <-ctx.Done():
				return 0, false, ctx.Err()
			case chunk, ok = <-d.chunks:
			}
		}
		if !ok {
			d.closed = true
			return 0, false, io.EOF
		}
		if len(chunk.data) > 0 {
			d.pending = append(d.pending, chunk.data...)
		}
		if chunk.err != nil {
			d.pendingErr = chunk.err
		}
	}
}

func (d *keyDecoder) readBytePollContext(ctx context.Context, timeout time.Duration, useTimeout bool) (byte, bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		if len(d.pending) > 0 {
			b := d.pending[0]
			d.pending = d.pending[1:]
			return b, true, nil
		}
		if d.pendingErr != nil {
			err := d.pendingErr
			d.pendingErr = nil
			if errors.Is(err, io.EOF) {
				d.closed = true
			}
			return 0, false, err
		}
		if d.closed {
			return 0, false, io.EOF
		}
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		if useTimeout || ctx.Done() != nil {
			waitFor := 40 * time.Millisecond
			if useTimeout {
				rem := time.Until(deadline)
				if rem <= 0 {
					return 0, false, nil
				}
				if rem < waitFor || ctx.Done() == nil {
					waitFor = rem
				}
			}
			ready, err := waitReadableFD(d.pollFD, waitFor)
			if err != nil {
				return 0, false, err
			}
			if !ready {
				if err := ctx.Err(); err != nil {
					return 0, false, err
				}
				if useTimeout && time.Until(deadline) <= 0 {
					return 0, false, nil
				}
				continue
			}
		}
		var buf [64]byte
		n, err := d.in.Read(buf[:])
		if n > 0 {
			d.pending = append(d.pending, buf[:n]...)
		}
		if err != nil {
			d.pendingErr = err
			if n == 0 {
				continue
			}
		}
		if len(d.pending) > 0 {
			b := d.pending[0]
			d.pending = d.pending[1:]
			return b, true, nil
		}
	}
}

func (d *keyDecoder) unreadByte(b byte) {
	d.pending = append([]byte{b}, d.pending...)
}

func (d *keyDecoder) readKey() (KeyEvent, error) {
	return d.readKeyContext(context.Background())
}

func (d *keyDecoder) readKeyContext(ctx context.Context) (KeyEvent, error) {
	ke, _, err := d.readKeyWaitContext(ctx, 0)
	return ke, err
}

// readKeyWaitContext reads one key, waiting at most timeout for its first byte
// when timeout is positive. A wait that ran out reports no key and consumed
// nothing, so the caller may look at something else and read again; the bytes
// after a first one keep the decoder's own short timeouts.
func (d *keyDecoder) readKeyWaitContext(ctx context.Context, timeout time.Duration) (KeyEvent, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	b, ok, err := d.readByteContext(ctx, timeout, timeout > 0)
	if err != nil {
		return KeyEvent{}, false, err
	}
	if !ok {
		if timeout > 0 {
			return KeyEvent{}, true, nil
		}
		return KeyEvent{}, false, io.EOF
	}
	ke, err := d.decodeKey(b)
	return ke, false, err
}

// decodeKey decodes the key that begins with b, reading the rest of a longer
// sequence with short timeouts so a lone escape or a cut sequence still ends.
func (d *keyDecoder) decodeKey(b byte) (KeyEvent, error) {
	switch b {
	case 0x03:
		return KeyEvent{Kind: KeyCtrlC}, nil
	case 0x04:
		return KeyEvent{Kind: KeyCtrlD}, nil
	case 0x01:
		return KeyEvent{Kind: KeyCtrlA}, nil
	case 0x05:
		return KeyEvent{Kind: KeyCtrlE}, nil
	case 0x15:
		return KeyEvent{Kind: KeyCtrlU}, nil
	case 0x17:
		return KeyEvent{Kind: KeyCtrlW}, nil
	case '\r', '\n':
		return KeyEvent{Kind: KeyEnter}, nil
	case '\t':
		return KeyEvent{Kind: KeyTab}, nil
	case 0x7f, 0x08:
		return KeyEvent{Kind: KeyBackspace}, nil
	case ' ':
		return KeyEvent{Kind: KeySpace, Rune: ' '}, nil
	case 0x1b:
		return d.readEscape(), nil
	}
	if b < 0x20 {
		return KeyEvent{Kind: KeyUnknown}, nil
	}
	if b < 0x80 {
		return KeyEvent{Kind: KeyRune, Rune: rune(b)}, nil
	}

	// UTF-8 multi-byte rune.
	need := 0
	switch {
	case b&0xE0 == 0xC0:
		need = 2
	case b&0xF0 == 0xE0:
		need = 3
	case b&0xF8 == 0xF0:
		need = 4
	default:
		return KeyEvent{Kind: KeyRune, Rune: utf8.RuneError}, nil
	}
	seq := make([]byte, 1, need)
	seq[0] = b
	for len(seq) < need {
		nb, got, err := d.readByte(100*time.Millisecond, true)
		if err != nil || !got {
			return KeyEvent{Kind: KeyRune, Rune: utf8.RuneError}, nil
		}
		if nb&0xC0 != 0x80 {
			d.unreadByte(nb)
			return KeyEvent{Kind: KeyRune, Rune: utf8.RuneError}, nil
		}
		seq = append(seq, nb)
	}
	r, size := utf8.DecodeRune(seq)
	if r == utf8.RuneError && size == 1 {
		// Invalid leading sequence; consume just the first byte already read.
		return KeyEvent{Kind: KeyRune, Rune: utf8.RuneError}, nil
	}
	return KeyEvent{Kind: KeyRune, Rune: r}, nil
}

func (d *keyDecoder) readEscape() KeyEvent {
	b, ok, err := d.readByte(30*time.Millisecond, true)
	if err != nil || !ok {
		return KeyEvent{Kind: KeyEsc}
	}
	switch b {
	case '[':
		var params []byte
		for {
			fb, got, rerr := d.readByte(30*time.Millisecond, true)
			if rerr != nil || !got {
				return KeyEvent{Kind: KeyUnknown}
			}
			if fb >= 0x40 && fb <= 0x7E {
				event := csiKeyEvent(string(params), fb)
				if event.Kind == KeyPaste {
					event.Text = d.readBracketedPaste()
				}
				return event
			}
			params = append(params, fb)
			if len(params) > 32 {
				for {
					more, mok, merr := d.readByte(30*time.Millisecond, true)
					if merr != nil || !mok {
						return KeyEvent{Kind: KeyUnknown}
					}
					if more >= 0x40 && more <= 0x7E {
						return KeyEvent{Kind: KeyUnknown}
					}
				}
			}
		}
	case 'O':
		fb, got, rerr := d.readByte(30*time.Millisecond, true)
		if rerr != nil || !got {
			return KeyEvent{Kind: KeyUnknown}
		}
		switch fb {
		case 'A':
			return KeyEvent{Kind: KeyUp}
		case 'B':
			return KeyEvent{Kind: KeyDown}
		case 'C':
			return KeyEvent{Kind: KeyRight}
		case 'D':
			return KeyEvent{Kind: KeyLeft}
		case 'H':
			return KeyEvent{Kind: KeyHome}
		case 'F':
			return KeyEvent{Kind: KeyEnd}
		default:
			return KeyEvent{Kind: KeyUnknown}
		}
	default:
		// ESC followed by an unrelated byte: report Esc and keep the byte.
		d.unreadByte(b)
		return KeyEvent{Kind: KeyEsc}
	}
}

func (d *keyDecoder) readBracketedPaste() string {
	const end = "\x1b[201~"
	var text strings.Builder
	matched := 0
	for {
		b, ok, err := d.readByte(100*time.Millisecond, true)
		if err != nil || !ok {
			text.WriteString(end[:min(matched, maxBracketedPasteBytes-text.Len())])
			break
		}
		if matched > 0 && b != end[matched] {
			text.WriteString(end[:min(matched, maxBracketedPasteBytes-text.Len())])
			matched = 0
		}
		if b == end[matched] {
			matched++
			if matched == len(end) {
				break
			}
		} else if text.Len() < maxBracketedPasteBytes {
			text.WriteByte(b)
		}
	}
	return text.String()
}

func parsePositiveInt(s string) (int, error) {
	if s == "" {
		return 0, io.ErrUnexpectedEOF
	}
	v := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, io.ErrUnexpectedEOF
		}
		v = v*10 + int(c-'0')
	}
	return v, nil
}

func csiKeyEvent(params string, final byte) KeyEvent {
	if len(params) > 0 && params[0] == '<' {
		// SGR mouse (\x1b[<button;col;row M/m): support wheel + left-button drag selection.
		parts := strings.Split(params[1:], ";")
		button := ""
		if len(parts) >= 1 {
			button = parts[0]
		}
		col, row := 0, 0
		if len(parts) >= 3 {
			if c, err := parsePositiveInt(parts[1]); err == nil && c > 0 {
				col = c - 1
			}
			if r, err := parsePositiveInt(parts[2]); err == nil && r > 0 {
				row = r - 1
			}
		}
		if final == 'M' {
			switch button {
			case "64":
				return KeyEvent{Kind: KeyScrollUp, Col: col, Row: row}
			case "65":
				return KeyEvent{Kind: KeyScrollDown, Col: col, Row: row}
			case "0":
				return KeyEvent{Kind: KeyMouseDown, Col: col, Row: row}
			case "32":
				return KeyEvent{Kind: KeyMouseDrag, Col: col, Row: row}
			}
		} else if final == 'm' && button == "0" {
			return KeyEvent{Kind: KeyMouseUp, Col: col, Row: row}
		}
		return KeyEvent{Kind: KeyUnknown}
	}
	switch final {
	case 'A':
		return KeyEvent{Kind: KeyUp}
	case 'B':
		return KeyEvent{Kind: KeyDown}
	case 'C':
		return KeyEvent{Kind: KeyRight}
	case 'D':
		return KeyEvent{Kind: KeyLeft}
	case 'H':
		return KeyEvent{Kind: KeyHome}
	case 'F':
		return KeyEvent{Kind: KeyEnd}
	case '~':
		if params == "200" {
			return KeyEvent{Kind: KeyPaste}
		}
		base := params
		if idx := strings.IndexByte(params, ';'); idx >= 0 {
			base = params[:idx]
		}
		switch base {
		case "1", "7":
			return KeyEvent{Kind: KeyHome}
		case "4", "8":
			return KeyEvent{Kind: KeyEnd}
		case "3":
			return KeyEvent{Kind: KeyDelete}
		case "5":
			return KeyEvent{Kind: KeyPageUp}
		case "6":
			return KeyEvent{Kind: KeyPageDown}
		}
	}
	return KeyEvent{Kind: KeyUnknown}
}

// RuneWidth returns the number of terminal columns occupied by r.
func RuneWidth(r rune) int {
	if r == 0 {
		return 0
	}
	if unicode.IsControl(r) {
		return 0
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if r == '\u200d' || (r >= 0xfe00 && r <= 0xfe0f) {
		return 0
	}
	if isWideRune(r) {
		return 2
	}
	return 1
}

func isWideRune(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115F:
		return true
	case r == 0x2329 || r == 0x232A:
		return true
	case r >= 0x2E80 && r <= 0x303E:
		return true
	case r >= 0x3041 && r <= 0x33FF:
		return true
	case r >= 0x3400 && r <= 0x4DBF:
		return true
	case r >= 0x4E00 && r <= 0x9FFF:
		return true
	case r >= 0xA000 && r <= 0xA4CF:
		return true
	case r >= 0xA960 && r <= 0xA97F:
		return true
	case r >= 0xAC00 && r <= 0xD7A3:
		return true
	case r >= 0xF900 && r <= 0xFAFF:
		return true
	case r >= 0xFE10 && r <= 0xFE19:
		return true
	case r >= 0xFE30 && r <= 0xFE6F:
		return true
	case r >= 0xFF00 && r <= 0xFF60:
		return true
	case r >= 0xFFE0 && r <= 0xFFE6:
		return true
	case r >= 0x1F300 && r <= 0x1F6FF:
		return true
	case r >= 0x1F900 && r <= 0x1F9FF:
		return true
	case r >= 0x1FA70 && r <= 0x1FAFF:
		return true
	case r >= 0x20000 && r <= 0x3FFFD:
		return true
	}
	return false
}

// StripANSI removes ANSI escape sequences from s.
func StripANSI(s string) string {
	if !strings.ContainsRune(s, 0x1b) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != 0x1b {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 >= len(s) {
			break
		}
		switch s[i+1] {
		case '[':
			i += 2
			for i < len(s) {
				c := s[i]
				i++
				if c >= 0x40 && c <= 0x7E {
					break
				}
			}
		case ']':
			i += 2
			for i < len(s) {
				if s[i] == 0x07 {
					i++
					break
				}
				if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
					i += 2
					break
				}
				i++
			}
		default:
			i += 2
			if s[i-1] >= 0x20 && s[i-1] <= 0x2F && i < len(s) {
				i++
			}
		}
	}
	return b.String()
}

// NormalizePastedText removes terminal controls and normalizes line endings.
func NormalizePastedText(s string) string {
	s = strings.ReplaceAll(StripANSI(s), "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if r == '\r' {
			return '\n'
		}
		if r != '\t' && r != '\n' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// DisplayWidth returns the visible terminal column width of s, ignoring ANSI escapes.
func DisplayWidth(s string) int {
	plain := StripANSI(s)
	w := 0
	for _, r := range plain {
		w += RuneWidth(r)
	}
	return w
}

func truncateWidth(s string, maxWidth int) string {
	if maxWidth <= 0 {
		return ""
	}
	plain := StripANSI(s)
	if DisplayWidth(plain) <= maxWidth {
		if strings.ContainsRune(s, 0x1b) {
			return s
		}
		return plain
	}
	if maxWidth == 1 {
		return "…"
	}
	target := maxWidth - 1
	var b strings.Builder
	w := 0
	for _, r := range plain {
		rw := RuneWidth(r)
		if w+rw > target {
			break
		}
		b.WriteRune(r)
		w += rw
	}
	b.WriteRune('…')
	return b.String()
}

// Terminal wraps input/output streams and optional TTY file descriptors.
type Terminal struct {
	density, theme string
	statusLeft     string
	taskProgress   string
	statusReady    string
	screenRows     int
	transcript     *transcript
	in             io.Reader
	out            io.Writer
	inFD           uintptr
	outFD          uintptr
	tty            bool
	realFD         bool
	cols           int
	rows           int
	color          bool
	dec            *keyDecoder
	buf            *bufio.Reader
	writeMu        sync.Mutex
	classic        bool
	dockHeight     int
	stateMu        sync.Mutex
	setTTYMu       sync.Mutex
	rawMu          sync.Mutex
	rawDepth       int
	rawState       *RawTerminal
	resizeHook     func()
	// now is the time source for the approval grace window; nil means real time.
	now func() time.Time
}

// clock returns the Terminal's time source. A Terminal built without one tells
// real time; tests supply their own to place keys before or after a grace window.
func (t *Terminal) clock() func() time.Time {
	if t.now != nil {
		return t.now
	}
	return time.Now
}

func NewTerminal(in io.Reader, out io.Writer, inFD, outFD uintptr) *Terminal {
	if in == nil {
		in = strings.NewReader("")
	}
	if out == nil {
		out = io.Discard
	}
	cols, rows := TermSize(outFD)
	tty := IsTTY(inFD)
	realFD := false
	if f, ok := in.(*os.File); ok && f.Fd() == inFD && tty {
		realFD = true
	}
	t := &Terminal{
		in:     in,
		out:    out,
		inFD:   inFD,
		outFD:  outFD,
		tty:    tty,
		realFD: realFD,
		cols:   cols,
		rows:   rows,
		color:  ColorEnabled(outFD),
	}
	if realFD {
		t.dec = newFDKeyDecoder(in, inFD)
	} else {
		t.dec = newKeyDecoder(in)
	}
	return t
}

func NewStdTerminal() *Terminal {
	return NewTerminal(os.Stdin, os.Stdout, os.Stdin.Fd(), os.Stdout.Fd())
}

func NewTestTerminal(in io.Reader, out io.Writer, cols, rows int, color bool) *Terminal {
	if in == nil {
		in = strings.NewReader("")
	}
	if out == nil {
		out = io.Discard
	}
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	t := &Terminal{
		in:     in,
		out:    out,
		inFD:   ^uintptr(0),
		outFD:  ^uintptr(0),
		tty:    true,
		realFD: false,
		cols:   cols,
		rows:   rows,
		color:  color,
	}
	t.dec = newKeyDecoder(in)
	return t
}

func (t *Terminal) SetTTY(v bool) {
	t.setTTYMu.Lock()
	t.tty = v
	t.setTTYMu.Unlock()
}

func (t *Terminal) TTY() bool {
	t.setTTYMu.Lock()
	defer t.setTTYMu.Unlock()
	return t.tty
}

// FullScreen requires a real terminal on both ends, independently of NO_COLOR.
func (t *Terminal) FullScreen() bool {
	if !t.realFD || !t.TTY() || !IsTTY(t.outFD) || strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb") {
		return false
	}
	density, _ := t.Display()
	return density != "plain"
}

// SetStatus supplies the two ends of the dock's status line.
func (t *Terminal) SetStatus(left, ready string) {
	t.stateMu.Lock()
	t.statusLeft, t.statusReady = left, ready
	t.stateMu.Unlock()
}

func (t *Terminal) Color() bool {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	return t.color && t.density != "plain"
}

func (t *Terminal) Size() (cols, rows int) {
	t.stateMu.Lock()
	outFD := t.outFD
	realFD := t.realFD
	cols = t.cols
	rows = t.rows
	t.stateMu.Unlock()
	if realFD && outFD != ^uintptr(0) && IsTTY(outFD) {
		return TermSize(outFD)
	}
	if cols <= 0 {
		return 80, 24
	}
	if rows <= 0 {
		return cols, 24
	}
	return cols, rows
}

func (t *Terminal) isInteractive() bool {
	return t.TTY()
}

func (t *Terminal) beginInteractive() func() {
	if !t.realFD {
		return func() {}
	}
	t.rawMu.Lock()
	defer t.rawMu.Unlock()
	if t.rawDepth == 0 {
		rt, err := MakeRaw(t.inFD)
		if err != nil {
			return func() {}
		}
		t.rawState = rt
	}
	t.rawDepth++
	var once sync.Once
	return func() {
		once.Do(func() {
			t.rawMu.Lock()
			defer t.rawMu.Unlock()
			t.rawDepth--
			if t.rawDepth <= 0 {
				t.rawDepth = 0
				if t.rawState != nil {
					t.rawState.Restore()
					t.rawState = nil
				}
			}
		})
	}
}

func (t *Terminal) writeString(s string) error {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	_, err := io.WriteString(t.out, s)
	return err
}

func (t *Terminal) ReadKey() (KeyEvent, error) {
	return t.ReadKeyContext(context.Background())
}

func isBufferedInput(r io.Reader) bool {
	switch r.(type) {
	case nil, *strings.Reader, *bytes.Reader, *bytes.Buffer:
		return true
	default:
		return false
	}
}

// WatchCancelKey monitors interactive terminal input for Esc or Ctrl+C while
// asynchronous work runs under ctx, invoking onCancel once if pressed and
// consuming the escape bytes cleanly without leaking them to subsequent prompts.
// Non-TTY or buffered non-interactive inputs return an immediate no-op wait.
// Calling wait stops the watcher, waits for its goroutine to exit, and
// restores terminal settings before returning.
func (t *Terminal) WatchCancelKey(ctx context.Context, onCancel func()) (wait func()) {
	if t == nil || !t.isInteractive() || isBufferedInput(t.in) {
		return func() {}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return func() {}
	}
	if t.dec == nil {
		t.dec = newKeyDecoder(t.in)
	}

	restore := t.beginInteractive()
	watchCtx, stopWatch := context.WithCancel(ctx)
	done := make(chan struct{})
	var cancelOnce sync.Once
	triggerCancel := func() {
		if onCancel != nil {
			cancelOnce.Do(onCancel)
		}
	}

	go func() {
		defer close(done)
		defer restore()
		for {
			ke, err := t.ReadKeyContext(watchCtx)
			if err != nil {
				return
			}
			if ke.Kind == KeyEsc || ke.Kind == KeyCtrlC {
				if watchCtx.Err() == nil {
					triggerCancel()
				}
				return
			}
		}
	}()

	var waitOnce sync.Once
	return func() {
		waitOnce.Do(func() {
			stopWatch()
			<-done
			restore()
		})
	}
}

// ReadKeyContext waits for the next key event or returns ctx.Err() if canceled.
func (t *Terminal) ReadKeyContext(ctx context.Context) (KeyEvent, error) {
	if t.dec == nil {
		t.dec = newKeyDecoder(t.in)
	}
	return t.dec.readKeyContext(ctx)
}

// ReadKeyContextWait reads the next key event, waiting at most timeout for it to
// begin arriving; idle then reports that nothing was read. The decoder keeps
// every byte, so the caller can poll between waits without losing input.
func (t *Terminal) ReadKeyContextWait(ctx context.Context, timeout time.Duration) (KeyEvent, error, bool) {
	if t.dec == nil {
		t.dec = newKeyDecoder(t.in)
	}
	ke, idle, err := t.dec.readKeyWaitContext(ctx, timeout)
	return ke, err, idle
}

// HoldRaw keeps the input in raw mode until the returned function runs, so a
// reader outside a prompt, such as one watching for commands during a task,
// sees keys as they are typed. Nested holds share one mode switch.
func (t *Terminal) HoldRaw() (restore func()) {
	return t.beginInteractive()
}

// Echo writes text the terminal would not echo itself while it is in raw
// mode, such as keys typed during a running task on an inline terminal.
func (t *Terminal) Echo(text string) error {
	if text == "" {
		return nil
	}
	return t.writeString(text)
}

// UnreadKeys puts text back in front of whatever the user types next, so the
// next prompt reads it as if it had just been typed. Only the key reader that
// stopped may call it.
func (t *Terminal) UnreadKeys(text string) {
	if text == "" || t.dec == nil {
		return
	}
	t.dec.mu.Lock()
	t.dec.pending = append([]byte(text), t.dec.pending...)
	t.dec.mu.Unlock()
}

// CanReadKeys reports whether keys arrive as they are typed: an interactive
// terminal on a real input stream, as opposed to a piped script.
func (t *Terminal) CanReadKeys() bool {
	return t.isInteractive() && !isBufferedInput(t.in)
}

// SetResizeHook registers resize to run whenever a prompt notices the grid
// changed, before it draws itself again.
func (t *Terminal) SetResizeHook(resize func()) {
	t.stateMu.Lock()
	t.resizeHook = resize
	t.stateMu.Unlock()
}

func (t *Terminal) resized() {
	t.stateMu.Lock()
	hook := t.resizeHook
	t.stateMu.Unlock()
	if hook != nil {
		hook()
	}
}

// SetSize sets the grid a terminal without a real output FD reports, for tests.
func (t *Terminal) SetSize(cols, rows int) {
	t.stateMu.Lock()
	t.cols, t.rows = cols, rows
	t.stateMu.Unlock()
}

func (t *Terminal) bufferedReader() *bufio.Reader {
	if t.buf == nil {
		t.buf = bufio.NewReader(t.in)
	}
	return t.buf
}

func (t *Terminal) readPlainLine() (string, bool, error) {
	line, err := t.bufferedReader().ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && len(line) > 0 {
			return strings.TrimRight(line, "\r\n"), false, nil
		}
		return "", false, err
	}
	return strings.TrimRight(line, "\r\n"), false, nil
}

// RenderState tracks an inline block of lines printed relative to the cursor
// so only those lines are erased and rewritten.
type RenderState struct {
	t          *Terminal
	mu         sync.Mutex
	lines      int
	curRow     int
	curCol     int
	cols       int
	lineWidths []int
}

func NewRenderState(t *Terminal) *RenderState {
	return &RenderState{t: t}
}

func (rs *RenderState) Lines() int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.lines
}

func wrappedRows(width, cols int) int {
	if width <= 0 || cols <= 0 {
		return 1
	}
	return 1 + (width-1)/cols
}

func (rs *RenderState) eraseLocked() error {
	if rs.t == nil || rs.lines == 0 {
		return nil
	}
	// The terminal may have reflowed the block since the last frame. Only
	// rows above the editing cursor contribute to the distance back to its top.
	curCols, curRows := rs.t.Size()
	up := 0
	for _, width := range rs.lineWidths[:rs.curRow] {
		up += wrappedRows(width, curCols)
	}
	if curCols < rs.cols {
		up += wrappedRows(rs.curCol+1, curCols) - 1
	}
	var b strings.Builder
	if up = min(up, curRows-1); up > 0 {
		b.WriteString("\x1b[" + itoa(up) + "A")
	}
	b.WriteString("\r\x1b[J")
	if rs.t.Color() {
		b.WriteString("\x1b[0m")
	}
	rs.lines, rs.curRow, rs.curCol, rs.cols = 0, 0, 0, 0
	rs.lineWidths = rs.lineWidths[:0]
	return rs.t.writeString(b.String())
}

// Render prints content (lines separated by '\n') at the block start and
// erases any lines rendered previously by this state.
func (rs *RenderState) Render(content string) error {
	if content == "" {
		return rs.Clear()
	}
	lines := strings.Split(content, "\n")
	return rs.RenderWithCursor(lines, len(lines)-1, 0)
}

// RenderWithCursor renders lines and leaves the cursor at cursorRow/cursorCol.
func (rs *RenderState) RenderWithCursor(lines []string, cursorRow, cursorCol int) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if len(lines) == 0 {
		return rs.eraseLocked()
	}
	if cursorRow < 0 {
		cursorRow = 0
	}
	if cursorRow >= len(lines) {
		cursorRow = len(lines) - 1
	}
	if cursorCol < 0 {
		cursorCol = 0
	}
	var b strings.Builder
	if err := rs.eraseLocked(); err != nil {
		return err
	}
	rs.cols, _ = rs.t.Size()
	cursorCol = min(cursorCol, rs.cols-1)
	up := -1 // writing ends on the last physical row
	for i, line := range lines {
		if i > 0 {
			b.WriteString("\r\n")
		}
		b.WriteString(line)
		width := cells(StripANSI(line))
		rs.lineWidths = append(rs.lineWidths, width)
		if i >= cursorRow {
			up += wrappedRows(width, rs.cols)
		}
	}
	if up > 0 {
		b.WriteString("\x1b[" + itoa(up) + "A")
	}
	b.WriteByte('\r')
	if cursorCol > 0 {
		b.WriteString("\x1b[")
		b.WriteString(itoa(cursorCol))
		b.WriteByte('C')
	}
	rs.lines = len(lines)
	rs.curRow = cursorRow
	rs.curCol = cursorCol
	return rs.t.writeString(b.String())
}

// Clear erases every line rendered by this state and returns to the start.
func (rs *RenderState) Clear() error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.eraseLocked()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func (t *Terminal) Display() (string, string) {
	w, _ := t.Size()
	t.stateMu.Lock()
	d, theme := t.density, t.theme
	t.stateMu.Unlock()
	if theme == "" {
		theme = "edge"
	}
	if d == "" {
		d = "rich"
		if !t.TTY() || t.realFD && !IsTTY(t.outFD) {
			d = "plain"
		}
	}
	if w < 24 {
		d = "plain"
	} else if w < 40 && d == "rich" {
		d = "compact"
	}
	return d, theme
}
func (t *Terminal) SetDisplay(key, value string) {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	if key == "/density" {
		t.density = value
	} else {
		t.theme = value
	}
}

func (t *Terminal) CopyMode() bool { t.stateMu.Lock(); defer t.stateMu.Unlock(); return !t.classic }
func (t *Terminal) SetCopyMode(clean bool) {
	t.stateMu.Lock()
	t.classic = !clean
	active := t.screenRows != 0
	t.stateMu.Unlock()
	if active {
		t.setMouse(clean)
	}
}
