//go:build windows

package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	// containerTimeout bounds one command. Tests shorten it to exercise the kill path.
	containerTimeout = 10 * time.Minute
	// containerStdout and containerStderr receive the command's streams; tests
	// replace them with buffers.
	containerStdout io.Writer = os.Stdout
	containerStderr io.Writer = os.Stderr
)

const (
	// containerTempName is the private TEMP directory, created inside the
	// workspace so the workspace grant already covers it and nothing else is
	// touched. It is removed when the launch ends.
	containerTempName = ".lyon-business-tmp"
	// containerProfilePrefix names the AppContainer profiles this backend creates;
	// the suffix is random, so no two launches share a profile or its SID.
	containerProfilePrefix = "lyon-business.sandbox."
	// containerDrainGrace bounds the wait for the streams once the tree is gone.
	containerDrainGrace = 10 * time.Second
	// containerKillWait bounds the wait for a terminated process to report its code.
	containerKillWait        = 10 * time.Second
	fileDeleteChild          = 0x40 // FILE_DELETE_CHILD is absent from x/sys/windows v0.32.
	containerWorkspaceAccess = windows.FILE_GENERIC_READ | windows.FILE_GENERIC_WRITE | windows.FILE_GENERIC_EXECUTE | windows.DELETE | fileDeleteChild

	procThreadAttributeSecurityCapabilities = 0x00020009
	procThreadAttributeHandleList           = 0x00020002
	tokenIsAppContainer                     = 29
	tokenCapabilities                       = 30
	tokenAppContainerSid                    = 31
)

var (
	errContainerTimeout = errors.New("windows: sandboxed command exceeded the time limit and was killed")
	// errTrialPrelaunch marks a failure of the trial launch itself: cmd.exe was
	// never created, so nothing of the command ran.
	errTrialPrelaunch = errors.New("sandbox: AppContainer trial prelaunch failure; the command was not executed")

	modUserenv                    = windows.NewLazySystemDLL("userenv.dll")
	procCreateAppContainerProfile = modUserenv.NewProc("CreateAppContainerProfile")
	procDeleteAppContainerProfile = modUserenv.NewProc("DeleteAppContainerProfile")
	procDeriveAppContainerSid     = modUserenv.NewProc("DeriveAppContainerSidFromAppContainerName")

	modKernel32                 = windows.NewLazySystemDLL("kernel32.dll")
	procIsProcessInJob          = modKernel32.NewProc("IsProcessInJob")
	procSetInformationJobObject = modKernel32.NewProc("SetInformationJobObject")
)

// securityCapabilities is SECURITY_CAPABILITIES, the attribute that makes
// CreateProcess start the process with a LowBox token for the AppContainer SID.
// No capability SIDs are requested.
type securityCapabilities struct {
	AppContainerSid *windows.SID
	Capabilities    uintptr
	CapabilityCount uint32
	Reserved        uint32
}

// callProc invokes a lazily bound system procedure. The directive makes every
// pointer converted to uintptr in a callProc argument escape to the heap, so a
// stack growth during the call cannot move it out from under the callee;
// callers keep it alive with runtime.KeepAlive until the call returns. lastErr
// carries GetLastError and is only meaningful when the call reports failure.
//
//go:uintptrescapes
func callProc(proc *windows.LazyProc, args ...uintptr) (r1 uintptr, lastErr error) {
	r1, _, lastErr = proc.Call(args...)
	if errno, ok := lastErr.(syscall.Errno); ok && errno == 0 {
		lastErr = nil
	}
	return r1, lastErr
}

// workspace must be a disposable snapshot: the per-run AppContainer SID is
// granted access to it. Windows may also expose resources via existing ACLs.
func runContainer(workspace, command string) (code int, err error) {
	return runContainerContext(context.Background(), workspace, command)
}

