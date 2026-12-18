//go:build windows

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"unsafe"

	"github.com/king-ly01/lyonex/internal/osport"
)

const (
	tokenQuery          = 0x0008
	tokenDuplicate      = 0x0002
	tokenAssignPrimary  = 0x0001
	tokenAdjustDefault  = 0x0080
	disableMaxPrivilege = 0x1
)

var (
	modAdvapi32               = syscall.NewLazyDLL("advapi32.dll")
	procOpenProcessToken      = modAdvapi32.NewProc("OpenProcessToken")
	procCreateRestrictedToken = modAdvapi32.NewProc("CreateRestrictedToken")
)

func createRestrictedPrimaryToken() (syscall.Token, error) {
	curProc, err := syscall.GetCurrentProcess()
	if err != nil {
		return 0, err
	}
	var token syscall.Token
	r1, _, e1 := procOpenProcessToken.Call(
		uintptr(curProc),
		uintptr(tokenQuery|tokenDuplicate|tokenAssignPrimary|tokenAdjustDefault),
		uintptr(unsafe.Pointer(&token)),
	)
	if r1 == 0 {
		return 0, fmt.Errorf("OpenProcessToken failed: %w", e1)
	}
	defer syscall.CloseHandle(syscall.Handle(token))

	var restricted syscall.Token
	r2, _, e2 := procCreateRestrictedToken.Call(
		uintptr(token),
		uintptr(disableMaxPrivilege),
		0, 0,
		0, 0,
		0, 0,
		uintptr(unsafe.Pointer(&restricted)),
	)
	if r2 == 0 {
		return 0, fmt.Errorf("CreateRestrictedToken failed: %w", e2)
	}
	return restricted, nil
}

func DetectABI() (int, error) {
	tok, err := createRestrictedPrimaryToken()
	if err != nil {
		return 0, err
	}
	_ = syscall.CloseHandle(syscall.Handle(tok))
	return 1, nil
}

func Supported() bool {
	_, err := DetectABI()
	return err == nil
}

func BuildShellCommand(mode Mode, workspace, command string) (*exec.Cmd, error) {
	mode, err := ParseMode(string(mode))
	if err != nil {
		return nil, err
	}
	if err := EnsureSupported(mode); err != nil {
		return nil, err
	}
	cmd := osport.Shell(command)
	cmd.Dir = workspace
	osport.Group(cmd)
	if mode != ModeOff {
		if !filepath.IsAbs(workspace) {
			return nil, errors.New("absolute workspace required")
		}
		tok, err := createRestrictedPrimaryToken()
		if err != nil {
			return nil, fmt.Errorf("windows restricted token unavailable (fail-closed): %w", err)
		}
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.Token = tok
		cmd.Env = append(os.Environ(),
			"LYONEX_SANDBOX_BACKEND=windows-restricted-token",
			"LYONEX_SANDBOX_POLICY="+string(mode),
			"LYONEX_SANDBOX_ROOT="+workspace,
		)
	}
	return cmd, nil
}
