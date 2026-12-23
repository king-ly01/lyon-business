//go:build linux

package sandbox

import (
	"bufio"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestNetworkDenyInheritedSockets(t *testing.T) {
	t.Setenv(NetworkEnv, "deny")
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pair[1])
	socket := os.NewFile(uintptr(pair[0]), "inherited")
	defer socket.Close()
	cmd, err := BuildShellCommand(ModeOff, t.TempDir(), "test ! -S /proc/self/fd/3")
	if err != nil {
		t.Fatal(err)
	}
	cmd.ExtraFiles = []*os.File{socket}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("extra socket: %v %s", err, out)
	}
	cmd, err = BuildShellCommand(ModeOff, t.TempDir(), "true")
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin = socket
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "socket on standard descriptor") {
		t.Fatalf("stdin: %v %s", err, out)
	}
}

func assertMarker(t *testing.T, path, want string) {
	t.Helper()
	if data, err := os.ReadFile(path); err != nil || strings.TrimSpace(string(data)) != want {
		t.Fatalf("marker %s: %q, %v; want %q", path, data, err, want)
	}
}

func assertNetworkRefused(t *testing.T, what string, err, cause error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: error = nil, want one wrapping ErrNetworkUnavailable", what)
	}
	if !errors.Is(err, ErrNetworkUnavailable) || !errors.Is(err, cause) {
		t.Fatalf("%s: error %v does not wrap ErrNetworkUnavailable and %v", what, err, cause)
	}
	for _, want := range []string{NetworkEnv, NetworkEnv + "=allow"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: error %v does not mention %q", what, err, want)
		}
	}
}

func TestParseNetwork(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want Network
	}{
		{raw: "", want: NetworkAllow},
		{raw: "  ", want: NetworkAllow},
		{raw: "allow", want: NetworkAllow},
		{raw: " Allow ", want: NetworkAllow},
		{raw: "deny", want: NetworkDeny},
		{raw: "DENY", want: NetworkDeny},
	} {
		got, err := ParseNetwork(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("ParseNetwork(%q) = %v, %v, want %v, nil", tc.raw, got, err, tc.want)
		}
	}
	for _, raw := range []string{"alow", "0", "false", "off", "deny-network", "deny allow"} {
		_, err := ParseNetwork(raw)
		if err == nil || !strings.Contains(err.Error(), NetworkEnv) || !strings.Contains(err.Error(), "deny or allow") {
			t.Errorf("ParseNetwork(%q) error = %v, want one naming %s and its two values", raw, err, NetworkEnv)
		}
	}
	if NetworkDeny.String() != "deny" || NetworkAllow.String() != "allow" {
		t.Fatalf("Network.String() = %q, %q, want deny, allow", NetworkDeny, NetworkAllow)
	}
}

// TestNetworkUnknownValueRefusesEveryMode proves an illegal value is refused before
// anything is spawned, whatever the mode, while the unset and allow values build as before.
func TestNetworkUnknownValueRefusesEveryMode(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	marker := filepath.Join(ws, "marker.txt")
	const command = "echo ran > marker.txt"

	t.Setenv(NetworkEnv, "maybe")
	for _, mode := range []Mode{ModeOff, ModeWorkspaceWrite, ModeReadOnly, ""} {
		cmd, err := BuildShellCommand(mode, ws, command)
		if err == nil || errors.Is(err, ErrNetworkUnavailable) || strings.Contains(err.Error(), "maybe") {
			t.Fatalf("BuildShellCommand(%q) with %s=maybe: cmd = %v, err = %v, want the parse error", mode, NetworkEnv, cmd, err)
		}
		assertNoFile(t, marker)
	}
	for _, raw := range []string{"", "allow"} {
		t.Setenv(NetworkEnv, raw)
		cmd, err := BuildShellCommand(ModeOff, ws, command)
		if err != nil {
			t.Fatalf("%s=%q: BuildShellCommand(off) error = %v", NetworkEnv, raw, err)
		}
		if cmd.Args[1] == InternalExecFlag {
			t.Fatalf("%s=%q: off went through the bootstrap: %v", NetworkEnv, raw, cmd.Args)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s=%q: off command failed: %v (output %q)", NetworkEnv, raw, err, out)
		}
		assertMarker(t, marker, "ran")
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
	}
}

