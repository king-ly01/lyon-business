package ui

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// openTestPTY hands out a master/slave pair from /dev/ptmx. The TIOCGPTN and
// TIOCSPTLCK request numbers are Linux ioctls, which is why this file is
// Linux-only rather than Unix-wide.
func openTestPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("open /dev/ptmx: %v", err)
	}
	var ptn uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), 0x80045430, uintptr(unsafe.Pointer(&ptn))); errno != 0 {
		_ = m.Close()
		t.Skipf("TIOCGPTN: %v", errno)
	}
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), 0x40045431, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		_ = m.Close()
		t.Skipf("TIOCSPTLCK: %v", errno)
	}
	s, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", ptn), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		_ = m.Close()
		t.Skipf("open slave pty: %v", err)
	}
	t.Cleanup(func() {
		_ = s.Close()
		_ = m.Close()
	})
	return m, s
}

func getTermios(t *testing.T, fd uintptr) syscall.Termios {
	t.Helper()
	var ts syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TCGETS), uintptr(unsafe.Pointer(&ts))); errno != 0 {
		t.Fatalf("TCGETS: %v", errno)
	}
	return ts
}

// TestWatchCancelKeyPTY drives WatchCancelKey over a real PTY: raw mode is
// active while watching, Esc cancels, termios is restored, and no leaked bytes
// reach the next ReadPrompt.
func TestWatchCancelKeyPTY(t *testing.T) {
	master, slave := openTestPTY(t)
	origTerm := getTermios(t, slave.Fd())

	var out bytes.Buffer
	term := NewTerminal(slave, &out, slave.Fd(), slave.Fd())
	if !term.TTY() {
		t.Fatal("expected PTY slave to report TTY")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wait := term.WatchCancelKey(ctx, cancel)

	// Raw mode should have cleared ICANON & ECHO while watching.
	activeTerm := getTermios(t, slave.Fd())
	if activeTerm.Lflag&(syscall.ICANON|syscall.ECHO|syscall.ISIG) != 0 {
		t.Fatalf("expected raw mode active while watching, lflag=%#x", activeTerm.Lflag)
	}

	if _, err := master.Write([]byte{0x1b}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("PTY Esc did not cancel")
	}
	wait()

	restoredTerm := getTermios(t, slave.Fd())
	if restoredTerm.Lflag != origTerm.Lflag || restoredTerm.Iflag != origTerm.Iflag {
		t.Fatalf("termios not restored: got lflag=%#x iflag=%#x, want lflag=%#x iflag=%#x",
			restoredTerm.Lflag, restoredTerm.Iflag, origTerm.Lflag, origTerm.Iflag)
	}

	// Subsequent ReadPrompt sees zero leaked \x1b bytes.
	go func() {
		_, _ = master.Write([]byte("next\r"))
	}()
	line, canceled, eof, err := term.ReadPrompt("> ", nil, nil, "en")
	if err != nil || canceled || eof || line != "next" {
		t.Fatalf("PTY ReadPrompt after Esc = (%q, canceled=%v, eof=%v, err=%v), want %q", line, canceled, eof, err, "next")
	}

	// Also verify wait() without Esc restores termios promptly (no stall).
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	wait2 := term.WatchCancelKey(ctx2, cancel2)
	start := time.Now()
	wait2()
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("PTY wait() stalled without input: %v", elapsed)
	}
	afterNoop := getTermios(t, slave.Fd())
	if afterNoop.Lflag != origTerm.Lflag {
		t.Fatalf("termios not restored after noop wait: lflag=%#x, want %#x", afterNoop.Lflag, origTerm.Lflag)
	}
}
