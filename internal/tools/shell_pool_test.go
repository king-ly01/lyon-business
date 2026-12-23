//go:build linux || darwin

package tools

import (
	"context"
	"io"
	"os/exec"
	"testing"

	"github.com/king-ly01/lyon-business/internal/osport"
	"github.com/king-ly01/lyon-business/internal/sandbox"
)

func TestShellWorkerIsolation(t *testing.T) {
	var p shellPool
	defer p.close()
	cmd := osport.Shell("pwd")
	cmd.Dir, cmd.Env, cmd.Stdout = t.TempDir(), []string{"LANG=C"}, io.Discard
	if poolable(cmd, "pwd", sandbox.ModeReadOnly) || poolable(exec.Command("wrapper"), "pwd", sandbox.ModeOff) {
		t.Fatal("wrapper bypass")
	}
	for _, s := range []string{"cd /", "printf -v X a", "echo $RANDOM", "echo a;exit", "echo $(pwd)", "echo x &", "read x", "echo x\necho y"} {
		if poolable(cmd, s, sandbox.ModeOff) {
			t.Fatal(s)
		}
	}
	run := func(command string, want int) *shellWorker {
		t.Helper()
		buf := newBoundedBuffer(4096)
		cmd.Stdout = buf
		got, timeout, err := p.dispatch(t.Context(), cmd, "s", command)
		if err != nil || timeout || got != want || command == "pwd" && buf.Output() != cmd.Dir+"\n" {
			t.Fatal(got, timeout, err, buf.Output())
		}
		return p.idle[len(p.idle)-1]
	}
	first := run("pwd", 0)
	if run("false", 1) != first || run("pwd", 0) != first {
		t.Fatal("did not reuse")
	}
	cmd.Dir = t.TempDir()
	if run("pwd", 0) == first {
		t.Fatal("crossed workspace")
	}
	cmd.Env = []string{"LANG=C", "FOO=bar"}
	w := run("pwd", 0)
	if len(p.idle) != 3 {
		t.Fatal("crossed environment")
	}
	w.in.Close()
	if _, _, err := p.dispatch(t.Context(), cmd, "s", "pwd"); err == nil {
		t.Fatal("ignored broken pipe")
	}
	if run("pwd", 0) == w {
		t.Fatal("kept failed worker")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, timeout, _ := p.dispatch(ctx, cmd, "s", "pwd"); !timeout {
		t.Fatal("ignored cancellation")
	}
	run("pwd", 0)
}
