package sandbox

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestMain(m *testing.M) {
	DispatchTrialWorker()
	os.Exit(m.Run())
}

func TestApplyWorkerHandshake(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	t.Setenv(NetworkEnv, "deny")
	for _, approve := range []byte{0, 1} {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, applyFlag, `echo stdout & echo stderr 1>&2 & echo hello>out.txt`)
		cmd.Dir = ws
		var diag bytes.Buffer
		cmd.Stderr = &diag
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var ready [len("snapshot ready v4\n")]byte
		if _, err := io.ReadFull(out, ready[:]); err != nil || string(ready[:]) != "snapshot ready v4\n" {
			in.Close()
			cmd.Wait()
			t.Fatalf("handshake: %q %v %s", ready, err, diag.String())
		}
		_, writeErr := in.Write([]byte{approve})
		in.Close()
		wire, readErr := io.ReadAll(out)
		waitErr := cmd.Wait()
		if err := errors.Join(writeErr, readErr); err != nil {
			t.Fatal(err)
		}
		if approve == 0 {
			if cmd.ProcessState.ExitCode() != 126 || len(wire) != 0 || !strings.Contains(diag.String(), "cancelled before launch") {
				t.Fatalf("rejected: %x %v %s", wire, waitErr, diag.String())
			}
			continue
		}
		if waitErr != nil || len(wire) < 12 || binary.LittleEndian.Uint32(wire) != 0 {
			t.Fatalf("worker: %x %v %s", wire, waitErr, diag.String())
		}
		end := 8 + int(binary.LittleEndian.Uint32(wire[4:]))
		if end+11 > len(wire) || !bytes.Contains(wire[8:end], []byte(`"op":"create","path":"out.txt"`)) || string(wire[end:end+7]) != "hello\r\n" {
			t.Fatalf("bad diff: %q", wire)
		}
		output := wire[end+11:]
		if int(binary.LittleEndian.Uint32(wire[end+7:])) != len(output) || !bytes.Contains(output, []byte("stdout")) || !bytes.Contains(output, []byte("stderr")) {
			t.Fatalf("bad combined output: %q", wire)
		}
		if _, err := os.Stat(filepath.Join(ws, "out.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("workspace changed: %v", err)
		}
	}
}

func TestApplyWorkerSubdirModifyAndDelete(t *testing.T) {
	ws := t.TempDir()
	if err := os.Mkdir(filepath.Join(ws, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"keep.txt", "obsolete.txt"} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(NetworkEnv, "deny")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, applyFlag, `echo QA42_NEW>sub\new.txt&echo QA42_CHANGED>keep.txt&powershell -NoProfile -Command [IO.File]::Delete([IO.Path]::Combine([Environment]::CurrentDirectory,'obsolete.txt'))`)
	cmd.Dir = ws
	cmd.Stdin = bytes.NewReader([]byte{1})
	var diag bytes.Buffer
	cmd.Stderr = &diag
	data, err := cmd.Output()
	wire, ready := bytes.CutPrefix(data, []byte("snapshot ready v4\n"))
	if err != nil || !ready || len(wire) < 12 || binary.LittleEndian.Uint32(wire) != 0 {
		t.Fatalf("apply worker: %v %s %q", err, diag.String(), data)
	}
	end := 8 + int(binary.LittleEndian.Uint32(wire[4:]))
	var manifest struct{ Ops []applyOp }
	if end > len(wire)-4 || json.Unmarshal(wire[8:end], &manifest) != nil || len(manifest.Ops) != 3 {
		t.Fatalf("invalid diff: %q", wire)
	}
	for i, want := range []string{"modify keep.txt", "delete obsolete.txt", "create sub/new.txt"} {
		op := manifest.Ops[i]
		if op.Op+" "+op.Path != want {
			t.Fatalf("want %s, got %+v", want, op)
		}
	}
	if !bytes.HasPrefix(wire[end:], []byte("QA42_CHANGED\r\nQA42_NEW\r\n")) {
		t.Fatalf("unexpected payload: %q", wire[end:])
	}
}

