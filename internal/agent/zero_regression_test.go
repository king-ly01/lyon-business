package agent

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
)

// CLI checks B17 and B30 live with the unexported slash/attach handlers.
// Run TestZeroRegression across packages to include those and the wire matrix.
func TestZeroRegression(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"B01/WAL", TestWALCrashRecoveryFollowedByRunTurn},
		{"B01/orphan", TestRunTurnPairsOrphanedMidHistoryCallsBeforeRequest},
		{"B03/responses", responsesMidTurnSummary},
		{"B04/128KiB", TestSummaryTranscriptBudget},
		{"B04/fallback", TestMidTurnCompactBytesHTTP500},
		{"B05/eight-tools", TestPruneStaleToolOutputsIfLargeHoldsPrefixForEightToolSteps},
		{"B05/four-images", TestInspectedImagesCapCountsPicturesNotMessages},
		{"B06/new-session", TestWorkspaceNotesFilterExistingDataAndPrompt},
		{"B07/cancel-and-resume", TestRunTurnContextCancellation},
		{"B11/AutoSafe", TestAutoSafeHardBlock},
		{"B12/once", TestPermissionsOnceCoversAnyToolCall},
	} {
		t.Run(tc.name, tc.run)
	}
}

func responsesMidTurnSummary(t *testing.T) {
	isolateAgentTest(t)
	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n")
	})
	c := fs.client()
	c.API = "responses"
	e := &Engine{Workspace: t.TempDir(), Model: "mock", Client: c, Messages: []model.Message{
		{Role: "user", Content: "before"},
		{Role: "assistant", Content: "[cancelled]", LyonInterruption: "cancelled"},
		{Role: "system", Content: "MID_TURN_SUMMARY"},
	}}
	if _, err := e.RunTurn(t.Context(), "after", Hooks{}); err != nil {
		t.Fatal(err)
	}
	body := fs.requestBody(0)
	var req struct {
		Instructions string
		Input        []struct {
			Role    string
			Content json.RawMessage
		}
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatal(err)
	}
	if len(req.Input) != 4 || strings.Contains(req.Instructions, "MID_TURN_SUMMARY") || strings.Contains(string(body), "lyon_interruption") {
		t.Fatalf("unexpected request: %s", body)
	}
	for i, item := range req.Input {
		if item.Role != []string{"user", "assistant", "developer", "user"}[i] {
			t.Fatalf("unexpected input[%d] role %q", i, item.Role)
		}
		if !strings.Contains(string(item.Content), []string{"before", "[cancelled]", "MID_TURN_SUMMARY", "after"}[i]) {
			t.Fatalf("unexpected input[%d]: %s", i, item.Content)
		}
	}
}