// TestNetworkDenyRefusesWithoutBackend injects a host without seccomp and proves deny
// is refused for every mode including off, before anything is spawned, while the
// filesystem backend decision and the allow value are untouched.
func TestNetworkDenyRefusesWithoutBackend(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	marker := filepath.Join(ws, "marker.txt")
	const command = "echo ran > marker.txt"
	cause := errors.New("seccomp: operation not permitted")
	defer SetSeccompProbeForTest(func() error { return cause })()
	t.Setenv(NetworkEnv, "deny")

	for _, mode := range []Mode{ModeOff, ModeWorkspaceWrite, ModeReadOnly, ""} {
		cmd, err := BuildShellCommand(mode, ws, command)
		assertNetworkRefused(t, "BuildShellCommand("+string(mode)+")", err, cause)
		if cmd != nil {
			t.Fatalf("BuildShellCommand(%q) returned a command despite the refusal: %v", mode, cmd)
		}
		assertNoFile(t, marker)
	}
	if err := EnsureSupported(ModeWorkspaceWrite); err != nil {
		t.Fatalf("the network refusal changed the filesystem decision: %v", err)
	}
	if backend := ActiveBackend(); backend == "unavailable" {
		t.Fatal("ActiveBackend() = unavailable on a host that enforces filesystem modes")
	}

	t.Setenv(NetworkEnv, "allow")
	cmd, err := BuildShellCommand(ModeOff, ws, command)
	if err != nil {
		t.Fatalf("allow needs no network backend: %v", err)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("allow command failed: %v (output %q)", err, out)
	}
	assertMarker(t, marker, "ran")
}

