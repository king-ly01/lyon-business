package model

import (
	"encoding/json"
	"strings"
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
func TestResponsesIndexedCalls(t *testing.T) {
	raw := `data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"first","name":"web_search"}}
data: {"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","call_id":"second","name":"read_file"}}
data: {"type":"response.function_call_arguments.delta","output_index":2,"delta":"{\"path\":\"SPEC.md\"}"}
data: {"type":"response.function_call_arguments.done","output_index":1,"arguments":"{\"query\":\"rust\"}"}
data: {"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","call_id":"first","name":"web_search","arguments":"{\"query\":\"rust\"}"}}
data: {"type":"response.completed"}
`
	r, err := parseResponsesSSEWithLang(strings.NewReader(raw), nil, "en")
	if err != nil || len(r.ToolCalls) != 2 || r.ToolCalls[0].Function.Arguments != `{"query":"rust"}` || r.ToolCalls[1].Function.Arguments != `{"path":"SPEC.md"}` {
		t.Fatalf("%+v %v", r, err)
	}
}
