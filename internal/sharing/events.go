package sharing

import (
	"time"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

const (
	EventSnapshot         = "snapshot"
	EventUserMessage      = "user_message"
	EventTurnStart        = "turn_start"
	EventThinkingDelta    = "thinking_delta"
	EventThinkingDone     = "thinking_done"
	EventTextDelta        = "text_delta"
	EventToolStart        = "tool_start"
	EventToolEnd          = "tool_end"
	EventUsage            = "usage"
	EventApprovalRequest  = "approval_request"
	EventApprovalResolved = "approval_resolved"
	EventQuestionRequest  = "question_request"
	EventQuestionResolved = "question_resolved"
	EventTurnDone         = "turn_done"
	EventHostClosing      = "host_closing"
	EventCancel           = "cancel"
)

// CompactResult reports a host compaction; Error is set when it failed partway.
type CompactResult struct {
	Before int    `json:"before"`
	After  int    `json:"after"`
	Error  string `json:"error,omitempty"`
}

type PendingApproval struct {
	ID         string                 `json:"id"`
	ToolName   string                 `json:"tool_name"`
	Capability permissions.Capability `json:"capability"`
	Detail     string                 `json:"detail"`
}

type PendingQuestion struct {
	ID      string                `json:"id"`
	Request tools.QuestionRequest `json:"request"`
}

type StateSnapshot struct {
	SessionID       string           `json:"session_id"`
	HostPID         int              `json:"host_pid"`
	HostVersion     string           `json:"host_version,omitempty"`
	Busy            bool             `json:"busy"`
	PendingApproval *PendingApproval `json:"pending_approval,omitempty"`
	PendingQuestion *PendingQuestion `json:"pending_question,omitempty"`
	TotalUsage      *model.Usage     `json:"total_usage,omitempty"`
	LastSeq         uint64           `json:"last_seq"`
}

type Event struct {
	Type          string                  `json:"type"`
	Seq           uint64                  `json:"seq,omitempty"`
	SessionID     string                  `json:"session_id,omitempty"`
	Actor         string                  `json:"actor,omitempty"`
	Prompt        string                  `json:"prompt,omitempty"`
	Delta         string                  `json:"delta,omitempty"`
	ToolName      string                  `json:"tool_name,omitempty"`
	ToolArgs      string                  `json:"tool_args,omitempty"`
	ToolOutput    string                  `json:"tool_output,omitempty"`
	ToolErr       bool                    `json:"tool_err,omitempty"`
	Usage         *model.Usage            `json:"usage,omitempty"`
	TotalUsage    *model.Usage            `json:"total_usage,omitempty"`
	Approval      *PendingApproval        `json:"approval,omitempty"`
	Question      *PendingQuestion        `json:"question,omitempty"`
	Decision      int                     `json:"decision,omitempty"`
	Answer        *tools.QuestionResponse `json:"answer,omitempty"`
	Error         string                  `json:"error,omitempty"`
	StoppedReason string                  `json:"stopped_reason,omitempty"`
	Busy          bool                    `json:"busy,omitempty"`
	ElapsedMS     int64                   `json:"elapsed_ms,omitempty"`
	TotalChars    int                     `json:"total_chars,omitempty"`
	Timestamp     time.Time               `json:"timestamp,omitempty"`
}