// TestNetworkDenyOffNeedsNoFilesystemBackend is the host this feature targets: no
// Landlock, no bubblewrap. off plus deny still runs, confined only by the network filter:
// a file outside the workspace is written, a loopback socket is not.
func TestNetworkDenyOffNeedsNoFilesystemBackend(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if ActiveBackend() != "landlock" {
		t.Skipf("ActiveBackend() = %q, this host cannot contrast a working and a missing filesystem backend", ActiveBackend())
	}
	ws := t.TempDir()
	t.Cleanup(SetDetectABIFuncForTest(func() (int, error) { return 0, unix.ENOSYS }))
	t.Cleanup(SetBwrapProbeForTest(func() bool { return false }))
	if ActiveBackend() != "unavailable" {
		t.Fatalf("ActiveBackend() = %q, want unavailable with both probes failing", ActiveBackend())
	}
	t.Setenv(NetworkEnv, "deny")

	if _, err := BuildShellCommand(ModeWorkspaceWrite, ws, "true"); !errors.Is(err, ErrLandlockUnavailable) {
		t.Fatalf("workspace-write without a filesystem backend: err = %v, want ErrLandlockUnavailable", err)
	}
	cmd, err := BuildShellCommand(ModeOff, ws, "true")
	if err != nil {
		t.Fatalf("off with deny must not need a filesystem backend: %v", err)
	}
	if len(cmd.Args) != 6 || cmd.Args[1] != InternalExecFlag || cmd.Args[2] != "off" || cmd.Args[3] != "deny" {
		t.Fatalf("off with deny must bootstrap the filter: %v", cmd.Args)
	}

	outside, err := os.MkdirTemp("/var/tmp", "lyon-business-net-off-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(outside) })
	probe := probeCommand(t, "tcp", "127.0.0.1:9")
	out, err := runSandboxedShell(t, ModeOff, ws, "echo ok > "+filepath.Join(outside, "off.txt")+"; "+probe)
	if err != nil {
		t.Fatalf("off with deny failed: %v (output %q)", err, out)
	}
	assertMarker(t, filepath.Join(outside, "off.txt"), "ok")
	assertProbeDenied(t, out)
}

// TestNetworkArgvCarriesTheDecision checks the bootstrap argv for the default mode.
func TestNetworkArgvCarriesTheDecision(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	requireLandlock(t)
	ws := t.TempDir()
	t.Setenv(NetworkEnv, "deny")
	cmd, err := BuildShellCommand(ModeWorkspaceWrite, ws, "echo hi")
	if err != nil {
		t.Fatal(err)
	}
	if len(cmd.Args) != 8 || cmd.Args[1] != InternalExecFlag || cmd.Args[2] != string(ModeWorkspaceWrite) || cmd.Args[3] != "deny" || cmd.Args[6] != "landlock" {
		t.Fatalf("deny must reach the bootstrap by argv: %v", cmd.Args)
	}
	for _, entry := range cmd.Env {
		if strings.HasPrefix(entry, NetworkEnv+"=") {
			t.Fatalf("the bootstrap environment carries %q; the decision travels by argv", entry)
		}
	}
}

// The sandboxed probe: this test binary run again inside the shell, with the probe and
// its target as positional arguments, printing one line the outer test judges.
func TestNetworkProbeHelper(t *testing.T) {
	args := flag.Args()
	if len(args) != 2 {
		return
	}
	fmt.Println(probe(args[0], args[1]))
	os.Exit(0)
}

func probe(kind, target string) string {
	var (
		conn net.Conn
		err  error
	)
	switch kind {
	case "tcp":
		conn, err = net.DialTimeout("tcp", target, 3*time.Second)
	case "udp":
		conn, err = net.Dial("udp", target)
	case "unix":
		conn, err = net.Dial("unix", target)
	default:
		return "ERR unknown probe " + kind
	}
	if err != nil {
		return "ERR " + err.Error()
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write([]byte("ping\n")); err != nil {
		return "ERR " + err.Error()
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return "ERR " + err.Error()
	}
	return "OK " + strings.TrimSpace(line)
}

// probeCommand quotes the helper so the shell runs the test binary again, inside the
// sandbox, as the probe for target.
func probeCommand(t *testing.T, kind, target string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("'%s' -test.run '^TestNetworkProbeHelper$' %s '%s'", strings.ReplaceAll(exe, "'", `'\\''`), kind, target)
}

func assertProbeDenied(t *testing.T, out string) {
	t.Helper()
	if !strings.Contains(out, "ERR ") || !strings.Contains(strings.ToLower(out), "operation not permitted") || strings.Contains(out, "OK ") {
		t.Fatalf("probe was not refused by the filter (output %q)", out)
	}
}

type echoServers struct {
	tcp, udp, unix string
	hits           [3]chan struct{}
}

// startEchoServers listens on loopback TCP, loopback UDP and a Unix socket in dir,
// answering every request with "pong" and counting each one on hits.
func startEchoServers(t *testing.T, dir string) *echoServers {
	t.Helper()
	s := &echoServers{hits: [3]chan struct{}{make(chan struct{}, 16), make(chan struct{}, 16), make(chan struct{}, 16)}}
	serve := func(conn net.Conn, hit chan struct{}) {
		go func() {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			if line, err := bufio.NewReader(conn).ReadString('\n'); err != nil || line != "ping\n" {
				return
			}
			if _, err := conn.Write([]byte("pong\n")); err != nil {
				return
			}
			hit <- struct{}{}
		}()
	}
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcp.Close() })
	s.tcp = tcp.Addr().String()
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			serve(conn, s.hits[0])
		}
	}()
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp.Close() })
	s.udp = udp.LocalAddr().String()
	go func() {
		buf := make([]byte, 64)
		for {
			_, from, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			if _, err := udp.WriteTo([]byte("pong\n"), from); err != nil {
				return
			}
			s.hits[1] <- struct{}{}
		}
	}()
	s.unix = filepath.Join(dir, "probe.sock")
	ux, err := net.Listen("unix", s.unix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ux.Close() })
	go func() {
		for {
			conn, err := ux.Accept()
			if err != nil {
				return
			}
			serve(conn, s.hits[2])
		}
	}()
	// Every server is up: a direct probe, outside any sandbox, must get through and
	// be counted. The hit is recorded by the server goroutine after it replies, so
	// it is awaited rather than drained: a late hit would otherwise be blamed on
	// the first sandboxed probe.
	if got := probe("tcp", s.tcp); !strings.HasPrefix(got, "OK") {
		t.Fatalf("the test process itself cannot reach its loopback server: %s", got)
	}
	select {
	case <-s.hits[0]:
	case <-time.After(10 * time.Second):
		t.Fatal("the loopback server did not count the direct probe")
	}
	s.drain()
	return s
}

func (s *echoServers) drain() {
	for _, h := range s.hits {
		for {
			select {
			case <-h:
				continue
			default:
			}
			break
		}
	}
}

