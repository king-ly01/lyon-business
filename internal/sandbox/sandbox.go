// Package sandbox runs shell commands under the kernel filesystem policy the platform
// can actually enforce: Landlock (ABI 3 or newer) or bubblewrap on Linux, Seatbelt on
// macOS. Windows has no backend that confines writes to the workspace, so every non-off
// mode is refused there. Nothing runs unsandboxed unless the caller chooses ModeOff.
package sandbox

import (
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"github.com/king-ly01/lyon-business/internal/osport"
)

// Mode controls the filesystem policy applied to shell commands.
type Mode string

const (
	ModeWorkspaceWrite Mode = "workspace-write"
	ModeReadOnly       Mode = "read-only"
	ModeOff            Mode = "off"
)

// MinLandlockABI is the lowest Landlock ABI treated as complete write protection.
// REFER (ABI 2) closes rename and link across directories and TRUNCATE (ABI 3) closes
// truncate(2) and O_TRUNC; on an older kernel neither read-only nor workspace-write
// can be honored, so bubblewrap is used instead or the mode is refused.
const MinLandlockABI = 3

// ErrLandlockUnavailable is wrapped by every error returned when a non-off mode cannot
// be enforced on the running kernel. Nothing runs unsandboxed unless the caller chooses
// ModeOff explicitly.
var ErrLandlockUnavailable = errors.New("landlock sandbox unavailable")

// errNoDirectoryIsolation is the probe cause on Windows: a restricted token drops
// privileges but leaves every directory the user can write reachable, so it is neither
// probed nor applied.
var errNoDirectoryIsolation = errors.New("windows: no backend confines reads or writes to the workspace (restricted tokens are not directory isolation)")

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

var (
	bwrapMu   sync.RWMutex
	bwrapFunc = bwrapRuns
)

// SetBwrapProbeForTest replaces the bubblewrap usability probe behind ActiveBackend,
// EnsureSupported and BuildShellCommand. nil restores the real probe. The returned
// function restores the previous probe; defer it.
func SetBwrapProbeForTest(fn func() bool) func() {
	if fn == nil {
		fn = bwrapRuns
	}
	bwrapMu.Lock()
	prev := bwrapFunc
	bwrapFunc = fn
	bwrapMu.Unlock()
	return func() {
		bwrapMu.Lock()
		bwrapFunc = prev
		bwrapMu.Unlock()
	}
}

func bwrapUsable() bool {
	bwrapMu.RLock()
	fn := bwrapFunc
	bwrapMu.RUnlock()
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

// ActiveBackend reports the enforcement mechanism non-off modes get on this host:
// "landlock", "bwrap", "seatbelt" or "unavailable". It is the same decision
// BuildShellCommand makes, so a status display never names a backend that will not run.
func ActiveBackend() string {
	backend, _ := selectBackend()
	return backend
}

func selectBackend() (string, error) {
	if runtime.GOOS == "windows" {
		// No directory isolation is possible, whatever a probe says.
		_, err := detectABI()
		if err == nil {
			err = errNoDirectoryIsolation
		}
		return "unavailable", unavailableError(err)
	}
	abi, err := detectABI()
	if err == nil {
		if runtime.GOOS == "darwin" {
			return "seatbelt", nil
		}
		if abi >= MinLandlockABI {
			return "landlock", nil
		}
		err = fmt.Errorf("landlock ABI %d < %d: truncate and refer would not be confined", abi, MinLandlockABI)
	} else if runtime.GOOS != "linux" || !landlockMissing(err) {
		return "unavailable", unavailableError(err)
	}
	if _, ok := bwrapBinary(); ok && bwrapUsable() {
		return "bwrap", nil
	}
	return "unavailable", unavailableError(fmt.Errorf("%w; bubblewrap (%s) cannot build the namespace", err, strings.Join(bwrapCandidates, ", ")))
}

// landlockMissing reports the errno values a kernel without Landlock returns; any other
// probe failure is unexpected and refused as is.
func landlockMissing(err error) bool {
	return errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES)
}

// bwrapCandidates are where bubblewrap lives on merged and split /usr systems.
var bwrapCandidates = []string{"/usr/bin/bwrap", "/bin/bwrap"}

// bwrapBinary finds an executable bubblewrap; existence alone does not make it usable.
func bwrapBinary() (string, bool) {
	for _, candidate := range bwrapCandidates {
		if path, err := exec.LookPath(candidate); err == nil {
			return path, true
		}
	}
	return "", false
}

var (
	bwrapOnce  sync.Once
	bwrapWorks bool
)

// bwrapBase mounts the host read-only with fresh /proc and /dev inside a new PID
// namespace. The probe and the real exec share it, so the probe exercises exactly the
// privileges a shell needs.
func bwrapBase() []string {
	return []string{"--die-with-parent", "--unshare-pid", "--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev"}
}

// bwrapRuns reports whether bubblewrap can really build the namespace here. Unprivileged
// user namespaces may be refused (AppArmor on Ubuntu 24.04, containers) and bwrap then
// exits before running anything, so the binary existing proves nothing. The first answer
// is cached: it cannot change within a process.
func bwrapRuns() bool {
	bwrapOnce.Do(func() {
		path, ok := bwrapBinary()
		if !ok {
			return
		}
		cmd := exec.Command(path, append(bwrapBase(), "--", "/bin/true")...)
		cmd.Stdout, cmd.Stderr = nil, nil
		bwrapWorks = cmd.Run() == nil
	})
	return bwrapWorks
}

// EnsureSupported reports whether mode can be enforced on this kernel. ModeOff never
// needs a backend. A non-off mode without one returns an error that wraps
// ErrLandlockUnavailable and the probe cause. Callers must not fall back to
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

// BuildBackgroundCommand is BuildShellCommand for a command run with StartBackground:
// on Linux it goes through the bootstrap whatever the mode, so the task's whole tree is
// fenced into the process group the cleanup kills.
func BuildBackgroundCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	cmd, err := buildBackgroundCommand(mode, workspace, command)
	if err != nil {
		return nil, err
	}
	cmd.Env = append(osport.EnvList(osport.ShellEnvironment()), cmd.Env...)
	return cmd, nil
}
