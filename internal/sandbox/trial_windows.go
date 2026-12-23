package sandbox

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/sys/windows"
)

const workerFlag = "--internal-container-trial-v2"
const exportFlag = "--internal-container-export-v3"
const applyFlag = "--internal-container-apply-v4"

func applyInvocation() bool {
	return len(os.Args) == 3 && os.Args[1] == applyFlag
}

func workerInvocation() bool {
	return applyInvocation() || len(os.Args) == 3 && os.Args[1] == workerFlag || len(os.Args) == 4 && os.Args[1] == exportFlag
}

// DispatchTrialWorker runs after package initialization so Windows control
// callbacks can enter the Go runtime while the command is running.
func DispatchTrialWorker() {
	if !workerInvocation() {
		return
	}
	host, disconnected := context.WithCancel(context.Background())
	ctx, stop := signal.NotifyContext(host, os.Interrupt)
	parent, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(os.Getppid()))
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot monitor trial host:", err)
		os.Exit(126)
	}
	go func() {
		defer windows.CloseHandle(parent)
		windows.WaitForSingleObject(parent, windows.INFINITE)
		disconnected()
	}()
	var output trialLog
	containerStdout = &output
	if applyInvocation() {
		containerStderr = &output
	}
	var result trialResult
	code, err := runTrialWorker(ctx, os.Args[2], &result)
	stop()
	disconnected()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(126)
	}
	if applyInvocation() {
		if err := writeApplyFrame(os.Stdout, uint32(code), result.ops, output.String()); err != nil {
			os.Exit(126)
		}
		os.Exit(0)
	}
	if err := binary.Write(os.Stdout, binary.LittleEndian, uint32(code)); err != nil {
		os.Exit(126)
	}
	if os.Args[1] == exportFlag {
		artifact := result.artifact
		if binary.Write(os.Stdout, binary.LittleEndian, uint32(len(artifact))) != nil {
			os.Exit(126)
		}
		if _, err := os.Stdout.Write(artifact); err != nil {
			os.Exit(126)
		}
	}
	if _, err := io.WriteString(os.Stdout, output.String()); err != nil {
		os.Exit(126)
	}
	os.Exit(0)
}

type trialResult struct {
	artifact []byte
	ops      []applyOp
}

func runTrialWorker(ctx context.Context, command string, result *trialResult) (code int, err error) {
	workspace, err := os.Getwd()
	if err != nil {
		return -1, err
	}
	if _, err = NetworkFromEnv(); err != nil {
		return -1, err
	}
	root, err := os.MkdirTemp("", "lyon-business-trial-")
	if err != nil {
		return -1, err
	}
	// TEMP may be an 8.3 short path (the GitHub Actions runner's C:\Users\RUNNER~1\...):
	// the AppContainer must be granted, and cmd.exe must start in, the real long path.
	// One that cannot be resolved is refused rather than kept short: nothing would
	// then prove what the name leads to.
	long, err := longPath(root)
	if err != nil {
		return -1, errors.Join(err, os.RemoveAll(root))
	}
	root = long
	defer func() { err = errors.Join(err, os.RemoveAll(root)) }()
	// From here until the worker ends, the root and every directory above it, then
	// work, stay open without delete sharing: the wait for approval can be long, and
	// a root renamed away and replaced meanwhile, by a junction for one, would send
	// the grant below it somewhere else. The handles go before the removal, in the
	// reverse of this order.
	release, err := pinAncestors(root)
	if err != nil {
		return -1, err
	}
	defer release()
	rootPin, err := pinDirectory(root)
	if err != nil {
		return -1, err
	}
	defer windows.CloseHandle(rootPin)
	dst := filepath.Join(root, "work")
	if err = os.Mkdir(dst, 0700); err != nil {
		return -1, err
	}
	workPin, err := pinDirectory(dst)
	if err != nil {
		return -1, err
	}
	defer windows.CloseHandle(workPin)
	setup, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var baseline map[string]BaselineEntry
	if applyInvocation() {
		baseline = make(map[string]BaselineEntry)
	}
	if err = copySnapshotWithBaseline(setup, workspace, dst, defaultSnapshotLimits(), baseline); err != nil {
		return -1, err
	}
	if err := setup.Err(); err != nil {
		return -1, err
	}
	if os.Args[1] == exportFlag {
		name := os.Args[3]
		if !filepath.IsLocal(name) || filepath.Base(name) != name || strings.ContainsAny(name, ":~") || strings.HasPrefix(name, ".") || strings.TrimRight(name, " .") != name || snapshotExcluded(name) {
			return -1, errors.New("invalid export name")
		}
		if _, err := os.Lstat(filepath.Join(dst, name)); !errors.Is(err, os.ErrNotExist) {
			return -1, errors.New("export conflicts with snapshot")
		}
		fmt.Println("snapshot ready v3")
	} else if applyInvocation() {
		if _, err := fmt.Print("snapshot ready v4\n"); err != nil {
			return -1, err
		}
	} else {
		fmt.Println("snapshot ready v2")
	}
	approval := make(chan bool, 1)
	go func() {
		var confirm [1]byte
		_, err := io.ReadFull(os.Stdin, confirm[:])
		approval <- err == nil && confirm[0] == 1
	}()
	select {
	case <-setup.Done():
		return -1, setup.Err()
	case approved := <-approval:
		if !approved {
			return -1, errors.New("trial cancelled before launch")
		}
	}
	if err := setup.Err(); err != nil {
		return -1, err
	}
	cancel()
	code, err = runContainerContext(ctx, dst, command)
	if err == nil && code == 0 && os.Args[1] == exportFlag {
		result.artifact, err = readExport(dst, os.Args[3])
	}
	if err == nil && code == 0 && applyInvocation() {
		result.ops, err = buildApplyDiff(ctx, dst, baseline)
	}
	return code, err
}