func TestWorkerConsoleBreakBeforeApproval(t *testing.T) {
	if cp, _ := windows.GetConsoleCP(); cp == 0 {
		t.Skip("requires an attached Windows console")
	}
	root, ws := t.TempDir(), t.TempDir()
	t.Setenv("TEMP", root)
	t.Setenv("TMP", root)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, workerFlag, "echo unexpected")
	cmd.Dir = ws
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var diag bytes.Buffer
	cmd.Stderr = &diag
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var ready [len("snapshot ready v2\n")]byte
	if _, err := io.ReadFull(out, ready[:]); err != nil || string(ready[:]) != "snapshot ready v2\n" {
		in.Close()
		cmd.Wait()
		t.Fatalf("handshake: %v %q %s", err, ready, diag.String())
	}
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(cmd.Process.Pid)); err != nil {
		in.Close()
		cmd.Wait()
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 126 || !strings.Contains(diag.String(), "context canceled") {
		t.Fatalf("console break: %v %s", err, diag.String())
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("snapshot residue: %v %v", entries, err)
	}
}

func TestContainerInterruptCleansUp(t *testing.T) {
	root := t.TempDir()
	before := appContainerProfiles(t)
	captureContainerOutput(t)
	setContainerTimeout(t, 15*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	marker := filepath.Join(root, "started")
	go func() {
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := os.Stat(marker); err == nil {
					cancel()
					return
				}
			}
		}
	}()
	_, err := runContainerContext(ctx, root, `echo ready>started & for /l %i in (1,0,2) do echo x>nul`)
	if !errors.Is(err, context.Canceled) || errors.Is(err, errContainerTimeout) {
		t.Fatalf("interrupt: %v", err)
	}
	assertNoPrivateTemp(t, root)
	assertProfilesGone(t, before)
}

func TestTrialWorkerHandshakeAndDiscard(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TEMP", root)
	t.Setenv("TMP", root)
	t.Setenv("LYON_SHELL_NETWORK", "deny")
	ws := filepath.Join(root, "work")
	if err := os.Mkdir(ws, 0700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"seed.txt": "original", ".env": "private", ".lyon-business-tmp": "reserved"} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	before := appContainerProfiles(t)
	declined := errors.New("policy changed")
	code, output, err := RunTrial(ws, "echo started", func() error { return declined })
	if !errors.Is(err, declined) || code != -1 || strings.Contains(output, "started") {
		t.Fatalf("cancel: exit=%d output=%q err=%v", code, output, err)
	}
	code, output, err = RunTrial(ws, `type seed.txt & echo changed>seed.txt & type seed.txt & (if exist .env echo unexpected) & exit /b 126`, func() error { return nil })
	if err != nil || code != 126 || !strings.Contains(output, "original") || !strings.Contains(output, "changed") || strings.Contains(output, "unexpected") {
		t.Fatalf("trial: exit=%d output=%q err=%v", code, output, err)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "seed.txt")); err != nil || string(b) != "original" {
		t.Fatalf("source changed: %q, %v", b, err)
	}
	code, output, err = RunTrial(ws, `for /l %i in (1,1,2000) do @echo 1234567890123456789012345678901234567890`, func() error { return nil })
	if err != nil || code != 0 || len(output) != 65536 || !strings.HasSuffix(output, "[output truncated]\n") {
		t.Fatalf("truncated output: exit=%d bytes=%d err=%v", code, len(output), err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "work" || !slices.Equal(before, appContainerProfiles(t)) {
		t.Fatalf("trial cleanup: entries=%v err=%v", entries, err)
	}
}

// TestLongPathRefusesWhatItCannotResolve: the long form of a short path is the
// resolved directory, and anything that cannot be resolved to one is an error, never
// the path as given.
func TestLongPathRefusesWhatItCannotResolve(t *testing.T) {
	long, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	short, err := shortPath(long)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := longPath(short); err != nil || !strings.EqualFold(got, long) {
		t.Fatalf("longPath(%q) = %q, %v; want %q", short, got, err, long)
	}
	file := filepath.Join(long, "file")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(long, "missing"), file, long + string(filepath.Separator) + ".." + string(filepath.Separator) + "missing"} {
		if got, err := longPath(path); err == nil || got != "" {
			t.Fatalf("longPath(%q) = %q, %v; want it refused", path, got, err)
		}
	}
}

