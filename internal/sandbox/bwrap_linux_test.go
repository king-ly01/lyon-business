//go:build linux

package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// assertRefused checks a refusal that names every fact in wants and the way out.
func assertRefused(t *testing.T, what string, err error, wants ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: error = nil, want one wrapping ErrLandlockUnavailable", what)
	}
	if !errors.Is(err, ErrLandlockUnavailable) {
		t.Fatalf("%s: error %v does not wrap ErrLandlockUnavailable", what, err)
	}
	for _, want := range append(wants, "--sandbox off", "sandbox=off") {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: error %v does not mention %q", what, err, want)
		}
	}
}

// requireBwrap forces the bubblewrap backend the way a kernel without Landlock would
// select it: the ABI probe reports ENOSYS and the real bwrap usability probe decides.
// CI sets LYONEX_SANDBOX_REQUIRE_BWRAP to turn an unusable bwrap into a failure
// instead of a skip.
func requireBwrap(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(SetDetectABIFuncForTest(func() (int, error) { return 0, syscall.ENOSYS }))
	backend := ActiveBackend()
	if backend != "bwrap" {
		if os.Getenv("LYONEX_SANDBOX_REQUIRE_BWRAP") != "" {
			t.Fatalf("ActiveBackend() = %q, CI requires bwrap", backend)
		}
		t.Skipf("ActiveBackend() = %q, bubblewrap cannot build the namespace on this host", backend)
	}
}

func assertBwrapArgs(t *testing.T, args []string) {
	t.Helper()
	// exe __sandbox-exec <mode> <network> <workspace> <command> bwrap <dev:inode> <bwrap>
	if len(args) != 9 || args[1] != InternalExecFlag || args[6] != "bwrap" || !filepath.IsAbs(args[8]) {
		t.Fatalf("expected bwrap argv, got %v", args)
	}
}

func TestBwrapFallbackAndRootSwap(t *testing.T) {
	requireBwrap(t)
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
	assertBwrapArgs(t, cmd.Args)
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

func TestBwrapWriteBoundary(t *testing.T) {
	requireBwrap(t)
	ws := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ws, "link")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode    Mode
		path    string
		allowed bool
	}{
		{ModeWorkspaceWrite, "inside", true}, {ModeWorkspaceWrite, "link/escaped", false}, {ModeReadOnly, "blocked", false},
	} {
		cmd, err := BuildShellCommand(tc.mode, ws, "touch "+tc.path)
		if err != nil {
			t.Fatal(err)
		}
		assertBwrapArgs(t, cmd.Args)
		if out, err := cmd.CombinedOutput(); (err == nil) != tc.allowed {
			t.Fatalf("%s: %s %v", tc.path, out, err)
		}
		if _, err := os.Stat(filepath.Join(ws, tc.path)); (err == nil) != tc.allowed {
			t.Fatalf("%s: %v", tc.path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "escaped")); !os.IsNotExist(err) {
		t.Fatalf("the read-only root let a symlink escape the workspace: %v", err)
	}
}

// TestBackendsWithOldLandlockABI covers kernels that have Landlock but not ABI 3:
// truncate and refer would stay unconfined, so bwrap is selected when it really runs
// and every non-off mode is refused otherwise. ApplyLandlock refuses the same ABI
// instead of applying a partial policy, and an installed but unusable bwrap is no
// backend at all.
func TestBackendsWithOldLandlockABI(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	modes := []Mode{ModeWorkspaceWrite, ModeReadOnly, ""}

	defer SetBwrapProbeForTest(func() bool { return false })()
	for _, abi := range []int{1, 2} {
		gap := "landlock ABI 2 < 3"
		if abi == 1 {
			gap = "landlock ABI 1 < 3"
		}
		defer SetDetectABIFuncForTest(func() (int, error) { return abi, nil })()
		for _, mode := range modes {
			err := EnsureSupported(mode)
			assertRefused(t, "EnsureSupported("+string(mode)+")", err, gap, "bubblewrap")
			cmd, err := BuildShellCommand(mode, ws, "true")
			assertRefused(t, "BuildShellCommand("+string(mode)+")", err, gap, "bubblewrap")
			if cmd != nil {
				t.Fatalf("BuildShellCommand(%q) returned %v without a backend", mode, cmd)
			}
		}
		if ActiveBackend() != "unavailable" {
			t.Fatalf("ABI %d without bwrap: ActiveBackend() = %q", abi, ActiveBackend())
		}
		err := ApplyLandlock(ModeReadOnly, ws, "")
		assertRefused(t, "ApplyLandlock(read-only)", err, gap, "truncate")
		probe := filepath.Join(t.TempDir(), "still-writable")
		if err := os.WriteFile(probe, []byte("ok"), 0o644); err != nil {
			t.Fatalf("the thread was restricted by a refused policy: %v", err)
		}
	}

	_, installed := bwrapBinary()
	defer SetBwrapProbeForTest(func() bool { return true })()
	for _, abi := range []int{1, 2} {
		defer SetDetectABIFuncForTest(func() (int, error) { return abi, nil })()
		if !installed {
			if got := ActiveBackend(); got != "unavailable" {
				t.Fatalf("ABI %d without bwrap binary: ActiveBackend() = %q", abi, got)
			}
			continue
		}
		if got := ActiveBackend(); got != "bwrap" {
			t.Fatalf("ABI %d with usable bwrap: ActiveBackend() = %q", abi, got)
		}
		for _, mode := range modes {
			cmd, err := BuildShellCommand(mode, ws, "true")
			if err != nil {
				t.Fatalf("ABI %d: BuildShellCommand(%q) error = %v", abi, mode, err)
			}
			assertBwrapArgs(t, cmd.Args)
		}
	}

	// ABI 3 keeps Landlock whatever bwrap could do; an installed bwrap that cannot
	// build its namespace is not a backend.
	for _, abi := range []int{3, 4} {
		defer SetDetectABIFuncForTest(func() (int, error) { return abi, nil })()
		if ActiveBackend() != "landlock" {
			t.Fatalf("ABI %d: ActiveBackend() = %q", abi, ActiveBackend())
		}
	}
	defer SetDetectABIFuncForTest(func() (int, error) { return 0, syscall.ENOSYS })()
	defer SetBwrapProbeForTest(func() bool { return false })()
	if ActiveBackend() != "unavailable" {
		t.Fatalf("ActiveBackend() = %q with an unusable bwrap", ActiveBackend())
	}
	assertRefused(t, "EnsureSupported(workspace-write)", EnsureSupported(ModeWorkspaceWrite), "bubblewrap")
}
