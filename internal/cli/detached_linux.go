//go:build linux

package cli

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/store"
	"golang.org/x/sys/unix"
)

type runMeta struct {
	PID       int    `json:"pid"`
	Starttime uint64 `json:"starttime"`
	StartedAt int64  `json:"started_at"`
}

func validID(id string) bool { return len(id) == 32 && strings.Trim(id, "0123456789abcdef") == "" }

func runsRoot(create bool) (*os.Root, error) {
	dir, err := config.DataDir()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "runs")
	if create {
		if err = os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
		if err = os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	private := func(fi os.FileInfo) bool {
		return fi != nil && fi.IsDir() && fi.Mode()&^os.ModeDir == 0700 && fi.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid())
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !private(info) {
		return nil, os.ErrPermission
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	current, err := root.Stat(".")
	if err != nil || !private(current) || !os.SameFile(info, current) {
		root.Close()
		return nil, os.ErrPermission
	}
	return root, nil
}

func runControl(o cliOptions, out io.Writer) error {
	root, err := runsRoot(o.Detach)
	if errors.Is(err, os.ErrNotExist) && o.ListRuns {
		return json.NewEncoder(out).Encode([]runSummary{})
	}
	if err != nil {
		return err
	}
	defer root.Close()
	switch {
	case o.Detach:
		return launch(root, o, out)
	case o.ListRuns:
		return listRuns(root, out)
	case o.FollowRun != "":
		return follow(root, o.FollowRun, out)
	default:
		return cancelRun(root, o.CancelRun, out)
	}
}

func moveLock(f *os.File) (*os.File, error) {
	if f.Fd() > 2 {
		return f, nil
	}
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 3)
	f.Close()
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), f.Name()), nil
}

func launch(root *os.Root, o cliOptions, out io.Writer) error {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	id := hex.EncodeToString(b[:])
	var files []*os.File
	var names []string
	started := false
	defer func() {
		for _, f := range files {
			f.Close()
		}
		if !started {
			for _, name := range names {
				root.Remove(name)
			}
		}
	}()
	for _, suffix := range []string{".lock", ".jsonl", ".stderr"} {
		name := id + suffix
		f, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
		if err != nil {
			return err
		}
		names = append(names, name)
		if suffix == ".lock" {
			f, err = moveLock(f)
			if err != nil {
				return err
			}
		}
		files = append(files, f)
		if err = store.CheckPrivateFile(f); err != nil {
			return err
		}
		if suffix == ".lock" {
			if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				return err
			}
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, o.workerArgs...)
	cmd.Stdout = files[1]
	cmd.Stderr = files[2]
	cmd.ExtraFiles = []*os.File{files[0]}
	cmd.Env = append(os.Environ(), "LYON_DETACHED_LOCK_FD=3", "LYON_DETACHED_RUN_ID="+id)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	pipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		pipe.Close()
		return err
	}
	_, err = io.WriteString(pipe, o.Prompt)
	if err = errors.Join(err, pipe.Close()); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return err
	}
	started = true
	cmd.Process.Release()
	return json.NewEncoder(out).Encode(map[string]string{"run_id": id, "status": "started"})
}

func groupStart(pid int) (uint64, error) {
	if pid <= 1 {
		return 0, os.ErrPermission
	}
	path := fmt.Sprintf("/proc/%d/stat", pid)
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return 0, os.ErrPermission
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return 0, err
	}
	return parseStat(string(raw), pid)
}

// parseStat returns the start time from a /proc/<pid>/stat line and accepts
// only pid's own line for a live process that leads its session and process
// group. A zombie or dead leader keeps its ids but cannot be signalled.
func parseStat(s string, pid int) (uint64, error) {
	if !strings.HasPrefix(s, fmt.Sprintf("%d (", pid)) {
		return 0, os.ErrPermission
	}
	end := strings.LastIndexByte(s, ')')
	if end < 0 {
		return 0, os.ErrPermission
	}
	fields := strings.Fields(s[end+1:])
	if len(fields) < 20 || fields[2] != strconv.Itoa(pid) || fields[3] != strconv.Itoa(pid) || fields[0] == "Z" || fields[0] == "X" {
		return 0, os.ErrPermission
	}
	return strconv.ParseUint(fields[19], 10, 64)
}

