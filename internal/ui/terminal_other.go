//go:build !linux

package ui

import (
	"golang.org/x/term"
	"sync"
)

type RawTerminal struct {
	once  sync.Once
	fd    int
	state *term.State
}

func MakeRaw(fd uintptr) (*RawTerminal, error) {
	state, err := term.MakeRaw(int(fd))
	if err != nil {
		return nil, err
	}
	return &RawTerminal{fd: int(fd), state: state}, nil
}
func (r *RawTerminal) Restore() {
	if r != nil {
		r.once.Do(func() { term.Restore(r.fd, r.state) })
	}
}
func TermSize(fd uintptr) (int, int) {
	w, h, err := term.GetSize(int(fd))
	if err != nil || w < 1 || h < 1 {
		return 80, 24
	}
	return w, h
}
func IsTTY(fd uintptr) bool { return term.IsTerminal(int(fd)) }