func runContainerContext(ctx context.Context, workspace, command string) (code int, err error) {
	if strings.ContainsRune(command, 0) {
		return -1, errors.New("sandbox: command contains a NUL character")
	}
	if os.Getenv("SystemRoot") == "" {
		return -1, errors.New("sandbox: SystemRoot is not set; refusing to guess the Windows directory")
	}
	ws, err := containerWorkspace(workspace)
	if err != nil {
		return -1, err
	}
	cmdExe, err := systemCmd()
	if err != nil {
		return -1, err
	}
	job, err := newKillOnCloseJob()
	if err != nil {
		return -1, err
	}
	profile, err := newAppContainerProfile()
	if err != nil {
		windows.CloseHandle(job)
		return -1, err
	}
	c := &container{job: job, profile: profile, ws: ws, cmdExe: cmdExe}
	defer func() { err = errors.Join(err, c.release(ctx, applyInvocation() && err == nil && code == 0)) }()

	// In a zero-capability AppContainer, cmd.exe's dir and del fail querying
	// the volume root when C:\ lacks an ALL APPLICATION PACKAGES ACE. Win32
	// file APIs, PowerShell [IO.File]::Delete, rd, move, copy and for still
	// work inside the snapshot.
	c.granted = true
	if err = setWorkspaceAccess(ws, profile.sid, windows.GRANT_ACCESS); err != nil {
		return -1, err
	}
	tmp := filepath.Join(ws, containerTempName)
	if err = os.Mkdir(tmp, 0o700); err != nil {
		return -1, fmt.Errorf("sandbox: private TEMP: %w", err)
	}
	c.tmp = tmp
	if workerInvocation() {
		desktop, closeDesktop, err := privateDesktop(profile.sid, job)
		if err != nil {
			return -1, prelaunchDesktopError(err)
		}
		c.desktop = desktop
		c.closeDesktop = closeDesktop
	}
	if err = ctx.Err(); err != nil {
		return -1, err
	}
	if err = c.start(command); err != nil {
		return -1, err
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		windows.TerminateJobObject(job, 1)
	})
	code, err = c.wait()
	if !stop() {
		<-done
	}
	return code, errors.Join(err, ctx.Err())
}

// prelaunchDesktopError frames the failure of the private window station or
// desktop. It happens before cmd.exe exists, so the error says that nothing of
// the command ran, keeps the cause and names the file tools as what still works
// for workspace changes. It suggests neither running the trial again nor with
// more rights: the station depends on the session and token this process
// already has, not on the command.
func prelaunchDesktopError(cause error) error {
	return fmt.Errorf("%w. Cause: private desktop unavailable: %w The workspace file tools (read_file, write_file, edit_file, apply_patch) remain available for reading and changing files in the workspace.", errTrialPrelaunch, cause)
}

// container owns every resource of one launch so release can tear them all down.
type container struct {
	job          windows.Handle
	profile      *appContainerProfile
	ws           string
	tmp          string
	cmdExe       string
	granted      bool
	desktop      *uint16
	closeDesktop func()

	stdin   windows.Handle
	pipes   [2]struct{ read, write windows.Handle }
	drained []<-chan error
	proc    windows.Handle
	thread  windows.Handle
}