func (s *echoServers) assertNoHit(t *testing.T, what string) {
	t.Helper()
	for i, name := range []string{"tcp", "udp", "unix"} {
		select {
		case <-s.hits[i]:
			t.Fatalf("%s reached the %s server despite deny", what, name)
		default:
		}
	}
}

// TestNetworkDenyBlocksLoopbackUDPAndChildren is the measured Linux check. For every
// mode, including off, LYON_SHELL_NETWORK=deny keeps the shell and the processes it
// spawns off loopback TCP, UDP and local Unix services; the child's own
// environment, cleared or claiming allow, cannot lift it; empty and allow keep the
// loopback reachable, and the test process serving on loopback is itself untouched.
func TestNetworkDenyBlocksLoopbackUDPAndChildren(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	unixDir, err := os.MkdirTemp("/tmp", "lyon-business-net-unix-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(unixDir) })
	servers := startEchoServers(t, unixDir)
	ws := t.TempDir()
	bash, _ := exec.LookPath("bash")

	run := func(t *testing.T, mode Mode, text string) string {
		t.Helper()
		cmd, err := BuildShellCommand(mode, ws, text)
		if err != nil {
			t.Fatalf("BuildShellCommand(%q) error = %v", mode, err)
		}
		// The child is told "allow" and must not be able to act on it.
		cmd.Env = append(cmd.Env, NetworkEnv+"=allow")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %q: %v (%s)", mode, text, err, out)
		}
		return string(out)
	}
	for _, mode := range []Mode{ModeOff, ModeWorkspaceWrite, ModeReadOnly} {
		t.Run("deny/"+string(mode), func(t *testing.T) {
			if mode != ModeOff {
				requireLandlock(t)
			}
			t.Setenv(NetworkEnv, "deny")
			for _, probe := range []struct {
				kind, target string
			}{{"tcp", servers.tcp}, {"udp", servers.udp}, {"unix", servers.unix}} {
				servers.drain()
				nested := "sh -c " + shellQuote("sh -c "+shellQuote(probeCommand(t, probe.kind, probe.target)))
				out := run(t, mode, "env -i "+probeCommand(t, probe.kind, probe.target)+"; "+nested)
				assertProbeDenied(t, out)
				if got := strings.Count(out, "ERR "); got != 2 {
					t.Fatalf("both the direct and the nested %s probe must report a refusal (output %q)", probe.kind, out)
				}
				servers.assertNoHit(t, probe.kind)
			}
			if bash != "" {
				out := run(t, mode, fmt.Sprintf("exec 3<>/dev/tcp/%s && echo ping >&3 && head -n1 <&3 || echo refused", strings.Replace(servers.tcp, ":", "/", 1)))
				if !strings.Contains(out, "refused") || strings.Contains(out, "pong") {
					t.Fatalf("bash /dev/tcp reached loopback under deny: %q", out)
				}
				servers.assertNoHit(t, "/dev/tcp")
			}
			servers.drain()
		})
	}
	for _, raw := range []string{"", "allow"} {
		t.Run(rawOrEmpty(raw)+"/off", func(t *testing.T) {
			t.Setenv(NetworkEnv, raw)
			out := run(t, ModeOff, probeCommand(t, "tcp", servers.tcp)+"; "+probeCommand(t, "udp", servers.udp)+"; "+probeCommand(t, "unix", servers.unix))
			if n := strings.Count(out, "OK pong"); n != 3 {
				t.Fatalf("%s=%q: expected three replies (output %q)", NetworkEnv, raw, out)
			}
			for _, h := range servers.hits {
				select {
				case <-h:
				default:
					t.Fatalf("%s=%q: a server saw no request (output %q)", NetworkEnv, raw, out)
				}
			}
			servers.drain()
		})
	}
}

