package permissions

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadPolicyFileStripsUTF8BOM(t *testing.T) {
	p := filepath.Join(t.TempDir(), "permissions.json")
	raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"mode":"auto","sandbox":"off","read":"allow"}`)...)
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	pf, err := loadPolicyFile(p)
	if err != nil {
		t.Fatalf("BOM JSON failed: %v", err)
	}
	if pf.Mode != ModeAuto || pf.Sandbox != "off" {
		t.Fatalf("unexpected policy: %+v", pf)
	}
}

func TestZeroRegression(t *testing.T) {
	t.Run("B11/AutoSafe", TestAutoSafe)
	t.Run("B12/deny", TestGlobalDenyBeatsSessionAndCLIAllow)
	t.Run("B12/reload", TestGlobalDenyHoldsForTrustedProjectAndReloadWorkspace)
	t.Run("Windows/UTF8BOM", TestReadPolicyFileStripsUTF8BOM)
}