// TestTrialRootStaysPinnedAcrossApproval: between "snapshot ready" and the approval,
// the snapshot root and its work directory cannot be renamed, removed or replaced,
// so what the grant later descends into is the directory the worker copied. They
// are released for the cleanup once the worker ends.
func TestTrialRootStaysPinnedAcrossApproval(t *testing.T) {
	temp, ws := t.TempDir(), t.TempDir()
	t.Setenv("TEMP", temp)
	t.Setenv("TMP", temp)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, workerFlag, "echo unexpected")
	cmd.Dir = ws
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var diag bytes.Buffer
	cmd.Stderr = &diag
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var ready [len("snapshot ready v2\n")]byte
	if _, err := io.ReadFull(out, ready[:]); err != nil || string(ready[:]) != "snapshot ready v2\n" {
		in.Close()
		cmd.Wait()
		t.Fatalf("handshake: %v %q %s", err, ready, diag.String())
	}
	entries, err := os.ReadDir(temp)
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "lyon-business-trial-") {
		in.Close()
		cmd.Wait()
		t.Fatalf("trial root: %v %v", entries, err)
	}
	root := filepath.Join(temp, entries[0].Name())
	work := filepath.Join(root, "work")
	for _, attempt := range []struct {
		name string
		do   func() error
	}{
		{"rename the root", func() error { return os.Rename(root, root+"-moved") }},
		{"rename work", func() error { return os.Rename(work, filepath.Join(root, "moved")) }},
		{"remove work", func() error { return os.Remove(work) }},
		{"remove the root", func() error { return os.RemoveAll(root) }},
	} {
		if err := attempt.do(); err == nil {
			in.Close()
			cmd.Wait()
			t.Fatalf("%s succeeded while the worker waited for approval", attempt.name)
		}
	}
	if info, err := os.Stat(work); err != nil || !info.IsDir() {
		in.Close()
		cmd.Wait()
		t.Fatalf("snapshot root no longer holds work: %v", err)
	}
	if _, err := in.Write([]byte{0}); err != nil {
		t.Fatal(err)
	}
	in.Close()
	wire, _ := io.ReadAll(out)
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) || exitErr.ExitCode() != 126 || len(wire) != 0 || !strings.Contains(diag.String(), "cancelled before launch") {
		t.Fatalf("declined worker: %x %v %s", wire, err, diag.String())
	}
	if entries, err := os.ReadDir(temp); err != nil || len(entries) != 0 {
		t.Fatalf("snapshot residue: %v %v", entries, err)
	}
}

// shortPath renders path with 8.3 short names, the way the GitHub Actions runner
// exposes TEMP (C:\Users\RUNNER~1\...). Without short names on the volume it is the
// path itself.
func shortPath(path string) (string, error) {
	from, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	buf := make([]uint16, windows.MAX_PATH)
	n, err := windows.GetShortPathName(from, &buf[0], uint32(len(buf)))
	if err != nil {
		return "", err
	}
	return windows.UTF16ToString(buf[:n]), nil
}

func TestTrialWorkerStartsInTheLongPathOfAShortTemp(t *testing.T) {
	long, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	short, err := shortPath(long)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEMP", short)
	t.Setenv("TMP", short)
	t.Setenv(NetworkEnv, "deny")
	ws := filepath.Join(short, "work")
	if err := os.Mkdir(ws, 0700); err != nil {
		t.Fatal(err)
	}
	// Inside the AppContainer a short working directory is denied file deletes.
	code, output, err := RunTrial(ws, `echo %CD%`, func() error { return nil })
	if err != nil || code != 0 {
		t.Fatalf("trial: exit=%d output=%q err=%v", code, output, err)
	}
	cwd := strings.TrimSpace(output)
	if !strings.HasPrefix(strings.ToLower(cwd), strings.ToLower(long)+`\`) || !strings.HasSuffix(cwd, `\work`) {
		t.Fatalf("working directory %q is not below the long path %q (short %q)", cwd, long, short)
	}
	if entries, err := os.ReadDir(short); err != nil || len(entries) != 1 || entries[0].Name() != "work" {
		t.Fatalf("trial cleanup: entries=%v err=%v", entries, err)
	}
}