func rawOrEmpty(raw string) string {
	if raw == "" {
		return "unset"
	}
	return raw
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// The seccomp program is evaluated here instruction by instruction, so every rule is
// checked without needing a 32-bit or x32 binary: the kernel verifies the same code
// when it loads it, which the probes above exercise for real.
func TestDenyNetworkFilterProgram(t *testing.T) {
	filter, err := denyNetworkFilter()
	if err != nil {
		t.Fatal(err)
	}
	arch, _ := auditArch()
	if runtime.GOARCH == "amd64" && arch != unix.AUDIT_ARCH_X86_64 || runtime.GOARCH == "arm64" && arch != unix.AUDIT_ARCH_AARCH64 {
		t.Fatalf("auditArch() = %#x on %s", arch, runtime.GOARCH)
	}
	data := func(arch uint32, nr uint32, args ...uint64) []byte {
		buf := make([]byte, 64)
		binary.LittleEndian.PutUint32(buf[0:], nr)
		binary.LittleEndian.PutUint32(buf[4:], arch)
		for i, a := range args {
			binary.LittleEndian.PutUint64(buf[16+8*i:], a)
		}
		return buf
	}
	run := func(data []byte) uint32 {
		var a uint32
		for pc := 0; pc < len(filter); pc++ {
			f := filter[pc]
			switch {
			case f.Code == unix.BPF_LD|unix.BPF_W|unix.BPF_ABS:
				a = binary.LittleEndian.Uint32(data[f.K:])
			case f.Code == unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K:
				if a == f.K {
					pc += int(f.Jt)
				} else {
					pc += int(f.Jf)
				}
			case f.Code == unix.BPF_JMP|unix.BPF_JGE|unix.BPF_K:
				if a >= f.K {
					pc += int(f.Jt)
				} else {
					pc += int(f.Jf)
				}
			case f.Code == unix.BPF_RET|unix.BPF_K:
				return f.K
			default:
				t.Fatalf("instruction %d: unexpected code %#x", pc, f.Code)
			}
		}
		t.Fatal("the program fell off its end")
		return 0
	}
	other := uint32(0xc0000003) // AUDIT_ARCH_I386
	if runtime.GOARCH == "arm64" {
		other = unix.AUDIT_ARCH_X86_64
	}
	const (
		allow = unix.SECCOMP_RET_ALLOW
		kill  = unix.SECCOMP_RET_KILL_PROCESS
		eperm = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	)
	for _, tc := range []struct {
		name string
		data []byte
		want uint32
	}{
		{"socket AF_UNIX", data(arch, unix.SYS_SOCKET, unix.AF_UNIX), eperm},
		{"socketpair high word", data(arch, unix.SYS_SOCKETPAIR, 0x1_0000_0001), allow},
		{"socket AF_INET", data(arch, unix.SYS_SOCKET, unix.AF_INET), eperm},
		{"socket AF_INET6", data(arch, unix.SYS_SOCKET, unix.AF_INET6), eperm},
		{"socket AF_NETLINK", data(arch, unix.SYS_SOCKET, unix.AF_NETLINK), eperm},
		{"socket AF_PACKET", data(arch, unix.SYS_SOCKET, unix.AF_PACKET), eperm},
		{"socketpair AF_UNIX", data(arch, unix.SYS_SOCKETPAIR, unix.AF_UNIX), allow},
		{"socketpair AF_INET", data(arch, unix.SYS_SOCKETPAIR, unix.AF_INET), eperm},
		{"io_uring_setup", data(arch, unix.SYS_IO_URING_SETUP), eperm},
		{"io_uring_enter", data(arch, unix.SYS_IO_URING_ENTER), eperm},
		{"io_uring_register", data(arch, unix.SYS_IO_URING_REGISTER), eperm},
		{"ptrace", data(arch, unix.SYS_PTRACE), eperm},
		{"process_vm_writev", data(arch, unix.SYS_PROCESS_VM_WRITEV), eperm},
		{"pidfd_getfd", data(arch, unix.SYS_PIDFD_GETFD), eperm},
		{"connect", data(arch, unix.SYS_CONNECT, 3), eperm},
		{"execve", data(arch, unix.SYS_EXECVE, 1, 2, 3), allow},
		{"clone", data(arch, unix.SYS_CLONE, 1), allow},
		{"openat", data(arch, unix.SYS_OPENAT), allow},
		{"x32 socket number", data(arch, x32SyscallBit|unix.SYS_SOCKET, unix.AF_INET), kill},
		{"i386 socketcall", data(other, 102, 1), kill},
		{"any other ABI", data(other, unix.SYS_SOCKET, unix.AF_INET), kill},
	} {
		if got := run(tc.data); got != tc.want {
			t.Errorf("%s: filter returned %#x, want %#x", tc.name, got, tc.want)
		}
	}
	if last := filter[len(filter)-1]; last.Code != unix.BPF_RET|unix.BPF_K || last.K != unix.SECCOMP_RET_ALLOW {
		t.Fatalf("the program must end by allowing everything else: %#v", last)
	}
}
