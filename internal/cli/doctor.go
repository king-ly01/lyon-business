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
	"github.com/king-ly01/lyon-business/internal/hooks"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
)

// Doctor statuses. PASS needs nothing, WARN works but carries a risk worth
// knowing, FAIL is a state a user would hit. Every non-PASS row carries one
// actionable one-line fix; the doctor itself never changes anything.
const (
	doctorPass = "PASS"
	doctorWarn = "WARN"
	doctorFail = "FAIL"
)

// doctorCheck is one typed, ordered row of the doctor report. Fix is always
// present in JSON (empty for PASS) so scripts see one stable shape.
type doctorCheck struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Summary string `json:"summary"`
	Fix     string `json:"fix"`
}

// doctorCheckIDs is the order every report keeps, in text and JSON.
var doctorCheckIDs = []string{"workspace", "sandbox", "permissions", "audit_storage", "model_config", "desktop_env"}

// doctorInput is everything the checks read. configured is a boolean, never a
// key: no check prints a profile, endpoint, environment value or real path.
type doctorInput struct {
	workspace  string
	perms      *permissions.Manager
	configured bool
	// configErr is the model selection's own fixed-text failure, if any.
	configErr error
}

// runDoctor evaluates every check in order. It is read-only: nothing is
// created, chmodded, chowned, written or sent over the network.
func runDoctor(in doctorInput) []doctorCheck {
	return []doctorCheck{
		doctorWorkspace(in.workspace, in.perms),
		doctorSandbox(in.workspace, in.perms),
		doctorPermissions(in.perms),
		doctorAuditStorage(),
		doctorModelConfig(in.configured, in.configErr),
		doctorDesktopEnv(),
	}
}

// doctorFailed reports whether any check is a FAIL; --doctor exits 1 then.
func doctorFailed(checks []doctorCheck) bool {
	for _, c := range checks {
		if c.Status == doctorFail {
			return true
		}
	}
	return false
}

// writeDoctorText renders "[PASS|WARN|FAIL] <id>: <summary>" and, for every
// non-PASS row, the next line "  fix: <one-line fix>".
func writeDoctorText(w io.Writer, checks []doctorCheck) error {
	for _, c := range checks {
		if _, err := fmt.Fprintf(w, "[%s] %s: %s\n", c.Status, c.ID, c.Summary); err != nil {
			return err
		}
		if c.Status == doctorPass {
			continue
		}
		if _, err := fmt.Fprintf(w, "  fix: %s\n", c.Fix); err != nil {
			return err
		}
	}
	return nil
}

func doctorNoPerms(id string) doctorCheck {
	return doctorCheck{ID: id, Status: doctorFail, Summary: "permission manager unavailable", Fix: "re-run lyon-business in the workspace"}
}

// cmdDoctor prints the same ordered checks as --doctor against the live
// session, so it reflects /mode, /permissions, /models and /connect changes.
func (a *app) cmdDoctor() error {
	return writeDoctorText(a.stdout, runDoctor(doctorInput{workspace: a.workspace, perms: a.perms, configured: a.client != nil}))
}

func doctorWorkspace(workspace string, perms *permissions.Manager) doctorCheck {
	c := doctorCheck{ID: "workspace"}
	info, err := os.Stat(workspace)
	if err != nil || !info.IsDir() {
		c.Status, c.Summary, c.Fix = doctorFail, "workspace is not an accessible directory", "lyon-business -C <project directory>"
		return c
	}
	if home, herr := os.UserHomeDir(); herr == nil {
		if h, err := os.Stat(home); err == nil && os.SameFile(h, info) {
			c.Status, c.Summary, c.Fix = doctorWarn,
				"workspace is the home directory, so workspace-write covers every file you own",
				"lyon-business -C <project directory>"
			return c
		}
	}
	if perms == nil {
		return doctorNoPerms(c.ID)
	}
	if !perms.IsTrusted() {
		hasHooks, hasMCP := hooks.HasProjectFile(workspace), config.HasProjectMCPConfig(workspace)
		if hasHooks || hasMCP {
			c.Status, c.Summary, c.Fix = doctorWarn,
				"untrusted workspace: project "+untrustedExtensionKind(hasHooks, hasMCP)+" are disabled",
				"/trust"
			return c
		}
	}
	trust := "untrusted"
	if perms.IsTrusted() {
		trust = "trusted"
	}
	c.Status, c.Summary = doctorPass, "directory accessible; trust: "+trust
	return c
}

