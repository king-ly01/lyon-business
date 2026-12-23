package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// TestRuntimeInfoReportsCanonicalShellNetworkPolicy proves --runtime-info reports
// LYON_SHELL_NETWORK as one of four canonical words and never the raw value, whatever
// the platform can enforce, without starting a session or contacting a provider.
func TestRuntimeInfoReportsCanonicalShellNetworkPolicy(t *testing.T) {
	ws, data, _ := setupEnv(t, "en")
	for _, tc := range []struct{ raw, want string }{
		{"", "default"},
		{"deny", "deny"}, {" DENY ", "deny"},
		{"allow", "allow"}, {"Allow", "allow"},
		{"bogus", "invalid"}, {"deny all", "invalid"}, {"off", "invalid"},
		{"https://example.invalid/secret", "invalid"},
	} {
		t.Setenv("LYON_SHELL_NETWORK", tc.raw)
		code, out, stderr := runHeadlessCLI(t, []string{"--runtime-info", "--json", "-C", ws})
		var info struct {
			ShellNetworkPolicy string `json:"shell_network_policy"`
		}
		if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &info) != nil {
			t.Fatalf("LYON_SHELL_NETWORK=%q: %d %s %s", tc.raw, code, out, stderr)
		}
		if info.ShellNetworkPolicy != tc.want {
			t.Fatalf("LYON_SHELL_NETWORK=%q: shell_network_policy = %q, want %q (%s)", tc.raw, info.ShellNetworkPolicy, tc.want, out)
		}
		if raw := strings.TrimSpace(tc.raw); tc.want == "invalid" && strings.Contains(out, raw) {
			t.Fatalf("LYON_SHELL_NETWORK=%q: runtime info leaked the raw value: %s", tc.raw, out)
		}
	}
	if _, err := os.Stat(data + "/lyon-business/sessions"); !os.IsNotExist(err) {
		t.Fatal("runtime-info opened session store")
	}
}
