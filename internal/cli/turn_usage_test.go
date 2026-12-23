package cli

import (
	"encoding/json"
	"github.com/king-ly01/lyon-business/internal/model"
	"net/http"
	"testing"
)

func TestHeadlessTurnUsage(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	srv := newCLIChatServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSEStream(w, nil, nil, []model.ToolCall{toolCall("t", "list_dir", `{"path":"."}`)}, &model.Usage{PromptTokens: 11, CachedTokens: 4, CompletionTokens: 6, ReasoningTokens: 3, TotalTokens: 17})
	}, func(w http.ResponseWriter, r *http.Request) {
		writeSSEStream(w, nil, []string{"done"}, nil, &model.Usage{PromptTokens: 13, CachedTokens: 6, CompletionTokens: 4, ReasoningTokens: 2, TotalTokens: 17})
	})
	configureProfile(t, srv.URL(), "mock-model")
	code, out, stderr := runHeadlessCLI(t, []string{"-p", "list", "--output-format", "json", "-C", ws})
	var result struct{ Usage model.Usage }
	if code != 0 || json.Unmarshal([]byte(out), &result) != nil || result.Usage != (model.Usage{PromptTokens: 24, CachedTokens: 10, CompletionTokens: 10, ReasoningTokens: 5, TotalTokens: 34}) {
		t.Fatalf("%d %s %s", code, out, stderr)
	}
}
