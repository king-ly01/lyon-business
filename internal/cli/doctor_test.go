package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/ui"
)

var (
	doctorCheckLine = regexp.MustCompile(`^\[(PASS|WARN|FAIL)\] ([a-z_]+): (.+)$`)
	doctorFixLine   = regexp.MustCompile(`^  fix: (\S.*)$`)
)

// parseDoctorText asserts that every line is a check line, that every
// non-PASS check is followed by exactly one non-empty fix line, and that no
// PASS check has one. It returns the checks in printed order.
func parseDoctorText(t *testing.T, out string) []doctorCheck {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	var checks []doctorCheck
	for i := 0; i < len(lines); i++ {
		m := doctorCheckLine.FindStringSubmatch(lines[i])
		if m == nil {
			t.Fatalf("doctor line %d is not a check line: %q\n%s", i, lines[i], out)
		}
		c := doctorCheck{Status: m[1], ID: m[2], Summary: m[3]}
		if c.Status != doctorPass {
			if i+1 >= len(lines) {
				t.Fatalf("non-PASS %s has no fix line:\n%s", c.ID, out)
			}
			f := doctorFixLine.FindStringSubmatch(lines[i+1])
			if f == nil {
				t.Fatalf("non-PASS %s is not followed by a fix line: %q\n%s", c.ID, lines[i+1], out)
			}
			c.Fix = f[1]
			i++
		}
		checks = append(checks, c)
	}
	return checks
}

func doctorIDs(checks []doctorCheck) []string {
	ids := make([]string, 0, len(checks))
	for _, c := range checks {
		ids = append(ids, c.ID)
	}
	return ids
}

func doctorByID(checks []doctorCheck) map[string]doctorCheck {
	byID := make(map[string]doctorCheck, len(checks))
	for _, c := range checks {
		byID[c.ID] = c
	}
	return byID
}

func doctorMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func dirMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	doctorMust(t, err)
	return info.Mode().Perm()
}

// doctorText runs --doctor with args and returns its parsed text report.
func doctorText(t *testing.T, ws string, args ...string) (int, []doctorCheck, string) {
	t.Helper()
	code, out, stderr := runHeadlessCLI(t, append([]string{"--doctor", "-C", ws}, args...))
	if stderr != "" {
		t.Fatalf("--doctor %v wrote to stderr: %s", args, stderr)
	}
	return code, parseDoctorText(t, out), out
}

func TestDoctorTextReportOrderedAndActionable(t *testing.T) {
	ws, _, data := setupEnv(t, "en")
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	code, checks, out := doctorText(t, ws, "--sandbox", "off")
	if !slices.Equal(doctorIDs(checks), doctorCheckIDs) {
		t.Fatalf("check order %v\n%s", doctorIDs(checks), out)
	}
	byID := doctorByID(checks)
	if c := byID["sandbox"]; c.Status != doctorWarn || !strings.Contains(c.Summary, "sandbox off") || !strings.Contains(c.Fix, "--sandbox off") {
		t.Fatalf("sandbox off must be a WARN with a fix naming the flag: %+v", c)
	}
	if c := byID["model_config"]; c.Status != doctorFail || !strings.Contains(c.Summary, "configured: false") || !strings.Contains(c.Fix, "/connect") {
		t.Fatalf("missing model must be a FAIL pointing at /connect: %+v", c)
	}
	for _, id := range []string{"workspace", "permissions", "audit_storage"} {
		if byID[id].Status != doctorPass || byID[id].Fix != "" {
			t.Fatalf("%s should pass on a fresh environment: %+v", id, byID[id])
		}
	}
	wantDesktop := doctorWarn
	if runtime.GOOS != "linux" {
		wantDesktop = doctorPass
	}
	if byID["desktop_env"].Status != wantDesktop {
		t.Fatalf("desktop_env = %+v, want %s", byID["desktop_env"], wantDesktop)
	}
	if code != 1 {
		t.Fatalf("a FAIL must exit 1, got %d", code)
	}
	// Read-only: no session store, audit or run storage was created.
	for _, created := range []string{filepath.Join(data, "lyon-business", "sessions"), filepath.Join(data, "lyon-business", "runs")} {
		if _, err := os.Stat(created); !os.IsNotExist(err) {
			t.Fatalf("doctor created %s: %v", created, err)
		}
	}
}

