package model

import (
	"strings"
	"sync"
)

// Capabilities describes family defaults, not a live probe or a deployment quota.
type Capabilities struct {
	ContextWindow         int  `json:"context_window"`
	SupportsVision        bool `json:"supports_vision"`
	SupportsParallelTools bool `json:"supports_parallel_tools"`
	SupportsReasoning     bool `json:"supports_reasoning"`
	SupportsPromptCache   bool `json:"supports_prompt_cache"`
	PreferResponsesAPI    bool `json:"prefer_responses_api"`
}

// EffortMode classifies how a model exposes reasoning effort control.
type EffortMode string

const (
	EffortUnsupported EffortMode = "unsupported"
	EffortFixedOn     EffortMode = "fixed_on"
	EffortBinary      EffortMode = "binary"
	EffortLevels      EffortMode = "levels"
)

// EffortSpec describes the exact native reasoning effort options a model supports.
type EffortSpec struct {
	Mode    EffortMode
	Levels  []string
	Default string
	Source  string // "family" | "learned" | "fallback"
}

func (s EffortSpec) IsConfigurable() bool {
	return (s.Mode == EffortBinary || s.Mode == EffortLevels) && len(s.Levels) > 0
}

func (s EffortSpec) DisplayLabel(effort string) string {
	norm := CanonicalEffort(effort)
	if s.Mode == EffortBinary {
		if norm == "" || norm == "none" {
			return "off"
		}
		return "on"
	}
	if (norm == "" || norm == "none") && containsStr(s.Levels, "max") {
		return "off"
	}
	if norm == "" {
		return "none"
	}
	return norm
}

func (s EffortSpec) AllowedLabels() string {
	out := make([]string, len(s.Levels))
	for i, lv := range s.Levels {
		out[i] = s.DisplayLabel(lv)
	}
	return strings.Join(out, "|")
}

func (s EffortSpec) Clamp(requested string) string {
	norm := CanonicalEffort(requested)
	if s.Mode == EffortUnsupported || s.Mode == EffortFixedOn {
		return "none"
	}
	if s.Mode == EffortBinary {
		if norm == "" || norm == "none" {
			return "none"
		}
		return "high"
	}
	if len(s.Levels) == 0 {
		return "none"
	}
	if containsStr(s.Levels, norm) {
		return norm
	}
	if norm == "max" && containsStr(s.Levels, "xhigh") {
		return "xhigh"
	}
	if norm == "xhigh" && containsStr(s.Levels, "max") {
		return "max"
	}
	rank := func(e string) int {
		switch e {
		case "none", "":
			return 0
		case "minimal":
			return 1
		case "low":
			return 2
		case "medium":
			return 3
		case "high":
			return 4
		case "xhigh":
			return 5
		case "max":
			return 6
		default:
			return 3
		}
	}
	target := rank(norm)
	best := s.Levels[0]
	bestDiff := absInt(rank(best) - target)
	for _, cand := range s.Levels[1:] {
		if d := absInt(rank(cand) - target); d < bestDiff {
			best = cand
			bestDiff = d
		}
	}
	return best
}

func (s EffortSpec) ParseInput(raw string) (string, bool) {
	if s.Mode == EffortUnsupported || s.Mode == EffortFixedOn {
		return "", false
	}
	lower := strings.ToLower(strings.TrimSpace(raw))
	if s.Mode == EffortBinary {
		switch lower {
		case "off", "none", "false", "0":
			return "none", true
		case "on", "true", "1", "high", "medium", "low":
			return "high", true
		default:
			return "", false
		}
	}
	norm, ok := ParseFlexibleEffort(lower)
	if !ok {
		return "", false
	}
	if containsStr(s.Levels, norm) {
		return norm, true
	}
	if norm == "max" && containsStr(s.Levels, "xhigh") {
		return "xhigh", true
	}
	if norm == "xhigh" && containsStr(s.Levels, "max") {
		return "max", true
	}
	return "", false
}

func (s EffortSpec) OpenAIWire(effort string) string {
	norm := CanonicalEffort(effort)
	if norm == "" || norm == "none" || !s.IsConfigurable() {
		return ""
	}
	if s.Source == "fallback" && (norm == "max" || norm == "xhigh") {
		return norm
	}
	clamped := s.Clamp(norm)
	if clamped == "none" {
		return ""
	}
	return clamped
}