// start creates cmd.exe suspended, proves it carries the AppContainer token and
// is in the job, then resumes it. When start fails nothing of the command ran.
func (c *container) start(command string) error {
	env, err := environmentBlock(containerEnvironment(c.cmdExe, c.tmp))
	if err != nil {
		return err
	}
	if c.stdin, err = openInheritableNUL(); err != nil {
		return fmt.Errorf("sandbox: stdin: %w", err)
	}
	for i := range c.pipes {
		read, write, err := newInheritablePipe()
		if err != nil {
			return fmt.Errorf("sandbox: pipe: %w", err)
		}
		c.pipes[i].read, c.pipes[i].write = read, write
	}
	attrs, err := windows.NewProcThreadAttributeList(3)
	if err != nil {
		return err
	}
	defer attrs.Delete()
	const procThreadAttributeJobList = 0x0002000d
	job := c.job
	if err := attrs.Update(procThreadAttributeJobList, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
		return fmt.Errorf("sandbox: job list attribute: %w", err)
	}
	caps := securityCapabilities{AppContainerSid: c.profile.sid}
	if err := attrs.Update(procThreadAttributeSecurityCapabilities, unsafe.Pointer(&caps), unsafe.Sizeof(caps)); err != nil {
		return fmt.Errorf("sandbox: security capabilities attribute: %w", err)
	}
	// Only the three standard handles are inherited, whatever else this process
	// happens to hold inheritable.
	handles := []windows.Handle{c.stdin, c.pipes[0].write, c.pipes[1].write}
	if err := attrs.Update(procThreadAttributeHandleList, unsafe.Pointer(&handles[0]), unsafe.Sizeof(handles[0])*uintptr(len(handles))); err != nil {
		return fmt.Errorf("sandbox: handle list attribute: %w", err)
	}
	si := windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Desktop = c.desktop
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = windows.STARTF_USESTDHANDLES
	si.StdInput, si.StdOutput, si.StdErr = handles[0], handles[1], handles[2]

	app, err := windows.UTF16PtrFromString(c.cmdExe)
	if err != nil {
		return err
	}
	line, err := windows.UTF16FromString(containerCommandLine(c.cmdExe, command))
	if err != nil {
		return err
	}
	cwd, err := windows.UTF16PtrFromString(c.ws)
	if err != nil {
		return err
	}
	var pi windows.ProcessInformation
	err = windows.CreateProcess(app, &line[0], nil, nil, true,
		windows.CREATE_SUSPENDED|windows.CREATE_NO_WINDOW|windows.CREATE_UNICODE_ENVIRONMENT|windows.EXTENDED_STARTUPINFO_PRESENT,
		&env[0], cwd, &si.StartupInfo, &pi)
	runtime.KeepAlive(handles)
	runtime.KeepAlive(&job)
	runtime.KeepAlive(caps)
	if err != nil {
		return fmt.Errorf("sandbox: start cmd.exe: %w", err)
	}
	c.proc, c.thread = pi.Process, pi.Thread

	// The child holds its own copies from here on; dropping ours is what lets the
	// pipes reach end of file once the tree is gone. Draining starts before the
	// first instruction so a chatty command can never block on a full pipe.
	c.closeChildEnds()
	c.startDrain()
	if err := c.verifySuspended(); err != nil {
		c.terminate()
		return err
	}
	if _, err := windows.ResumeThread(c.thread); err != nil {
		c.terminate()
		return fmt.Errorf("sandbox: resume cmd.exe: %w", err)
	}
	return nil
}

// verifySuspended proves, before cmd.exe runs, that its token is the AppContainer
// this launch created and that it sits in the job.
func (c *container) verifySuspended() error {
	var inJob int32
	ok, err := callProc(procIsProcessInJob, uintptr(c.proc), uintptr(c.job), uintptr(unsafe.Pointer(&inJob)))
	runtime.KeepAlive(&inJob)
	if ok == 0 {
		if err == nil {
			err = errors.New("IsProcessInJob failed")
		}
		return fmt.Errorf("sandbox: job membership: %w", err)
	}
	if inJob == 0 {
		return errors.New("sandbox: cmd.exe is not in the job")
	}
	var tok windows.Token
	if err := windows.OpenProcessToken(c.proc, windows.TOKEN_QUERY, &tok); err != nil {
		return fmt.Errorf("sandbox: open token of cmd.exe: %w", err)
	}
	defer tok.Close()
	info, err := tokenInformation(tok, tokenIsAppContainer, 4)
	if err != nil {
		return fmt.Errorf("sandbox: token of cmd.exe: %w", err)
	}
	if len(info) < 4 || *(*uint32)(unsafe.Pointer(&info[0])) != 1 {
		return errors.New("sandbox: token of cmd.exe is not an AppContainer")
	}
	info, err = tokenInformation(tok, tokenCapabilities, 64)
	if err != nil {
		return fmt.Errorf("sandbox: query token capabilities: %w", err)
	}
	// TokenCapabilities is a TOKEN_GROUPS whose first DWORD is GroupCount.
	if len(info) < 4 || *(*uint32)(unsafe.Pointer(&info[0])) != 0 {
		return errors.New("sandbox: expected an AppContainer without capabilities")
	}
	// TOKEN_APPCONTAINER_INFORMATION starts with the package SID.
	info, err = tokenInformation(tok, tokenAppContainerSid, 256)
	if err != nil {
		return fmt.Errorf("sandbox: token of cmd.exe: %w", err)
	}
	if len(info) < int(unsafe.Sizeof(uintptr(0))) {
		return fmt.Errorf("sandbox: token of cmd.exe: AppContainer SID is %d bytes", len(info))
	}
	got := *(**windows.SID)(unsafe.Pointer(&info[0]))
	if got == nil {
		return errors.New("sandbox: token of cmd.exe has no AppContainer SID")
	}
	if !windows.EqualSid(got, c.profile.sid) {
		return fmt.Errorf("sandbox: token of cmd.exe has AppContainer SID %s, want %s", got, c.profile.sid)
	}
	return nil
}

