package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
)

type QuestionRequest struct {
	Question    string   `json:"question"`
	Options     []string `json:"options"`
	MultiSelect bool     `json:"multi_select,omitempty"`
}

type QuestionResponse struct {
	Selected []string `json:"selected"`
	Custom   string   `json:"custom,omitempty"`
	Canceled bool     `json:"canceled,omitempty"`
}

type QuestionHandler func(ctx context.Context, req QuestionRequest) (QuestionResponse, error)

type DelegateTask struct {
	Model           string                   `json:"model,omitempty"`
	Permissions     *permissions.DelegateCap `json:"permissions,omitempty"`
	Writable        *bool                    `json:"writable,omitempty"`
	TimeoutSecs     *int                     `json:"timeout_secs,omitempty"`
	Verify          []Assertion              `json:"verify,omitempty"`
	MaxVerifyRounds *int                     `json:"max_verify_rounds,omitempty"`

	Role         string `json:"role,omitempty"`
	MaxToolCalls int    `json:"max_tool_calls,omitempty"`
	MaxReadCalls *int   `json:"max_read_calls,omitempty"`
	Title        string `json:"title,omitempty"`
	Prompt       string `json:"prompt"`
	Agent        string `json:"agent,omitempty"`
	Mode         string `json:"mode,omitempty"`
	Worktree     bool   `json:"worktree,omitempty"`
	MaxSteps     int    `json:"max_steps,omitempty"`
}

type DelegateRequest struct {
	Orchestration   string                   `json:"-"`
	Model           string                   `json:"-"`
	Permissions     *permissions.DelegateCap `json:"permissions,omitempty"`
	Writable        *bool                    `json:"writable,omitempty"`
	TimeoutSecs     *int                     `json:"timeout_secs,omitempty"`
	Verify          []Assertion              `json:"verify,omitempty"`
	MaxVerifyRounds *int                     `json:"max_verify_rounds,omitempty"`

	Role         string         `json:"role,omitempty"`
	MaxToolCalls int            `json:"max_tool_calls,omitempty"`
	MaxReadCalls *int           `json:"max_read_calls,omitempty"`
	Title        string         `json:"-"`
	Prompt       string         `json:"prompt,omitempty"`
	Tasks        []DelegateTask `json:"tasks,omitempty"`
	Agent        string         `json:"agent,omitempty"`
	Mode         string         `json:"mode,omitempty"`
	Worktree     bool           `json:"worktree,omitempty"`
	MaxSteps     int            `json:"max_steps,omitempty"`
}

type DelegateHandler func(ctx context.Context, req DelegateRequest) (string, error)

type SkillLoadFunc func(name string) (string, error)

type Env struct {
	FinalAudit    FinalAudit
	ExtraDirs     []ExtraDir
	Workspace     string
	SessionID     string
	Sandbox       sandbox.Mode
	ApprovedShell *ShellRequest
	Tasks         *TaskManager
	Todos         *TodoStore
	AskQuestion   QuestionHandler
	LoadSkill     SkillLoadFunc
	Delegate      DelegateHandler

	// StoreDir is the session store directory. When set, large shell,
	// grep_search and read_file outputs are spilled under
	// StoreDir/tool-outputs/<SessionID>/ and summarized for the model; when
	// empty every tool keeps its legacy truncation.
	StoreDir string
}

type ImageAttachment struct {
	MIMEType   string `json:"mime_type"`
	Base64Data string `json:"base64_data"`
}

type RichOutput struct {
	Text    string            `json:"text"`
	Images  []ImageAttachment `json:"images,omitempty"`
	IsError bool              `json:"is_error,omitempty"`
}

type Tool interface {
	Name() string
	Description() string
	Capability() permissions.Capability
	Parameters() json.RawMessage
	Execute(ctx context.Context, args json.RawMessage, env *Env) (string, error)
}

// RichTool is an optional interface implemented by tools (such as MCP tools) that can return multimodal outputs.
type RichTool interface {
	Tool
	ExecuteRich(ctx context.Context, args json.RawMessage, env *Env) (RichOutput, error)
}

type Registry struct {
	tools map[string]Tool
}

func NewRegistry() *Registry {
	return &Registry{tools: make(map[string]Tool)}
}

func NewDefaultRegistry() *Registry {
	r := NewRegistry()
	r.Register(&ReadFileTool{})
	r.Register(&ReadToolOutputTool{})
	r.Register(&ViewImageTool{})
	r.Register(&WriteFileTool{})
	r.Register(&OfficeCreateTool{})
	r.Register(&EditFileTool{})
	r.Register(&ApplyPatchTool{})
	r.Register(&ListDirTool{})
	r.Register(&FindFilesTool{})
	r.Register(&GrepSearchTool{})
	r.Register(&ShellTool{})
	r.Register(&DesktopWindowsTool{})
	r.Register(&DesktopObserveTool{})
	r.Register(&DesktopActTool{})
	r.Register(&BackgroundRunTool{})
	r.Register(&ManageTaskTool{})
	r.Register(&WebFetchTool{})
	r.Register(&WebSearchTool{})
	r.Register(&BrowserTool{})
	r.Register(&AskQuestionTool{})
	r.Register(&UpdateTasksTool{})
	r.Register(&ReadTasksTool{})
	r.Register(&LoadSkillTool{})
	r.Register(&RememberTool{})
	r.Register(&RecallMemoryTool{})
	r.Register(&DelegateTool{})
	r.Register(&OrchestrateTool{})
	return r
}

func (r *Registry) Register(t Tool) {
	r.tools[t.Name()] = t
}

// Close closes any registered tools that implement io.Closer (such as BrowserTool).
func (r *Registry) Close() error {
	if r == nil {
		return nil
	}
	var errs []error
	for _, t := range r.tools {
		if c, ok := t.(io.Closer); ok {
			if err := c.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (r *Registry) Get(name string) (Tool, bool) {
	t, ok := r.tools[name]
	if !ok && name == "task" {
		t, ok = r.tools["delegate"]
	}
	return t, ok
}

// CloneWithout returns a shallow copy of the registry excluding the specified tool names.
func (r *Registry) CloneWithout(excluded ...string) *Registry {
	skip := make(map[string]bool, len(excluded))
	for _, name := range excluded {
		skip[name] = true
	}
	out := NewRegistry()
	for name, t := range r.tools {
		if !skip[name] {
			out.tools[name] = t
		}
	}
	return out
}

func (r *Registry) Names() []string {
	names := make([]string, 0, len(r.tools))
	names = slices.AppendSeq(names, maps.Keys(r.tools))
	slices.Sort(names)
	return names
}

func (r *Registry) ToolDefs() []model.ToolDef {
	names := r.Names()
	defs := make([]model.ToolDef, 0, len(names))
	for _, n := range names {
		t := r.tools[n]
		defs = append(defs, model.ToolDef{
			Type: "function",
			Function: model.FunctionDef{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  t.Parameters(),
			},
		})
	}
	return defs
}

func decodeArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}