var runtimeInfoTopLevelKeys = []string{
	"capabilities", "checks", "execution_report", "executor", "mode", "model", "permissions", "protocol", "provider_tuning",
	"quality", "review_model", "runtime", "sandbox", "sandbox_assurance", "sandbox_backend", "shell_network_policy",
	"verify", "version", "vision", "vision_model",
}

// checkObjectKeys returns the keys of every object in a JSON array in document order.
func checkObjectKeys(t *testing.T, raw json.RawMessage) [][]string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		t.Fatalf("checks is not an array: %v %v", tok, err)
	}
	var out [][]string
	for dec.More() {
		if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
			t.Fatalf("checks element is not an object: %v %v", tok, err)
		}
		var keys []string
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				t.Fatal(err)
			}
			key, ok := tok.(string)
			if !ok {
				t.Fatalf("object key %v is not a string", tok)
			}
			keys = append(keys, key)
			var value json.RawMessage
			if err := dec.Decode(&value); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := dec.Token(); err != nil {
			t.Fatal(err)
		}
		out = append(out, keys)
	}
	return out
}

func decodeDoctorJSON(t *testing.T, args []string) (int, map[string]json.RawMessage, []doctorCheck) {
	t.Helper()
	code, out, stderr := runHeadlessCLI(t, args)
	var doc map[string]json.RawMessage
	if stderr != "" || json.Unmarshal([]byte(out), &doc) != nil {
		t.Fatalf("%v: %d %s %s", args, code, out, stderr)
	}
	var keys []string
	for key := range doc {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, runtimeInfoTopLevelKeys) {
		t.Fatalf("%v: top-level keys %v, want %v\n%s", args, keys, runtimeInfoTopLevelKeys, out)
	}
	// The typed shape is exact: unknown fields are refused and the key order is fixed.
	dec := json.NewDecoder(bytes.NewReader(doc["checks"]))
	dec.DisallowUnknownFields()
	var checks []doctorCheck
	if err := dec.Decode(&checks); err != nil {
		t.Fatalf("%v: checks: %v\n%s", args, err, out)
	}
	for i, want := range [][]string{{"id", "status", "summary", "fix"}} {
		_ = want
		_ = i
	}
	for i, keys := range checkObjectKeys(t, doc["checks"]) {
		if !slices.Equal(keys, []string{"id", "status", "summary", "fix"}) {
			t.Fatalf("%v: checks[%d] keys %v\n%s", args, i, keys, out)
		}
	}
	if !slices.Equal(doctorIDs(checks), doctorCheckIDs) {
		t.Fatalf("%v: check order %v\n%s", args, doctorIDs(checks), out)
	}
	for _, c := range checks {
		if (c.Status != doctorPass) != (c.Fix != "") {
			t.Fatalf("%v: %+v must carry a fix exactly when it is not PASS", args, c)
		}
	}
	return code, doc, checks
}

func TestDoctorJSONKeepsEveryRuntimeInfoField(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t)
	configureProfile(t, srv.URL(), "test")
	t.Setenv("DISPLAY", ":0")
	// --runtime-info gains checks and still exits 0 whatever they say.
	if code, _, checks := func() (int, map[string]json.RawMessage, []doctorCheck) {
		return decodeDoctorJSON(t, []string{"--runtime-info", "--output-format", "json", "-C", ws, "--sandbox", "off"})
	}(); code != 0 || doctorFailed(checks) {
		t.Fatalf("--runtime-info: code=%d checks=%+v", code, checks)
	}
	// --doctor shares the document and exits 0 while nothing FAILs.
	for _, args := range [][]string{
		{"--doctor", "--output-format", "json", "-C", ws, "--sandbox", "off"},
		{"--doctor", "--json", "-C", ws, "--sandbox", "off"},
	} {
		code, doc, checks := decodeDoctorJSON(t, args)
		if code != 0 || doctorFailed(checks) || len(doc["checks"]) == 0 {
			t.Fatalf("%v: code=%d checks=%+v", args, code, checks)
		}
		if byID := doctorByID(checks); byID["model_config"].Status != doctorPass || !strings.Contains(byID["model_config"].Summary, "configured: true") {
			t.Fatalf("%v: configured profile must pass: %+v", args, byID["model_config"])
		}
	}
	// A FAIL flips only --doctor's exit code.
	code, _, checks := decodeDoctorJSON(t, []string{"--doctor", "--output-format", "json", "-C", ws, "--sandbox", "off", "--base-url", "https://example.invalid/v1", "-m", "manual"})
	_ = code
	if !doctorFailed(checks) {
		t.Fatalf("an unconfigured endpoint must FAIL model_config: %+v", checks)
	}
	if code != 1 {
		t.Fatalf("--doctor must exit 1 on FAIL, got %d", code)
	}
	if len(srv.requestPaths()) != 0 {
		t.Fatalf("doctor sent requests: %v", srv.requestPaths())
	}
}

