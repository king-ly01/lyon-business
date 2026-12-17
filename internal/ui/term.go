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
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"
)

// RawTerminal holds the saved termios state for an FD put into raw mode.
type RawTerminal struct {
	mu     sync.Mutex
	fd     uintptr
	orig   syscall.Termios
	active bool
}

// MakeRaw switches fd into raw input mode. OPOST is left intact so '\n'
// continues to move to column zero. ISIG is cleared so Ctrl+C arrives as a key.
func MakeRaw(fd uintptr) (*RawTerminal, error) {
	var old syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TCGETS), uintptr(unsafe.Pointer(&old)))
	if errno != 0 {
		return nil, errno
	}
	raw := old
	raw.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cflag &^= syscall.CSIZE | syscall.PARENB
	raw.Cflag |= syscall.CS8
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0
	_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TCSETS), uintptr(unsafe.Pointer(&raw)))
	if errno != 0 {
		return nil, errno
	}
	return &RawTerminal{fd: fd, orig: old, active: true}, nil
}

// Restore puts the terminal back into the state captured by MakeRaw.
func (r *RawTerminal) Restore() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active {
		return
	}
	orig := r.orig
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, r.fd, uintptr(syscall.TCSETS), uintptr(unsafe.Pointer(&orig)))
	r.active = false
}

type winSize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

// TermSize returns the terminal size for fd, falling back to 80x24.
func TermSize(fd uintptr) (cols, rows int) {
	var ws winSize
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TIOCGWINSZ), uintptr(unsafe.Pointer(&ws)))
	if errno != 0 || ws.Col == 0 || ws.Row == 0 {
		return 80, 24
	}
	return int(ws.Col), int(ws.Row)
}

// IsTTY reports whether fd refers to a terminal.
func IsTTY(fd uintptr) bool {
	var termios syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TCGETS), uintptr(unsafe.Pointer(&termios)))
	return errno == 0
}

// ColorEnabled reports whether ANSI color should be emitted on outFD.
func ColorEnabled(outFD uintptr) bool {
	if os.Getenv("NO_COLOR") != "" {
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
	KeyPaste
)

const maxBracketedPasteBytes = 1 << 20

type KeyEvent struct {
	Kind KeyKind
	Rune rune
	Text string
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

type linuxPollFD struct {
	Fd      int32
	Events  int16
	Revents int16
}

func waitReadableFD(fd uintptr, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return false, nil
		}
		if int(fd) >= 0 && int(fd) < 1024 {
			var rfds syscall.FdSet
			idx := int(fd) / 64
			bit := uint(fd) % 64
			rfds.Bits[idx] |= 1 << bit
			tv := syscall.NsecToTimeval(rem.Nanoseconds())
			n, err := syscall.Select(int(fd)+1, &rfds, nil, nil, &tv)
			if err == syscall.EINTR {
				continue
			}
			if err != nil {
				return false, err
			}
			return n > 0, nil
		}
		pfd := linuxPollFD{Fd: int32(fd), Events: 0x0001}
		ts := syscall.NsecToTimespec(rem.Nanoseconds())
		r1, _, errno := syscall.Syscall6(
			syscall.SYS_PPOLL,
			uintptr(unsafe.Pointer(&pfd)),
			1,
			uintptr(unsafe.Pointer(&ts)),
			0,
			0,
			0,
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return false, errno
		}
		return int(r1) > 0, nil
	}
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
	d.mu.Lock()
	defer d.mu.Unlock()
	b, ok, err := d.readByteContext(ctx, 0, false)
	if err != nil {
		return KeyEvent{}, err
	}
	if !ok {
		return KeyEvent{}, io.EOF
	}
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

func csiKeyEvent(params string, final byte) KeyEvent {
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
	in       io.Reader
	out      io.Writer
	inFD     uintptr
	outFD    uintptr
	tty      bool
	realFD   bool
	cols     int
	rows     int
	color    bool
	dec      *keyDecoder
	buf      *bufio.Reader
	writeMu  sync.Mutex
	stateMu  sync.Mutex
	setTTYMu sync.Mutex
	rawMu    sync.Mutex
	rawDepth int
	rawState *RawTerminal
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

func (t *Terminal) Color() bool {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	return t.color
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
	t       *Terminal
	mu      sync.Mutex
	lines   int
	curRow  int
	started bool
}

func NewRenderState(t *Terminal) *RenderState {
	return &RenderState{t: t}
}

func (rs *RenderState) Lines() int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.lines
}

func (rs *RenderState) eraseLocked() error {
	if rs.t == nil || rs.lines == 0 {
		rs.lines = 0
		rs.curRow = 0
		rs.started = false
		return nil
	}
	var b strings.Builder
	if rs.curRow < rs.lines-1 {
		down := rs.lines - 1 - rs.curRow
		b.WriteString("\x1b[")
		b.WriteString(itoa(down))
		b.WriteByte('B')
	}
	b.WriteString("\r\x1b[2K")
	for i := 1; i < rs.lines; i++ {
		b.WriteString("\x1b[1A\r\x1b[2K")
	}
	if rs.t.Color() {
		b.WriteString("\x1b[0m")
	}
	rs.lines = 0
	rs.curRow = 0
	rs.started = false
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
	for i, line := range lines {
		if i > 0 {
			b.WriteString("\r\n")
		}
		b.WriteString(line)
	}
	if cursorRow < len(lines)-1 {
		b.WriteString("\x1b[")
		b.WriteString(itoa(len(lines) - 1 - cursorRow))
		b.WriteByte('A')
	}
	b.WriteByte('\r')
	if cursorCol > 0 {
		b.WriteString("\x1b[")
		b.WriteString(itoa(cursorCol))
		b.WriteByte('C')
	}
	rs.lines = len(lines)
	rs.curRow = cursorRow
	rs.started = true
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
