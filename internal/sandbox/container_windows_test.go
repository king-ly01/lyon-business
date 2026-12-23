//go:build windows

package sandbox

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// captureContainerOutput routes the sandbox streams into buffers for one test.
func captureContainerOutput(t *testing.T) (stdout, stderr *bytes.Buffer) {
	t.Helper()
	stdout, stderr = &bytes.Buffer{}, &bytes.Buffer{}
	prevOut, prevErr := containerStdout, containerStderr
	containerStdout, containerStderr = stdout, stderr
	t.Cleanup(func() { containerStdout, containerStderr = prevOut, prevErr })
	return stdout, stderr
}

func setContainerTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := containerTimeout
	containerTimeout = d
	t.Cleanup(func() { containerTimeout = prev })
}

// appContainerProfiles lists the profile folders this backend created and left
// behind, so tests prove every launch cleans up after itself.
func appContainerProfiles(t *testing.T) []string {
	t.Helper()
	dir := appContainerProfileDir("")
	if dir == "" {
		t.Fatal("cannot locate %LOCALAPPDATA%\\Packages")
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), containerProfilePrefix) {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names
}

func assertProfilesGone(t *testing.T, before []string) {
	t.Helper()
	if after := appContainerProfiles(t); !reflect.DeepEqual(after, before) {
		t.Fatalf("AppContainer profiles changed: before %v after %v", before, after)
	}
}

func assertNoPrivateTemp(t *testing.T, ws string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(ws, containerTempName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private TEMP left behind: %v", err)
	}
}

// deriveAppContainerSid computes the SID of a name without creating a profile.
func deriveAppContainerSid(t *testing.T, name string) *windows.SID {
	t.Helper()
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	var sid *windows.SID
	hr, _ := callProc(procDeriveAppContainerSid, uintptr(unsafe.Pointer(namePtr)), uintptr(unsafe.Pointer(&sid)))
	runtime.KeepAlive(namePtr)
	runtime.KeepAlive(&sid)
	if hr != 0 || sid == nil {
		t.Fatalf("DeriveAppContainerSidFromAppContainerName(%q): %v", name, hresultError("derive", hr))
	}
	return sid
}

type aceFacts struct {
	mask  uint32
	flags uint8
}

// workspaceAces maps every allow ACE's SID to its access mask and inheritance flags.
func workspaceAces(t *testing.T, dir string) map[string]aceFacts {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		runtime.KeepAlive(sd)
		t.Fatalf("no DACL on %s: %v %v", dir, dacl, err)
	}
	aces := map[string]aceFacts{}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			t.Fatal(err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		aces[sid.String()] = aceFacts{mask: uint32(ace.Mask), flags: ace.Header.AceFlags}
	}
	runtime.KeepAlive(sd)
	return aces
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func TestContainerCommandLineKeepsCommandVerbatim(t *testing.T) {
	const exe = `C:\Windows\System32\cmd.exe`
	for _, command := range []string{
		"echo ran > marker.txt",
		`type "C:\Program Files\seed.txt" > copy.txt`,
		`echo "quoted \"nested\"" & echo more`,
		`dir C:\ && echo done`,
		"",
	} {
		line := containerCommandLine(exe, command)
		const head = `"` + exe + `" /d /s /c "`
		if !strings.HasPrefix(line, head) || !strings.HasSuffix(line, `"`) {
			t.Fatalf("command line %q lacks the quoted system shell with /d /s /c", line)
		}
		// /s makes cmd.exe drop the first quote after /c and the last quote of the line.
		body := strings.TrimSuffix(strings.TrimPrefix(line, head), `"`)
		if body != command {
			t.Fatalf("cmd.exe would run %q, want %q", body, command)
		}
	}
}