// tokenInformation returns the TOKEN_INFORMATION_CLASS buffer; size is a first
// guess that grows when Windows asks for more.
func tokenInformation(tok windows.Token, class uint32, size int) ([]byte, error) {
	buf := make([]byte, size)
	var n uint32
	err := windows.GetTokenInformation(tok, class, &buf[0], uint32(len(buf)), &n)
	if errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) && n > uint32(len(buf)) {
		buf = make([]byte, n)
		err = windows.GetTokenInformation(tok, class, &buf[0], n, &n)
	}
	if err != nil {
		return nil, err
	}
	if n > uint32(len(buf)) {
		n = uint32(len(buf))
	}
	return buf[:n], nil
}

// closeChildEnds drops this process's copies of the handles the child inherited.
func (c *container) closeChildEnds() {
	windows.CloseHandle(c.stdin)
	c.stdin = 0
	for i := range c.pipes {
		windows.CloseHandle(c.pipes[i].write)
		c.pipes[i].write = 0
	}
}

// startDrain copies both pipes to the output writers concurrently, so a command
// that fills one never blocks on the other. Each copy ends at end of file, which
// only arrives once every process holding the write end is gone.
func (c *container) startDrain() {
	for i, dst := range []io.Writer{containerStdout, containerStderr} {
		src := os.NewFile(uintptr(c.pipes[i].read), []string{"sandbox stdout", "sandbox stderr"}[i])
		c.pipes[i].read = 0
		done := make(chan error, 1)
		go func() {
			_, err := io.Copy(dst, src)
			done <- errors.Join(err, src.Close())
		}()
		c.drained = append(c.drained, done)
	}
}

// drainAll waits for the stream copies within grace. It may be called again after
// it already succeeded; only the unfinished copies are awaited.
func (c *container) drainAll(grace time.Duration) error {
	var errs []error
	budget := time.NewTimer(grace)
	defer budget.Stop()
	for len(c.drained) > 0 {
		select {
		case err := <-c.drained[0]:
			errs = append(errs, err)
			c.drained = c.drained[1:]
		case <-budget.C:
			return errors.Join(append(errs, fmt.Errorf("sandbox: %d output stream(s) still open %s after the process tree ended", len(c.drained), grace))...)
		}
	}
	return errors.Join(errs...)
}

// terminate ends cmd.exe where it stands and waits for the exit code to settle.
func (c *container) terminate() {
	windows.TerminateProcess(c.proc, 1)
	windows.WaitForSingleObject(c.proc, milliseconds(containerKillWait))
}

// wait returns cmd.exe's exit code once the tree is gone and the streams are
// drained. A command that exceeds containerTimeout is killed with its tree and
// reported with errContainerTimeout.
func (c *container) wait() (int, error) {
	ev, err := windows.WaitForSingleObject(c.proc, milliseconds(containerTimeout))
	if err != nil {
		return -1, fmt.Errorf("sandbox: wait for cmd.exe: %w", err)
	}
	timedOut := ev == uint32(windows.WAIT_TIMEOUT)
	if timedOut {
		windows.TerminateJobObject(c.job, 1)
		if ev, err = windows.WaitForSingleObject(c.proc, milliseconds(containerKillWait)); err != nil || ev != windows.WAIT_OBJECT_0 {
			return -1, errors.Join(errContainerTimeout, fmt.Errorf("sandbox: cmd.exe did not end after termination (wait result %d: %v)", ev, err))
		}
	}
	var code uint32
	if err := windows.GetExitCodeProcess(c.proc, &code); err != nil {
		return -1, fmt.Errorf("sandbox: exit code of cmd.exe: %w", err)
	}
	// Processes the command left in the background keep the pipes open; the job
	// ends them, then end of file reaches the drains.
	windows.TerminateJobObject(c.job, 1)
	if err := c.drainAll(containerDrainGrace); err != nil {
		return int(code), err
	}
	if timedOut {
		return int(code), errContainerTimeout
	}
	return int(code), nil
}

