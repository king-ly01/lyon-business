package tools

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/osport"
	"github.com/king-ly01/lyon-business/internal/sandbox"
)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var reservedEnv = regexp.MustCompile(`^(?:LYON_BUSINESS_|LYONEX_|LYON_|XDG_|GODEBUG|GOFLAGS|GOTOOLCHAIN|LD_|DYLD_|BASH|GIT_|SSH_|AWS_|AZURE_|GOOGLE_|BWRAP_|SANDBOX_|(?:HOME|USER|LOGNAME|SHELL|PATH|PWD|OLDPWD|TMPDIR|TEMP|TMP|ENV|IFS|CDPATH|SHELLOPTS|NODE_OPTIONS|PYTHONPATH|PYTHONHOME|RUBYOPT|PERL5OPT|SYSTEMROOT|WINDIR|COMSPEC|PATHEXT|USERPROFILE|USERNAME|APPDATA|LOCALAPPDATA)$)|TOKEN|SECRET|PASS(?:WORD|WD)?|AUTH|CREDENTIAL|KEY|COOKIE|BEARER`)

type profileSettings struct {
	env map[string]string
	tmp string
}

func expandShellValue(value, ws, home string) string {
	if value == "~" {
		value = home
	} else if strings.HasPrefix(value, "~/") || strings.HasPrefix(value, `~\`) {
		value = filepath.Join(home, value[2:])
	}
	return strings.ReplaceAll(value, "{workspace}", ws)
}

func (s *profileSettings) merge(env map[string]string, tmpDir, ws, home string) {
	for k, val := range env {
		upper := strings.ToUpper(k)
		if !envName.MatchString(k) || reservedEnv.MatchString(upper) || strings.IndexByte(val, 0) >= 0 {
			continue
		}
		if runtime.GOOS == "windows" {
			k = upper
		}
		s.env[k] = expandShellValue(val, ws, home)
	}
	if strings.TrimSpace(tmpDir) != "" {
		s.tmp = expandShellValue(tmpDir, ws, home)
	}
}

type tempKey struct{ workspace, session, base string }
type ownedTemp struct {
	path   string
	dir    *os.File
	forget func()
}

func (t ownedTemp) intact() bool {
	original, err := t.dir.Stat()
	if err != nil {
		return false
	}
	current, err := os.Lstat(t.path)
	return err == nil && current.IsDir() && os.SameFile(original, current)
}

func (tm *TaskManager) sessionTemp(key tempKey) (string, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if key.session == "" {
		key.session = tm.sessionID
	}
	if t, ok := tm.temps[key]; ok {
		if !t.intact() {
			return "", fmt.Errorf("session temporary directory replaced")
		}
		return t.path, nil
	}
	if err := os.MkdirAll(key.base, 0700); err != nil {
		return "", err
	}
	base, err := filepath.EvalSymlinks(key.base)
	if err != nil {
		return "", err
	}
	path, err := os.MkdirTemp(base, "lyon-business-session-*")
	if err != nil {
		return "", err
	}
	dir, err := os.Open(path)
	if err != nil {
		// Without a directory handle we cannot verify ownership for recursive removal.
		_ = os.Remove(path)
		return "", err
	}
	if tm.temps == nil {
		tm.temps = make(map[tempKey]ownedTemp)
	}
	t := ownedTemp{path: path, dir: dir}
	t.forget = trackSessionTemp(key, t)
	tm.temps[key] = t
	return path, nil
}

func (tm *TaskManager) cleanupTemps() {
	tm.shells.close()
	tm.mu.Lock()
	defer tm.mu.Unlock()
	for key, t := range tm.temps {
		owned := t.intact()
		_ = t.dir.Close()
		if owned {
			_ = os.RemoveAll(t.path)
		}
		if t.forget != nil {
			t.forget()
		}
		delete(tm.temps, key)
	}
}

func (tm *TaskManager) configureShell(cmd *exec.Cmd, session string, mode sandbox.Mode) error {
	ws, err := filepath.Abs(cmd.Dir)
	if err != nil {
		return err
	}
	settings := profileSettings{env: map[string]string{}}
	for _, entry := range cmd.Env {
		k, val, _ := strings.Cut(entry, "=")
		settings.env[k] = val
	}
	home := settings.env["HOME"]
	if profiles, err := config.LoadProfiles(); err == nil && profiles != nil {
		settings.merge(profiles.Env, profiles.TmpDir, ws, home)
		if active, ok := profiles.ActiveProfile(); ok {
			settings.merge(active.Env, active.TmpDir, ws, home)
		}
	}
	base := settings.tmp
	if base == "" || mode == sandbox.ModeReadOnly {
		base = os.TempDir()
		if mode == sandbox.ModeWorkspaceWrite && runtime.GOOS != "windows" {
			base = "/tmp"
		}
		if mode == sandbox.ModeWorkspaceWrite && sandbox.ActiveBackend() == "bwrap" {
			base = ws
		}
	}
	if !filepath.IsAbs(base) {
		base = filepath.Join(ws, base)
	}
	tmp, err := tm.sessionTemp(tempKey{ws, session, base})
	if err != nil {
		return fmt.Errorf("session temp: %w", err)
	}
	for _, k := range []string{"TMPDIR", "TEMP", "TMP"} {
		settings.env[k] = tmp
	}
	cmd.Env = osport.EnvList(settings.env)
	return nil
}
