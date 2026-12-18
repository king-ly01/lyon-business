package model

import "encoding/json"

func (u *Usage) UnmarshalJSON(data []byte) error {
	type plain Usage
	type details struct {
		Cached    int `json:"cached_tokens"`
		Reasoning int `json:"reasoning_tokens"`
	}
	var v struct {
		plain
		Input             int     `json:"input_tokens"`
		Output            int     `json:"output_tokens"`
		CacheHit          int     `json:"prompt_cache_hit_tokens"`
		CacheRead         int     `json:"cache_read_input_tokens"`
		PromptDetails     details `json:"prompt_tokens_details"`
		InputDetails      details `json:"input_tokens_details"`
		OutputDetails     details `json:"output_tokens_details"`
		CompletionDetails details `json:"completion_tokens_details"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*u = Usage(v.plain)
	if u.PromptTokens == 0 {
		u.PromptTokens = v.Input
	}
	if u.CompletionTokens == 0 {
		u.CompletionTokens = v.Output
	}
	if u.CachedTokens == 0 {
		u.CachedTokens = max(v.CacheHit, v.CacheRead, v.PromptDetails.Cached, v.InputDetails.Cached)
	}
	if u.ReasoningTokens == 0 {
		u.ReasoningTokens = max(v.OutputDetails.Reasoning, v.CompletionDetails.Reasoning)
	}
	return nil
}