func TestContainerEnvironmentIsMinimal(t *testing.T) {
	t.Setenv("SystemRoot", `C:\Windows`)
	t.Setenv("SystemDrive", "C:")
	t.Setenv("USERNAME", "tester")
	t.Setenv("PATH", `C:\Windows\System32;C:\tools`)
	t.Setenv("PATHEXT", ".COM;.EXE")
	for _, key := range []string{"WINDIR", "NUMBER_OF_PROCESSORS", "PROCESSOR_ARCHITECTURE", "OS"} {
		t.Setenv(key, "not-inherited")
	}
	for _, key := range []string{"USERPROFILE", "HOME", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP", "ComSpec", "LYON_SHELL_NETWORK", "LYON_BUSINESS_API_KEY", "GITHUB_TOKEN"} {
		t.Setenv(key, `C:\leak\`+key)
	}
	const cmdExe = `C:\Windows\System32\cmd.exe`
	const tmp = `C:\ws\` + containerTempName

	got := map[string]string{}
	for _, entry := range containerEnvironment(cmdExe, tmp) {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("entry %q has no '='", entry)
		}
		if _, dup := got[key]; dup {
			t.Fatalf("duplicate entry for %s", key)
		}
		got[key] = value
	}
	want := map[string]string{
		"SystemRoot":  `C:\Windows`,
		"SystemDrive": "C:",
		"WINDIR":      `C:\Windows`,
		"USERPROFILE": tmp, "HOME": tmp, "APPDATA": tmp, "LOCALAPPDATA": tmp,
		"PATH":    `C:\Windows\System32;C:\Windows;C:\Windows\System32\Wbem;C:\Windows\System32\WindowsPowerShell\v1.0`,
		"PATHEXT": containerPathExtensions,
		"ComSpec": cmdExe,
		"TEMP":    tmp,
		"TMP":     tmp,
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %q, want %q", key, got[key], value)
		}
		delete(got, key)
	}
	for key := range got {
		t.Errorf("sandbox environment carries %s=%q", key, got[key])
	}

}

func TestEnvironmentBlockSortedAndTerminated(t *testing.T) {
	block, err := environmentBlock([]string{"B=2", "A=1", "C=30"})
	if err != nil {
		t.Fatal(err)
	}
	if len(block) < 2 || block[len(block)-1] != 0 || block[len(block)-2] != 0 {
		t.Fatalf("block %v does not end with two NULs", block)
	}
	if got := strings.TrimRight(string(utf16.Decode(block)), "\x00"); got != "A=1\x00B=2\x00C=30" {
		t.Fatalf("block = %q, want sorted NUL-separated entries", got)
	}
	if block, _ = environmentBlock(nil); len(block) != 2 || block[0] != 0 || block[1] != 0 {
		t.Fatalf("empty block = %v, want two NULs", block)
	}
	if _, err := environmentBlock([]string{"A=x\x00y"}); err == nil {
		t.Fatal("an entry with NUL was accepted")
	}
}

func TestNewAppContainerNameFitsTheProfilePattern(t *testing.T) {
	pattern := regexp.MustCompile(`^[-_. A-Za-z0-9]{1,64}$`)
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		name, err := newAppContainerName()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(name, containerProfilePrefix) || !pattern.MatchString(name) {
			t.Fatalf("profile name %q breaks the userenv.dll pattern", name)
		}
		if seen[name] {
			t.Fatalf("profile name %q repeated", name)
		}
		seen[name] = true
	}
}

func TestSystemCmdComesFromTheWindowsDirectory(t *testing.T) {
	cmdExe, err := systemCmd()
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(cmdExe) || filepath.Base(cmdExe) != "cmd.exe" {
		t.Fatalf("systemCmd = %q", cmdExe)
	}
	if _, err := os.Stat(cmdExe); err != nil {
		t.Fatalf("system cmd.exe: %v", err)
	}
}

func TestContainerWorkspaceRefusesLinks(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	ws, err := containerWorkspace(real)
	if err != nil || ws != filepath.Clean(real) {
		t.Fatalf("containerWorkspace(%s) = %q, %v", real, ws, err)
	}
	if _, err := containerWorkspace(filepath.Join(root, "missing")); err == nil {
		t.Fatal("a missing workspace was accepted")
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := containerWorkspace(file); err == nil {
		t.Fatal("a file was accepted as the workspace")
	}
	link := filepath.Join(root, "link")
	linkDirectory(t, link, real)
	t.Cleanup(func() { _ = os.Remove(link) })
	if _, err := containerWorkspace(link); err == nil {
		t.Fatal("a link was accepted as the workspace")
	}
}

func TestSetWorkspaceAccessGrantsAndRevokes(t *testing.T) {
	sid := deriveAppContainerSid(t, "lyon-business.sandbox.test")
	defer windows.FreeSid(sid)
	ws := t.TempDir()
	sub := filepath.Join(ws, "sub")
	file := filepath.Join(sub, "existing.txt")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	before := workspaceAces(t, ws)
	if _, exists := before[sid.String()]; exists {
		t.Fatalf("fresh directory already carries an ACE for %s", sid)
	}

	if err := setWorkspaceAccess(ws, sid, windows.GRANT_ACCESS); err != nil {
		t.Fatalf("grant: %v", err)
	}
	granted := workspaceAces(t, ws)
	for _, path := range []string{sub, file} {
		if _, ok := workspaceAces(t, path)[sid.String()]; !ok {
			t.Fatalf("missing grant on %s", path)
		}
	}
	ace, ok := granted[sid.String()]
	if !ok {
		t.Fatalf("grant left no ACE for %s: %v", sid, granted)
	}
	if ace.mask != containerWorkspaceAccess {
		t.Fatalf("ACE mask = %#x, want Modify %#x", ace.mask, containerWorkspaceAccess)
	}
	if want := uint8(windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE); ace.flags != want {
		t.Fatalf("ACE flags = %#x, want %#x (files and subdirectories inherit)", ace.flags, want)
	}
	for sidString := range before {
		if _, kept := granted[sidString]; !kept {
			t.Fatalf("grant removed the existing ACE for %s", sidString)
		}
	}
	probe := filepath.Join(ws, "probe.txt")
	if err := os.WriteFile(probe, []byte("x"), 0o600); err != nil {
		t.Fatalf("owner lost access after the grant: %v", err)
	}
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}

	if err := setWorkspaceAccess(ws, sid, windows.REVOKE_ACCESS); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	for _, path := range []string{ws, sub, file} {
		if _, still := workspaceAces(t, path)[sid.String()]; still {
			t.Fatalf("ACE for %s survived the revoke on %s", sid, path)
		}
	}
	if !reflect.DeepEqual(workspaceAces(t, ws), before) {
		t.Fatalf("DACL after grant and revoke differs from the original: %v", workspaceAces(t, ws))
	}
	if err := setWorkspaceAccess(ws, sid, windows.REVOKE_ACCESS); err != nil {
		t.Fatalf("revoke without a grant: %v", err)
	}
}

// linkDirectory makes link a directory link to target: a symbolic link where the
// process may create one, a junction otherwise. An unprivileged CI runner
// fails os.Symlink with ERROR_PRIVILEGE_NOT_HELD (1314); a junction needs no
// privilege and carries the same reparse attribute the refusals test.
func linkDirectory(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Skipf("cannot create a directory link here: %v %s", err, out)
	}
}

// TestSetWorkspaceAccessRefusesALinkOnTheWay: a grant descends only through plain
// directories. A workspace reached through a link or junction above it is refused
// before anything is granted, the directory behind the link stays as it was, and
// while the walk's ancestors are held none of them can be renamed out from under it.
func TestSetWorkspaceAccessRefusesALinkOnTheWay(t *testing.T) {
	sid := deriveAppContainerSid(t, "lyon-business.sandbox.test")
	defer windows.FreeSid(sid)
	root := t.TempDir()
	real := filepath.Join(root, "real")
	ws := filepath.Join(real, "ws")
	for _, dir := range []string{real, ws} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "link")
	linkDirectory(t, link, ws)
	t.Cleanup(func() { _ = os.Remove(link) })
	before := workspaceAces(t, ws)
	if _, exists := before[sid.String()]; exists {
		t.Fatalf("fresh directory already carries an ACE for %s", sid)
	}
	for _, mode := range []windows.ACCESS_MODE{windows.GRANT_ACCESS, windows.REVOKE_ACCESS} {
		if err := setWorkspaceAccess(link, sid, mode); !errors.Is(err, errSnapshotSpecial) {
			t.Fatalf("setWorkspaceAccess through %s (mode %d) = %v, want a refused link", link, mode, err)
		}
		if aces := workspaceAces(t, ws); len(aces) != len(before) {
			t.Fatalf("the directory behind the link changed: %v", aces)
		}
	}

	release, err := pinAncestors(ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{real, root} {
		if err := os.Rename(dir, dir+"-moved"); err == nil {
			_ = os.Rename(dir+"-moved", dir)
			t.Fatalf("%s was renamed while it was held open", dir)
		}
	}
	release()
	if err := os.Rename(real, real+"-moved"); err != nil {
		t.Fatalf("ancestor still pinned after release: %v", err)
	}
	if err := os.Rename(real+"-moved", real); err != nil {
		t.Fatal(err)
	}

	if err := setWorkspaceAccess(ws, sid, windows.GRANT_ACCESS); err != nil {
		t.Fatalf("grant to the directory itself: %v", err)
	}
	if err := setWorkspaceAccess(ws, sid, windows.REVOKE_ACCESS); err != nil {
		t.Fatalf("revoke: %v", err)
	}
}

func TestPinDirectoryRefusesALink(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "dir")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	h, err := pinDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+"-moved"); err == nil {
		_ = os.Rename(dir+"-moved", dir)
		windows.CloseHandle(h)
		t.Fatal("a pinned directory was renamed")
	}
	if err := os.Remove(dir); err == nil {
		windows.CloseHandle(h)
		t.Fatal("a pinned directory was removed")
	}
	windows.CloseHandle(h)
	if err := os.Remove(dir); err != nil {
		t.Fatalf("directory still pinned after the handle closed: %v", err)
	}
	link := filepath.Join(root, "link")
	linkDirectory(t, link, root)
	t.Cleanup(func() { _ = os.Remove(link) })
	if h, err := pinDirectory(link); !errors.Is(err, errSnapshotSpecial) || h != 0 {
		t.Fatalf("pinDirectory(link) = %d, %v; want it refused", h, err)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if h, err := pinDirectory(file); err == nil || h != 0 {
		t.Fatalf("pinDirectory(file) = %d, %v; want it refused", h, err)
	}
}

func TestHresultErrorUnwrapsWin32Codes(t *testing.T) {
	err := hresultError("CreateAppContainerProfile", 0x80070005)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) || !strings.Contains(err.Error(), "0x80070005") {
		t.Fatalf("HRESULT_FROM_WIN32(ERROR_ACCESS_DENIED) = %v", err)
	}
	err = hresultError("DeleteAppContainerProfile", 0x80004005)
	if err == nil || !strings.Contains(err.Error(), "HRESULT 0x80004005") {
		t.Fatalf("E_FAIL = %v", err)
	}
}

// TestPrelaunchDesktopErrorSaysNothingRan proves a private window station
// failure reads as a launch that never happened: the cause survives unwrapping,
// nothing suggests running the trial again or with more rights, and the file
// tools are named as what still works. No station, profile or ACL is touched.
func TestPrelaunchDesktopErrorSaysNothingRan(t *testing.T) {
	for name, errno := range map[string]syscall.Errno{
		"access denied":   windows.ERROR_ACCESS_DENIED,
		"out of desktops": windows.ERROR_NOT_ENOUGH_MEMORY,
	} {
		cause := fmt.Errorf("create private station: %w", errno)
		err := prelaunchDesktopError(cause)
		if !errors.Is(err, errTrialPrelaunch) || !errors.Is(err, errno) || !errors.Is(err, cause) {
			t.Errorf("%s: prelaunch error lost its cause: %v", name, err)
		}
		msg := err.Error()
		for _, want := range []string{
			"prelaunch failure",
			"command was not executed",
			"private desktop unavailable: create private station: " + errno.Error(),
			"workspace file tools",
			"read_file", "write_file", "edit_file", "apply_patch",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s: prelaunch error %q lacks %q", name, msg, want)
			}
		}
		for _, banned := range []string{"retry", "re-run", "rerun", "again", "elevat", "admin", "sandbox off", "sandbox=off", "unsandboxed", "without a sandbox"} {
			if strings.Contains(strings.ToLower(msg), banned) {
				t.Errorf("%s: prelaunch error %q suggests %q", name, msg, banned)
			}
		}
		if strings.ContainsAny(msg, "\r\n") {
			t.Errorf("%s: prelaunch error %q spans several lines", name, msg)
		}
	}
}

func TestMillisecondsClampsWaits(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want uint32
	}{
		{0, 0},
		{-time.Second, 0},
		{1500 * time.Millisecond, 1500},
		{100 * 365 * 24 * time.Hour, windows.INFINITE},
	} {
		if got := milliseconds(tc.d); got != tc.want {
			t.Errorf("milliseconds(%s) = %d, want %d", tc.d, got, tc.want)
		}
	}
}

func TestRunContainerRefusesBeforeCreatingAnything(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := appContainerProfiles(t)
	for name, tc := range map[string]struct{ workspace, command string }{
		"missing workspace": {filepath.Join(root, "missing"), "echo x"},
		"file workspace":    {file, "echo x"},
		"NUL in command":    {root, "echo x\x00y"},
	} {
		code, err := runContainer(tc.workspace, tc.command)
		if err == nil || code != -1 {
			t.Errorf("%s: runContainer = %d, %v; want -1 and a refusal", name, code, err)
		}
	}
	assertProfilesGone(t, before)
	assertNoPrivateTemp(t, root)
}

func TestRunContainerRunsCommandInAppContainer(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	before := appContainerProfiles(t)
	stdout, stderr := captureContainerOutput(t)

	marker := filepath.Join(ws, "marker.txt")
	code, err := runContainer(ws, `echo err 1>&2 & echo tmp=%TEMP% & echo ran> marker.txt`)
	if err != nil {
		t.Fatalf("runContainer: %v", err)
	}
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	data, err := os.ReadFile(marker)
	if err != nil || strings.TrimSpace(string(data)) != "ran" {
		t.Fatalf("marker = %q, %v; want %q", data, err, "ran")
	}
	got := strings.TrimSpace(stdout.String())
	rel, err := filepath.Rel(filepath.Join(ws, containerTempName), strings.TrimPrefix(got, "tmp="))
	if !strings.HasPrefix(got, "tmp=") || err != nil || !filepath.IsLocal(rel) {
		t.Fatalf("TEMP escaped the private directory: %q (%v)", got, err)
	}
	if got := strings.TrimSpace(stderr.String()); got != "err" {
		t.Fatalf("stderr = %q, want %q", got, "err")
	}
	assertNoPrivateTemp(t, ws)
	assertProfilesGone(t, before)
	for sid := range workspaceAces(t, ws) {
		if strings.HasPrefix(sid, "S-1-15-2-") {
			t.Fatalf("workspace still grants access to AppContainer %s", sid)
		}
	}
}

func TestRunContainerReturnsTheExitCodeWithoutError(t *testing.T) {
	ws := t.TempDir()
	captureContainerOutput(t)
	code, err := runContainer(ws, "exit 3")
	if err != nil || code != 3 {
		t.Fatalf("runContainer(exit 3) = %d, %v; want 3 and no error", code, err)
	}
}

func TestRunContainerDeniesEverythingOutsideTheWorkspace(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	outside := filepath.Join(root, "outside")
	for _, dir := range []string{ws, outside} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	seed := filepath.Join(outside, "seed.txt")
	if err := os.WriteFile(seed, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	stderr, stdout := captureContainerOutput(t)

	code, err := runContainer(ws, `echo pwn> "`+outside+`\pwn.txt" & type "`+seed+`"> seed_copy.txt`)
	if err != nil {
		t.Fatalf("runContainer: %v", err)
	}
	if code == 0 {
		t.Fatalf("a write outside the workspace succeeded (stdout %q stderr %q)", stdout.String(), stderr.String())
	}
	if _, statErr := os.Stat(filepath.Join(outside, "pwn.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("file outside the workspace was written: %v", statErr)
	}
	if copy, readErr := os.ReadFile(filepath.Join(ws, "seed_copy.txt")); readErr == nil && len(copy) != 0 {
		t.Fatalf("file outside the workspace was read: %q", copy)
	}
	assertNoPrivateTemp(t, ws)
}

func TestRunContainerEndsProcessesTheCommandLeavesBehind(t *testing.T) {
	ws := t.TempDir()
	stdout, stderr := captureContainerOutput(t)
	setContainerTimeout(t, 15*time.Second)
	before := appContainerProfiles(t)
	orphan := filepath.Join(ws, "orphan.txt")
	started := filepath.Join(ws, "started.txt")

	for name, script := range map[string]string{
		"child.cmd":  "@echo off\r\necho started>started.txt\r\n:again\r\necho x>>orphan.txt\r\ngoto again\r\n",
		"parent.cmd": "@echo off\r\nstart \"\" /b %ComSpec% /d /c child.cmd\r\nif errorlevel 1 exit /b 1\r\n:wait\r\nif not exist orphan.txt goto wait\r\nexit /b 0\r\n",
	} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(script), 0600); err != nil {
			t.Fatal(err)
		}
	}
	began := time.Now()
	if code, err := runContainer(ws, "parent.cmd"); err != nil || code != 0 {
		t.Fatalf("runContainer: %v exit=%d stdout=%q stderr=%q", err, code, stdout, stderr)
	}
	if elapsed := time.Since(began); elapsed > 60*time.Second {
		t.Fatalf("runContainer took %s for a command that returns once its child started", elapsed)
	}
	if _, err := os.Stat(started); err != nil {
		t.Fatalf("the grandchild never started, so this test proves nothing: %v", err)
	}
	time.Sleep(1500 * time.Millisecond)
	first := fileSize(orphan)
	if first <= 0 {
		t.Fatal("grandchild did not write its control file")
	}
	time.Sleep(2500 * time.Millisecond)
	if second := fileSize(orphan); second != first {
		t.Fatalf("a process the command started outlived the launch: %s grew from %d to %d bytes", orphan, first, second)
	}
	assertProfilesGone(t, before)
}

func TestRunContainerKillsTheTreeOnTimeout(t *testing.T) {
	ws := t.TempDir()
	captureContainerOutput(t)
	setContainerTimeout(t, 3*time.Second)
	before := appContainerProfiles(t)

	started := time.Now()
	code, err := runContainer(ws, `for /l %i in (1,0,2) do echo x>nul`)
	elapsed := time.Since(started)
	if !errors.Is(err, errContainerTimeout) {
		t.Fatalf("runContainer = %d, %v; want errContainerTimeout", code, err)
	}
	if elapsed < 3*time.Second || elapsed > 60*time.Second {
		t.Fatalf("runContainer took %s; want the 3s limit plus teardown", elapsed)
	}
	assertNoPrivateTemp(t, ws)
	assertProfilesGone(t, before)
}