func TestDoctorAuditStorageUnsafeFailsWithoutRepair(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory modes")
	}
	ws, _, data := setupEnv(t, "en")
	srv := newCLIChatServer(t)
	configureProfile(t, srv.URL(), "test")
	audit := filepath.Join(data, "lyon-business", "sessions", "execution-audit")
	runs := filepath.Join(data, "lyon-business", "runs")
	doctorMust(t, os.MkdirAll(audit, 0o755))
	doctorMust(t, os.Chmod(audit, 0o755))

	// 0755 is a FAIL with a chmod fix; the doctor repairs nothing and prints no real path.
	code, checks, out := doctorText(t, ws, "--sandbox", "off")
	c := doctorByID(checks)["audit_storage"]
	if code != 1 || c.Status != doctorFail || !strings.Contains(c.Summary, "execution-audit has mode 0755 instead of 0700") {
		t.Fatalf("0755 audit directory must FAIL: code=%d %+v\n%s", code, c, out)
	}
	if c.Fix != `chmod 700 "$XDG_DATA_HOME/lyon-business/sessions/execution-audit"` {
		t.Fatalf("fix must be an actionable command without the real path: %q", c.Fix)
	}
	if strings.Contains(out, data) {
		t.Fatalf("doctor printed the real data path:\n%s", out)
	}
	if mode := dirMode(t, audit); mode != 0o755 {
		t.Fatalf("doctor chmodded the audit directory to %o", mode)
	}
	if _, err := os.Lstat(runs); !os.IsNotExist(err) {
		t.Fatalf("doctor created the runs directory: %v", err)
	}
	code, _, checks = decodeDoctorJSON(t, []string{"--doctor", "--output-format", "json", "-C", ws, "--sandbox", "off"})
	if c := doctorByID(checks)["audit_storage"]; code != 1 || c.Status != doctorFail || c.Fix == "" {
		t.Fatalf("JSON must report the same audit_storage FAIL: code=%d %+v", code, c)
	}

	// 0700 passes; a 0755 runs directory fails on its own and stays 0755.
	doctorMust(t, os.Chmod(audit, 0o700))
	doctorMust(t, os.MkdirAll(runs, 0o755))
	doctorMust(t, os.Chmod(runs, 0o755))
	code, checks, _ = doctorText(t, ws, "--sandbox", "off")
	if c := doctorByID(checks)["audit_storage"]; code != 1 || c.Status != doctorFail || !strings.Contains(c.Summary, "runs has mode 0755 instead of 0700") || c.Fix != `chmod 700 "$XDG_DATA_HOME/lyon-business/runs"` {
		t.Fatalf("0755 runs directory must FAIL: code=%d %+v", code, c)
	}
	if dirMode(t, runs) != 0o755 || dirMode(t, audit) != 0o700 {
		t.Fatal("doctor changed a directory mode")
	}
	doctorMust(t, os.Chmod(runs, 0o700))
	if code, checks, _ := doctorText(t, ws, "--sandbox", "off"); code != 0 {
		t.Fatalf("0700 directories must pass: code=%d %+v", code, checks)
	} else if c := doctorByID(checks)["audit_storage"]; c.Status != doctorPass || c.Summary != "execution-audit 0700, runs 0700, owned by the current user" {
		t.Fatalf("unexpected audit_storage summary: %+v", c)
	}

	// A symlink is refused even though the store would follow it; it is left in place.
	doctorMust(t, os.Remove(audit))
	doctorMust(t, os.Symlink(runs, audit))
	code, checks, _ = doctorText(t, ws, "--sandbox", "off")
	if c := doctorByID(checks)["audit_storage"]; code != 1 || c.Status != doctorFail || !strings.Contains(c.Summary, "execution-audit is a symbolic link") || c.Fix != `rm "$XDG_DATA_HOME/lyon-business/sessions/execution-audit"` {
		t.Fatalf("symlinked audit directory must FAIL: code=%d %+v", code, c)
	}
	if info, err := os.Lstat(audit); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("doctor removed the symlink: %v", err)
	}

	// A regular file is refused as well.
	doctorMust(t, os.Remove(audit))
	doctorMust(t, os.WriteFile(audit, []byte("x"), 0o600))
	code, checks, _ = doctorText(t, ws, "--sandbox", "off")
	if c := doctorByID(checks)["audit_storage"]; code != 1 || c.Status != doctorFail || !strings.Contains(c.Summary, "execution-audit is not a directory") || !strings.Contains(c.Fix, "mv ") {
		t.Fatalf("audit file must FAIL: code=%d %+v", code, c)
	}
	if len(srv.requestPaths()) != 0 {
		t.Fatalf("doctor sent requests: %v", srv.requestPaths())
	}
}

