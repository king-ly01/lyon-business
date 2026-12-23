package agent

import (
	"errors"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestGlobalAutoUnsandboxedNetworkDeny(t *testing.T) {
	defer sandbox.SetSeccompProbeForTest(func() error { return errors.New("missing seccomp") })()
	defer sandbox.SetDetectABIFuncForTest(func() (int, error) { return 0, errors.New("unavailable") })()
	e := shellOnceEngine(t, permissions.CLIOverrides{})
	if err := e.Perms.SetGlobalAutoApprove(true); err != nil {
		t.Fatal(err)
	}
	t.Setenv(sandbox.NetworkEnv, "deny")
	ctx := WithLocalTurn(t.Context(), func() bool { return true })
	out := shellArgsCall(t, ctx, e, &tools.ShellTool{}, escalationArgs)
	if out.Status != ToolBlocked || !strings.Contains(out.Output, "missing seccomp") {
		t.Fatal("network policy bypassed", out)
	}
}
