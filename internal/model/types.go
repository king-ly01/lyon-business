package model

import "encoding/json"

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

type Message struct {
	Role             string        `json:"role"`
	Content          string        `json:"content,omitempty"`
	ContentParts     []ContentPart `json:"content_parts,omitempty"`
	ReasoningContent string        `json:"reasoning_content,omitempty"`
	ReasoningSource  string        `json:"reasoning_source,omitempty"`
	LyonThinking     string        `json:"lyon_thinking,omitempty"`
	LyonElapsedMS    int64         `json:"lyon_elapsed_ms,omitempty"`   // thinking duration; persisted, never sent upstream
	LyonInterruption string        `json:"lyon_interruption,omitempty"` // why a turn stopped early; persisted, never sent upstream
	ToolCalls        []ToolCall    `json:"tool_calls,omitempty"`
	ToolCallID       string        `json:"tool_call_id,omitempty"`
	ToolFailed       bool          `json:"lyon_tool_failed,omitempty"`
	OutputMetadata   string        `json:"lyon_output_metadata,omitempty"`
	CompactFacts     *CompactFacts `json:"lyon_compact_facts,omitempty"`
	Name             string        `json:"name,omitempty"`
	// Native is the private replay envelope of a native-protocol reply: the
	// signed thinking and call references the producing provider needs back
	// verbatim. It rides only in session persistence and never leaves the
	// process on a wire built from this message.
	Native *NativeReplay `json:"lyon_native,omitempty"`
}

type CompactFacts struct {
	Tasks     []TodoItem `json:"tasks,omitempty"`
	Files     []string   `json:"files,omitempty"`
	LastError string     `json:"last_error,omitempty"`
	Spills    []string   `json:"spills,omitempty"`
}

type TodoItem struct {
	ID       string `json:"id"`
	Content  string `json:"content"`
	Status   string `json:"status"`
	Priority string `json:"priority,omitempty"`
}

type ToolDef struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

type FunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CachedTokens     int `json:"cached_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	ReasoningTokens  int `json:"reasoning_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type StreamEventType string

const (
	StreamThinking StreamEventType = "thinking"
	StreamText     StreamEventType = "text"
	StreamUsage    StreamEventType = "usage"
)

type StreamEvent struct {
	Type  StreamEventType
	Delta string
	Usage *Usage
}

type ChatRequest struct {
	probeTokens     int
	Model           string
	Messages        []Message
	Tools           []ToolDef
	Temperature     *float64
	ReasoningEffort string // "low", "medium" or "high"; empty and "none" send nothing
	// SessionID keys the provider-side prompt cache for a session. The
	// Responses API receives it as prompt_cache_key; blank sends nothing.
	SessionID string
}

type ChatResponse struct {
	Content          string
	ReasoningContent string
	ReasoningSource  string
	ToolCalls        []ToolCall
	Usage            Usage
	Native           *NativeReplay
}

type ModelInfo struct {
	ID      string `json:"id"`
	OwnedBy string `json:"owned_by,omitempty"`
}
