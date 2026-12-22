package sandbox

import (
	"fmt"
	"os"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Offsets of the fields of struct seccomp_data, the little-endian buffer the kernel
// hands to a filter: nr (u32), arch (u32), instruction_pointer (u64), args[6] (u64).
// The kernel truncates the socket family to the low 32 bits of args[0], so that word
// is the one judged.
const (
	seccompDataNr   = 0
	seccompDataArch = 4
	seccompDataArg0 = 16
	x32SyscallBit   = 0x40000000
)

// deniedCalls cannot be reached from a network-denied shell. io_uring creates sockets
// through IORING_OP_SOCKET instead of socket(2); ptrace, process_vm_readv/writev and
// pidfd_getfd drive or borrow from another process of the same user, which would
// create the socket on the shell's behalf.
var deniedCalls = []uintptr{
	unix.SYS_SOCKET, unix.SYS_CONNECT,
	unix.SYS_IO_URING_SETUP, unix.SYS_IO_URING_ENTER, unix.SYS_IO_URING_REGISTER,
	unix.SYS_PTRACE, unix.SYS_PROCESS_VM_READV, unix.SYS_PROCESS_VM_WRITEV, unix.SYS_PIDFD_GETFD,
}

// auditArch is the syscall ABI of this binary. Any other ABI (i386 through IA32
// emulation, x32) numbers its syscalls differently and is killed at its first call.
func auditArch() (uint32, error) {
	switch runtime.GOARCH {
	case "amd64":
		return unix.AUDIT_ARCH_X86_64, nil
	case "arm64":
		return unix.AUDIT_ARCH_AARCH64, nil
	}
	return 0, fmt.Errorf("%s/%s has no network isolation backend", runtime.GOOS, runtime.GOARCH)
}

func bpfStmt(code uint16, k uint32) unix.SockFilter {
	return unix.SockFilter{Code: code, K: k}
}

// bpfJump skips jt instructions when A matches k, jf otherwise.
func bpfJump(code uint16, k uint32, jt, jf uint8) unix.SockFilter {
	return unix.SockFilter{Code: code, Jt: jt, Jf: jf, K: k}
}

// retErrno answers a refused call with EPERM, the errno tools report as
// "Operation not permitted"; killing the process would read as a crash instead.
const retErrno = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM&0xffff)

// denyNetworkFilter is the seccomp program behind NetworkDeny. Everything is allowed
// except for foreign ABIs, the denied calls above and non-Unix socket pairs.
func denyNetworkFilter() ([]unix.SockFilter, error) {
	arch, err := auditArch()
	if err != nil {
		return nil, err
	}
	f := []unix.SockFilter{
		bpfStmt(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, seccompDataArch),
		bpfJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, arch, 1, 0),
		bpfStmt(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_KILL_PROCESS),
		bpfStmt(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, seccompDataNr),
		bpfJump(unix.BPF_JMP|unix.BPF_JGE|unix.BPF_K, x32SyscallBit, 0, 1),
		bpfStmt(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_KILL_PROCESS),
		bpfJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, unix.SYS_SOCKETPAIR, 0, 4),
		bpfStmt(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, seccompDataArg0),
		bpfJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, unix.AF_UNIX, 1, 0),
		bpfStmt(unix.BPF_RET|unix.BPF_K, retErrno),
		bpfStmt(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_ALLOW),
	}
	for _, nr := range deniedCalls {
		f = append(f,
			bpfJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, uint32(nr), 0, 1),
			bpfStmt(unix.BPF_RET|unix.BPF_K, retErrno),
		)
	}
	return append(f, bpfStmt(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_ALLOW)), nil
}

var (
	seccompMu    sync.RWMutex
	seccompProbe = probeSeccomp
)

// SetSeccompProbeForTest replaces the kernel probe behind ensureNetwork. nil restores
// the real probe. The returned function restores the previous probe; defer it.
func SetSeccompProbeForTest(fn func() error) func() {
	if fn == nil {
		fn = probeSeccomp
	}
	seccompMu.Lock()
	prev := seccompProbe
	seccompProbe = fn
	seccompMu.Unlock()
	return func() {
		seccompMu.Lock()
		seccompProbe = prev
		seccompMu.Unlock()
	}
}

// probeSeccomp reports whether this process may install a filter. SECCOMP_GET_ACTION_AVAIL
// only reads the kernel's table, and fails with the errno a real install would meet on a
// kernel without seccomp or under a container policy that forbids it.
func probeSeccomp() error {
	action := uint32(unix.SECCOMP_RET_KILL_PROCESS)
	_, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_GET_ACTION_AVAIL, 0, uintptr(unsafe.Pointer(&action)))
	if errno != 0 {
		return fmt.Errorf("seccomp: %w", errno)
	}
	_, err := auditArch()
	return err
}

// networkBackend is the Linux answer to ensureNetwork: seccomp, or the reason it is
// missing, before anything is spawned.
func networkBackend() error {
	seccompMu.RLock()
	probe := seccompProbe
	seccompMu.RUnlock()
	return probe()
}

// applyNetworkDeny installs the filter on the calling thread for good. It must run on
// the locked thread that then execs the shell: exec keeps the filter and PR_SET_NO_NEW_PRIVS,
// and every child of the command inherits both, which is what holds for the whole tree.
func applyNetworkDeny() error {
	if err := unix.CloseRange(3, ^uint(0), unix.CLOSE_RANGE_CLOEXEC); err != nil {
		return os.NewSyscallError("close_range", err)
	}
	for fd := 0; fd <= 2; fd++ {
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil {
			if err != unix.EBADF {
				return err
			}
		} else if stat.Mode&unix.S_IFMT == unix.S_IFSOCK {
			return fmt.Errorf("network deny: socket on standard descriptor %d", fd)
		}
	}
	program, err := denyNetworkFilter()
	if err != nil {
		return err
	}
	return installSeccomp(program)
}

// installSeccomp stacks program on the calling thread under PR_SET_NO_NEW_PRIVS, which
// is what lets an unprivileged process install it and what every descendant inherits.
func installSeccomp(program []unix.SockFilter) error {
	if _, _, errno := unix.Syscall(unix.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0); errno != 0 {
		return os.NewSyscallError("prctl(PR_SET_NO_NEW_PRIVS)", errno)
	}
	fprog := unix.SockFprog{Len: uint16(len(program)), Filter: &program[0]}
	_, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, 0, uintptr(unsafe.Pointer(&fprog)))
	if errno != 0 {
		return os.NewSyscallError("seccomp(SECCOMP_SET_MODE_FILTER)", errno)
	}
	return nil
}
