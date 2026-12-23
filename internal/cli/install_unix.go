//go:build !windows

package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

func defaultInstallDir() (string, error) {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "bin"), nil
	}
	return "", errors.New("cannot locate the user home directory for install; pass --dir <path>")
}

func dirOnPath(dir string) (bool, error) {
	want := filepath.Clean(dir)
	for _, p := range strings.Split(os.Getenv("PATH"), string(os.PathListSeparator)) {
		if p == "" {
			continue
		}
		if filepath.Clean(p) == want {
			return true, nil
		}
	}
	return false, nil
}

// addDirToPath appends an export line to the first existing shell rc file
// in ~/.bashrc, ~/.zshrc (~/.zshenv is not used to avoid duplicating on
// every interactive shell) or ~/.profile. The line is marker-tagged so a
// second run does not add a duplicate. The current process PATH is also
// updated so the caller's shell inherits nothing surprising.
func addDirToPath(dir string) error {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return errors.New("cannot locate the user home directory; add it to PATH manually: " + dir)
	}
	marker := `# lyon-business PATH`
	line := marker + "\nexport PATH=\"" + dir + ":$PATH\""
	for _, name := range []string{".bashrc", ".zshrc", ".profile"} {
		rc := filepath.Join(home, name)
		data, err := os.ReadFile(rc)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if strings.Contains(string(data), marker) {
			return nil
		}
		f, err := os.OpenFile(rc, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		_, werr := f.WriteString("\n" + line + "\n")
		cerr := f.Close()
		if werr != nil {
			return werr
		}
		if cerr != nil {
			return cerr
		}
		return nil
	}
	rc := filepath.Join(home, ".profile")
	return os.WriteFile(rc, []byte(line+"\n"), 0o644)
}
