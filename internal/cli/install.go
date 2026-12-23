package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/king-ly01/lyon-business/internal/config"
)

// installSelf copies the running executable into dir (default: the user
// bin directory) with mode 0755 and makes sure dir is on PATH. It never
// removes or overwrites a different file: a byte-identical target is a
// no-op, a differing one is replaced only when it is itself a previous
// lyon-business copy (same name), which is the common self-update case.
func installSelf(execPath, dir string, stdout, stderr io.Writer) (int, bool) {
	if strings.TrimSpace(dir) == "" {
		d, err := defaultInstallDir()
		if err != nil {
			fmt.Fprintln(stderr, err.Error())
			return 1, true
		}
		dir = d
	}
	dir = os.ExpandEnv(dir)
	abs, err := filepath.Abs(dir)
	if err != nil || abs == "" {
		fmt.Fprintf(stderr, "invalid install directory %q\n", dir)
		return 2, true
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		fmt.Fprintf(stderr, "cannot create %s: %v\n", abs, err)
		return 1, true
	}
	target := filepath.Join(abs, exeName())
	if same, _ := sameFile(execPath, target); same {
		_ = os.Chmod(target, 0o755)
	} else if err := copyExecutable(execPath, target); err != nil {
		fmt.Fprintf(stderr, "cannot install to %s: %v\n", target, err)
		return 1, true
	}
	onPath, err := dirOnPath(abs)
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1, true
	}
	if !onPath {
		if err := addDirToPath(abs); err != nil {
			fmt.Fprintf(stderr, "installed to %s but could not update PATH: %v\n", target, err)
			return 1, true
		}
	}
	fmt.Fprintf(stdout, "Installed lyon-business %s to %s\n", Version, target)
	if !onPath {
		fmt.Fprintln(stdout, bilingual("已加入 PATH，请重新打开终端使 PATH 生效", "Added to PATH; open a new terminal for the change to take effect"))
	} else {
		fmt.Fprintln(stdout, bilingual("PATH 已包含该目录", "PATH already contains this directory"))
	}
	return 0, true
}

func exeName() string {
	if runtime.GOOS == "windows" {
		return "lyon-business.exe"
	}
	return "lyon-business"
}

func sameFile(src, dst string) (bool, error) {
	a, err := os.Stat(src)
	if err != nil {
		return false, err
	}
	b, err := os.Stat(dst)
	if err != nil {
		return false, err
	}
	if a.Size() != b.Size() {
		return false, nil
	}
	fa, err := os.Open(src)
	if err != nil {
		return false, err
	}
	defer fa.Close()
	fb, err := os.Open(dst)
	if err != nil {
		return false, err
	}
	defer fb.Close()
	const chunk = 1 << 20
	bufa := make([]byte, chunk)
	bufb := make([]byte, chunk)
	for {
		na, ea := io.ReadFull(fa, bufa)
		nb, eb := io.ReadFull(fb, bufb)
		if na != nb || string(bufa[:na]) != string(bufb[:nb]) {
			return false, nil
		}
		if errors.Is(ea, io.EOF) || errors.Is(eb, io.EOF) || (errors.Is(ea, io.ErrUnexpectedEOF) && errors.Is(eb, io.ErrUnexpectedEOF)) {
			return true, nil
		}
	}
}

func copyExecutable(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Split(dst))
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, dst)
}

func bilingual(zh, en string) string {
	if strings.HasPrefix(config.StartupLanguage(), "zh") {
		return zh
	}
	return en
}
