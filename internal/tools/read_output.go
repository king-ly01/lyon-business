package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/store"
)

// readOutputMaxBytes bounds one read_tool_output reply.
const readOutputMaxBytes = 16 * 1024

// ReadToolOutputTool pages through a large shell, grep_search or read_file
// output of the current session that was spilled to the session store.
type ReadToolOutputTool struct{}

func (t *ReadToolOutputTool) Name() string                       { return "read_tool_output" }
func (t *ReadToolOutputTool) Capability() permissions.Capability { return permissions.CapRead }
func (t *ReadToolOutputTool) Description() string {
	return "Read a window of lines from a large shell, grep_search or read_file output of the current session that was spilled to disk, named by the output_id of its final {\"spilled\":true,...} line. Lines keep the L<n> numbering of that summary. Returns at most 16 KiB per call."
}
func (t *ReadToolOutputTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"output_id": {"type": "string", "description": "The output_id from the spilled output's JSON line, e.g. out-1."},
			"offset_line": {"type": "integer", "minimum": 1, "default": 1, "description": "First line to return, 1-indexed (default 1)."},
			"limit_lines": {"type": "integer", "minimum": 1, "maximum": 200, "default": 80, "description": "Maximum lines to return (default 80, at most 200)."}
		},
		"required": ["output_id"]
	}`)
}

func (t *ReadToolOutputTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		OutputID   string `json:"output_id"`
		OffsetLine *int   `json:"offset_line"`
		LimitLines *int   `json:"limit_lines"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	if env == nil || env.StoreDir == "" {
		return "", errors.New("tool output store is not configured")
	}
	id := args.OutputID
	if !store.ValidToolOutputID(id) {
		return "", fmt.Errorf("output_id %q must be 1-64 characters of letters, digits, _ or -", args.OutputID)
	}
	offset, limit := 1, spillDefaultLimit
	if args.OffsetLine != nil {
		if *args.OffsetLine < 1 {
			return "", errors.New("offset_line must be 1 or greater")
		}
		offset = *args.OffsetLine
	}
	if args.LimitLines != nil {
		if *args.LimitLines < 1 || *args.LimitLines > 200 {
			return "", errors.New("limit_lines must be between 1 and 200")
		}
		limit = *args.LimitLines
	}
	data, err := store.ReadToolOutput(env.StoreDir, env.SessionID, id)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("output %q not found in this session", id)
	}
	if err != nil {
		return "", fmt.Errorf("output %q is not readable: %w", id, err)
	}
	if len(data) == 0 {
		return "(empty output)", nil
	}
	return outputWindow(string(data), offset, limit)
}

// outputWindow renders lines[offset-1 : offset-1+limit] as "L<n>: text" within
// readOutputMaxBytes. A line that alone exceeds the budget is clipped when it
// is first; otherwise the window stops before it.
func outputWindow(data string, offset, limit int) (string, error) {
	const budget = readOutputMaxBytes
	var b strings.Builder
	i := 0
	for raw := range strings.Lines(data) {
		i++
		if i < offset {
			continue
		}
		if i-offset >= limit {
			break
		}
		prefix := "L" + strconv.Itoa(i) + ": "
		text := RedactOutput(strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r"))
		line := prefix + text
		if b.Len()+len(line)+1 > budget {
			if i == offset {
				shown := runeBoundary(text, budget-len(prefix)-64)
				fmt.Fprintf(&b, "%s%s… [line clipped at %d of %d bytes]\n", prefix, text[:shown], shown, len(text))
			}
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if i < offset {
		return "", fmt.Errorf("offset_line %d is beyond the %d lines", offset, i)
	}
	return b.String(), nil
}
