package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/mcp"
)

func TestMCPDoctorAliases(t *testing.T) {
	mgr, _ := mcp.NewLazyManager(map[string]config.MCPServerConfig{
		"web":    {URL: "http://127.0.0.1:0/?key=secret"},
		"broken": {Command: "nonexistent-lyon-test-executable"},
	}, map[string]config.MCPServerConfig{"blocked": {Command: "echo"}}, false)
	defer mgr.Close()
	var b bytes.Buffer
	a := &app{mcp: mgr, stdout: &b, lang: "en"}
	for _, cmd := range []string{"/mcps doctor", "/mcp doctor"} {
		b.Reset()
		a.handleSlashCommand(cmd)
		for _, s := range []string{"MCP doctor (3)", "web: transport=http connected=false disabled=false tools=0", "TLS", "broken: transport=stdio connected=false", "PATH", "blocked: transport=stdio connected=false disabled=true", "trust"} {
			if !strings.Contains(b.String(), s) || strings.Contains(b.String(), "secret") {
				t.Fatalf("%s: expected %q, got %s", cmd, s, b.String())
			}
		}
	}
}
