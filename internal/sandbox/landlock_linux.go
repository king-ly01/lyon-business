package sandbox

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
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

// addRuleFD adds a rule for the object open on fd, which the caller has already
// verified; nothing is reopened by name.
func addRuleFD(ruleset uintptr, fd int, access uint64, path string) error {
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

// addPathRule adds a rule for the object at path: a directory gets the whole access
// mask, anything else file access only.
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
	return addRuleFD(ruleset, fd, access, path)
}

// openDir opens the directory at path for a rule: O_PATH, so the descriptor grants
// nothing by itself, with O_DIRECTORY so a file put in a directory's place is refused
// instead of granted file access.
func openDir(path string) (int, syscall.Stat_t, error) {
	fd, err := syscall.Open(path, linuxOPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, syscall.Stat_t{}, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil {
		syscall.Close(fd)
		return -1, syscall.Stat_t{}, &os.PathError{Op: "fstat", Path: path, Err: err}
	}
	return fd, stat, nil
}

// directoryID identifies the directory at path by device and inode, opened as a
// directory, in the form the bootstrap argv carries.
func directoryID(path string) (string, error) {
	fd, stat, err := openDir(path)
	if err != nil {
		return "", err
	}
	syscall.Close(fd)
	return fdID(stat), nil
}

func fdID(stat syscall.Stat_t) string {
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
}

// openVerifiedDir opens the directory at path and proves, on the descriptor it
// opened, that this is the directory the parent identified as expected
// ("<dev>:<inode>"). The rule is then added through that same descriptor, so a path
// swapped in between the parent's check and this open grants nothing: it is either
// refused here or never reaches the ruleset.
func openVerifiedDir(path, expected string) (int, error) {
	fd, stat, err := openDir(path)
	if err != nil {
		return -1, err
	}
	if fdID(stat) != expected {
		syscall.Close(fd)
		return -1, fmt.Errorf("workspace changed before sandbox startup")
	}
	return fd, nil
}

// ApplyLandlock permanently restricts the calling OS thread. Call runtime.LockOSThread
// first and keep the goroutine pinned until it exits or replaces the process. An ABI
// below MinLandlockABI is refused, not partially applied: a policy that leaves
// truncate or rename unconfined would be reported as enforced while it is not.
//
// In ModeWorkspaceWrite the write grant is bound to the workspace directory the
// parent identified, expectedID being its "<dev>:<inode>": the directory is opened
// once, its identity verified on that descriptor, and the rule added through it.
func ApplyLandlock(mode Mode, workspace, expectedID string) error {
	mode, err := ParseMode(string(mode))
	if err != nil || mode == ModeOff {
		return err
	}
	if mode == ModeWorkspaceWrite && workspace == "" {
		return errors.New("sandbox: workspace cannot be empty")
	}
	if mode == ModeWorkspaceWrite && expectedID == "" {
		return errors.New("sandbox: workspace identity missing")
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
		if err := addPathRule(ruleset, "/tmp", fsAll); err != nil {
			return err
		}
		// The workspace is the directory the parent verified, never whatever its
		// path leads to now; the rule goes in through the verified descriptor.
		workspaceFD, err := openVerifiedDir(workspace, expectedID)
		if err != nil {
			return err
		}
		defer syscall.Close(workspaceFD)
		if err := addRuleFD(ruleset, workspaceFD, fsAll, workspace); err != nil {
			return err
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