// release tears everything down in the order that leaves nothing running: the
// job ends the tree, the handles go, the profile is deleted and verified gone,
// and the workspace grant and private TEMP are removed. Failures are reported,
// never hidden: a profile that survives is a leftover this run caused.
func (c *container) release(ctx context.Context, inspectTemp bool) error {
	var errs []error
	if c.job != 0 {
		errs = append(errs, windows.TerminateJobObject(c.job, 1), waitJobEmpty(c.job))
	}
	if c.proc != 0 {
		errs = append(errs, c.drainAll(containerDrainGrace))
		windows.CloseHandle(c.thread)
		windows.CloseHandle(c.proc)
		c.proc, c.thread = 0, 0
	}
	if c.stdin != 0 {
		windows.CloseHandle(c.stdin)
		c.stdin = 0
	}
	for i := range c.pipes {
		for _, h := range []windows.Handle{c.pipes[i].read, c.pipes[i].write} {
			if h != 0 {
				windows.CloseHandle(h)
			}
		}
		c.pipes[i] = struct{ read, write windows.Handle }{}
	}
	if c.job != 0 {
		windows.CloseHandle(c.job)
		c.job = 0
	}
	if c.closeDesktop != nil {
		c.closeDesktop()
		c.closeDesktop = nil
	}
	if c.granted {
		if err := setWorkspaceAccess(c.ws, c.profile.sid, windows.REVOKE_ACCESS); err != nil {
			errs = append(errs, fmt.Errorf("sandbox: revoke workspace grant: %w", err))
		}
		c.granted = false
	}
	if c.tmp != "" {
		// Private TEMP disappears before the diff. Reject unsafe entries here,
		// after the job drains, without exporting any temporary data.
		if inspectTemp && errors.Join(errs...) == nil {
			if _, err := os.Lstat(c.tmp); !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, inspectSnapshot(ctx, c.tmp, func(string, *os.File, os.FileInfo) error { return nil }))
			}
		}
		errs = append(errs, os.RemoveAll(c.tmp))
		c.tmp = ""
	}
	if c.profile != nil {
		errs = append(errs, c.profile.delete())
		c.profile = nil
	}
	return errors.Join(errs...)
}

func waitJobEmpty(job windows.Handle) error {
	var stats struct {
		Times                                 [4]int64
		PageFaults, Total, Active, Terminated uint32
	}
	deadline := time.Now().Add(containerKillWait)
	for {
		if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&stats)), uint32(unsafe.Sizeof(stats)), nil); err != nil {
			return err
		}
		if stats.Active == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("sandbox: %d processes still exiting", stats.Active)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func milliseconds(d time.Duration) uint32 {
	if d <= 0 {
		return 0
	}
	if ms := d.Milliseconds(); ms < math.MaxInt32 {
		return uint32(ms)
	}
	return windows.INFINITE
}

// containerWorkspace resolves the workspace and refuses anything but a plain
// directory: a link or junction could point the one writable grant elsewhere. The
// grant itself then descends with every ancestor held, which is what keeps the
// directories on the way from being swapped for links between this check and it.
func containerWorkspace(workspace string) (string, error) {
	ws, err := filepath.Abs(workspace)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(ws)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("sandbox: workspace %s is not a directory", ws)
	}
	if info.Sys().(*syscall.Win32FileAttributeData).FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return "", fmt.Errorf("sandbox: workspace %s is a link or junction; refusing to grant it", ws)
	}
	return ws, nil
}

// systemCmd is cmd.exe from the Windows directory, never from PATH or the
// workspace, and is also what ComSpec tells the command.
func systemCmd() (string, error) {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return "", fmt.Errorf("sandbox: system directory: %w", err)
	}
	if dir == "" {
		return "", errors.New("sandbox: system directory is empty")
	}
	return filepath.Join(dir, "cmd.exe"), nil
}

// containerCommandLine is the command line of the system shell. /d skips the
// AutoRun registry commands; /s makes cmd.exe strip exactly the first and the
// last quote of the text after /c, so the command is wrapped in plain quotes and
// reaches cmd.exe byte for byte, whatever quotes or backslashes it contains.
func containerCommandLine(cmdExe, command string) string {
	return `"` + cmdExe + `" /d /s /c "` + command + `"`
}

// containerPathExtensions is the PATHEXT cmd.exe falls back to.
const containerPathExtensions = ".COM;.EXE;.BAT;.CMD;.VBS;.VBE;.JS;.JSE;.WSF;.WSH;.MSC"