func TestDoctorNeverLeaksSecrets(t *testing.T) {
	ws, cfg, data := setupEnv(t, "en")
	srv := newCLIChatServer(t, sseHandler("done", "", nil))
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "sk-r43secret999999")
	t.Setenv("OPENAI_API_KEY", "sk-openai-leak-777")
	t.Setenv("LYON_SHELL_NETWORK", "https://secret.invalid/?token=private")
	profile := config.Profile{Name: "secret-profile", Provider: "custom", Model: "hidden-model", API: "chat",
		BaseURL: "https://user:secret@invalid.test/v1?token=private", APIKeyEnv: "LYON_BUSINESS_TEST_API_KEY",
		Env: map[string]string{"PRIVATE_TOKEN": "hidden-value"}}
	doctorMust(t, config.SaveProfiles(&config.ProfilesFile{Active: profile.Name, Profiles: []config.Profile{profile}}))
	// The model name is part of --runtime-info's documented output, so it is only
	// forbidden inside the checks themselves and the doctor text.
	everywhere := []string{"sk-r43secret999999", "sk-openai-leak-777", "secret-profile", "hidden-value", "PRIVATE_TOKEN",
		"LYON_BUSINESS_TEST_API_KEY", "invalid.test", "token=private", "user:secret", "secret.invalid", "allow-network", ws, cfg, data}
	checksOnly := append(slices.Clone(everywhere), "hidden-model")

	code, out, stderr := runHeadlessCLI(t, []string{"--doctor", "-C", ws})
	if stderr != "" || code != 1 {
		t.Fatalf("--doctor: %d %s %s", code, out, stderr)
	}
	doctor := parseDoctorText(t, out)
	if c := doctorByID(doctor)["sandbox"]; c.Status != doctorFail || !strings.Contains(c.Summary, "LYON_SHELL_NETWORK is neither allow nor deny") {
		t.Fatalf("invalid LYON_SHELL_NETWORK must FAIL without its value: %+v", c)
	}
	text := out
	_, doc, _ := decodeDoctorJSON(t, []string{"--doctor", "--output-format", "json", "-C", ws})
	_, infoDoc, _ := decodeDoctorJSON(t, []string{"--runtime-info", "--output-format", "json", "-C", ws})
	_, streamDoc, _ := decodeDoctorJSON(t, []string{"--doctor", "--json", "-C", ws})
	code, out, stderr = runHeadlessCLI(t, []string{"--runtime-info", "-C", ws})
	if stderr != "" || code != 0 {
		t.Fatalf("--runtime-info text: %d %s %s", code, out, stderr)
	}
	infoText := out
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/doctor\r/exit\r")
	if !strings.HasPrefix(stderr, "Session ID:") || code != 0 {
		t.Fatalf("/doctor: %d %s %s", code, out, stderr)
	}
	// The banner legitimately shows the model and workspace; only the doctor output is held to the stricter rule.
	slash := slashDoctorReport(t, out)
	if !slices.Equal(doctorIDs(parseDoctorText(t, slash)), doctorCheckIDs) {
		t.Fatalf("/doctor printed a different report:\n%s", slash)
	}
	if len(srv.requestPaths()) != 0 {
		t.Fatalf("doctor sent requests: %v", srv.requestPaths())
	}
	for name, body := range map[string]string{"--doctor": text, "--doctor json checks": string(doc["checks"]),
		"--runtime-info json checks": string(infoDoc["checks"]), "--doctor --json checks": string(streamDoc["checks"]), "/doctor": slash} {
		for _, secret := range checksOnly {
			if strings.Contains(body, secret) {
				t.Fatalf("%s leaked %q:\n%s", name, secret, body)
			}
		}
	}
	for name, body := range map[string]string{"--doctor": text, "--doctor json": string(mustJSON(t, doc)),
		"--runtime-info json": string(mustJSON(t, infoDoc)), "--doctor --json": string(mustJSON(t, streamDoc)),
		"--runtime-info text": infoText, "/doctor": slash} {
		for _, secret := range everywhere {
			if strings.Contains(body, secret) {
				t.Fatalf("%s leaked %q:\n%s", name, secret, body)
			}
		}
	}
}

