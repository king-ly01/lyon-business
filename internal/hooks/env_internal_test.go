package hooks

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// A hook subprocess inherits the environment minus every model provider
// credential; the three hook variables are set fresh.
func TestHookEnvDropsProviderCredentials(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-openai-leak")
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "bedrock-leak")
	t.Setenv("LYON_API_KEY", "lyon-leak")
	t.Setenv("HOOK_KEEP", "yes")
	t.Setenv("LYON_BUSINESS_TOOL_NAME", "stale")
	env := hookEnv(EventPreTool, "bash", "/w")
	joined := strings.Join(env, "\n")
	for _, leak := range []string{"sk-openai-leak", "bedrock-leak", "lyon-leak", "LYON_BUSINESS_TOOL_NAME=stale"} {
		if strings.Contains(joined, leak) {
			t.Errorf("hook env carries %q", leak)
		}
	}
	if !strings.Contains(joined, "HOOK_KEEP=yes") || !strings.Contains(joined, EnvToolName+"=bash") || !strings.Contains(joined, EnvWorkspace+"=/w") {
		t.Fatalf("hook env incomplete: %v", env)
	}
	dir := t.TempDir()
	rule := LoadedRule{HookRule: HookRule{Command: "env"}, Scope: ScopeGlobal}
	out, err := runHook(context.Background(), rule, hookEvent{Event: EventPreTool, Tool: "bash", Workspace: dir, Arguments: json.RawMessage(`{}`)}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"sk-openai-leak", "bedrock-leak", "lyon-leak"} {
		if strings.Contains(out, leak) {
			t.Errorf("hook process saw %q", leak)
		}
	}
	if !strings.Contains(out, "HOOK_KEEP=yes") {
		t.Fatalf("hook process lost harmless vars:\n%s", out)
	}
}
