package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestModeHelpers(t *testing.T) {
	parseCases := []struct {
		raw     string
		want    Mode
		wantErr bool
	}{
		{raw: "", want: ModeWorkspaceWrite},
		{raw: "   ", want: ModeWorkspaceWrite},
		{raw: "workspace-write", want: ModeWorkspaceWrite},
		{raw: "WORKSPACE-WRITE", want: ModeWorkspaceWrite},
		{raw: " Workspace-Write ", want: ModeWorkspaceWrite},
		{raw: "read-only", want: ModeReadOnly},
		{raw: "Read-Only", want: ModeReadOnly},
		{raw: "off", want: ModeOff},
		{raw: " OFF ", want: ModeOff},
		{raw: "invalid", wantErr: true},
		{raw: "unrestricted", wantErr: true},
	}

	for _, tc := range parseCases {
		got, err := ParseMode(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseMode(%q) error = nil, want non-nil", tc.raw)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseMode(%q) unexpected error = %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseMode(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	strictCases := []struct {
		mode Mode
		want int
	}{
		{mode: ModeOff, want: 0},
		{mode: ModeWorkspaceWrite, want: 1},
		{mode: ModeReadOnly, want: 2},
		{mode: Mode("unknown"), want: 0},
	}
	for _, tc := range strictCases {
		if got := Strictness(tc.mode); got != tc.want {
			t.Errorf("Strictness(%q) = %d, want %d", tc.mode, got, tc.want)
		}
	}

	stricterCases := []struct {
		a, b, want Mode
	}{
		{ModeOff, ModeWorkspaceWrite, ModeWorkspaceWrite},
		{ModeWorkspaceWrite, ModeOff, ModeWorkspaceWrite},
		{ModeWorkspaceWrite, ModeReadOnly, ModeReadOnly},
		{ModeReadOnly, ModeWorkspaceWrite, ModeReadOnly},
		{ModeOff, ModeReadOnly, ModeReadOnly},
		{ModeReadOnly, ModeReadOnly, ModeReadOnly},
		{ModeOff, ModeOff, ModeOff},
	}
	for _, tc := range stricterCases {
		if got := Stricter(tc.a, tc.b); got != tc.want {
			t.Errorf("Stricter(%q, %q) = %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}

func assertNoFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists, want it never created (stat error = %v)", path, err)
	}
}

func assertUnavailable(t *testing.T, what string, err, cause error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: error = nil, want one wrapping ErrLandlockUnavailable", what)
	}
	if !errors.Is(err, ErrLandlockUnavailable) {
		t.Fatalf("%s: error %v does not wrap ErrLandlockUnavailable", what, err)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("%s: error %v does not wrap probe cause %v", what, err, cause)
	}
	for _, want := range []string{"--sandbox off", "sandbox=off"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: error %v does not mention %q", what, err, want)
		}
	}
}

func TestEnsureSupportedWithInjectedProbe(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	cause := errors.New("landlock_create_ruleset (version): operation not permitted")
	failing := func() (int, error) { return 0, cause }

	if err := EnsureSupported(ModeOff); err != nil {
		t.Fatalf("EnsureSupported(off) error = %v, want nil", err)
	}
	if err := EnsureSupported(Mode("bogus")); err == nil || errors.Is(err, ErrLandlockUnavailable) {
		t.Fatalf("EnsureSupported(bogus) error = %v, want a parse error that is not the sentinel", err)
	}

	restore := SetDetectABIFuncForTest(failing)
	defer restore()
	if Supported() {
		t.Fatal("Supported() = true with failing probe, want false")
	}
	if err := EnsureSupported(ModeOff); err != nil {
		t.Fatalf("EnsureSupported(off) with failing probe error = %v, want nil", err)
	}
	for _, mode := range []Mode{ModeWorkspaceWrite, ModeReadOnly, ""} {
		assertUnavailable(t, "EnsureSupported("+string(mode)+")", EnsureSupported(mode), cause)
		cmd, err := BuildShellCommand(mode, ws, "echo never > never.txt")
		assertUnavailable(t, "BuildShellCommand("+string(mode)+")", err, cause)
		if cmd != nil {
			t.Fatalf("BuildShellCommand(%q) returned a command despite the refusal: %v", mode, cmd)
		}
	}
	assertNoFile(t, filepath.Join(ws, "never.txt"))

	restore()
	if err := EnsureSupported(ModeOff); err != nil {
		t.Fatalf("EnsureSupported(off) after restore error = %v, want nil", err)
	}
}

// TestBuildShellCommandRefusesUnsupportedKernel proves the refusal happens before
// spawn for every non-off mode, while an explicit ModeOff still runs.
func TestBuildShellCommandRefusesUnsupportedKernel(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	marker := filepath.Join(ws, "marker.txt")
	const command = "echo ran > marker.txt"
	cause := errors.New("landlock disabled by test")
	restore := SetDetectABIFuncForTest(func() (int, error) { return 0, cause })
	defer restore()

	for _, mode := range []Mode{ModeWorkspaceWrite, ModeReadOnly, ""} {
		_, err := BuildShellCommand(mode, ws, command)
		assertUnavailable(t, "BuildShellCommand("+string(mode)+")", err, cause)
	}
	assertNoFile(t, marker)

	cmd, err := BuildShellCommand(ModeOff, ws, command)
	if err != nil {
		t.Fatalf("BuildShellCommand(off) error = %v", err)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ModeOff command failed: %v (output %q)", err, out)
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read marker error = %v", err)
	}
	if strings.TrimSpace(string(data)) != "ran" {
		t.Fatalf("marker = %q, want %q", data, "ran")
	}
}

// TestSetDetectABIFuncForTestConcurrentProbe swaps the probe while other goroutines
// read it. Run with -race to see the synchronization hold.
func TestSetDetectABIFuncForTestConcurrentProbe(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cause := errors.New("landlock disabled by test")
	restore := SetDetectABIFuncForTest(func() (int, error) { return 0, cause })
	defer restore()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = Supported()
				_ = EnsureSupported(ModeReadOnly)
			}
		}()
	}
	for j := 0; j < 200; j++ {
		SetDetectABIFuncForTest(func() (int, error) { return 4, nil })()
	}
	wg.Wait()

	if Supported() {
		t.Fatal("Supported() = true after restorations, want the failing probe back")
	}
	assertUnavailable(t, "EnsureSupported(read-only)", EnsureSupported(ModeReadOnly), cause)
}

