package sandbox

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

const (
	sysLandlockCreateRuleset     = 444
	sysLandlockAddRule           = 445
	sysLandlockRestrictSelf      = 446
	landlockCreateRulesetVersion = 1 << 0
	landlockRulePathBeneath      = 1
	prSetNoNewPrivs              = 38
	linuxOPath                   = 0x200000

	fsExecute   = 1 << 0
	fsWriteFile = 1 << 1
	fsReadFile  = 1 << 2
	fsReadDir   = 1 << 3
	fsRefer     = 1 << 13
	fsTruncate  = 1 << 14
	fsFile      = fsExecute | fsWriteFile | fsReadFile | fsTruncate
)

// DetectABI returns the highest Landlock ABI version supported by the running kernel.
func DetectABI() (int, error) {
	version, _, errno := syscall.Syscall(sysLandlockCreateRuleset, 0, 0, landlockCreateRulesetVersion)
	if errno != 0 {
		return 0, os.NewSyscallError("landlock_create_ruleset (version)", errno)
	}
	if version == 0 {
		return 0, fmt.Errorf("unsupported Landlock ABI 0")
	}
	return int(version), nil
}

// Supported reports whether a filesystem sandbox can be selected.
func Supported() bool {
	return EnsureSupported(ModeReadOnly) == nil
}

func addPathRule(ruleset uintptr, path string, access uint64) error {
	fd, err := syscall.Open(path, linuxOPath|syscall.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer syscall.Close(fd)
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil {
		return &os.PathError{Op: "fstat", Path: path, Err: err}
	}
	if stat.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		access &= fsFile
	}

	// The kernel packs landlock_path_beneath_attr without trailing padding.
	var buf [12]byte
	binary.LittleEndian.PutUint64(buf[:8], access)
	binary.LittleEndian.PutUint32(buf[8:], uint32(int32(fd)))
	_, _, errno := syscall.Syscall6(sysLandlockAddRule, ruleset, landlockRulePathBeneath, uintptr(unsafe.Pointer(&buf[0])), 0, 0, 0)
	if errno != 0 {
		return &os.PathError{Op: "landlock_add_rule", Path: path, Err: errno}
	}
	return nil
}

// ApplyLandlock permanently restricts the calling OS thread. Call runtime.LockOSThread
// first and keep the goroutine pinned until it exits or replaces the process. An ABI
// below MinLandlockABI is refused, not partially applied: a policy that leaves
// truncate or rename unconfined would be reported as enforced while it is not.
func ApplyLandlock(mode Mode, workspace string) error {
	mode, err := ParseMode(string(mode))
	if err != nil || mode == ModeOff {
		return err
	}
	if mode == ModeWorkspaceWrite && workspace == "" {
		return errors.New("sandbox: workspace cannot be empty")
	}
	abi, err := detectABI()
	if err != nil {
		return unavailableError(err)
	}
	if abi < MinLandlockABI {
		return unavailableError(fmt.Errorf("landlock ABI %d < %d: truncate and refer would not be confined", abi, MinLandlockABI))
	}
	// Every access ABI 3 defines is handled; ABI 4 only adds network bits we do not request.
	fsAll := uint64(fsRefer-1) | fsRefer | fsTruncate
	attr := struct{ handledAccessFS, handledAccessNet uint64 }{handledAccessFS: fsAll}
	size := uintptr(8)
	if abi >= 4 {
		size = 16
	}
	ruleset, _, errno := syscall.Syscall(sysLandlockCreateRuleset, uintptr(unsafe.Pointer(&attr)), size, 0)
	if errno != 0 {
		return os.NewSyscallError("landlock_create_ruleset", errno)
	}
	defer syscall.Close(int(ruleset))

	if err := addPathRule(ruleset, "/", fsExecute|fsReadFile|fsReadDir); err != nil {
		return err
	}
	if err := addPathRule(ruleset, "/dev/null", (fsWriteFile|fsReadFile|fsTruncate)&fsAll); err != nil {
		return err
	}
	if mode == ModeWorkspaceWrite {
		for _, rawPath := range []string{"/tmp", workspace} {
			path := filepath.Clean(rawPath)
			if err := addPathRule(ruleset, path, fsAll); err != nil {
				return err
			}
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				return err
			}
			if resolved != path {
				if err := addPathRule(ruleset, resolved, fsAll); err != nil {
					return err
				}
			}
		}
	}
	if _, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); errno != 0 {
		return os.NewSyscallError("prctl(PR_SET_NO_NEW_PRIVS)", errno)
	}
	if _, _, errno := syscall.Syscall(sysLandlockRestrictSelf, ruleset, 0, 0); errno != 0 {
		return os.NewSyscallError("landlock_restrict_self", errno)
	}
	return nil
}
