package permissions

import "testing"

func TestZeroRegression(t *testing.T) {
	t.Run("B11/AutoSafe", TestAutoSafe)
	t.Run("B12/deny", TestGlobalDenyBeatsSessionAndCLIAllow)
	t.Run("B12/reload", TestGlobalDenyHoldsForTrustedProjectAndReloadWorkspace)
}
