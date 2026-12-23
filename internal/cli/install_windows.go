//go:build windows

package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows/registry"
)

func defaultInstallDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("cannot locate the user home directory for install")
	}
	return filepath.Join(home, ".lyon-business", "bin"), nil
}

// dirOnPath reports whether dir is listed in the persistent user PATH.
func dirOnPath(dir string) (bool, error) {
	cur, err := userPath()
	if err != nil {
		return false, fmt.Errorf("cannot read HKCU\\Environment\\Path: %w", err)
	}
	return pathContains(cur, dir), nil
}

func userPath() (string, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Environment`, registry.QUERY_VALUE)
	if err != nil {
		if !errors.Is(err, registry.ErrNotExist) && err != syscall.ERROR_FILE_NOT_FOUND {
			return "", err
		}
		return "", nil
	}
	defer k.Close()
	v, _, err := k.GetStringValue("Path")
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) || err == syscall.ERROR_FILE_NOT_FOUND {
			return "", nil
		}
		return "", err
	}
	return v, nil
}

func pathContains(path, dir string) bool {
	want := strings.ToLower(filepath.Clean(dir))
	for _, p := range strings.Split(path, ";") {
		if strings.ToLower(filepath.Clean(strings.TrimSpace(p))) == want {
			return true
		}
	}
	return false
}

// addDirToPath appends dir to HKCU\Environment\Path (keeping REG_EXPAND_SZ
// when the value already was expandable, REG_SZ otherwise) without
// duplicating it, then broadcasts WM_SETTINGCHANGE so Explorer and new
// terminals pick it up. Running it twice yields the same value.
func addDirToPath(dir string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Environment`, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	cur, typ, err := k.GetStringValue("Path")
	if err != nil {
		if !errors.Is(err, registry.ErrNotExist) && err != syscall.ERROR_FILE_NOT_FOUND {
			return err
		}
		cur, typ = "", registry.SZ
	}
	if pathContains(cur, dir) {
		return nil
	}
	next := cur
	if next != "" && !strings.HasSuffix(next, ";") {
		next += ";"
	}
	next += dir
	if typ == registry.EXPAND_SZ {
		err = k.SetExpandStringValue("Path", next)
	} else {
		err = k.SetStringValue("Path", next)
	}
	if err != nil {
		return err
	}
	broadcastSettingChange()
	return nil
}

func broadcastSettingChange() {
	env, err := syscall.UTF16PtrFromString("Environment")
	if err != nil {
		return
	}
	_, _, _ = syscall.NewLazyDLL("user32.dll").NewProc("SendMessageTimeoutW").Call(
		0xFFFFFFFF, // HWND_BROADCAST
		0x001A,     // WM_SETTINGCHANGE
		0,
		uintptr(unsafe.Pointer(env)),
		0x0002, // SMTO_ABORTIFHUNG
		3000,
		0,
	)
}
