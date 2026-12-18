package ui

import (
	"sync"
	"syscall"
	"time"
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
