package osport

import (
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// ShellEnvironment inherits only known non-secret settings, never the parent env wholesale.
func ShellEnvironment() map[string]string {
	env := make(map[string]string)
	for _, key := range strings.Fields("HOME USER LOGNAME LANG LC_ALL LC_CTYPE TERM TZ PATH SHELL XDG_CONFIG_HOME XDG_CACHE_HOME XDG_DATA_HOME NVM_DIR NVM_BIN VOLTA_HOME BUN_INSTALL PNPM_HOME NODE_PATH GOPATH GOROOT GOCACHE GOMODCACHE CARGO_HOME RUSTUP_HOME VIRTUAL_ENV JAVA_HOME VSCODE_CWD VSCODE_PID TERM_PROGRAM TERM_PROGRAM_VERSION SYSTEMROOT WINDIR SYSTEMDRIVE COMSPEC PATHEXT USERPROFILE USERNAME HOMEDRIVE HOMEPATH APPDATA LOCALAPPDATA PROGRAMFILES PROGRAMFILES(X86) TEMP TMP TMPDIR") {
		if value := os.Getenv(key); value != "" {
			env[key] = value
		}
	}
	home, _ := os.UserHomeDir()
	if home == "" || env["USER"] == "" {
		if u, err := user.Current(); err == nil {
			if home == "" {
				home = u.HomeDir
			}
			if env["USER"] == "" {
				env["USER"] = u.Username
			}
		}
	}
	if env["HOME"] == "" {
		env["HOME"] = home
	}
	if env["USER"] == "" {
		env["USER"] = env["USERNAME"]
		if env["USER"] == "" {
			env["USER"] = env["LOGNAME"]
		}
		if env["USER"] == "" {
			env["USER"] = filepath.Base(home)
		}
	}
	if env["LANG"] == "" {
		env["LANG"] = "C.UTF-8"
	}
	var paths []string
	seen := map[string]bool{}
	add := func(path string) {
		if filepath.IsAbs(path) && !seen[path] {
			paths = append(paths, path)
			seen[path] = true
		}
	}
	for _, p := range filepath.SplitList(env["PATH"]) {
		add(p)
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{"/usr/local/bin", "/usr/bin", "/bin", "/usr/local/sbin", "/usr/sbin", "/sbin", "/opt/homebrew/bin", "/usr/local/go/bin", "/snap/bin", "/Applications/Visual Studio Code.app/Contents/Resources/app/bin"} {
			add(p)
		}
	}
	for _, dir := range []string{"bin", ".local/bin", ".local/share/fnm", ".node/bin", ".npm/bin", ".volta/bin", ".bun/bin", ".cargo/bin", "go/bin", ".npm-global/bin", ".local/share/pnpm", ".vscode/bin", ".vscode-server/bin", ".vscode-server-insiders/bin", "AppData/Local/Programs/Microsoft VS Code/bin"} {
		add(filepath.Join(home, dir))
	}
	for _, key := range []string{"VOLTA_HOME", "BUN_INSTALL", "NVM_DIR"} {
		if env[key] == "" {
			dir := filepath.Join(home, map[string]string{"VOLTA_HOME": ".volta", "BUN_INSTALL": ".bun", "NVM_DIR": ".nvm"}[key])
			if info, err := os.Stat(dir); err == nil && info.IsDir() {
				env[key] = dir
			}
		}
		if key != "NVM_DIR" {
			add(filepath.Join(env[key], "bin"))
		}
	}
	add(env["NVM_BIN"])
	add(env["PNPM_HOME"])
	for _, dir := range []string{filepath.Join(env["NVM_DIR"], "versions", "node"), filepath.Join(home, ".vscode-server", "bin"), filepath.Join(home, ".vscode-server", "cli", "servers")} {
		if !filepath.IsAbs(dir) {
			continue
		}
		entries, _ := os.ReadDir(dir)
		for i := len(entries) - 1; i >= 0; i-- {
			if !entries[i].IsDir() {
				continue
			}
			suffix := "bin"
			if filepath.Base(dir) == "bin" {
				suffix = "bin/remote-cli"
			} else if filepath.Base(dir) == "servers" {
				suffix = "server/bin/remote-cli"
			}
			p := filepath.Join(dir, entries[i].Name(), suffix)
			if info, e := os.Stat(p); e == nil && info.IsDir() {
				add(p)
			}
		}
	}
	env["PATH"] = strings.Join(paths, string(os.PathListSeparator))
	return env
}

func EnvList(env map[string]string) []string {
	list := make([]string, 0, len(env))
	for k, v := range env {
		list = append(list, k+"="+v)
	}
	sort.Strings(list)
	return list
}
