package mcp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// A stdio server's announced Content-Length is checked before anything is allocated
// for it: a frame claiming 999999999 bytes fails the connection with the limit named
// and its body unread, while a frame of exactly the limit is still delivered. A line
// over the limit is refused the same way, so neither framing reads a server's output
// into memory without bound.
func TestStdioMessageSizeLimit(t *testing.T) {
	newTransport := func() (*stdioTransport, chan rpcResult) {
		tr := &stdioTransport{pending: make(map[int64]chan rpcResult), readerDone: make(chan struct{})}
		ch := make(chan rpcResult, 1)
		tr.pending[1] = ch
		return tr, ch
	}
	await := func(t *testing.T, ch chan rpcResult) rpcResult {
		t.Helper()
		select {
		case res := <-ch:
			return res
		case <-time.After(10 * time.Second):
			t.Fatal("the message was not delivered")
			return rpcResult{}
		}
	}
	const payload = `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`

	// The announced length is refused before the body is read.
	body := strings.Repeat(" ", 1024) + "\r\n"
	input := fmt.Sprintf("Content-Length: 999999999\r\nContent-Type: application/vscode-jsonrpc; charset=utf-8\r\n\r\n%s", body)
	r := bufio.NewReader(strings.NewReader(input))
	tr, ch := newTransport()
	err := tr.processLine(r, "Content-Length: 999999999\r\n")
	if err == nil || !errors.Is(err, errStdioMessageTooLarge) || !strings.Contains(err.Error(), "999999999") {
		t.Fatalf("processLine(999999999) error = %v", err)
	}
	if got := r.Buffered(); got != len(body) {
		t.Fatalf("%d body bytes remain buffered, want %d: the body was read for a refused frame", got, len(body))
	}
	select {
	case <-ch:
		t.Fatal("a refused frame was delivered")
	default:
	}

	// A frame of exactly the limit is delivered; one byte more is refused.
	for _, tc := range []struct {
		size int
		ok   bool
	}{{maxStdioMessage, true}, {maxStdioMessage + 1, false}} {
		frame := payload + strings.Repeat(" ", tc.size-len(payload))
		r := bufio.NewReader(bytes.NewReader(append([]byte("\r\n"), append([]byte(frame), '\n')...)))
		tr, ch := newTransport()
		err := tr.processLine(r, fmt.Sprintf("Content-Length: %d\r\n", tc.size))
		if !tc.ok {
			if err == nil || !errors.Is(err, errStdioMessageTooLarge) {
				t.Fatalf("frame of %d bytes: %v", tc.size, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("frame at the limit: %v", err)
		}
		if res := await(t, ch); res.err != nil || string(res.result) != `{"ok":true}` {
			t.Fatalf("frame at the limit delivered %+v", res)
		}
	}

	// Line-delimited output follows the same bound: a line of the limit is a
	// message, a longer one is refused without being collected whole, and a final
	// line without its newline still reaches the parser as before.
	line := payload + strings.Repeat(" ", maxStdioMessage-len(payload))
	r = bufio.NewReader(bytes.NewReader(append([]byte(line), '\n')))
	if got, err := readBoundedLine(r); err != nil || got != line+"\n" {
		t.Fatalf("readBoundedLine(at the limit) = %d bytes, %v", len(got), err)
	}
	r = bufio.NewReader(bytes.NewReader([]byte(line + " x\n")))
	if _, err := readBoundedLine(r); !errors.Is(err, errStdioMessageTooLarge) {
		t.Fatalf("readBoundedLine(over the limit) error = %v", err)
	}
	r = bufio.NewReader(strings.NewReader(payload))
	if got, err := readBoundedLine(r); got != payload || !errors.Is(err, io.EOF) {
		t.Fatalf("readBoundedLine(EOF) = %q, %v", got, err)
	}
	r = bufio.NewReader(bytes.NewReader([]byte(payload + "\n{\"jsonrpc\":\"2.0\"}\n")))
	if got, err := readBoundedLine(r); err != nil || got != payload+"\n" {
		t.Fatalf("readBoundedLine(first of two) = %q, %v", got, err)
	}

	// readLoop fails the pending callers with the limit and closes the transport
	// instead of reading the rest of the server's output.
	tr, ch = newTransport()
	tr.readLoop(bufio.NewReader(bytes.NewReader([]byte(line + " \n" + payload + "\n"))))
	res := await(t, ch)
	if !errors.Is(res.err, errStdioMessageTooLarge) || !strings.Contains(res.err.Error(), "read mcp stdout") {
		t.Fatalf("pending caller got %v", res.err)
	}
	select {
	case <-tr.readerDone:
	default:
		t.Fatal("the reader is still running")
	}
	tr.mu.Lock()
	closed := tr.closed
	tr.mu.Unlock()
	if !closed {
		t.Fatal("the transport stayed open after an oversized line")
	}
}
