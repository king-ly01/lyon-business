package model

import (
	"encoding/json"
	"testing"
)

func TestUsageProviderDetails(t *testing.T) {
	for _, raw := range []string{
		`{"prompt_tokens":20,"prompt_tokens_details":{"cached_tokens":10},"completion_tokens":5,"completion_tokens_details":{"reasoning_tokens":2}}`,
		`{"input_tokens":20,"input_tokens_details":{"cached_tokens":10},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":2}}`,
		`{"prompt_tokens":20,"prompt_cache_hit_tokens":10,"completion_tokens":5,"reasoning_tokens":2}`,
	} {
		var u Usage
		if err := json.Unmarshal([]byte(raw), &u); err != nil || u.PromptTokens != 20 || u.CachedTokens != 10 || u.ReasoningTokens != 2 || u.CompletionTokens != 5 {
			t.Fatalf("%+v %v", u, err)
		}
	}
}
