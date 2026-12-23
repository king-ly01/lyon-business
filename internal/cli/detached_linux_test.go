//go:build linux

package cli

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/store"
	"golang.org/x/sys/unix"
)

func TestDetachedFlags(t *testing.T) {
	for _, args := range []string{"--detach", "--plan --detach -p abc", "--detach --auto -p abc", "--detach --mode accept-edits -p abc", "--detach --sandbox off -p abc", "--detach --output-format text -p abc", "--detach --runtime-info -p abc", "--detach --list-models -p abc", "--list-runs --plan", "--follow-run xx --plan", "--cancel-run xx --plan", "--detached-turn --output-format stream-json --prompt-stdin --auto"} {
		if _, code, done := parseFlags(strings.Fields(args), io.Discard, io.Discard); !done || code != 2 {
			t.Error(args)
		}
	}
	opts, _, done := parseFlags([]string{"--detach", "--prompt=private", "-p", "sensitive", "--max-read-calls", "0"}, io.Discard, io.Discard)
	if done || strings.Contains(strings.Join(opts.workerArgs, " "), "sensitive") || strings.Contains(strings.Join(opts.workerArgs, " "), "private") {
		t.Fatal(opts.workerArgs)
	}
}

// statLine builds a /proc/<pid>/stat line whose comm holds spaces and
// parentheses, so a parser must cut at the last ')' to find the fields.
func statLine(pid int, state string, pgrp, session int, starttime string) string {
	return fmt.Sprintf("%d (a (weird) name) %s %d %d %d 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 %s 0 0", pid, state, pid-1, pgrp, session, starttime)
}

func TestDetachedParseStat(t *testing.T) {
	const pid = 123
	if st, err := parseStat(statLine(pid, "S", pid, pid, "45678"), pid); err != nil || st != 45678 {
		t.Fatal(st, err)
	}
	for _, state := range []string{"R", "S", "D", "T", "I"} {
		if st, err := parseStat(statLine(pid, state, pid, pid, "1"), pid); err != nil || st != 1 {
			t.Fatal(state, st, err)
		}
	}
	for _, tc := range []struct{ name, line string }{
		{"zombie", statLine(pid, "Z", pid, pid, "45678")},
		{"dead", statLine(pid, "X", pid, pid, "45678")},
		{"other process group", statLine(pid, "S", pid+1, pid, "45678")},
		{"other session", statLine(pid, "S", pid, pid+1, "45678")},
		{"another pid", statLine(pid+1, "S", pid+1, pid+1, "45678")},
		{"foreign prefix", "x (y) S 1 123 123 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 45678 0 0"},
		{"no closing parenthesis", "123 (y 123 123 " + strings.Repeat("0 ", 15) + "999 0"},
		{"truncated", statLine(pid, "S", pid, pid, "45678")[:40]},
	} {
		if st, err := parseStat(tc.line, pid); !errors.Is(err, os.ErrPermission) {
			t.Errorf("%s: accepted %d (%v)", tc.name, st, err)
		}
	}
	line := fmt.Sprintf("%d (x)\ny) S %d %d %d 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 77 0 0", pid, pid-1, pid, pid)
	if st, err := parseStat(line, pid); err != nil || st != 77 {
		t.Fatal(st, err)
	}
}

func TestDetachedGroupStart(t *testing.T) {
	for _, pid := range []int{-1, 0, 1} {
		if st, err := groupStart(pid); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("pid %d: %d %v", pid, st, err)
		}
	}
	if _, err := groupStart(1 << 30); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing pid: %v", err)
	}
	cmd := exec.Command("/bin/true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	pid := cmd.Process.Pid
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		t.Fatal(err)
	}
	if st, err := parseStat(string(raw), pid); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("zombie line accepted: %d %v", st, err)
	}
	if st, err := groupStart(pid); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("zombie accepted: %d %v", st, err)
	}
}

func auditDir() string {
	return filepath.Join(os.Getenv("XDG_DATA_HOME"), "lyon-business", "sessions", "execution-audit")
}

func auditCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(auditDir())
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestDetachedTail(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root, err := runsRoot(true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	id := strings.Repeat("a", 32)
	lock := filepath.Join(root.Name(), id+".lock")
	log := filepath.Join(root.Name(), id+".jsonl")
	if err = os.WriteFile(lock, nil, 0600); err != nil {
		t.Fatal(err)
	}
	const success = `{"type":"result","ok":true}` + "\n" + `{"type":"run_end","ok":true}` + "\n"
	for i, data := range []string{success, success + "x", strings.Replace(success, "true", "false", 1), `{"type":"error"}` + "\n" + success, `{"type":"run_end","ok":true}` + "\n", strings.Repeat("x", 8<<20) + "\n" + success, strings.TrimSuffix(success, "\n")} {
		if err = os.WriteFile(log, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err = follow(root, id, &out)
		if (err == nil) != (i == 0) || i == 0 && out.String() != success || i == 5 && out.Len() != 0 {
			t.Errorf("case %d: %v", i, err)
		}
	}
	alias := strings.Repeat("d", 32)
	for _, tc := range []struct {
		data string
		ok   bool
	}{{strings.SplitAfter(success, "\n")[0], true}, {strings.SplitAfter(success, "\n")[0] + "{}\n", false}, {strings.Replace(success, `"run_end","ok":true`, `"run_end","ok":false`, 1), false}} {
		if err = os.WriteFile(log, []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		if (follow(root, id, io.Discard) == nil) != tc.ok {
			t.Fatal(tc.data)
		}
	}
	if err = os.Symlink(filepath.Base(lock), filepath.Join(root.Name(), alias+".lock")); err != nil {
		t.Fatal(err)
	}
	if cancelRun(root, alias, io.Discard) == nil {
		t.Fatal("accepted symlink")
	}
	if err = os.Link(lock, lock+".copy"); err != nil {
		t.Fatal(err)
	}
	if cancelRun(root, id, io.Discard) == nil {
		t.Fatal("accepted hard link")
	}
	if auditCount(t) != 0 {
		t.Fatal("audited a refused cancel")
	}
	if err = os.Chmod(root.Name(), 0755); err != nil {
		t.Fatal(err)
	}
	for _, create := range []bool{false, true} {
		if _, err = runsRoot(create); err == nil {
			t.Fatal("accepted public directory")
		}
	}
	if st, _ := os.Stat(root.Name()); st.Mode().Perm() != 0755 {
		t.Fatal("changed mode")
	}
}

func TestDetachedWorker(t *testing.T) {
	if os.Getenv("R41_HELPER") == "yes" {
		lock, err := adoptDetachedLock()
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		flags, err := unix.FcntlInt(3, unix.F_GETFD, 0)
		if err != nil || flags&unix.FD_CLOEXEC == 0 {
			t.Fatal("lock leak")
		}
		moved, err := moveLock(os.Stdin)
		if err != nil || moved.Fd() < 3 {
			t.Fatal("low fd")
		}
		defer moved.Close()
		syscall.Kill(os.Getpid(), syscall.SIGHUP)
		time.Sleep(30 * time.Millisecond)
		os.Stdout.WriteString("ready\n")
		time.Sleep(10 * time.Second)
		return
	}
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root, err := runsRoot(true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	id := strings.Repeat("b", 32)
	f, err := root.OpenFile(id+".lock", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDetachedWorker$")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{f}
	cmd.Env = append(os.Environ(), "R41_HELPER=yes", "LYON_DETACHED_LOCK_FD=3", "LYON_DETACHED_RUN_ID="+id)
	cmd.Stderr = os.Stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	var b [6]byte
	if _, err = io.ReadFull(pipe, b[:]); err != nil || string(b[:]) != "ready\n" {
		t.Fatal(err, string(b[:]))
	}
	var out bytes.Buffer
	if err = listRuns(root, &out); err != nil || !strings.Contains(out.String(), "running") || strings.Contains(out.String(), "pid") {
		t.Fatal(out.String(), err)
	}
	m, err := readMeta(f)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := groupStart(cmd.Process.Pid); err != nil || st != m.Starttime || m.PID != cmd.Process.Pid {
		t.Fatal("helper identity", m, st, err)
	}
	write := func(m runMeta) {
		data, _ := json.Marshal(m)
		if err := f.Truncate(0); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt(data, 0); err != nil {
			t.Fatal(err)
		}
	}
	m.Starttime++
	write(m)
	if cancelRun(root, id, io.Discard) == nil || cmd.Process.Signal(syscall.Signal(0)) != nil || auditCount(t) != 0 {
		t.Fatal("stale identity")
	}
	m.Starttime--
	write(m)
	f.Close()
	out.Reset()
	if err = cancelRun(root, id, &out); err != nil || !strings.Contains(out.String(), "cancelled") {
		t.Fatal(err, out.String())
	}
	out.Reset()
	if err = cancelRun(root, id, &out); err != nil || !strings.Contains(out.String(), "already_ended") {
		t.Fatal(err, out.String())
	}
	dir := auditDir()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	var row store.AuditEvent
	if json.Unmarshal(raw, &row) != nil {
		t.Fatal(string(raw))
	}
	hash := func(s string) string { sum := sha256.Sum256([]byte(s)); return fmt.Sprintf("%x", sum[:8]) }
	if row.Stage != "cancel_run" || row.Tool != "detached" || row.Outcome != "cancelled" || row.Status != "cancelled" || row.TimeMS <= 0 || row.Operation != hash(id) || row.Principal != hash(fmt.Sprintf("uid:%d", os.Geteuid())) {
		t.Fatal(string(raw))
	}
	if row.TaskID != "" || row.ExitCode != nil {
		t.Fatal(string(raw))
	}
	for _, leak := range []string{"pid", "prompt", id} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("audit leaked %q: %s", leak, raw)
		}
	}
}

// TestDetachedCancelKillsWhatTheLeaderLeft: the lock is released when the leader
// exits, but a member of its group that ignores SIGTERM must not outlive the
// cancellation. "cancelled" is reported only once that member is gone too, and a
// leader that merely drops its lock while it keeps running is not "cancelled" at all.
func TestDetachedCancelKillsWhatTheLeaderLeft(t *testing.T) {
	switch os.Getenv("R47_LEFTOVER") {
	case "leader":
		lock, err := adoptDetachedLock()
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		child := exec.Command(os.Args[0], "-test.run=^TestDetachedCancelKillsWhatTheLeaderLeft$")
		child.Env = replaceEnv(os.Environ(), "R47_LEFTOVER=stubborn")
		child.Stdout = os.Stdout
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(os.Stdout, "ready %d\n", child.Process.Pid)
		time.Sleep(10 * time.Second)
		return
	case "stubborn":
		signal.Ignore(syscall.SIGTERM)
		// Armed: from here on the TERM that stops the run does not stop this one.
		fmt.Fprintln(os.Stdout, "armed")
		time.Sleep(10 * time.Second)
		return
	}
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root, err := runsRoot(true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	id := strings.Repeat("c", 32)
	f, err := root.OpenFile(id+".lock", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDetachedCancelKillsWhatTheLeaderLeft$")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{f}
	cmd.Env = replaceEnv(os.Environ(), "R47_LEFTOVER=leader", "LYON_DETACHED_LOCK_FD=3", "LYON_DETACHED_RUN_ID="+id)
	cmd.Stderr = os.Stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	var ready string
	var stubborn int
	lines := bufio.NewReader(pipe)
	if _, err := fmt.Fscan(lines, &ready, &stubborn); err != nil || ready != "ready" || stubborn <= 0 {
		t.Fatal(ready, stubborn, err)
	}
	if _, err := lines.ReadString('\n'); err != nil { // the rest of the "ready" line
		t.Fatal(err)
	}
	if armed, err := lines.ReadString('\n'); err != nil || armed != "armed\n" {
		t.Fatalf("the leader's child did not arm itself: %q %v", armed, err)
	}
	if group, err := syscall.Getpgid(stubborn); err != nil || group != cmd.Process.Pid {
		t.Fatalf("the leader's child %d is in group %d, not the leader's %d: %v", stubborn, group, cmd.Process.Pid, err)
	}
	f.Close()
	var out bytes.Buffer
	if err = cancelRun(root, id, &out); err != nil || !strings.Contains(out.String(), "cancelled") {
		t.Fatal(err, out.String())
	}
	if !leaderGone(stubborn) {
		t.Fatalf("the leader's child %d outlived the cancellation", stubborn)
	}
	if err := syscall.Kill(stubborn, syscall.SIGTERM); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("the leader's child %d still takes signals: %v", stubborn, err)
	}
	if auditCount(t) != 1 {
		t.Fatal("the confirmed cancellation was not audited once")
	}
}

// replaceEnv sets each NAME=value entry in env, replacing an earlier entry of the same
// name, so a helper process sees the role the test chose and not the one it inherited.
func replaceEnv(env []string, set ...string) []string {
	name := func(kv string) string { k, _, _ := strings.Cut(kv, "="); return k }
	out := env[:0:0]
	for _, kv := range env {
		keep := true
		for _, s := range set {
			if name(s) == name(kv) {
				keep = false
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return append(out, set...)
}

func TestDetachedCancelSelf(t *testing.T) {
	id := strings.Repeat("c", 32)
	if os.Getenv("R41_HELPER") == "group-member" {
		if err := runControl(cliOptions{CancelRun: id}, io.Discard); !errors.Is(err, os.ErrPermission) {
			t.Fatal("own process group cancellation", err)
		}
		return
	}
	if os.Getenv("R41_HELPER") == "self-leader" {
		root, err := runsRoot(false)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		f, err := root.OpenFile(id+".lock", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		st, err := groupStart(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		if err = json.NewEncoder(f).Encode(runMeta{os.Getpid(), st, time.Now().UnixMilli()}); err != nil {
			t.Fatal(err)
		}
		if err = f.Sync(); err != nil {
			t.Fatal(err)
		}
		if err := cancelRun(root, id, io.Discard); !errors.Is(err, os.ErrPermission) {
			t.Fatal("self cancellation", err)
		}
		member := exec.Command(os.Args[0], "-test.run=^TestDetachedCancelSelf$")
		member.Env = append(os.Environ(), "R41_HELPER=group-member")
		if out, err := member.CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
		return
	}
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root, err := runsRoot(true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDetachedCancelSelf$")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = append(os.Environ(), "R41_HELPER=self-leader")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper did not survive: %v\n%s", err, out)
	}
	if auditCount(t) != 0 {
		t.Fatal("audited a refused cancel")
	}
}

func TestDetachedRunsRoot(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	data := filepath.Join(os.Getenv("XDG_DATA_HOME"), "lyon-business")
	id := strings.Repeat("0", 32)
	if _, err := runsRoot(false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing runs root: %v", err)
	}
	var out, stderr bytes.Buffer
	if code := Run([]string{"--list-runs"}, nil, &out, &stderr); code != 0 || out.String() != "[]\n" || stderr.Len() != 0 {
		t.Fatalf("list without runs: %d %q %q", code, out.String(), stderr.String())
	}
	for _, args := range [][]string{{"--follow-run=" + id}, {"--cancel-run", id}} {
		out.Reset()
		stderr.Reset()
		if code := Run(args, nil, &out, &stderr); code != 1 || out.Len() != 0 || stderr.Len() == 0 {
			t.Fatalf("%s without runs: %d %q %q", strings.Join(args, " "), code, out.String(), stderr.String())
		}
	}
	if _, err := os.Stat(data); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read commands created the data directory")
	}
	root, err := runsRoot(true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	info, err := os.Stat(filepath.Join(data, "runs"))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatal(info, err)
	}
	out.Reset()
	if code := Run([]string{"--list-runs"}, nil, &out, &stderr); code != 0 || out.String() != "[]\n" {
		t.Fatalf("empty list: %d %q", code, out.String())
	}
	good := strings.Repeat("1", 32)
	f, err := root.OpenFile(good+".lock", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	type row struct {
		ID     string `json:"run_id"`
		Status string `json:"status"`
	}
	list := func() ([]row, error) {
		t.Helper()
		out.Reset()
		var rows []row
		if err := listRuns(root, &out); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(out.Bytes(), &rows); err != nil {
			t.Fatal(err, out.String())
		}
		return rows, nil
	}
	rows, err := list()
	if err != nil || len(rows) != 1 || rows[0].ID != good || rows[0].Status != "running" {
		t.Fatal(rows, err)
	}
	for _, name := range []string{"foo.lock", ".lock", "abc.lock", strings.Repeat("A", 32) + ".lock", strings.Repeat("a", 31) + ".lock", strings.Repeat("a", 33) + ".lock", good + ".lock.copy", "notes.txt", strings.Repeat("a", 32) + ".jsonl", strings.Repeat("a", 32) + ".stderr"} {
		h, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(name, err)
		}
		h.Close()
	}
	if rows, err = list(); err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	runs := filepath.Join(data, "runs")
	cases := []struct {
		name  string
		plant func(path string) error
	}{
		{"symlink", func(path string) error { return os.Symlink(filepath.Join(runs, good+".lock"), path) }},
		{"public mode", func(path string) error {
			if err := os.WriteFile(path, nil, 0600); err != nil {
				return err
			}
			return os.Chmod(path, 0644)
		}},
		{"directory", func(path string) error { return os.Mkdir(path, 0700) }},
		{"fifo", func(path string) error { return syscall.Mkfifo(path, 0600) }},
		{"hard link", func(path string) error { return os.Link(filepath.Join(runs, good+".lock"), path) }},
	}
	for i, tc := range cases {
		path := filepath.Join(runs, strings.Repeat(strconv.Itoa(i+2), 32)+".lock")
		if err := tc.plant(path); err != nil {
			t.Fatal(tc.name, err)
		}
		if rows, err = list(); !errors.Is(err, os.ErrPermission) {
			t.Errorf("%s: listed %v (%v)", tc.name, rows, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(tc.name, err)
		}
		if rows, err = list(); err != nil || len(rows) != 1 {
			t.Fatalf("%s: %v %v", tc.name, rows, err)
		}
	}
}