// containerEnvironment is the whole environment cmd.exe sees: a few system
// settings needed to run, ComSpec fixed to the system shell, and TEMP and TMP
// inside the private directory. Nothing from the user's profile, nothing this
// process was handed beyond the allowlist, so no credential travels along.
func containerEnvironment(cmdExe, tmpDir string) []string {
	env := make([]string, 0, 12)
	system := filepath.Dir(cmdExe)
	root := filepath.Dir(system)
	path := strings.Join([]string{system, root, filepath.Join(system, "Wbem"), filepath.Join(system, "WindowsPowerShell", "v1.0")}, ";")
	for _, key := range []string{"USERPROFILE", "HOME", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP"} {
		env = append(env, key+"="+tmpDir)
	}
	return append(env, "PATH="+path, "PATHEXT="+containerPathExtensions, "ComSpec="+cmdExe, "SystemRoot="+root, "SystemDrive="+filepath.VolumeName(root), "WINDIR="+root)
}

// environmentBlock encodes the entries, sorted by name as Windows expects, as the
// UTF-16 block CreateProcessW reads with CREATE_UNICODE_ENVIRONMENT: each entry
// NUL terminated, then a final NUL.
func environmentBlock(entries []string) ([]uint16, error) {
	if len(entries) == 0 {
		return []uint16{0, 0}, nil
	}
	sorted := append([]string(nil), entries...)
	sort.Strings(sorted)
	block := make([]uint16, 0, len(sorted)*32+1)
	for _, entry := range sorted {
		if strings.IndexByte(entry, 0) >= 0 {
			return nil, errors.New("sandbox: environment entry contains a NUL character")
		}
		block = append(block, utf16.Encode([]rune(entry))...)
		block = append(block, 0)
	}
	return append(block, 0), nil
}

// openInheritableNUL is the child's standard input: an empty device rather than
// this process's input.
func openInheritableNUL() (windows.Handle, error) {
	path, err := windows.UTF16PtrFromString(`NUL`)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, inheritable(), windows.OPEN_EXISTING, 0, 0)
}

// newInheritablePipe returns a pipe whose write end the child inherits and whose
// read end stays in this process.
func newInheritablePipe() (read, write windows.Handle, err error) {
	if err = windows.CreatePipe(&read, &write, inheritable(), 0); err != nil {
		return 0, 0, err
	}
	if err = windows.SetHandleInformation(read, windows.HANDLE_FLAG_INHERIT, 0); err != nil {
		windows.CloseHandle(read)
		windows.CloseHandle(write)
		return 0, 0, err
	}
	return read, write, nil
}

func inheritable() *windows.SecurityAttributes {
	return &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), InheritHandle: 1}
}

// newKillOnCloseJob creates the job the command runs in. KILL_ON_JOB_CLOSE ends
// the tree when this process dies or the handle closes; breakaway is not
// allowed, so no child can leave it.
func newKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("sandbox: create job: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	ok, err := callProc(procSetInformationJobObject, uintptr(job), uintptr(windows.JobObjectExtendedLimitInformation), uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	runtime.KeepAlive(&info)
	if ok == 0 {
		windows.CloseHandle(job)
		if err == nil {
			err = errors.New("SetInformationJobObject failed")
		}
		return 0, fmt.Errorf("sandbox: job limits: %w", err)
	}
	return job, nil
}

