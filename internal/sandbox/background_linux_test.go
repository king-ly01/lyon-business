package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBackgroundHostKilled(t *testing.T) {
	if path := os.Getenv("LYON_TEST_TREE_FILE"); path != "" {
		cmd := exec.Command("/bin/sh", "-c", `sh -c 'sleep 30 & echo "$PPID $$ $!" > "$LYON_TEST_TREE_FILE"; wait' & wait`)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cleanup, err := StartBackground(cmd)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		_ = cmd.Wait()
		return
	}
	path := filepath.Join(t.TempDir(), "pids")
	host := exec.Command(os.Args[0], "-test.run=^TestBackgroundHostKilled$")
	host.Env = append(os.Environ(), "LYON_TEST_TREE_FILE="+path)
	host.Stderr = os.Stderr
	if err := host.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if host.ProcessState == nil {
			_ = host.Process.Kill()
			_ = host.Wait()
		}
	}()
	var pids [3]int
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(path)
		if _, err := fmt.Sscan(string(data), &pids[0], &pids[1], &pids[2]); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("tree did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	pgid, err := syscall.Getpgid(pids[0])
	if err != nil || pgid <= 1 || pgid == syscall.Getpgrp() {
		t.Fatal(pgid, err)
	}
	defer syscall.Kill(-pgid, syscall.SIGKILL)
	if err := host.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = host.Wait()
	deadline = time.Now().Add(2 * time.Second)
	for _, pid := range pids {
		for {
			stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			if os.IsNotExist(err) || strings.Contains(string(stat), ") Z ") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("process %d survived host SIGKILL", pid)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestBackgroundCleanup(t *testing.T) {
	cmd := exec.Command("/bin/true")
	cleanup, err := StartBackground(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if cleanup == nil {
		t.Fatal("missing cleanup")
	}
	defer cleanup()
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil || pgid == cmd.Process.Pid {
		t.Fatal(pgid, err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	cleanup()
	if err := syscall.Kill(pgid, 0); err != syscall.ESRCH {
		t.Fatal("watcher not reaped", err)
	}
}

func TestBackgroundStartFailure(t *testing.T) {
	cmd := exec.Command(filepath.Join(t.TempDir(), "missing"))
	if cleanup, err := StartBackground(cmd); err == nil {
		cleanup()
		t.Fatal("started missing executable")
	}
	if pgid := cmd.SysProcAttr.Pgid; pgid <= 1 || syscall.Kill(pgid, 0) != syscall.ESRCH {
		t.Fatal("watcher not reaped on start failure", pgid)
	}
}
