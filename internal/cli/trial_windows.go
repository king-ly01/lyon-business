package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/ui"
)

func (a *app) sandboxTrial(command string) error {
	if command == "" || strings.IndexFunc(command, unicode.IsControl) >= 0 || len(command) > 4096 || a.toolDisplay(command) != command {
		return errors.New("expected a visible single-line command")
	}
	check := func() error {
		if !a.localWorkflowTerminal() {
			return errors.New("requires the local interactive host terminal")
		}
		if _, err := sandbox.NetworkFromEnv(); err != nil {
			return err
		}
		if err := a.perms.CheckSnapshotReads(); err != nil {
			return err
		}
		d, _, err := a.perms.EvaluateCommand("shell", command)
		if err != nil {
			return err
		}
		if d == permissions.Deny || a.perms.EffectiveRule(permissions.CapRead) == permissions.Deny || a.perms.EffectiveSandbox() == sandbox.ModeReadOnly {
			return errors.New("sandbox trial denied by policy")
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	detail := fmt.Sprintf("Windows AppContainer trial: copy %q except repository metadata and common credential files, run once, discard changes. Command: %q", a.workspace, command)
	choice, err := a.term.SelectLocalApproval(context.Background(), "shell", permissions.CapShell, detail, a.lang, ui.OnceOnly)
	if err != nil {
		return err
	}
	if choice != 0 {
		return errors.New("sandbox trial cancelled")
	}
	if err := check(); err != nil {
		return err
	}
	code, output, err := sandbox.RunTrial(a.workspace, command, check)
	if output != "" {
		fmt.Fprintf(a.stdout, "%q\n", a.toolDisplay(output))
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "AppContainer trial exit=%d\n", code)
	return nil
}