// setWorkspaceAccess grants or revokes the SID's access to path and everything below
// it, each entry through the handle it was inspected by, never a link target named
// from outside. The ancestors of path are held open without delete sharing for the
// whole walk and each entry the same way for as long as its own subtree is worked on:
// nothing on the way can be renamed, removed or replaced meanwhile, and a link or
// junction anywhere on the way is refused rather than followed, so the grant lands
// on the directory the caller named and nowhere else.
func setWorkspaceAccess(path string, sid *windows.SID, mode windows.ACCESS_MODE) error {
	release, err := pinAncestors(path)
	if err != nil {
		return err
	}
	defer release()
	const flags = windows.DACL_SECURITY_INFORMATION | windows.UNPROTECTED_DACL_SECURITY_INFORMATION
	var walk func(path string) error
	walk = func(path string) error {
		h, info, err := openPinned(path, windows.FILE_READ_DATA|windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
		if err != nil {
			return fmt.Errorf("open workspace entry %s: %w", path, err)
		}
		// Held until the subtree below is done: the children are opened by name
		// through this very directory.
		defer windows.CloseHandle(h)
		if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return fmt.Errorf("%s: %w", path, errSnapshotSpecial)
		}
		dir := info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
		if !dir && info.NumberOfLinks != 1 {
			return fmt.Errorf("%s: %w", path, errSnapshotHardlink)
		}
		entry := windows.EXPLICIT_ACCESS{
			AccessPermissions: containerWorkspaceAccess,
			AccessMode:        mode,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_USER,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		}
		if dir {
			entry.Inheritance = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
		}
		if err := mergeDACL(h, path, entry, flags); err != nil {
			return err
		}
		if !dir {
			return nil
		}
		children, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		var errs []error
		for _, child := range children {
			if err := walk(filepath.Join(path, child.Name())); err != nil {
				if mode == windows.GRANT_ACCESS {
					return err
				}
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	return walk(path)
}

// openPinned opens path as it is, a link as the link itself rather than its target,
// without delete sharing: while the handle is open the entry cannot be renamed,
// removed or replaced, so whatever is done through the handle or opened below it by
// name is what was inspected here. The caller closes the handle.
func openPinned(path string, access uint32) (windows.Handle, windows.ByHandleFileInformation, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, windows.ByHandleFileInformation{}, err
	}
	h, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, windows.ByHandleFileInformation{}, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		windows.CloseHandle(h)
		return 0, windows.ByHandleFileInformation{}, err
	}
	return h, info, nil
}

// pinAncestors opens every directory from the volume root down to the parent of
// path, each without delete sharing and as a plain directory or not at all, and
// returns what closes them all. Until then no ancestor of path can be renamed,
// removed or replaced, so a later open of path by name descends through the
// directories that were inspected.
func pinAncestors(path string) (release func(), err error) {
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	var handles []windows.Handle
	release = func() {
		for _, h := range handles {
			windows.CloseHandle(h)
		}
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		h, err := pinDirectory(dir)
		if err != nil {
			release()
			return nil, err
		}
		handles = append(handles, h)
		if parent := filepath.Dir(dir); parent == dir {
			return release, nil
		}
	}
}

// pinDirectory opens path, which must be a plain directory, as it is and without
// delete sharing: while the handle is open nothing can rename, remove or replace
// the entry, so every later open of the path is this directory. The caller closes
// the handle.
//
// NTFS only enforces dwShareMode (blocking DELETE/rename/remove) when DesiredAccess
// requests data or execute/traverse access (FILE_LIST_DIRECTORY or FILE_TRAVERSE);
// metadata-only handles (FILE_READ_ATTRIBUTES alone) are ignored by IoSetShareAccess
// on modern Windows, allowing a leaf directory to be renamed or unlinked while open.
func pinDirectory(path string) (windows.Handle, error) {
	h, info, err := openPinned(path, windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		h, info, err = openPinned(path, windows.FILE_TRAVERSE|windows.FILE_READ_ATTRIBUTES)
	}
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", path, err)
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != windows.FILE_ATTRIBUTE_DIRECTORY {
		windows.CloseHandle(h)
		return 0, fmt.Errorf("%s: %w", path, errSnapshotSpecial)
	}
	return h, nil
}

func mergeDACL(h windows.Handle, path string, entry windows.EXPLICIT_ACCESS, flags windows.SECURITY_INFORMATION) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read DACL of %s: %w", path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		runtime.KeepAlive(sd)
		return fmt.Errorf("%s has no DACL to extend: %w", path, err)
	}
	if dacl == nil {
		runtime.KeepAlive(sd)
		return fmt.Errorf("%s has a NULL DACL that grants everyone access; refusing", path)
	}
	merged, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{entry}, dacl)
	runtime.KeepAlive(sd)
	if err != nil {
		return fmt.Errorf("extend DACL of %s: %w", path, err)
	}
	if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, flags, nil, nil, merged, nil); err != nil {
		return fmt.Errorf("write DACL of %s: %w", path, err)
	}
	return nil
}

// appContainerProfile is the per-user profile of one launch.
type appContainerProfile struct {
	name string
	sid  *windows.SID
	dir  string // %LOCALAPPDATA%\Packages\<name>; empty when that folder cannot be located
}