func adoptDetachedLock() (*os.File, error) {
	if os.Getenv("LYON_DETACHED_LOCK_FD") != "3" {
		return nil, os.ErrPermission
	}
	if _, err := unix.FcntlInt(3, unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
		return nil, err
	}
	signal.Ignore(syscall.SIGHUP)
	id := os.Getenv("LYON_DETACHED_RUN_ID")
	os.Unsetenv("LYON_DETACHED_RUN_ID")
	os.Unsetenv("LYON_DETACHED_LOCK_FD")
	if !validID(id) {
		return nil, os.ErrPermission
	}
	lock := os.NewFile(3, "lock")
	ok := false
	defer func() {
		if !ok {
			lock.Close()
		}
	}()
	if err := store.CheckPrivateFile(lock); err != nil {
		return nil, err
	}
	root, err := runsRoot(false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	named, err := openRun(root, id, ".lock")
	if err != nil {
		return nil, err
	}
	defer named.Close()
	if done, err := ended(named); err != nil || done {
		return nil, os.ErrPermission
	}
	info, err := named.Stat()
	actual, e := lock.Stat()
	if err != nil || e != nil || !os.SameFile(info, actual) || actual.Size() != 0 {
		return nil, os.ErrPermission
	}
	if err = syscall.Flock(3, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, err
	}
	pid := os.Getpid()
	st, err := groupStart(pid)
	if err != nil {
		return nil, err
	}
	if err = json.NewEncoder(lock).Encode(runMeta{pid, st, time.Now().UnixMilli()}); err != nil {
		return nil, err
	}
	if err = lock.Sync(); err != nil {
		return nil, err
	}
	ok = true
	return lock, nil
}

func openRun(root *os.Root, id, suffix string) (*os.File, error) {
	if !validID(id) {
		return nil, errors.New("invalid run ID")
	}
	before, err := root.Lstat(id + suffix)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, os.ErrPermission
	}
	f, err := root.OpenFile(id+suffix, store.ReadNoFollow, 0)
	if err != nil {
		return nil, err
	}
	actual, err := f.Stat()
	if err != nil || !os.SameFile(before, actual) {
		f.Close()
		return nil, os.ErrPermission
	}
	if err = store.CheckPrivateFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func ended(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

func readMeta(f *os.File) (m runMeta, err error) {
	var b [1024]byte
	n, err := f.ReadAt(b[:], 0)
	if err != io.EOF {
		return m, os.ErrInvalid
	}
	err = json.Unmarshal(b[:n], &m)
	return
}

type runSummary struct {
	ID      string `json:"run_id"`
	Status  string `json:"status"`
	Started int64  `json:"started_at"`
}

func listRuns(root *os.Root, out io.Writer) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	rows := []runSummary{}
	for _, entry := range entries {
		id, found := strings.CutSuffix(entry.Name(), ".lock")
		if !found || !validID(id) {
			continue
		}
		f, err := openRun(root, id, ".lock")
		if err != nil {
			return err
		}
		done, err := ended(f)
		m, _ := readMeta(f)
		f.Close()
		if err != nil {
			return err
		}
		status := "running"
		if done {
			status = "ended"
		}
		rows = append(rows, runSummary{id, status, m.StartedAt})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Started < rows[j].Started })
	return json.NewEncoder(out).Encode(rows)
}

func auditCancel(id string) error {
	s, err := store.Open()
	if err != nil {
		return err
	}
	return s.Audit(store.AuditEvent{Stage: "cancel_run", Tool: "detached", Operation: id, Outcome: "cancelled", Status: "cancelled"})
}

