package tools

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
)

func TestSessionReapAfterKill(t *testing.T) {
	const child = "LYON_BUSINESS_TEST_REAP_CHILD"
	if ws := os.Getenv(child); ws != "" && os.Getenv("XDG_CONFIG_HOME") == filepath.Join(ws, "..", "config") {
		p, err := NewTaskManager().sessionTemp(tempKey{ws, "child", ws})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(p, "nested"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Fatal(syscall.Kill(os.Getpid(), syscall.SIGKILL))
	}
	ws := filepath.Join(t.TempDir(), "workspace")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(ws, "..", "config"))
	cmd := exec.Command(os.Args[0], "-test.run=^TestSessionReapAfterKill$")
	cmd.Env = append(os.Environ(), child+"="+ws)
	if out, err := cmd.CombinedOutput(); err == nil || cmd.ProcessState == nil || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected SIGKILL: %v %s", err, out)
	}
	entries, err := os.ReadDir(ws)
	if err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
	name := entries[0].Name()
	path := filepath.Join(ws, name)
	cfg, _ := config.ConfigDir()
	proof := filepath.Join(cfg, "session-temps", name)
	data, err := os.ReadFile(proof)
	if err != nil {
		t.Fatal(err)
	}
	var r sessionReceipt
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	age := func(p string) { must(os.Chtimes(p, old, old)) }
	write := func(rec sessionReceipt) {
		data, err := json.Marshal(rec)
		must(err)
		must(os.WriteFile(proof, data, 0600))
		age(proof)
	}
	check := func(p string, gone bool) {
		t.Helper()
		tm := NewTaskManager()
		fresh, err := tm.sessionTemp(tempKey{ws, "new", ws})
		must(err)
		tm.KillAll()
		if _, err := os.Lstat(fresh); !os.IsNotExist(err) {
			t.Fatal("normal cleanup failed", err)
		}
		if _, err := os.Lstat(p); (gone && !os.IsNotExist(err)) || (!gone && err != nil) {
			t.Fatalf("%s gone=%t: %v", p, gone, err)
		}
	}
	age(path)
	age(proof)
	check(path, false) // creation timestamp is fresh
	r.Created = old.UnixNano()
	for _, change := range []func(*sessionReceipt){
		func(s *sessionReceipt) { s.PID = int32(os.Getpid()) },
		func(s *sessionReceipt) { s.PID = 0 },
		func(s *sessionReceipt) { s.Base += "-other" },
		func(s *sessionReceipt) { s.Parent.Ino++ },
		func(s *sessionReceipt) { s.Dir.Dev++ },
		func(s *sessionReceipt) { s.Dir.UID++ },
	} {
		bad := r
		change(&bad)
		write(bad)
		check(path, false)
	}
	write(r)
	must(os.Rename(ws, ws+".original"))
	must(os.Mkdir(ws, 0700))
	must(os.Rename(filepath.Join(ws+".original", name), path))
	check(path, false) // original directory under a replaced base
	must(os.Rename(path, filepath.Join(ws+".original", name)))
	must(os.Remove(ws))
	must(os.Rename(ws+".original", ws))
	must(os.Chtimes(path, time.Now(), time.Now()))
	check(path, false) // recently used directory
	age(path)
	must(os.Chmod(proof, 0644))
	check(path, false)
	must(os.Chmod(proof, 0600))
	must(os.Chmod(path, 0755))
	check(path, false)
	must(os.Chmod(path, 0700))
	must(os.Rename(path, path+".saved"))
	must(os.Symlink(path+".saved", path))
	check(path, false)
	must(os.Remove(path))
	must(os.Mkdir(path, 0700))
	age(path)
	check(path, false)
	must(os.Remove(path))
	must(os.Rename(path+".saved", path))
	must(os.Rename(proof, proof+".saved"))
	must(os.Symlink(proof+".saved", proof))
	check(path, false)
	must(os.Remove(proof))
	must(os.WriteFile(filepath.Join(path, ".lyon-business-session"), data, 0600))
	age(path)
	check(path, false) // no external receipt
	must(os.Rename(proof+".saved", proof))
	outside := t.TempDir()
	must(os.Symlink(outside, filepath.Join(path, "link")))
	age(path)
	check(path, true)
	if _, err := os.Stat(outside); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(proof); !os.IsNotExist(err) {
		t.Fatal("receipt left behind", err)
	}
}

func TestSessionReapStore(t *testing.T) {
	ws, xdg := t.TempDir(), t.TempDir()
	for _, dir := range []string{ws, xdg} {
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("XDG_CONFIG_HOME", ws)
	if sessionStore(ws) != nil {
		t.Fatal("trusted workspace config")
	}
	if _, err := os.Stat(filepath.Join(ws, "lyon-business")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", xdg)
	cfg, _ := config.ConfigDir()
	if err := os.Symlink(ws, cfg); err != nil {
		t.Fatal(err)
	}
	if sessionStore(ws) != nil {
		t.Fatal("trusted symlinked config")
	}
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	tm := NewTaskManager()
	p, err := tm.sessionTemp(tempKey{ws, "normal", ws})
	if err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(cfg, "session-temps")
	proof := filepath.Join(store, filepath.Base(p))
	for path, mode := range map[string]os.FileMode{store: 0700, proof: 0600} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Fatal(info, err)
		}
	}
	tm.KillAll()
	if _, err := os.Stat(proof); !os.IsNotExist(err) {
		t.Fatal("normal cleanup left receipt", err)
	}
	if err := os.Chmod(store, 0755); err != nil {
		t.Fatal(err)
	}
	p, err = tm.sessionTemp(tempKey{ws, "unsafe", ws})
	if err != nil {
		t.Fatal(err)
	}
	tm.KillAll()
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("unsafe store blocked normal cleanup", err)
	}
	if sessionStore(ws) != nil {
		t.Fatal("trusted public store")
	}
}

func TestSessionReapBudget(t *testing.T) {
	base := t.TempDir()
	dir, err := os.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	path := filepath.Join(base, "candidate")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(path, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	id, _, ok := sessionStat(int(dir.Fd()), "candidate")
	budget := 1
	if !ok || removeSessionDir(int(dir.Fd()), "candidate", id, time.Now(), &budget, 0) {
		t.Fatal("exceeded scan budget")
	}
	if entries, err := os.ReadDir(path); err != nil || len(entries) != 2 {
		t.Fatal(entries, err)
	}
}