// newAppContainerProfile creates a profile without any capability and returns
// its SID. The caller owns the SID and must delete the profile.
func newAppContainerProfile() (*appContainerProfile, error) {
	if err := procCreateAppContainerProfile.Find(); err != nil {
		return nil, fmt.Errorf("sandbox: userenv.dll: %w", err)
	}
	if err := procDeleteAppContainerProfile.Find(); err != nil {
		return nil, fmt.Errorf("sandbox: userenv.dll: %w", err)
	}
	name, err := newAppContainerName()
	if err != nil {
		return nil, err
	}
	sid, err := createAppContainerProfile(name, name, "Lyon Business sandbox profile, deleted after one command")
	if err != nil {
		return nil, err
	}
	return &appContainerProfile{name: name, sid: sid, dir: appContainerProfileDir(name)}, nil
}

// newAppContainerName returns a fresh profile name: the fixed prefix that marks
// profiles this backend created, plus 64 random bits. It fits the pattern
// userenv.dll accepts, [-_. A-Za-z0-9]+, within 64 characters.
func newAppContainerName() (string, error) {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return containerProfilePrefix + hex.EncodeToString(nonce[:]), nil
}

// createAppContainerProfile calls userenv.dll with no capabilities.
func createAppContainerProfile(name, display, description string) (*windows.SID, error) {
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	displayPtr, err := windows.UTF16PtrFromString(display)
	if err != nil {
		return nil, err
	}
	descriptionPtr, err := windows.UTF16PtrFromString(description)
	if err != nil {
		return nil, err
	}
	var sid *windows.SID
	hr, _ := callProc(procCreateAppContainerProfile, uintptr(unsafe.Pointer(namePtr)), uintptr(unsafe.Pointer(displayPtr)), uintptr(unsafe.Pointer(descriptionPtr)), 0, 0, uintptr(unsafe.Pointer(&sid)))
	runtime.KeepAlive(namePtr)
	runtime.KeepAlive(displayPtr)
	runtime.KeepAlive(descriptionPtr)
	runtime.KeepAlive(&sid)
	if hr != 0 || sid == nil {
		if sid != nil {
			windows.FreeSid(sid)
		}
		if hr == 0 {
			return nil, errors.New("sandbox: CreateAppContainerProfile returned no SID")
		}
		return nil, hresultError("CreateAppContainerProfile", hr)
	}
	return sid, nil
}

// appContainerProfileDir locates the profile folder userenv.dll creates.
func appContainerProfileDir(name string) string {
	root, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil || root == "" {
		root = os.Getenv("LOCALAPPDATA")
	}
	if root == "" {
		return ""
	}
	return filepath.Join(root, "Packages", name)
}

// delete verifies the folder and mapping. A SID can still be derived after deletion.
// It is safe to call once; later calls do nothing.
func (p *appContainerProfile) delete() error {
	if p == nil || p.name == "" {
		return nil
	}
	name, sid, dir := p.name, p.sid, p.dir
	*p = appContainerProfile{}
	var mapping string
	if sid != nil {
		mapping = `Software\Classes\Local Settings\Software\Microsoft\Windows\CurrentVersion\AppContainer\Mappings\` + sid.String()
		windows.FreeSid(sid)
	}
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	hr, _ := callProc(procDeleteAppContainerProfile, uintptr(unsafe.Pointer(namePtr)))
	runtime.KeepAlive(namePtr)
	if hr != 0 {
		return hresultError("DeleteAppContainerProfile", hr)
	}
	if mapping != "" {
		key, err := registry.OpenKey(registry.CURRENT_USER, mapping, registry.QUERY_VALUE)
		if err == nil {
			key.Close()
			return errors.New("sandbox: AppContainer mapping survived profile deletion")
		}
		if !errors.Is(err, registry.ErrNotExist) && !errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return fmt.Errorf("sandbox: verify AppContainer mapping removal: %w", err)
		}
	}
	if dir != "" {
		if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("sandbox: DeleteAppContainerProfile succeeded but %s is still present (%v)", dir, statErr)
		}
	}
	return nil
}

// hresultError renders a userenv.dll result; the Win32 code inside an
// HRESULT_FROM_WIN32 is unwrapped so the message reads like a system error.
func hresultError(op string, hr uintptr) error {
	h := uint32(hr)
	if h&0xFFFF0000 == 0x80070000 {
		return fmt.Errorf("sandbox: %s: %w (HRESULT 0x%08X)", op, windows.Errno(h&0xFFFF), h)
	}
	return fmt.Errorf("sandbox: %s: HRESULT 0x%08X", op, h)
}