func mustJSON(t *testing.T, doc map[string]json.RawMessage) []byte {
	t.Helper()
	raw, err := json.Marshal(doc)
	doctorMust(t, err)
	return raw
}

func TestDoctorFlagConflicts(t *testing.T) {
	setupEnv(t, "en")
	for _, args := range [][]string{
		{"--doctor", "--runtime-info"}, {"--doctor", "-p", "x"}, {"--doctor", "--prompt-stdin"},
		{"--doctor", "--list-models"}, {"--doctor", "--list-models", "--probe"},
		{"--detach", "--doctor", "-p", "x"},
		{"--detached-turn", "--doctor", "--output-format", "stream-json", "--prompt-stdin"},
	} {
		var stderr bytes.Buffer
		if _, code, done := parseFlags(args, io.Discard, &stderr); !done || code != 2 || stderr.Len() == 0 {
			t.Errorf("accepted %v: code=%d done=%v stderr=%q", args, code, done, stderr.String())
		}
	}
	for _, args := range [][]string{
		{"--doctor"}, {"--doctor", "--output-format", "json"}, {"--doctor", "-C", "dir", "--auto", "--plan"}, {"--doctor", "--sandbox", "off", "--json"},
	} {
		opts, code, done := parseFlags(args, io.Discard, io.Discard)
		if done || code != 0 || !opts.Doctor || opts.RuntimeInfo {
			t.Errorf("%v: opts=%+v code=%d done=%v", args, opts, code, done)
		}
	}
	var help, stderr bytes.Buffer
	if _, code, done := parseFlags([]string{"--help"}, &help, &stderr); !done || code != 0 || stderr.Len() != 0 {
		t.Fatalf("--help: code=%d done=%v stderr=%q", code, done, stderr.String())
	}
	for _, want := range []string{"\n      --doctor\n          ", "exit 1 on any FAIL", "\n  /new /sessions /resume /theme /density /copy-mode /copy /compact /diff /cd /tasks /skills /clear /doctor /status /exit\n"} {
		if !strings.Contains(help.String(), want) {
			t.Errorf("help missing %q", want)
		}
	}
}

func slashDoctorReport(t *testing.T, out string) string {
	t.Helper()
	start := strings.Index(out, "[PASS] workspace:")
	if start < 0 {
		t.Fatalf("missing doctor report: %s", out)
	}
	report, _, _ := strings.Cut(ui.StripANSI(out[start:]), "lyon-business>")
	return strings.TrimSpace(report)
}