func CanonicalEffort(raw string) string {
	if v, ok := ParseFlexibleEffort(raw); ok {
		return v
	}
	return "none"
}

func ParseFlexibleEffort(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none", "off", "default", "false", "0":
		return "none", true
	case "minimal", "min":
		return "minimal", true
	case "low":
		return "low", true
	case "medium", "med":
		return "medium", true
	case "high", "on", "true", "1":
		return "high", true
	case "xhigh", "extra-high", "extra_high":
		return "xhigh", true
	case "max":
		return "max", true
	default:
		return "", false
	}
}

func containsStr(list []string, target string) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

var (
	learnedEffortsMu sync.RWMutex
	learnedEfforts   = map[string]EffortSpec{}
)

func effortCacheKey(origin, modelID string) string {
	return strings.ToLower(strings.TrimSpace(origin)) + "|" + strings.ToLower(strings.TrimSpace(modelID))
}

func RecordLearnedEffort(origin, modelID string, spec EffortSpec) {
	if strings.TrimSpace(origin) == "" || strings.TrimSpace(modelID) == "" {
		return
	}
	learnedEffortsMu.Lock()
	learnedEfforts[effortCacheKey(origin, modelID)] = spec
	learnedEffortsMu.Unlock()
}

func GetLearnedEffort(origin, modelID string) (EffortSpec, bool) {
	learnedEffortsMu.RLock()
	spec, ok := learnedEfforts[effortCacheKey(origin, modelID)]
	learnedEffortsMu.RUnlock()
	return spec, ok
}

// LearnEffortFrom400 parses real upstream HTTP 400 enum/unsupported-parameter messages
// and caches the learned EffortSpec for subsequent turns and /effort menus.
func LearnEffortFrom400(origin, modelID, errText string) (EffortSpec, bool) {
	lower := strings.ToLower(errText)
	mentions := strings.Contains(lower, "reasoning_effort") ||
		strings.Contains(lower, "reasoning.effort") ||
		(strings.Contains(lower, "reasoning") && strings.Contains(lower, "effort")) ||
		(strings.Contains(lower, "thinking") && strings.Contains(lower, "not supported"))
	if !mentions {
		return EffortSpec{}, false
	}
	unsupported := strings.Contains(lower, "not supported") ||
		strings.Contains(lower, "unsupported parameter") ||
		strings.Contains(lower, "unknown parameter") ||
		strings.Contains(lower, "unrecognized request argument") ||
		strings.Contains(lower, "does not support")
	if unsupported && !strings.Contains(lower, "supported values") && !strings.Contains(lower, "must be one of") && !strings.Contains(lower, "valid values") {
		spec := EffortSpec{Mode: EffortUnsupported, Default: "none", Source: "learned"}
		RecordLearnedEffort(origin, modelID, spec)
		return spec, true
	}
	enumSlice := lower
	for _, marker := range []string{"supported values", "must be one of", "valid values", "allowed values"} {
		if idx := strings.Index(lower, marker); idx >= 0 {
			enumSlice = lower[idx:]
			break
		}
	}
	var found []string
	for _, tok := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"} {
		if strings.Contains(enumSlice, "'"+tok+"'") || strings.Contains(enumSlice, `"`+tok+`"`) || strings.Contains(enumSlice, "`"+tok+"`") {
			found = append(found, tok)
		}
	}
	if len(found) > 0 {
		def := found[0]
		if containsStr(found, "medium") {
			def = "medium"
		} else if containsStr(found, "high") {
			def = "high"
		}
		spec := EffortSpec{Mode: EffortLevels, Levels: found, Default: def, Source: "learned"}
		RecordLearnedEffort(origin, modelID, spec)
		return spec, true
	}
	return EffortSpec{}, false
}

