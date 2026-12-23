//go:build linux

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// requireLandlock keeps the kernel-enforcement tests on hosts whose shell really runs
// under Landlock ABI 3 or newer. CI sets LYON_BUSINESS_SANDBOX_REQUIRE_LANDLOCK to turn a
// missing backend into a failure instead of a skip.
func requireLandlock(t *testing.T) {
	t.Helper()
	if backend := ActiveBackend(); backend != "landlock" {
		if os.Getenv("LYON_BUSINESS_SANDBOX_REQUIRE_LANDLOCK") != "" {
			t.Fatalf("ActiveBackend() = %q, CI requires landlock", backend)
		}
		t.Skipf("ActiveBackend() = %q, Landlock ABI >= %d not active on this host", backend, MinLandlockABI)
	}
}

func TestDetectABIAndSupported(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	requireLandlock(t)
	abi, err := DetectABI()
	if err != nil {
		t.Fatalf("DetectABI() error = %v", err)
	}
	if abi < MinLandlockABI {
		t.Fatalf("DetectABI() = %d, want >= %d", abi, MinLandlockABI)
	}
	if !Supported() {
		t.Fatal("Supported() = false, want true")
	}
	if ActiveBackend() != "landlock" {
		t.Fatalf("ActiveBackend() = %q, want landlock", ActiveBackend())
	}
}

func runSandboxedShell(t *testing.T, mode Mode, workspace, command string) (string, error) {
	t.Helper()
	cmd, err := BuildShellCommand(mode, workspace, command)
	if err != nil {
		t.Fatalf("BuildShellCommand(%q, %q, %q) error = %v", mode, workspace, command, err)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("BuildShellCommand(%q) did not configure Setpgid: true", mode)
	}
	out, runErr := cmd.CombinedOutput()
	return string(out), runErr
}

func assertPermissionDenied(t *testing.T, out string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected non-zero exit error, got nil (output: %q)", out)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() == 0 {
		t.Fatalf("expected non-zero *exec.ExitError, got %v (output: %q)", err, out)
	}
	if !strings.Contains(strings.ToLower(out), "permission denied") {
		t.Fatalf("expected permission denied output, got %q", out)
	}
}

