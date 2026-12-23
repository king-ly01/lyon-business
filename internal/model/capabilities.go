package model

import "strings"

// Capabilities describes family defaults, not a live probe or a deployment quota.
type Capabilities struct {
	ContextWindow         int  `json:"context_window"`
	SupportsVision        bool `json:"supports_vision"`
	SupportsParallelTools bool `json:"supports_parallel_tools"`
	SupportsReasoning     bool `json:"supports_reasoning"`
	SupportsPromptCache   bool `json:"supports_prompt_cache"`
	PreferResponsesAPI    bool `json:"prefer_responses_api"`
}

// Match whole families, not embedded names such as proto1 or gpt-50.
func family(id, prefix string) bool {
	return strings.HasPrefix(id, prefix) && (len(id) == len(prefix) || strings.ContainsRune("-.:_@", rune(id[len(prefix)])))
}

func baseModel(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	id = id[strings.LastIndexByte(id, '/')+1:]
	if i := strings.Index(id, ".claude-"); i >= 0 {
		id = id[i+1:]
	}
	return id
}

func DetectCapabilities(protocol, modelID string) Capabilities {
	id := baseModel(modelID)
	is := func(s string) bool { return family(id, s) }
	has := func(s string) bool { return strings.Contains(id, s) }
	c := Capabilities{ContextWindow: 128_000}
	switch {
	case is("gpt-5"), is("gpt-6"), is("astra"), is("codex"), has("-gpt-5-"), has("-gpt-6-"):
		c = Capabilities{400_000, true, true, true, true, true}
		if is("gpt-5.4") && !has("mini") && !has("nano") {
			c.ContextWindow = 1_050_000
		}
	case is("o1"), is("o3"), is("o4"):
		legacy := is("o1-mini") || is("o1-preview")
		c = Capabilities{200_000, !legacy && !is("o3-mini"), !legacy, true, true, !legacy}
		if legacy {
			c.ContextWindow = 128_000
		}
	case is("gpt-4o"), is("chatgpt-4o"), is("gpt-4.1"), is("gpt-4-turbo"):
		c = Capabilities{128_000, true, true, false, !is("gpt-4-turbo"), false}
		if is("gpt-4.1") {
			c.ContextWindow = 1_000_000
		}
	case is("claude"), is("opus"), is("sonnet"), is("haiku"):
		old := is("claude-3") && !is("claude-3-7") && !is("claude-3.7")
		c = Capabilities{200_000, true, true, !old, true, false}
		if has("4-6") || has("4.6") || has("[1m]") {
			c.ContextWindow = 1_000_000
		}
	case is("gemini-1.5"), is("gemini-2"), is("gemini-3"):
		thought := is("gemini-2.5") || is("gemini-3") || has("thinking")
		c = Capabilities{1_000_000, true, true, thought, true, false}
	case is("deepseek"), is("r1"), is("v3"), is("reasoner"):
		r1 := is("r1") || is("deepseek-r1") || has("reasoner")
		c = Capabilities{128_000, has("-vl"), !r1, r1 || has("v3.1") || has("v3.2"), true, false}
	case is("glm-4"), is("glm-4v"), is("glm-5"):
		c = Capabilities{128_000, has("v"), true, is("glm-5") || has("4.5") || has("4.6") || has("4.7"), true, false}
		if is("glm-5") || has("4.6") || has("4.7") {
			c.ContextWindow = 200_000
		}
	case is("qwen2.5"), is("qwen3"), is("qwq"):
		c = Capabilities{128_000, has("-vl") || has("omni"), !is("qwq"), !is("qwen2.5") && !has("coder") && !has("instruct"), true, false}
		if is("qwen3-coder") {
			c.ContextWindow = 1_000_000
		}
	case is("kimi-k2"):
		c = Capabilities{200_000, false, true, true, true, false}
	case is("amazon.nova-lite"), is("amazon.nova-pro"), is("amazon.nova-micro"):
		c = Capabilities{300_000, true, true, false, true, false}
		if is("amazon.nova-micro") {
			c.ContextWindow = 128_000
			c.SupportsVision = false
		}
	case is("llava"), is("llama3.2-vision"), is("gemma3"):
		c.SupportsVision = true
	default:
		c.SupportsReasoning = has("-thinking") || has("-reasoner")
	}
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "ollama", "ollama-openai", "vllm":
		c.SupportsPromptCache = false
		c.PreferResponsesAPI = false
	case "openrouter", "bedrock", "aws-bedrock", "gemini", "anthropic":
		c.PreferResponsesAPI = false
	}
	return c
}

func ModelContextWindow(id string) int { return DetectCapabilities("", id).ContextWindow }

func (c *Client) Capabilities(id string) Capabilities {
	if c == nil {
		return DetectCapabilities("", id)
	}
	api, _ := c.ResolvedAPI(id)
	caps := DetectCapabilities(string(api), id)
	if api == APIOllama && c.opts.NumCtx != nil {
		caps.ContextWindow = *c.opts.NumCtx
	}
	return caps
}

// The OpenAI effort field isn't interchangeable with native thought budgets.
// Preserve explicit effort for opaque deployment aliases and custom gateways.
func acceptsOpenAIEffort(id string) bool {
	name := baseModel(id)
	if family(name, "o1-mini") || family(name, "o1-preview") {
		return false
	}
	c := DetectCapabilities("", name)
	if c.PreferResponsesAPI {
		return true
	}
	return !c.SupportsPromptCache && !family(name, "gpt")
}

func openAIReasoner(id string) bool {
	name := baseModel(id)
	return isOpenAIResponsesFamily(name) || family(name, "o1")
}