// Match whole family tokens anywhere in a gateway-prefixed ID (e.g. business-gpt-6.3-astra).
func hasToken(id, token string) bool {
	isBoundary := func(b byte) bool {
		return !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9'))
	}
	for start := 0; start < len(id); {
		idx := strings.Index(id[start:], token)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(token)
		leftOK := pos == 0 || isBoundary(id[pos-1])
		rightOK := end == len(id) || isBoundary(id[end])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
	return false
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
	if i := strings.IndexByte(id, ':'); i >= 0 {
		id = id[:i]
	}
	return id
}

// DetectEffortSpec returns the 3-layer adaptive reasoning effort profile for (protocol, modelID, origin).
func DetectEffortSpec(protocol, modelID, origin string) EffortSpec {
	if origin != "" {
		if learned, ok := GetLearnedEffort(origin, modelID); ok {
			return learned
		}
	}
	id := baseModel(modelID)
	has := func(t string) bool { return hasToken(id, t) }
	anyOf := func(tokens ...string) bool {
		for _, t := range tokens {
			if hasToken(id, t) {
				return true
			}
		}
		return false
	}
	proto := strings.ToLower(strings.TrimSpace(protocol))

	if proto == "ollama" || proto == "ollama-openai" {
		if has("gpt-oss") {
			return EffortSpec{Mode: EffortLevels, Levels: []string{"low", "medium", "high"}, Default: "medium", Source: "family"}
		}
		if anyOf("deepseek-r1", "r1", "qwq", "thinking") ||
			(has("qwen3") && !anyOf("coder", "instruct")) ||
			anyOf("glm-4.5", "glm-4.6", "glm-4.7", "glm-5", "glm4") {
			return EffortSpec{Mode: EffortBinary, Levels: []string{"none", "high"}, Default: "high", Source: "family"}
		}
		if anyOf("llama", "llama2", "llama3", "llama4", "mistral", "mixtral", "gemma", "gemma2", "gemma3", "codellama", "phi", "phi3", "phi4", "starcoder", "qwen2.5", "qwen3-coder") ||
			strings.HasPrefix(id, "llama") || strings.HasPrefix(id, "gemma") || strings.HasPrefix(id, "phi") {
			return EffortSpec{Mode: EffortUnsupported, Default: "none", Source: "family"}
		}
		return EffortSpec{Mode: EffortBinary, Levels: []string{"none", "high"}, Default: "none", Source: "fallback"}
	}

	if anyOf("gpt-5.2", "gpt-5.3", "gpt-5.4", "gpt-5.5", "gpt-6", "codex", "astra") {
		return EffortSpec{Mode: EffortLevels, Levels: []string{"none", "low", "medium", "high", "xhigh"}, Default: "high", Source: "family"}
	}
	if has("gpt-5") {
		return EffortSpec{Mode: EffortLevels, Levels: []string{"minimal", "low", "medium", "high"}, Default: "high", Source: "family"}
	}
	if anyOf("o1-mini", "o1-preview") {
		return EffortSpec{Mode: EffortUnsupported, Default: "none", Source: "family"}
	}
	if anyOf("o1", "o3", "o4") {
		return EffortSpec{Mode: EffortLevels, Levels: []string{"low", "medium", "high"}, Default: "medium", Source: "family"}
	}
	if anyOf("gpt-4o", "gpt-4.1", "gpt-4-turbo", "gpt-4", "gpt-3.5") {
		return EffortSpec{Mode: EffortUnsupported, Default: "none", Source: "family"}
	}

	if anyOf("claude", "sonnet", "opus", "haiku") {
		if anyOf("4.7", "4-7", "4.6", "4-6", "4.5", "4-5", "4.1", "4-1", "4") {
			return EffortSpec{Mode: EffortLevels, Levels: []string{"none", "low", "medium", "high", "max"}, Default: "high", Source: "family"}
		}
		if anyOf("3.7", "3-7") {
			return EffortSpec{Mode: EffortLevels, Levels: []string{"none", "low", "medium", "high"}, Default: "medium", Source: "family"}
		}
		return EffortSpec{Mode: EffortUnsupported, Default: "none", Source: "family"}
	}

	if anyOf("gemini-3", "gemini-3.0", "gemini-3.1") {
		if has("flash") {
			return EffortSpec{Mode: EffortLevels, Levels: []string{"minimal", "low", "medium", "high"}, Default: "medium", Source: "family"}
		}
		return EffortSpec{Mode: EffortLevels, Levels: []string{"low", "high"}, Default: "high", Source: "family"}
	}
	if has("gemini-2.5") {
		if has("flash") {
			return EffortSpec{Mode: EffortLevels, Levels: []string{"none", "low", "medium", "high"}, Default: "medium", Source: "family"}
		}
		return EffortSpec{Mode: EffortLevels, Levels: []string{"low", "medium", "high"}, Default: "medium", Source: "family"}
	}
	if anyOf("gemini-2.0", "gemini-1.5", "gemini-1.0") {
		return EffortSpec{Mode: EffortUnsupported, Default: "none", Source: "family"}
	}

	if anyOf("deepseek-reasoner", "reasoner", "deepseek-r1", "r1") {
		return EffortSpec{Mode: EffortFixedOn, Default: "none", Source: "family"}
	}
	if anyOf("deepseek-v3.1", "deepseek-v3.2") || (has("deepseek") && anyOf("v3.1", "v3.2", "thinking")) {
		return EffortSpec{Mode: EffortLevels, Levels: []string{"none", "low", "medium", "high"}, Default: "medium", Source: "family"}
	}
	if has("deepseek") || id == "v3" {
		return EffortSpec{Mode: EffortUnsupported, Default: "none", Source: "family"}
	}

	if anyOf("glm-5", "glm-4.5", "glm-4.5v", "glm-4.6", "glm-4.6v", "glm-4.7", "glm-z1") {
		return EffortSpec{Mode: EffortLevels, Levels: []string{"none", "low", "medium", "high"}, Default: "medium", Source: "family"}
	}
	if anyOf("glm-4", "glm-4v") {
		return EffortSpec{Mode: EffortUnsupported, Default: "none", Source: "family"}
	}
	if has("qwq") || (has("qwen3") && !anyOf("coder", "instruct")) {
		return EffortSpec{Mode: EffortLevels, Levels: []string{"none", "low", "medium", "high"}, Default: "medium", Source: "family"}
	}
	if anyOf("qwen", "qwen2.5", "qwen3-coder") {
		return EffortSpec{Mode: EffortUnsupported, Default: "none", Source: "family"}
	}
	if (has("kimi-k2") && has("thinking")) || has("minimax-m2") || has("thinking") {
		return EffortSpec{Mode: EffortLevels, Levels: []string{"none", "low", "medium", "high"}, Default: "medium", Source: "family"}
	}

	switch proto {
	case "responses", "azure-responses":
		return EffortSpec{Mode: EffortLevels, Levels: []string{"none", "low", "medium", "high", "xhigh"}, Default: "none", Source: "fallback"}
	case "anthropic", "bedrock", "aws-bedrock":
		return EffortSpec{Mode: EffortLevels, Levels: []string{"none", "low", "medium", "high", "max"}, Default: "none", Source: "fallback"}
	default:
		return EffortSpec{Mode: EffortLevels, Levels: []string{"none", "low", "medium", "high"}, Default: "none", Source: "fallback"}
	}
}

func DetectCapabilities(protocol, modelID string) Capabilities {
	id := baseModel(modelID)
	is := func(s string) bool { return family(id, s) }
	has := func(s string) bool { return strings.Contains(id, s) }
	c := Capabilities{ContextWindow: 128_000}
	switch {
	case is("gpt-5"), is("gpt-6"), is("astra"), is("codex"), hasToken(id, "gpt-5"), hasToken(id, "gpt-6"), hasToken(id, "astra"):
		c = Capabilities{400_000, true, true, true, true, true}
		if hasToken(id, "gpt-5.4") && !has("mini") && !has("nano") {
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

func acceptsOpenAIEffort(id string) bool {
	spec := DetectEffortSpec("", id, "")
	if !spec.IsConfigurable() {
		return false
	}
	if spec.Source == "learned" || spec.Source == "fallback" {
		return true
	}
	name := baseModel(id)
	c := DetectCapabilities("", name)
	return c.PreferResponsesAPI || hasToken(name, "o1")
}

func openAIReasoner(id string) bool {
	name := baseModel(id)
	return isOpenAIResponsesFamily(name) || family(name, "o1")
}
