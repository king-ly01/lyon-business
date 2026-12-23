package tools

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/king-ly01/lyon-business/internal/osport"
	"github.com/king-ly01/lyon-business/internal/sandbox"
)

// Only stateless literal builtins can share an interpreter. Arbitrary scripts
// could consume the protocol from stdin, change traps or leave writers alive.
func poolable(cmd *exec.Cmd, command string, mode sandbox.Mode) bool {
	if mode != sandbox.ModeOff || !filepath.IsAbs(cmd.Dir) || len(command) > 4096 || cmd.Env == nil {
		return false
	}
	switch cmd.Path {
	case "/bin/bash", "/usr/bin/bash", "/bin/sh":
	default:
		return false
	}
	// Startup files, imported functions and shell option overrides can make
	// otherwise literal builtins stateful. Keep the one-shot path for them.
	for _, entry := range cmd.Env {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "BASH_ENV", "ENV", "SHELLOPTS", "BASHOPTS", "PROMPT_COMMAND", "BASH_XTRACEFD", "CDPATH", "POSIXLY_CORRECT":
			return false
		}
		if strings.HasPrefix(key, "BASH_FUNC_") {
			return false
		}
	}
	if strings.ContainsAny(cmd.Dir, "\x1e\r\n") {
		return false
	}
	if command == "true" || command == "false" || command == "pwd" {
		return true
	}
	if !strings.HasPrefix(command, "echo ") && !(strings.HasPrefix(command, "printf ") && len(command) > 7 && command[7] != '-' && command[7] != ' ') {
		return false
	}
	for i := 0; i < len(command); i++ {
		c := command[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(" ./_:-", c) >= 0) {
			return false
		}
	}
	return true
}

type shellPool struct {
	mu     sync.Mutex
	idle   []*shellWorker
	closed bool
}
type shellWorker struct {
	cmd     *exec.Cmd
	in      io.WriteCloser
	out     *os.File
	reader  *bufio.Reader
	session string
	expiry  *time.Timer
}

func (w *shellWorker) kill() { _ = osport.Kill(w.cmd.Process.Pid) }
func (w *shellWorker) close() {
	w.kill()
	w.in.Close()
	w.out.Close()
	_ = w.cmd.Wait()
}
func (p *shellPool) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}
func (p *shellPool) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for _, w := range p.idle {
		if w.expiry.Stop() {
			w.close()
		}
	}
	p.idle = nil
}
func (p *shellPool) put(w *shellWorker) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || len(p.idle) >= 4 {
		w.close()
		return
	}
	p.idle = append(p.idle, w)
	w.expiry = time.AfterFunc(time.Minute, func() {
		p.mu.Lock()
		p.idle = slices.DeleteFunc(p.idle, func(v *shellWorker) bool { return v == w })
		p.mu.Unlock()
		w.close()
	})
}
func (p *shellPool) take(cmd *exec.Cmd, session string) (*shellWorker, error) {
	p.mu.Lock()
	for i, w := range p.idle {
		if w.session == session && w.cmd.Dir == cmd.Dir && w.cmd.Path == cmd.Path && slices.Equal(w.cmd.Env, cmd.Env) && w.expiry.Stop() {
			p.idle = slices.Delete(p.idle, i, i+1)
			p.mu.Unlock()
			return w, nil
		}
	}
	p.mu.Unlock()
	args := []string{"-s"}
	if cmd.Path != "/bin/sh" {
		args = []string{"--noprofile", "--norc", "-s"}
	}
	worker := exec.Command(cmd.Path, args...)
	worker.Dir, worker.Env = cmd.Dir, cmd.Env
	osport.Group(worker)
	r, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer write.Close()
	worker.Stdout, worker.Stderr = write, write
	in, err := worker.StdinPipe()
	if err != nil {
		r.Close()
		return nil, err
	}
	if err = worker.Start(); err != nil {
		r.Close()
		in.Close()
		return nil, err
	}
	return &shellWorker{cmd: worker, in: in, out: r, reader: bufio.NewReader(r), session: session}, nil
}

// The output pipe is shared by stdout and stderr just as in ExecuteRich.
// RS cannot occur in literal commands; authenticate the trailer as well.
func (w *shellWorker) exchange(command string, sink io.Writer) (int, error) {
	var nonce [16]byte
	rand.Read(nonce[:])
	tag := hex.EncodeToString(nonce[:])
	dir := strings.ReplaceAll(w.cmd.Dir, "'", `'\''`)
	script := "umask 022; cd -P '" + dir + "' || exit 125; " + command + `; printf '\036` + tag + `%d\n' "$?"` + "\n"
	if _, err := io.WriteString(w.in, script); err != nil {
		return 0, err
	}
	for {
		data, err := w.reader.ReadSlice(0x1e)
		if err == nil {
			data = data[:len(data)-1]
		}
		if _, e := sink.Write(data); e != nil {
			return 0, e
		}
		if err == nil {
			break
		}
		if err != bufio.ErrBufferFull {
			return 0, err
		}
	}
	line, err := w.reader.ReadSlice('\n')
	if err != nil {
		return 0, err
	}
	if len(line) != len(tag)+2 || string(line[:len(tag)]) != tag || line[len(tag)] < '0' || line[len(tag)] > '9' {
		return 0, errors.New("invalid shell response")
	}
	return int(line[len(tag)] - '0'), nil
}
func (p *shellPool) dispatch(ctx context.Context, cmd *exec.Cmd, session, command string) (int, bool, error) {
	if ctx.Err() != nil {
		return 0, true, nil
	}
	w, err := p.take(cmd, session)
	if err != nil {
		return 0, false, err
	}
	killed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { w.kill(); close(killed) })
	code, err := w.exchange(command, cmd.Stdout)
	if !stop() {
		<-killed
		w.close()
		return 0, true, nil
	}
	if err != nil {
		w.close()
		return 0, false, err
	}
	p.put(w)
	return code, false, nil
}