func TestKernelSandboxWorkspaceWrite(t *testing.T) {
	requireLandlock(t)

	ws := t.TempDir()
	outsideDir, err := os.MkdirTemp("/var/tmp", "lyon-business-ll-out-*")
	if err != nil {
		t.Fatalf("os.MkdirTemp(/var/tmp) error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(outsideDir) })

	if out, err := runSandboxedShell(t, ModeWorkspaceWrite, ws, "echo ok > inside.txt"); err != nil {
		t.Fatalf("workspace write failed: %v (output: %q)", err, out)
	}
	data, err := os.ReadFile(filepath.Join(ws, "inside.txt"))
	if err != nil {
		t.Fatalf("read inside.txt error = %v", err)
	}
	if strings.TrimSpace(string(data)) != "ok" {
		t.Fatalf("inside.txt = %q, want %q", string(data), "ok\n")
	}

	// Verify overwrite/truncate and rename inside workspace work on ABI >= 3.
	if out, err := runSandboxedShell(t, ModeWorkspaceWrite, ws, "echo next > inside.txt && mv inside.txt moved.txt"); err != nil {
		t.Fatalf("workspace truncate/rename failed: %v (output: %q)", err, out)
	}
	if _, err := os.Stat(filepath.Join(ws, "moved.txt")); err != nil {
		t.Fatalf("stat moved.txt error = %v", err)
	}

	blockedPath := filepath.Join(outsideDir, "blocked.txt")
	out, err := runSandboxedShell(t, ModeWorkspaceWrite, ws, "echo pwn > "+blockedPath)
	assertPermissionDenied(t, out, err)
	if _, statErr := os.Stat(blockedPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("blocked.txt stat error = %v, want os.ErrNotExist", statErr)
	}

	// Truncating and renaming a file outside the workspace are writes too (ABI 2/3).
	seed := filepath.Join(outsideDir, "seed.txt")
	if err := os.WriteFile(seed, []byte("keep\n"), 0o644); err != nil {
		t.Fatalf("seed write error = %v", err)
	}
	out, err = runSandboxedShell(t, ModeWorkspaceWrite, ws, "truncate -s 0 "+seed)
	assertPermissionDenied(t, out, err)
	if data, readErr := os.ReadFile(seed); readErr != nil || strings.TrimSpace(string(data)) != "keep" {
		t.Fatalf("truncate outside the workspace changed %s: %q %v", seed, data, readErr)
	}
	out, err = runSandboxedShell(t, ModeWorkspaceWrite, ws, "mv "+seed+" "+filepath.Join(ws, "stolen.txt"))
	assertPermissionDenied(t, out, err)
	if _, statErr := os.Stat(filepath.Join(ws, "stolen.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("rename into the workspace moved an outside file: %v", statErr)
	}

	tmpDir, err := os.MkdirTemp("/tmp", "lyon-business-ll-tmp-*")
	if err != nil {
		t.Fatalf("os.MkdirTemp(/tmp) error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	tmpFile := filepath.Join(tmpDir, "tmp.txt")
	if out, err := runSandboxedShell(t, ModeWorkspaceWrite, ws, "echo tmpok > "+tmpFile); err != nil {
		t.Fatalf("/tmp write failed: %v (output: %q)", err, out)
	}
	tmpData, err := os.ReadFile(tmpFile)
	if err != nil {
		t.Fatalf("read tmp.txt error = %v", err)
	}
	if strings.TrimSpace(string(tmpData)) != "tmpok" {
		t.Fatalf("tmp.txt = %q, want %q", string(tmpData), "tmpok\n")
	}

	if out, err := runSandboxedShell(t, ModeWorkspaceWrite, ws, "echo hi > /dev/null"); err != nil {
		t.Fatalf("/dev/null redirect failed: %v (output: %q)", err, out)
	}

	// Prove the workspace rule itself allows writes outside /tmp while sibling /var/tmp stays blocked.
	wsOutsideTmp, err := os.MkdirTemp("/var/tmp", "lyon-business-ll-ws-*")
	if err != nil {
		t.Fatalf("os.MkdirTemp(/var/tmp) workspace error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(wsOutsideTmp) })

	if out, err := runSandboxedShell(t, ModeWorkspaceWrite, wsOutsideTmp, "echo wsok > ok.txt"); err != nil {
		t.Fatalf("workspace write outside /tmp failed: %v (output: %q)", err, out)
	}
	sibBlocked := filepath.Join(outsideDir, "sib_blocked.txt")
	out, err = runSandboxedShell(t, ModeWorkspaceWrite, wsOutsideTmp, "echo pwn > "+sibBlocked)
	assertPermissionDenied(t, out, err)
	if _, statErr := os.Stat(sibBlocked); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("sib_blocked.txt stat error = %v, want os.ErrNotExist", statErr)
	}
}

func TestKernelSandboxReadOnly(t *testing.T) {
	requireLandlock(t)

	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "inside.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatalf("seed inside.txt error = %v", err)
	}

	roPath := filepath.Join(ws, "ro.txt")
	out, err := runSandboxedShell(t, ModeReadOnly, ws, "echo fail > ro.txt")
	assertPermissionDenied(t, out, err)
	if _, statErr := os.Stat(roPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("ro.txt stat error = %v, want os.ErrNotExist", statErr)
	}

	// truncate(2) bypassed write-file checks before ABI 3; it must be denied here.
	out, err = runSandboxedShell(t, ModeReadOnly, ws, "truncate -s 0 inside.txt")
	assertPermissionDenied(t, out, err)
	if data, readErr := os.ReadFile(filepath.Join(ws, "inside.txt")); readErr != nil || string(data) != "ok\n" {
		t.Fatalf("read-only truncate changed inside.txt: %q %v", data, readErr)
	}

	tmpDir, err := os.MkdirTemp("/tmp", "lyon-business-ll-ro-*")
	if err != nil {
		t.Fatalf("os.MkdirTemp(/tmp) error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	tmpBlocked := filepath.Join(tmpDir, "ro_tmp.txt")
	out, err = runSandboxedShell(t, ModeReadOnly, ws, "echo fail > "+tmpBlocked)
	assertPermissionDenied(t, out, err)
	if _, statErr := os.Stat(tmpBlocked); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("ro_tmp.txt stat error = %v, want os.ErrNotExist", statErr)
	}

	out, err = runSandboxedShell(t, ModeReadOnly, ws, "ls . >/dev/null && cat inside.txt")
	if err != nil {
		t.Fatalf("read-only read failed: %v (output: %q)", err, out)
	}
	if strings.TrimSpace(out) != "ok" {
		t.Fatalf("read-only output = %q, want %q", out, "ok\n")
	}
}

func TestKernelSandboxModeOff(t *testing.T) {
	ws := t.TempDir()
	outsideDir, err := os.MkdirTemp("/var/tmp", "lyon-business-ll-off-*")
	if err != nil {
		t.Fatalf("os.MkdirTemp(/var/tmp) error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(outsideDir) })

	allowedPath := filepath.Join(outsideDir, "allowed.txt")
	if out, err := runSandboxedShell(t, ModeOff, ws, "echo ok > "+allowedPath); err != nil {
		t.Fatalf("ModeOff write failed: %v (output: %q)", err, out)
	}
	data, err := os.ReadFile(allowedPath)
	if err != nil {
		t.Fatalf("read allowed.txt error = %v", err)
	}
	if strings.TrimSpace(string(data)) != "ok" {
		t.Fatalf("allowed.txt = %q, want %q", string(data), "ok\n")
	}
}

func TestBuildShellCommandAndValidation(t *testing.T) {
	requireLandlock(t)
	ws := t.TempDir()

	if _, err := BuildShellCommand(Mode("invalid"), ws, "echo hi"); err == nil {
		t.Fatal("BuildShellCommand(invalid) error = nil, want non-nil")
	}

	cmdDefault, err := BuildShellCommand("", ws, "echo hi")
	if err != nil {
		t.Fatalf("BuildShellCommand(\"\") error = %v", err)
	}
	// exe __sandbox-exec <mode> <network> <root> <command> landlock <dev:inode>
	root, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	id, err := directoryID(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(cmdDefault.Args) != 8 || cmdDefault.Args[1] != InternalExecFlag || cmdDefault.Args[2] != string(ModeWorkspaceWrite) ||
		cmdDefault.Args[3] != "allow" || cmdDefault.Args[4] != root || cmdDefault.Args[5] != "echo hi" || cmdDefault.Args[6] != "landlock" || cmdDefault.Args[7] != id {
		t.Fatalf("unexpected default args: %v", cmdDefault.Args)
	}

	cmdOff, err := BuildShellCommand(ModeOff, ws, "echo hi")
	if err != nil {
		t.Fatalf("BuildShellCommand(ModeOff) error = %v", err)
	}
	if cmdOff.Path == "" || len(cmdOff.Args) < 3 || (cmdOff.Args[0] != "/bin/sh" && filepath.Base(cmdOff.Args[0]) != "bash") {
		t.Fatalf("unexpected ModeOff args: %v", cmdOff.Args)
	}

	if err := ApplyLandlock(ModeWorkspaceWrite, "", ""); err == nil {
		t.Fatal("ApplyLandlock(ModeWorkspaceWrite, \"\", \"\") error = nil, want non-nil")
	}
	if err := ApplyLandlock(ModeOff, "", ""); err != nil {
		t.Fatalf("ApplyLandlock(ModeOff, \"\", \"\") error = %v, want nil", err)
	}

	// Verify symlinked workspace in /var/tmp works while sibling /var/tmp stays blocked.
	realWS, err := os.MkdirTemp("/var/tmp", "lyon-business-ll-real-*")
	if err != nil {
		t.Fatalf("os.MkdirTemp(/var/tmp) realWS error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(realWS) })
	linkParent := t.TempDir()
	symWS := filepath.Join(linkParent, "sym-ws")
	if err := os.Symlink(realWS, symWS); err != nil {
		t.Fatalf("os.Symlink error = %v", err)
	}
	if out, err := runSandboxedShell(t, ModeWorkspaceWrite, symWS, "echo sym > sym.txt"); err != nil {
		t.Fatalf("symlink workspace write failed: %v (output: %q)", err, out)
	}
	if _, err := os.Stat(filepath.Join(realWS, "sym.txt")); err != nil {
		t.Fatalf("stat sym.txt via realWS error = %v", err)
	}
}

// TestSelfExecWrapperRefusesMissingWorkspace covers a workspace the parent cannot
// resolve: the command is refused before anything is spawned.
func TestSelfExecWrapperRefusesMissingWorkspace(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	requireLandlock(t)
	ws := t.TempDir()
	marker := filepath.Join(ws, "never.txt")

	file := filepath.Join(ws, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, badWS := range []string{filepath.Join(ws, "does-not-exist"), file} {
		cmd, err := BuildShellCommand(ModeWorkspaceWrite, badWS, "echo never > "+marker)
		if err == nil || cmd != nil {
			t.Fatalf("BuildShellCommand(%q) = %v, %v; want a refusal: the workspace is not a directory", badWS, cmd, err)
		}
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("command ran despite the refusal: stat error = %v", statErr)
	}
}

// TestSelfExecWrapperExits126WhenApplyFails covers the kernel probe passing in the
// parent while the child cannot bind the policy to the verified directory: the
// workspace is swapped for another after the command was built. The child exits 126
// with a "sandbox:" stderr line, whether the swap is seen through the working
// directory or only through the path the rule would name.
func TestSelfExecWrapperExits126WhenApplyFails(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	requireLandlock(t)
	for _, tc := range []struct {
		name string
		dir  func(ws, moved string) string
	}{
		{"working directory", func(ws, moved string) string { return ws }},
		{"rule path only", func(ws, moved string) string { return moved }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			moved := filepath.Join(filepath.Dir(ws), filepath.Base(ws)+"-moved")
			marker := filepath.Join(moved, "never.txt")
			cmd, err := BuildShellCommand(ModeWorkspaceWrite, ws, "echo never > "+marker)
			if err != nil {
				t.Fatalf("BuildShellCommand error = %v", err)
			}
			// The directory the parent verified moves away; another one takes its path.
			if err := os.Rename(ws, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(ws, 0o755); err != nil {
				t.Fatal(err)
			}
			cmd.Dir = tc.dir(ws, moved)
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 126 {
				t.Fatalf("expected exit code 126 on a swapped workspace, got err=%v output=%q", err, string(out))
			}
			if !strings.Contains(string(out), "sandbox: cannot start shell:") || !strings.Contains(string(out), "workspace changed") {
				t.Fatalf("expected the workspace change on stderr, got %q", string(out))
			}
			if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("command ran despite failed sandbox start: stat error = %v", statErr)
			}
		})
	}
}

// TestLandlockRootSwap mirrors the bubblewrap case: a workspace reached through a
// symlink that is repointed between the parent's check and the child's start is
// refused, and nothing is written to the directory the link now names.
func TestLandlockRootSwap(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	requireLandlock(t)
	ws := t.TempDir()
	other := t.TempDir()
	link := filepath.Join(t.TempDir(), "ws")
	if err := os.Symlink(ws, link); err != nil {
		t.Fatal(err)
	}
	cmd, err := BuildShellCommand(ModeWorkspaceWrite, link, "touch escaped")
	if err != nil {
		t.Fatal(err)
	}
	if len(cmd.Args) != 8 || cmd.Args[6] != "landlock" {
		t.Fatalf("expected landlock argv, got %v", cmd.Args)
	}
	if err = os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "workspace changed") {
		t.Fatalf("%s %v", out, err)
	}
	if _, err = os.Stat(filepath.Join(other, "escaped")); !os.IsNotExist(err) {
		t.Fatal("escaped")
	}
}

// openVerifiedDir binds the rule target to the descriptor it checked: the identity
// must match on that descriptor, a file in a directory's place is refused, and a
// missing identity never restricts the thread.
func TestOpenVerifiedDirAndMissingIdentity(t *testing.T) {
	ws := t.TempDir()
	id, err := directoryID(ws)
	if err != nil {
		t.Fatal(err)
	}
	fd, err := openVerifiedDir(ws, id)
	if err != nil {
		t.Fatalf("openVerifiedDir(verified) error = %v", err)
	}
	syscall.Close(fd)
	if _, err := openVerifiedDir(ws, "0:0"); err == nil || err.Error() != "workspace changed before sandbox startup" {
		t.Fatalf("openVerifiedDir(other identity) error = %v", err)
	}
	file := filepath.Join(ws, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openVerifiedDir(file, id); err == nil {
		t.Fatal("openVerifiedDir(file) error = nil")
	}
	if _, err := directoryID(file); err == nil {
		t.Fatal("directoryID(file) error = nil")
	}
	// The real identity of a directory reached through a symlink is what the open
	// descriptor says, so a link that names the verified directory is accepted.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(ws, link); err != nil {
		t.Fatal(err)
	}
	if fd, err := openVerifiedDir(link, id); err != nil {
		t.Fatalf("openVerifiedDir(symlink to verified) error = %v", err)
	} else {
		syscall.Close(fd)
	}
	if err := ApplyLandlock(ModeWorkspaceWrite, ws, ""); err == nil || err.Error() != "sandbox: workspace identity missing" {
		t.Fatalf("ApplyLandlock without identity error = %v", err)
	}
	if err := ApplyLandlock(ModeWorkspaceWrite, ws, "0:0"); err == nil || err.Error() != "workspace changed before sandbox startup" {
		t.Fatalf("ApplyLandlock with a stale identity error = %v", err)
	}
	// A refused policy leaves the thread as it was.
	probe := filepath.Join(t.TempDir(), "still-writable")
	if err := os.WriteFile(probe, []byte("ok"), 0o644); err != nil {
		t.Fatalf("the thread was restricted by a refused policy: %v", err)
	}
}