// TestActiveBackendMatchesLaunch is the probe/display consistency check: whatever
// ActiveBackend names, EnsureSupported and BuildShellCommand decide the same way, for
// every probe answer and either bubblewrap answer. Windows refuses regardless.
func TestActiveBackendMatchesLaunch(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	abiCause := errors.New("landlock_create_ruleset (version): function not implemented")
	probes := []struct {
		name string
		fn   func() (int, error)
	}{
		{"abi 1", func() (int, error) { return 1, nil }},
		{"abi 2", func() (int, error) { return 2, nil }},
		{"abi 3", func() (int, error) { return 3, nil }},
		{"abi 4", func() (int, error) { return 4, nil }},
		{"abi 0", func() (int, error) { return 0, nil }},
		{"probe error", func() (int, error) { return 0, abiCause }},
	}
	for _, probe := range probes {
		for _, bwrap := range []bool{false, true} {
			t.Run(probe.name+"/bwrap="+map[bool]string{false: "no", true: "yes"}[bwrap], func(t *testing.T) {
				defer SetDetectABIFuncForTest(probe.fn)()
				defer SetBwrapProbeForTest(func() bool { return bwrap })()
				backend := ActiveBackend()
				switch backend {
				case "landlock", "bwrap", "seatbelt", "unavailable":
				default:
					t.Fatalf("ActiveBackend() = %q, want a known backend", backend)
				}
				for _, mode := range []Mode{ModeWorkspaceWrite, ModeReadOnly, ""} {
					cmd, err := BuildShellCommand(mode, ws, "true")
					if backend == "unavailable" {
						if !errors.Is(err, ErrLandlockUnavailable) {
							t.Fatalf("backend unavailable but BuildShellCommand(%q) err = %v, cmd = %v", mode, err, cmd)
						}
						if cmd != nil {
							t.Fatalf("backend unavailable but BuildShellCommand(%q) returned %v", mode, cmd)
						}
						continue
					}
					if err != nil {
						t.Fatalf("backend %q but BuildShellCommand(%q) error = %v", backend, mode, err)
					}
				}
			})
		}
	}
}
