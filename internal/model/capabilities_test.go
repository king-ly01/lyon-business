package model

import "testing"

func TestDetectCapabilities(t *testing.T) {
	for _, tc := range []struct {
		protocol, id string
		want         Capabilities
	}{
		{"chat", "gpt-4o-mini", Capabilities{128000, true, true, false, true, false}},
		{"azure-responses", " GPT-5.2 ", Capabilities{400000, true, true, true, true, true}},
		{"auto", "gpt-6", Capabilities{400000, true, true, true, true, true}},
		{"azure", "o1", Capabilities{200000, true, true, true, true, true}},
		{"responses", "o3-mini", Capabilities{200000, false, true, true, true, true}},
		{"auto", "o4-mini", Capabilities{200000, true, true, true, true, true}},
		{"openrouter", "openai/gpt-5:free", Capabilities{400000, true, true, true, true, false}},
		{"anthropic", "claude-3.5-haiku", Capabilities{200000, true, true, false, true, false}},
		{"bedrock", bedrockARN, Capabilities{200000, true, true, false, true, false}},
		{"bedrock", "us.anthropic.claude-3-7-sonnet-v1:0", Capabilities{200000, true, true, true, true, false}},
		{"anthropic", "claude-opus-4-1", Capabilities{200000, true, true, true, true, false}},
		{"gemini", "models/gemini-2.0-flash", Capabilities{1000000, true, true, false, true, false}},
		{"gemini", "gemini-2.5-pro", Capabilities{1000000, true, true, true, true, false}},
		{"gemini", "gemini-3-flash", Capabilities{1000000, true, true, true, true, false}},
		{"ollama", "deepseek-r1:8b", Capabilities{128000, false, false, true, false, false}},
		{"chat", "deepseek-reasoner", Capabilities{128000, false, false, true, true, false}},
		{"chat", "deepseek-v3", Capabilities{128000, false, true, false, true, false}},
		{"chat", "glm-4v", Capabilities{128000, true, true, false, true, false}},
		{"chat", "glm-5", Capabilities{200000, false, true, true, true, false}},
		{"vllm", "Qwen/Qwen2.5-VL-7B-Instruct", Capabilities{128000, true, true, false, false, false}},
		{"ollama", "qwen3:8b", Capabilities{128000, false, true, true, false, false}},
		{"chat", "Qwen/QwQ-32B", Capabilities{128000, false, false, true, true, false}},
		{"auto", "proto1", Capabilities{ContextWindow: 128000}},
		{"auto", "gpt-50", Capabilities{ContextWindow: 128000}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			if got := DetectCapabilities(tc.protocol, tc.id); got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestNoIncompatibleReasoningFields(t *testing.T) {
	for _, id := range []string{"gpt-4o", "o1-mini", "claude-3-5-haiku", "deepseek-r1", "gemini-2.5-pro", "qwen3", "glm-5"} {
		body, err := chatBodyMap(ChatRequest{Model: id, ReasoningEffort: "high"}, "")
		if err != nil || body["reasoning_effort"] != nil {
			t.Errorf("%s: %v %v", id, body, err)
		}
	}
}

func TestAdaptiveEffortSpecAnd400Learning(t *testing.T) {
	astra := DetectEffortSpec("responses", "business-gpt-6.3-astra", "")
	if astra.AllowedLabels() != "none|low|medium|high|xhigh" || astra.OpenAIWire("max") != "xhigh" {
		t.Fatalf("astra spec = %+v, wire(max)=%q", astra, astra.OpenAIWire("max"))
	}
	if got := DetectEffortSpec("responses", "gpt-5-mini", "").AllowedLabels(); got != "minimal|low|medium|high" {
		t.Fatalf("gpt-5-mini = %q", got)
	}
	if got := DetectEffortSpec("responses", "openai/o3", "").AllowedLabels(); got != "low|medium|high" {
		t.Fatalf("o3 = %q", got)
	}
	if DetectEffortSpec("chat", "gpt-4o", "").IsConfigurable() {
		t.Fatal("gpt-4o should not be configurable")
	}
	if got := DetectEffortSpec("anthropic", "claude-opus-4-6", "").AllowedLabels(); got != "off|low|medium|high|max" {
		t.Fatalf("claude-opus-4-6 = %q", got)
	}
	if got := DetectEffortSpec("gemini", "gemini-3-pro", "").AllowedLabels(); got != "low|high" {
		t.Fatalf("gemini-3-pro = %q", got)
	}
	if got := DetectEffortSpec("gemini", "gemini-3-flash", "").AllowedLabels(); got != "minimal|low|medium|high" {
		t.Fatalf("gemini-3-flash = %q", got)
	}
	if got := DetectEffortSpec("ollama", "gpt-oss:20b", "").AllowedLabels(); got != "low|medium|high" {
		t.Fatalf("ollama gpt-oss = %q", got)
	}
	if got := DetectEffortSpec("ollama", "qwen3:32b", "").Mode; got != EffortBinary {
		t.Fatalf("ollama qwen3 mode = %q", got)
	}
	if DetectEffortSpec("ollama", "llama3:8b", "").IsConfigurable() {
		t.Fatal("ollama llama3 should not be configurable")
	}
	orig := "https://go-learn-test.example.invalid"
	learned, ok := LearnEffortFrom400(orig, "custom-acme", "Invalid value 'xhigh' for reasoning_effort. Supported values are: 'low', 'medium', and 'high'.")
	if !ok || learned.AllowedLabels() != "low|medium|high" {
		t.Fatalf("learned = (%+v, %v)", learned, ok)
	}
	cached := DetectEffortSpec("chat", "custom-acme", orig)
	if cached.Source != "learned" || cached.AllowedLabels() != "low|medium|high" {
		t.Fatalf("cached = %+v", cached)
	}
}