func cancelRun(root *os.Root, id string, out io.Writer) error {
	lock, err := openRun(root, id, ".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	reportCancellation := func(status string) error {
		var auditErr error
		if status == "cancelled" {
			auditErr = auditCancel(id)
		}
		return errors.Join(json.NewEncoder(out).Encode(map[string]string{"run_id": id, "status": status}), auditErr)
	}
	status := "already_ended"
	var target runMeta
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		done, err := ended(lock)
		if err != nil {
			return err
		}
		if done {
			return reportCancellation(status)
		}
		m, err := readMeta(lock)
		if err != nil && sig == syscall.SIGTERM {
			deadline := time.Now().Add(time.Second)
			for err != nil && time.Now().Before(deadline) {
				info, e := lock.Stat()
				if e != nil || info.Size() != 0 {
					break
				}
				if done, e := ended(lock); e != nil {
					return e
				} else if done {
					return reportCancellation(status)
				}
				time.Sleep(10 * time.Millisecond)
				m, err = readMeta(lock)
			}
		}
		if err != nil {
			return err
		}
		if m.PID == os.Getpid() || m.PID == syscall.Getpgrp() {
			return os.ErrPermission
		}
		if sig == syscall.SIGTERM {
			target = m
		}
		st, err := groupStart(m.PID)
		if err != nil || m != target || st != m.Starttime {
			return os.ErrPermission
		}
		done, err = ended(lock)
		if err != nil {
			return err
		}
		if done {
			return reportCancellation(status)
		}
		if err = syscall.Kill(-m.PID, sig); err != nil && err != syscall.ESRCH {
			return err
		}
		status = "cancelled"
		wait := 3 * time.Second
		if sig == syscall.SIGKILL {
			wait = 2 * time.Second
		}
		deadline := time.Now().Add(wait)
		for time.Now().Before(deadline) {
			done, err := ended(lock)
			if err != nil {
				return err
			}
			if done {
				// The lock goes as the run shuts down; "cancelled" means the leader is
				// gone and nothing it left in its process group runs any more.
				if err := confirmExit(m.PID, exitWait); err != nil {
					return err
				}
				return reportCancellation(status)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	return errors.New("run did not release lock")
}

// exitWait bounds how long a cancelled run's leader and group are given to go away.
const exitWait = 2 * time.Second

// leaderGone reports whether pid no longer runs: /proc holds no such process or only
// its zombie. The leader is not this process's child, so nobody waits for it here; its
// stat line is the only record of its exit.
func leaderGone(pid int) bool {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		return false
	}
	state := strings.Fields(string(raw[strings.LastIndexByte(string(raw), ')')+1:]))
	return len(state) > 0 && (state[0] == "Z" || state[0] == "X")
}

// confirmExit waits for the leader to exit, then kills what it left in its process
// group and waits for the group to run dry: a member that ignored the TERM would
// otherwise outlive a cancellation reported as complete.
func confirmExit(pid int, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for !leaderGone(pid) {
		if time.Now().After(deadline) {
			return fmt.Errorf("run leader %d released its lock without exiting", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		return err
	}
	for {
		live, err := sandbox.LiveGroupMembers(pid)
		if err != nil {
			return err
		}
		if live == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("run left %d process(es) running in group %d", live, pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type runTail struct {
	sawResultOK, sawError bool
	runEndOK              *bool
	partial               []byte
}

func (t *runTail) line(line []byte) {
	var ev struct {
		Type string `json:"type"`
		OK   *bool  `json:"ok"`
	}
	if json.Unmarshal(line, &ev) != nil || ev.Type == "" {
		t.sawError = true
		return
	}
	switch ev.Type {
	case "result":
		t.sawResultOK = ev.OK != nil && *ev.OK
		t.sawError = t.sawError || ev.OK != nil && !*ev.OK
	case "error":
		t.sawError = true
	case "run_end":
		t.runEndOK = ev.OK
	}
}

func follow(root *os.Root, id string, out io.Writer) error {
	lock, err := openRun(root, id, ".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	f, err := openRun(root, id, ".jsonl")
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var tail runTail
	done := false
	for {
		part, err := r.ReadSlice('\n')
		if len(tail.partial)+len(part) > 8<<20 {
			return errors.New("run line exceeds 8 MiB")
		}
		tail.partial = append(tail.partial, part...)
		switch err {
		case nil:
			tail.line(tail.partial)
			if _, err = out.Write(tail.partial); err != nil {
				return err
			}
			if err = flushRun(out); err != nil {
				return err
			}
			tail.partial = tail.partial[:0]
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			if done {
				if tail.sawResultOK && (tail.runEndOK == nil || *tail.runEndOK) && !tail.sawError && len(tail.partial) == 0 {
					return nil
				}
				return errors.New("run failed or incomplete")
			}
			done, err = ended(lock)
			if err != nil {
				return err
			}
			if !done {
				time.Sleep(50 * time.Millisecond)
			}
		default:
			return err
		}
	}
}