func untrustedExtensionKind(hasHooks, hasMCP bool) string {
	switch {
	case hasHooks && hasMCP:
		return "hooks and MCP servers"
	case hasHooks:
		return "hooks"
	default:
		return "MCP servers"
	}
}

func doctorSandbox(workspace string, perms *permissions.Manager) doctorCheck {
	c := doctorCheck{ID: "sandbox"}
	if perms == nil {
		return doctorNoPerms(c.ID)
	}
	network := shellNetworkPolicy(os.Getenv(sandbox.NetworkEnv))
	if network == "invalid" {
		c.Status, c.Summary, c.Fix = doctorFail,
			"LYON_SHELL_NETWORK is neither allow nor deny, so every shell launch is refused",
			"unset LYON_SHELL_NETWORK or set LYON_SHELL_NETWORK=allow"
		return c
	}
	policy := perms.EffectiveSandbox()
	if policy == sandbox.ModeOff {
		c.Status, c.Summary, c.Fix = doctorWarn,
			"sandbox off: shell commands run without filesystem confinement",
			"drop --sandbox off (or set sandbox=workspace-write) to confine writes to the workspace"
		return c
	}
	if _, err := sandbox.BuildShellCommand(policy, workspace, "true"); err != nil {
		if network == "deny" {
			c.Status, c.Summary, c.Fix = doctorFail,
				"LYON_SHELL_NETWORK=deny cannot be enforced on this host, so every shell launch is refused",
				"set LYON_SHELL_NETWORK=allow or unset it"
			return c
		}
		c.Status, c.Summary, c.Fix = doctorFail,
			fmt.Sprintf("%s requested, but no sandbox backend can enforce it on this host; shell commands are refused", policy),
			doctorBackendFix()
		return c
	}
	c.Status, c.Summary = doctorPass, fmt.Sprintf("%s enforced by %s", policy, sandbox.ActiveBackend())
	return c
}

func doctorBackendFix() string {
	switch runtime.GOOS {
	case "linux":
		return "install bubblewrap, or re-run with --sandbox off"
	case "windows":
		return "re-run with --sandbox off (Windows has no directory isolation backend)"
	default:
		return "re-run with --sandbox off"
	}
}

func doctorPermissions(perms *permissions.Manager) doctorCheck {
	c := doctorCheck{ID: "permissions"}
	if perms == nil {
		return doctorNoPerms(c.ID)
	}
	rules := perms.EffectiveSummary()
	parts := make([]string, 0, len(permissions.AllCapabilities))
	for _, cap := range permissions.AllCapabilities {
		parts = append(parts, fmt.Sprintf("%s=%s", cap, rules[cap]))
	}
	summary := strings.Join(parts, " ")
	var relaxed []string
	for _, cap := range []permissions.Capability{permissions.CapWrite, permissions.CapShell, permissions.CapWeb, permissions.CapMCP} {
		if rules[cap] == permissions.Allow {
			relaxed = append(relaxed, string(cap))
		}
	}
	switch {
	case perms.GlobalAutoApprove():
		c.Status, c.Fix = doctorWarn, "/permissions global off"
		c.Summary = "global auto-approve on: " + summary
	case len(relaxed) > 0:
		c.Status, c.Fix = doctorWarn, "review /permissions and drop --auto or --allow-* flags"
		c.Summary = strings.Join(relaxed, ", ") + " allowed without asking: " + summary
	default:
		c.Status, c.Summary = doctorPass, summary
		if perms.EffectiveMode() == permissions.ModePlan {
			c.Summary = "plan mode: " + summary
		}
	}
	return c
}

// doctorStorageDir is one private directory the store or detached runs create.
// path is what gets inspected; expr is the shell expression of the same
// directory, so a fix line stays actionable without printing the real path.
type doctorStorageDir struct {
	name, path, expr string
}

