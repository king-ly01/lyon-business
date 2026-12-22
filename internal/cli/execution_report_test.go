package cli

import (
	"encoding/json"
	"os"
	"testing"
)

func TestExecutionReport(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	t.Setenv("HOME", ws)
	t.Setenv("USERPROFILE", ws)
	code, out, stderr := runHeadlessCLI(t, []string{"--runtime-info", "--json", "--allow-read", "-C", ws})
	var r struct {
		Report struct {
			Home      bool           `json:"workspace_is_home"`
			Process   map[string]any `json:"process"`
			Preflight string         `json:"shell_preflight"`
		} `json:"execution_report"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &r) != nil || !r.Report.Home || r.Report.Preflight == "" {
		t.Fatal(code, out, stderr)
	}
	p := r.Report.Process
	if _, ok := p["parent_no_new_privs"]; !ok || p["uid"] != float64(os.Getuid()) || p["euid"] != float64(os.Geteuid()) || p["root"] != (os.Geteuid() == 0) {
		t.Fatal(out)
	}
}
