package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestBwrapFallbackAndRootSwap(t *testing.T) {
	defer SetDetectABIFuncForTest(func() (int, error) { return 0, syscall.ENOSYS })()
	if _, err := exec.LookPath(bwrapPath); err != nil {
		if ActiveBackend() != "unavailable" {
			t.Fatal(ActiveBackend())
		}
		return
	}
	if ActiveBackend() != "bwrap" {
		t.Fatal(ActiveBackend())
	}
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
	defer SetDetectABIFuncForTest(func() (int, error) { return 0, syscall.ENOSYS })()
	if ActiveBackend() != "bwrap" {
		t.Skip("bwrap unavailable")
	}
	if out, err := exec.Command(bwrapPath, "--unshare-pid", "--ro-bind", "/", "/", "--", "/bin/true").CombinedOutput(); err != nil {
		t.Skipf("namespace unavailable: %s", out)
	}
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
		if out, err := cmd.CombinedOutput(); (err == nil) != tc.allowed {
			t.Fatalf("%s: %s %v", tc.path, out, err)
		}
		if _, err := os.Stat(filepath.Join(ws, tc.path)); (err == nil) != tc.allowed {
			t.Fatalf("%s: %v", tc.path, err)
		}
	}
}