// longPath resolves path to its real long form: every 8.3 short name is expanded and
// links on the way are followed. Inside the AppContainer, file deletes below a short
// working directory are denied, so the snapshot root is always reached by this form.
// A path that cannot be resolved to an existing directory is an error, never the
// path as given: the short form would still work inside the AppContainer, but nothing
// would then prove what the name leads to.
func longPath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(resolved) {
		return "", fmt.Errorf("sandbox: %s resolves to the relative path %s", path, resolved)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("sandbox: %s resolves to %s, not a directory", path, resolved)
	}
	return resolved, nil
}

func readExport(dst, name string) ([]byte, error) {
	root, err := os.OpenRoot(dst)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 8<<20 {
		return nil, errors.New("export requires one regular file up to 8 MiB")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := checkSnapshotHandle(f, name, info); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, info.Size()+1))
	if err != nil || int64(len(data)) != info.Size() {
		return nil, errSnapshotChanged
	}
	return data, checkSnapshotHandle(f, name, info)
}

type trialLog struct {
	mu        sync.Mutex
	data      strings.Builder
	truncated bool
}

func (l *trialLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.data.String()
	if l.truncated {
		const marker = "\n[output truncated]\n"
		return s[:len(s)-len(marker)] + marker
	}
	return s
}

func (l *trialLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.data.Write(p[:min(len(p), 65536-l.data.Len())])
	l.truncated = l.truncated || n < len(p)
	return len(p), err
}

func trialText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	// cmd.exe diagnostics may use the system ANSI code page (CP_ACP).
	b := []byte(s)
	w := make([]uint16, len(b))
	n, err := windows.MultiByteToWideChar(0, 0, &b[0], int32(len(b)), &w[0], int32(len(w)))
	if err != nil || n == 0 {
		return strings.ToValidUTF8(s, "�")
	}
	return string(utf16.Decode(w[:n]))
}

func RunTrial(workspace, command string, check func() error) (int, string, error) {
	exe, err := os.Executable()
	if err != nil {
		return -1, "", err
	}
	cmd := exec.Command(exe, workerFlag, command)
	cmd.Dir = workspace
	in, err := cmd.StdinPipe()
	if err != nil {
		return -1, "", err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return -1, "", err
	}
	var log, diag trialLog
	cmd.Stderr = &diag
	if err = cmd.Start(); err != nil {
		return -1, "", err
	}
	var ready [len("snapshot ready v2\n")]byte
	if _, err = io.ReadFull(out, ready[:]); err == nil && string(ready[:]) == "snapshot ready v2\n" {
		if err = check(); err == nil {
			_, err = in.Write([]byte{1})
		}
	} else {
		err = errors.New("snapshot failed")
	}
	in.Close()
	var code uint32
	if err == nil {
		err = binary.Read(out, binary.LittleEndian, &code)
	}
	_, readErr := io.Copy(&log, out)
	waitErr := cmd.Wait()
	if failure := errors.Join(err, readErr, waitErr); failure != nil {
		return -1, trialText(diag.String()), fmt.Errorf("AppContainer worker failed: %w", failure)
	}
	return int(code), trialText(log.String()) + trialText(diag.String()), nil
}
