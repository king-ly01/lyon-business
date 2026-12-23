package model

import "testing"

func TestZeroRegression(t *testing.T) {
	t.Run("protocols", TestProtocolMatrix)
	t.Run("B03/mid-turn", TestProtocolMatrixMidTurnSystemIsNeverElevated)
	t.Run("B07/replay", TestProtocolMatrixSwitchStripsForeignReplay)
	t.Run("labels", TestMatrixCoversEveryLabel)
}