// auditStorageDirs lists <data>/sessions/execution-audit and <data>/runs, the
// directories the store and detached runs refuse to use unless they are 0700
// and owned by the current user.
func auditStorageDirs() ([]doctorStorageDir, error) {
	dataDir, err := config.DataDir()
	if err != nil {
		return nil, err
	}
	dataExpr := dataDirExpr()
	return []doctorStorageDir{
		{name: "execution-audit", path: filepath.Join(dataDir, "sessions", "execution-audit"), expr: dataExpr + "/sessions/execution-audit"},
		{name: "runs", path: filepath.Join(dataDir, "runs"), expr: dataExpr + "/runs"},
	}, nil
}

// dataDirExpr is the shell expression of config.DataDir without its value.
func dataDirExpr() string {
	if strings.TrimSpace(os.Getenv("XDG_DATA_HOME")) != "" {
		if runtime.GOOS == "windows" {
			return `%XDG_DATA_HOME%\lyon-business`
		}
		return `$XDG_DATA_HOME/lyon-business`
	}
	if runtime.GOOS == "windows" {
		return `%USERPROFILE%\.local\share\lyon-business`
	}
	return `$HOME/.local/share/lyon-business`
}

// doctorQuote wraps a shell expression in double quotes so the variable
// inside still expands.
func doctorQuote(expr string) string { return `"` + expr + `"` }

// doctorAuditStorage inspects the audit and run directories only when they
// exist. Anything other than a plain directory that is 0700 (or a DACL limited
// to the current user on Windows) and owned by the current user is a FAIL;
// the directory is never repaired here.
func doctorAuditStorage() doctorCheck {
	c := doctorCheck{ID: "audit_storage"}
	dirs, err := auditStorageDirs()
	if err != nil {
		c.Status, c.Summary, c.Fix = doctorFail, "cannot locate the data directory for audit storage", "set HOME or XDG_DATA_HOME"
		return c
	}
	var ok, problems, fixes []string
	for _, dir := range dirs {
		info, err := os.Lstat(dir.path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			problems = append(problems, dir.name+" cannot be inspected")
			fixes = append(fixes, fmt.Sprintf("mv %s %s.bak", doctorQuote(dir.expr), doctorQuote(dir.expr)))
			continue
		}
		if problem, fix := privateDirProblem(dir.path, info, dir.expr); problem != "" {
			problems = append(problems, dir.name+" "+problem)
			fixes = append(fixes, fix)
			continue
		}
		ok = append(ok, dir.name+" "+privateDirLabel(info))
	}
	if len(problems) > 0 {
		c.Status = doctorFail
		c.Summary = strings.Join(problems, "; ") + ": audit records could be read or replaced by another user"
		c.Fix = strings.Join(fixes, " && ")
		return c
	}
	if len(ok) == 0 {
		c.Status, c.Summary = doctorPass, "no audit or run storage yet; both are "+privateDirCreatedLabel+" on first use"
		return c
	}
	c.Status, c.Summary = doctorPass, strings.Join(ok, ", ")+", owned by the current user"
	return c
}

func doctorModelConfig(configured bool, configErr error) doctorCheck {
	c := doctorCheck{ID: "model_config"}
	if configured {
		c.Status, c.Summary = doctorPass, "configured: true; a profile and credential are available"
		return c
	}
	if configErr != nil {
		c.Status, c.Summary, c.Fix = doctorFail,
			"configured: false; "+configErr.Error(),
			"run /connect, or correct the selected profile or --api value"
		return c
	}
	c.Status, c.Summary, c.Fix = doctorFail,
		"configured: false; no usable profile or credential",
		"run /connect, or set LYON_BUSINESS_BASE_URL and LYON_BUSINESS_MODEL (plus LYON_BUSINESS_API_KEY when the endpoint needs one)"
	return c
}

// headlessDesktop reports a Linux host without a graphical session: GUI
// commands and desktop automation have no display to attach to.
func headlessDesktop() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	return strings.TrimSpace(os.Getenv("DISPLAY")) == "" && strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) == ""
}

func doctorDesktopEnv() doctorCheck {
	c := doctorCheck{ID: "desktop_env"}
	if headlessDesktop() {
		c.Status, c.Summary, c.Fix = doctorWarn,
			"headless: no graphical desktop (DISPLAY and WAYLAND_DISPLAY are unset); desktop automation and GUI commands are unavailable",
			"run inside a desktop session or point DISPLAY at a reachable X server"
		return c
	}
	c.Status, c.Summary = doctorPass, "graphical desktop session available"
	return c
}
