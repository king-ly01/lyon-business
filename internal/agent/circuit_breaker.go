package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/tools"
)

// Circuit breaker thresholds for repeated identical failures and consecutive
// failing tool steps inside a single turn.
const (
	CircuitBreakerWarnRepeats      = 3
	CircuitBreakerAbortRepeats     = 5
	CircuitBreakerWarnConsecutive  = 4
	CircuitBreakerAbortConsecutive = 8
)

// ErrCircuitBreaker is matched by errors.Is when the tool failure circuit breaker aborts a turn.
var ErrCircuitBreaker = errors.New("tool failure circuit breaker tripped")

// CircuitBreakerError describes why the engine stopped a turn after repeated failures.
type CircuitBreakerError struct {
	Lang                 string
	ToolName             string
	RepeatedFailures     int
	ConsecutiveFailSteps int
}

func (e *CircuitBreakerError) Error() string {
	var parts []string
	if e.RepeatedFailures >= CircuitBreakerAbortRepeats {
		if e.ToolName != "" {
			parts = append(parts, fmt.Sprintf("%s failed %d times with same arguments", e.ToolName, e.RepeatedFailures))
		} else {
			parts = append(parts, fmt.Sprintf("same failing tool call repeated %d times", e.RepeatedFailures))
		}
	}
	if e.ConsecutiveFailSteps >= CircuitBreakerAbortConsecutive {
		parts = append(parts, fmt.Sprintf("%d consecutive failing steps", e.ConsecutiveFailSteps))
	}
	reason := strings.Join(parts, "; ")
	if reason == "" {
		reason = "repeated tool failures"
	}
	return i18n.T(e.Lang, "circuit_breaker_abort", reason)
}

func (e *CircuitBreakerError) Unwrap() error {
	return ErrCircuitBreaker
}

type toolCallOutcome struct {
	name    string
	sig     string
	failed  bool
	blocked bool
	unknown bool
	images  []tools.ImageAttachment
}

func toolFailureSignature(name string, rawArgs json.RawMessage) string {
	trimmed := strings.TrimSpace(string(rawArgs))
	if trimmed != "" {
		var parsed any
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
			if canonical, err := json.Marshal(parsed); err == nil {
				return name + "\x00" + string(canonical)
			}
		}
		trimmed = strings.Join(strings.Fields(trimmed), " ")
	}
	return name + "\x00" + trimmed
}

func isToolFailure(res toolExecResult, blocked bool) bool {
	return blocked || !res.ok
}

type circuitBreakerState struct {
	repeatFailures       map[string]int
	consecutiveFailSteps int
}

func newCircuitBreakerState() *circuitBreakerState {
	return &circuitBreakerState{
		repeatFailures: make(map[string]int),
	}
}

func (cb *circuitBreakerState) observeStep(outcomes []toolCallOutcome, lang string) (string, error) {
	if len(outcomes) == 0 {
		return "", nil
	}
	var (
		stepFailure bool
		stepSuccess bool
		maxRepeat   int
		worstTool   string
	)
	for _, out := range outcomes {
		if !out.failed {
			stepSuccess = true
			continue
		}
		stepFailure = true
		cb.repeatFailures[out.sig]++
		if cb.repeatFailures[out.sig] > maxRepeat {
			maxRepeat = cb.repeatFailures[out.sig]
			worstTool = out.name
		}
	}
	if stepFailure && !stepSuccess {
		cb.consecutiveFailSteps++
	} else if stepSuccess {
		cb.consecutiveFailSteps = 0
	}

	if maxRepeat >= CircuitBreakerAbortRepeats || cb.consecutiveFailSteps >= CircuitBreakerAbortConsecutive {
		return "", &CircuitBreakerError{
			Lang:                 lang,
			ToolName:             worstTool,
			RepeatedFailures:     maxRepeat,
			ConsecutiveFailSteps: cb.consecutiveFailSteps,
		}
	}

	if maxRepeat >= CircuitBreakerWarnRepeats || cb.consecutiveFailSteps >= CircuitBreakerWarnConsecutive {
		var details []string
		if maxRepeat >= CircuitBreakerWarnRepeats {
			details = append(details, fmt.Sprintf("tool %q failed %d times with identical arguments in this turn", worstTool, maxRepeat))
		}
		if cb.consecutiveFailSteps >= CircuitBreakerWarnConsecutive {
			details = append(details, fmt.Sprintf("%d consecutive steps ended in tool errors", cb.consecutiveFailSteps))
		}
		return fmt.Sprintf("[Loop Steering Notice] %s. Stop repeating the same failing action: diagnose the root cause from prior tool outputs, try a genuinely different approach or parameters, or explain the blocker to the user without making further blind retries.", strings.Join(details, " and ")), nil
	}
	return "", nil
}
