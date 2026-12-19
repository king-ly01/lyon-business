// Package sandbox runs shell commands under Linux Landlock filesystem policies.
package sandbox

import (
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"github.com/king-ly01/lyonex/internal/osport"
)

// Mode controls the Landlock filesystem policy applied to shell commands.
type Mode string

const (
	ModeWorkspaceWrite Mode = "workspace-write"
	ModeReadOnly       Mode = "read-only"
	ModeOff            Mode = "off"
)

// ErrLandlockUnavailable is wrapped by every error returned when a non-off mode cannot
// be enforced on the running kernel. Nothing runs unsandboxed unless the caller chooses
// ModeOff explicitly.
var ErrLandlockUnavailable = errors.New("landlock sandbox unavailable")

// detectABIMu guards detectABIFunc, which tests swap while other goroutines probe.
var (
	detectABIMu   sync.RWMutex
	detectABIFunc = DetectABI
)

// SetDetectABIFuncForTest replaces the kernel probe behind Supported, EnsureSupported
// and ApplyLandlock. nil restores the real probe. The returned function restores the
// previous probe; defer it.
func SetDetectABIFuncForTest(fn func() (int, error)) func() {
	if fn == nil {
		fn = DetectABI
	}
	detectABIMu.Lock()
	prev := detectABIFunc
	detectABIFunc = fn
	detectABIMu.Unlock()
	return func() {
		detectABIMu.Lock()
		detectABIFunc = prev
		detectABIMu.Unlock()
	}
}

func detectABI() (int, error) {
	detectABIMu.RLock()
	fn := detectABIFunc
	detectABIMu.RUnlock()
	return fn()
}

// ParseMode normalizes raw and maps empty input to ModeWorkspaceWrite.
func ParseMode(raw string) (Mode, error) {
	m := Mode(strings.ToLower(strings.TrimSpace(raw)))
	switch m {
	case "":
		return ModeWorkspaceWrite, nil
	case ModeWorkspaceWrite, ModeReadOnly, ModeOff:
		return m, nil
	default:
		return "", fmt.Errorf("unknown sandbox mode %q", raw)
	}
}

// ActiveBackend reports the selected enforcement mechanism for non-off modes.
func ActiveBackend() string {
	backend, _ := selectBackend()
	return backend
}

func selectBackend() (string, error) {
	_, err := detectABI()
	if err == nil {
		if runtime.GOOS == "darwin" {
			return "seatbelt", nil
		}
		if runtime.GOOS == "windows" {
			return "windows-restricted-token", nil
		}
		return "landlock", nil
	}
	if runtime.GOOS == "linux" && (errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES)) {
		if _, e := exec.LookPath(bwrapPath); e == nil {
			return "bwrap", nil
		}
	}
	return "unavailable", unavailableError(err)
}

const bwrapPath = "/usr/bin/bwrap"

// EnsureSupported reports whether mode can be enforced on this kernel. ModeOff never
// needs Landlock. A non-off mode on a kernel without Landlock returns an error that
// wraps ErrLandlockUnavailable and the probe cause. Callers must not fall back to
// ModeOff on their own.
func EnsureSupported(mode Mode) error {
	mode, err := ParseMode(string(mode))
	if err != nil {
		return err
	}
	if mode == ModeOff {
		return nil
	}
	_, err = selectBackend()
	return err
}

func unavailableError(cause error) error {
	return fmt.Errorf("%w: %w; re-run with --sandbox off or set sandbox=off to run without a sandbox", ErrLandlockUnavailable, cause)
}

// Strictness returns a relative ordering where higher values are more restrictive.
func Strictness(m Mode) int {
	switch m {
	case ModeReadOnly:
		return 2
	case ModeWorkspaceWrite:
		return 1
	default:
		return 0
	}
}

// Stricter returns whichever mode enforces the higher strictness level.
func Stricter(a, b Mode) Mode {
	if Strictness(b) > Strictness(a) {
		return b
	}
	return a
}

// BuildShellCommand preserves platform policy metadata after the filtered environment.
func BuildShellCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	cmd, err := buildShellCommand(mode, workspace, command)
	if err != nil {
		return nil, err
	}
	cmd.Env = append(osport.EnvList(osport.ShellEnvironment()), cmd.Env...)
	return cmd, nil
}