func TestDoctorSlashCommandAndHelp(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/doctor\r/help\r/exit\r")
	if code != 0 || !strings.HasPrefix(stderr, "Session ID:") {
		t.Fatalf("/doctor: %d %s", code, stderr)
	}
	checks := parseDoctorText(t, slashDoctorReport(t, out))
	if !slices.Equal(doctorIDs(checks), doctorCheckIDs) {
		t.Fatalf("/doctor check order %v", doctorIDs(checks))
	}
	if c := doctorByID(checks)["model_config"]; c.Status != doctorFail || !strings.Contains(c.Fix, "/connect") {
		t.Fatalf("interactive session without a model must FAIL model_config: %+v", c)
	}
	if !strings.Contains(out, "\n  /doctor ") {
		t.Fatalf("/help does not list /doctor:\n%s", out)
	}
	// The slash command is registered without argument handling and is not an alias of another one.
	names := map[string]bool{}
	for _, cmd := range (&app{lang: "en"}).slashCommands() {
		names[cmd.Name] = true
	}
	if !names["/doctor"] || normalizeCommandName("/doctor") != "/doctor" || normalizeCommandName("/Doctor") != "/doctor" {
		t.Fatal("/doctor must resolve to itself")
	}
}

func TestDoctorPermissionsAndWorkspaceStates(t *testing.T) {
	ws, cfg, _ := setupEnv(t, "en")
	check := func(args ...string) map[string]doctorCheck {
		_, checks, _ := doctorText(t, ws, args...)
		return doctorByID(checks)
	}
	if c := check()["permissions"]; c.Status != doctorPass || c.Summary != "read=allow write=ask shell=ask web=ask mcp=ask" {
		t.Fatalf("fresh permissions: %+v", c)
	}
	if c := check("--auto")["permissions"]; c.Status != doctorWarn || !strings.HasPrefix(c.Summary, "write, shell, web, mcp allowed without asking: ") || !strings.Contains(c.Fix, "--auto") {
		t.Fatalf("--auto: %+v", c)
	}
	if c := check("--plan")["permissions"]; c.Status != doctorPass || !strings.HasPrefix(c.Summary, "plan mode: ") || !strings.Contains(c.Summary, "write=deny") {
		t.Fatalf("--plan: %+v", c)
	}
	if c := check("--mode", "accept-edits")["permissions"]; c.Status != doctorWarn || !strings.HasPrefix(c.Summary, "write allowed without asking: ") {
		t.Fatalf("accept-edits: %+v", c)
	}
	writeConfigFile(t, filepath.Join(cfg, "lyon-business", "auto-approve"), "on\n")
	if c := check()["permissions"]; c.Status != doctorWarn || c.Fix != "/permissions global off" || !strings.HasPrefix(c.Summary, "global auto-approve on: ") {
		t.Fatalf("global auto-approve: %+v", c)
	}
	writeConfigFile(t, filepath.Join(cfg, "lyon-business", "auto-approve"), "off\n")
	if c := check()["permissions"]; c.Status != doctorPass {
		t.Fatalf("auto-approve off: %+v", c)
	}

	// An untrusted workspace with project extensions warns until it is trusted.
	doctorMust(t, os.MkdirAll(filepath.Join(ws, ".lyon-business"), 0o755))
	doctorMust(t, os.WriteFile(filepath.Join(ws, ".lyon-business", "hooks.json"), []byte("{}"), 0o644))
	if c := check()["workspace"]; c.Status != doctorWarn || !strings.Contains(c.Summary, "untrusted workspace: project hooks are disabled") || c.Fix != "/trust" {
		t.Fatalf("untrusted hooks: %+v", c)
	}
	doctorMust(t, permissions.TrustWorkspace(ws))
	if c := check()["workspace"]; c.Status != doctorPass || c.Summary != "directory accessible; trust: trusted" {
		t.Fatalf("trusted: %+v", c)
	}

	// The home directory as workspace is a WARN on every platform.
	doctorMust(t, os.RemoveAll(filepath.Join(ws, ".lyon-business")))
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if c := check("-C", home)["workspace"]; c.Status != doctorWarn || !strings.Contains(c.Summary, "home directory") || !strings.Contains(c.Fix, "lyon-business -C") {
		t.Fatalf("home workspace: %+v", c)
	}
	// A vanished workspace is a FAIL rather than a panic.
	gone := filepath.Join(t.TempDir(), "gone")
	if code, checks, _ := doctorText(t, gone); code != 1 || len(checks) != 6 || checks[0].Status != doctorFail {
		t.Fatalf("missing workspace returned %d %+v", code, checks)
	}
}
