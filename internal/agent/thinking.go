package agent

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/king-ly01/lyon-business/internal/model"
)

var errThinkTimeout = errors.New("pure reasoning time limit exceeded")

func thinkLimit() time.Duration {
	secs, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("LYON_MAX_THINK_SECS")), 10, 64)
	if err != nil || secs < 0 || secs > int64((1<<63-1)/time.Second) {
		return 120 * time.Second
	}
	return time.Duration(secs) * time.Second
}

func lowerThinkEffort(req model.ChatRequest) string {
	switch strings.ToLower(strings.TrimSpace(req.ReasoningEffort)) {
	case "max", "xhigh":
		return "high"
	case "high":
		return "medium"
	case "medium":
		return "low"
	case "low", "minimal", "none":
		return "none"
	default:
		return CompactionReasoningEffort(req.Model)
	}
}

// Do not time out connection setup, visible output or the enclosing turn.
func streamWithThinkLimit(ctx context.Context, c *model.Client, req model.ChatRequest, onEvent func(model.StreamEvent), reset func()) (*model.ChatResponse, error) {
	limit := thinkLimit()
	if limit == 0 {
		return c.StreamChat(ctx, req, onEvent)
	}
	for attempt := 0; ; attempt++ {
		child, cancel := context.WithCancelCause(ctx)
		var timer *time.Timer
		var fired chan struct{}
		resp, err := c.StreamChatWithProgress(child, req, func(ev model.StreamEvent) {
			if onEvent != nil && child.Err() == nil {
				onEvent(ev)
			}
		}, func(phase model.StreamProgress) {
			switch phase {
			case model.ProgressReasoning:
				fired = make(chan struct{})
				timer = time.AfterFunc(limit, func() {
					cancel(errThinkTimeout)
					close(fired)
				})
			case model.ProgressOutput, model.ProgressEnd:
				// Join an already firing callback before emitting buffered
				// events or reusing this context for a transport retry.
				if timer != nil && !timer.Stop() {
					<-fired
				}
				timer = nil
			}
		})
		cancel(nil)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if context.Cause(child) != errThinkTimeout {
			return resp, err
		}
		if attempt > 0 {
			return nil, errThinkTimeout
		}
		if reset != nil {
			reset()
		}
		req.ReasoningEffort = lowerThinkEffort(req)
		req.Messages = append(slices.Clip(req.Messages), model.Message{Role: "user", Content: "Reasoning time limit reached. Stop deliberating; use the next concrete tool or answer concisely now."})
	}
}
