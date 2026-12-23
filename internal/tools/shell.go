package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/king-ly01/lyon-business/internal/logging"
	"github.com/king-ly01/lyon-business/internal/osport"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
)

const (
	defaultShellTimeoutSec = 30
	maxShellTimeoutSec     = 300
	maxShellOutputBytes    = 64 * 1024

	// MaxBackgroundTasks caps the background tasks a TaskManager keeps in TaskRunning.
	MaxBackgroundTasks = 16

	// MaxCompletedBackgroundTasks caps the finished (done, failed, killed) tasks a
	// TaskManager retains. The oldest finished tasks are pruned beyond it; running
	// tasks are never pruned.
	MaxCompletedBackgroundTasks = 32

	// sandboxStartupExit is the exit code the self-exec wrapper uses when Landlock
	// could not be applied; see sandbox/exec_linux.go.
	sandboxStartupExit = 126

	// A detached child can hold output pipes open after the shell group dies.
	shellWaitDelay = 2 * time.Second
)

// boundedBuffer is an io.Writer that keeps only the newest max bytes. Every
// Write drains fully and reports success, so a full buffer never blocks or
// SIGPIPEs the child; Output() reports how much was dropped.
type boundedBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	max     int
	dropped int64
	total   int64
}

func newBoundedBuffer(max int) *boundedBuffer {
	return &boundedBuffer{max: max}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.total += int64(len(p))
	if b.max <= 0 {
		b.dropped += int64(len(p))
		return len(p), nil
	}
	overflow := b.buf.Len() + len(p) - b.max
	if overflow <= 0 {
		return b.buf.Write(p)
	}
	b.dropped += int64(overflow)
	if len(p) >= b.max {
		// The old contents are dropped entirely; keep only the tail of p without
		// allocating for the rest.
		b.buf.Reset()
		_, _ = b.buf.Write(p[len(p)-b.max:])
		return len(p), nil
	}
	// Evict the oldest overflow bytes in place (copy handles overlap), then append.
	buf := b.buf.Bytes()
	copy(buf, buf[overflow:])
	b.buf.Truncate(len(buf) - overflow)
	_, _ = b.buf.Write(p)
	return len(p), nil
}

// String returns the raw retained tail.
func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Output returns the retained tail, prefixed with a truncation notice when
// bytes were dropped.
func (b *boundedBuffer) Output() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dropped == 0 {
		return b.buf.String()
	}
	return fmt.Sprintf("[output truncated: omitted %d bytes, showing last %d of %d bytes]\n%s",
		b.dropped, b.buf.Len(), b.total, b.buf.String())
}

// --- shell ---

const shellPermissionsSchema = `
            "sandbox_permissions": {"type":"string", "enum":["use_default","require_escalated"], "default":"use_default", "description":"Assess side effects first. Request require_escalated before execution only when this command needs to run outside the sandbox. Never automatically replay a command."},
            "justification": {"type":"string", "description":"Required for require_escalated. Explain why, affected paths and side effects without secrets."},`

type shellString string

func (s *shellString) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return errors.New("expected a string, got null")
	}
	return json.Unmarshal(data, (*string)(s))
}

type ShellRequest struct {
	Command            string      `json:"command"`
	TimeoutSeconds     int         `json:"timeout_seconds"`
	SandboxPermissions shellString `json:"sandbox_permissions"`
	Justification      shellString `json:"justification"`
}

func (r ShellRequest) RequiresEscalation() bool { return r.SandboxPermissions == "require_escalated" }

func ParseShellRequest(raw json.RawMessage) (ShellRequest, error) {
	r := ShellRequest{SandboxPermissions: "use_default"}
	if err := decodeArgs(raw, &r); err != nil {
		return ShellRequest{}, err
	}
	if strings.ContainsRune(r.Command, 0) {
		return ShellRequest{}, errors.New("command contains a null byte")
	}
	if strings.TrimSpace(r.Command) == "" {
		return ShellRequest{}, errors.New("command cannot be empty")
	}
	if r.RequiresEscalation() {
		if len(strings.TrimSpace(string(r.Justification))) > 2048 {
			return ShellRequest{}, errors.New("justification exceeds 2048 bytes")
		}
		if strings.TrimSpace(string(r.Justification)) == "" {
			return ShellRequest{}, errors.New("require_escalated requires a non-empty justification")
		}
	} else if r.SandboxPermissions != "use_default" {
		return ShellRequest{}, errors.New("sandbox_permissions must be use_default or require_escalated")
	} else if r.Justification != "" {
		return ShellRequest{}, errors.New("justification requires require_escalated")
	}
	return r, nil
}

func executableShell(raw json.RawMessage, env *Env) (ShellRequest, error) {
	r, err := ParseShellRequest(raw)
	if err != nil {
		return ShellRequest{}, err
	}
	if env != nil && env.ApprovedShell != nil {
		if *env.ApprovedShell != r || env.Sandbox != sandbox.ModeOff {
			return ShellRequest{}, errors.New("single-command approval mismatch")
		}
	} else if r.RequiresEscalation() {
		return ShellRequest{}, errors.New("single-command approval required")
	}
	return r, nil
}

type ShellTool struct{}

var _ RichTool = (*ShellTool)(nil)

func (t *ShellTool) Name() string                       { return "shell" }
func (t *ShellTool) Capability() permissions.Capability { return permissions.CapShell }
func (t *ShellTool) Description() string {
	return "Execute a native shell command in the workspace with timeout and full process-group cleanup."
}
func (t *ShellTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {` + shellPermissionsSchema + `
			"command": {"type": "string", "description": "Shell command to execute."},
			"timeout_seconds": {"type": "integer", "description": "Timeout in seconds (default 30, max 300)."}
		},
		"required": ["command"]
	}`)
}

func (t *ShellTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	out, err := t.ExecuteRich(ctx, raw, env)
	return out.Text, err
}

func (t *ShellTool) ExecuteRich(ctx context.Context, raw json.RawMessage, env *Env) (RichOutput, error) {
	args, err := executableShell(raw, env)
	if err != nil {
		return RichOutput{}, err
	}
	timeoutSec := args.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = defaultShellTimeoutSec
	}
	if timeoutSec > maxShellTimeoutSec {
		timeoutSec = maxShellTimeoutSec
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	var ws string
	var sbMode sandbox.Mode
	if env != nil {
		ws = env.Workspace
		sbMode = env.Sandbox
	}
	mode, err := sandbox.ParseMode(string(sbMode))
	if err != nil {
		return RichOutput{}, fmt.Errorf("invalid sandbox mode: %w", err)
	}
	cmd, err := sandbox.BuildShellCommand(mode, ws, args.Command)
	if err != nil {
		return RichOutput{}, fmt.Errorf("build sandbox shell: %w", err)
	}
	var tm *TaskManager
	var session string
	if env != nil {
		tm, session = env.Tasks, env.SessionID
	}
	if tm == nil {
		tm = NewTaskManager()
		defer tm.cleanupTemps()
	}
	if err := tm.configureShell(cmd, session, mode); err != nil {
		return RichOutput{}, err
	}
	cmd.WaitDelay = shellWaitDelay

	outBuf := newBoundedBuffer(maxShellOutputBytes)
	var full *spillBuffer
	var sink io.Writer = outBuf
	if env != nil && env.StoreDir != "" {
		// Keep the whole output as well (bounded by maxSpillBytes) so it can be
		// spilled before the legacy tail-only cut reaches the model.
		full = &spillBuffer{}
		sink = io.MultiWriter(outBuf, full)
	}
	cmd.Stdout = sink
	cmd.Stderr = sink

	var exitCode int
	var timedOut bool
	if env != nil && env.Tasks != nil && poolable(cmd, args.Command, mode) && !tm.shells.isClosed() {
		exitCode, timedOut, err = tm.shells.dispatch(runCtx, cmd, session, args.Command)
		if err != nil {
			return RichOutput{}, fmt.Errorf("shell worker: %w", err)
		}
	} else {
		if err := cmd.Start(); err != nil {
			return RichOutput{}, fmt.Errorf("start shell: %w", err)
		}

		done := make(chan error, 1)
		go func() {
			done <- cmd.Wait()
		}()

		var waitErr error

		select {
		case waitErr = <-done:
		case <-runCtx.Done():
			timedOut = true
			if cmd.Process != nil {
				_ = osport.Kill(cmd.Process.Pid)
			}
			waitErr = <-done
		}

		if waitErr != nil {
			exitCode = 1
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				exitCode = exitErr.ExitCode()
			}
		}
	}
	output := strings.TrimSpace(outBuf.Output())
	if full != nil {
		if result, large := full.summary(env, "shell"); large {
			output = result
		}
	}
	if timedOut {
		out := RichOutput{Text: output, IsError: true}
		if ctx.Err() != nil {
			return out, fmt.Errorf("command cancelled (process group killed)")
		}
		return out, fmt.Errorf("command timed out after %ds (process group killed)\n%s", timeoutSec, output)
	}
	if exitCode != 0 {
		// The wrapper could not apply Landlock in the child even though the parent
		// probe passed (for example a workspace the child cannot open as a rule).
		if mode != sandbox.ModeOff && exitCode == sandboxStartupExit && strings.Contains(output, "sandbox:") {
			return RichOutput{}, fmt.Errorf("sandboxed shell did not start (exit code %d): %s; re-run with --sandbox off or set sandbox=off to run without a sandbox", exitCode, output)
		}
		text := fmt.Sprintf("exit code %d", exitCode)
		if output != "" {
			text += "\n" + output
		}
		return RichOutput{Text: text, IsError: true}, nil
	}
	if output == "" {
		output = "(no output, exit code 0)"
	}
	return RichOutput{Text: output}, nil
}

// --- Background TaskManager ---

type TaskStatus string

const (
	TaskRunning     TaskStatus = "running"
	TaskDone        TaskStatus = "done"
	TaskFailed      TaskStatus = "failed"
	TaskKilled      TaskStatus = "killed"
	TaskInterrupted TaskStatus = "interrupted"
)

type BackgroundTask struct {
	ID        string
	Command   string
	WorkDir   string
	SessionID string
	StartedAt time.Time
	EndedAt   time.Time
	Status    TaskStatus
	ExitCode  int
	PID       int

	mu           sync.Mutex
	cmd          *exec.Cmd
	output       *boundedBuffer
	closeJob     func()
	doneCh       chan struct{}
	auditWritten *bool
	audit        FinalAudit
}

type TaskSnapshot struct {
	AuditWritten *bool      `json:"audit_written,omitempty"`
	ID           string     `json:"id"`
	Command      string     `json:"command"`
	SessionID    string     `json:"session_id,omitempty"`
	WorkDir      string     `json:"work_dir,omitempty"`
	Status       TaskStatus `json:"status"`
	ExitCode     int        `json:"exit_code"`
	PID          int        `json:"pid"`
	StartedAt    time.Time  `json:"started_at"`
	EndedAt      time.Time  `json:"ended_at,omitempty"`
	Output       string     `json:"output,omitempty"`
}

type TaskManager struct {
	shells    shellPool
	subOwner  *taskOwner
	owner     *taskOwner
	mu        sync.Mutex
	nextID    int
	sessionID string
	temps     map[tempKey]ownedTemp
	// active counts tasks in TaskRunning. Lock order is always tm.mu before bt.mu, so
	// a slot is reserved before spawn and released exactly once when a task leaves
	// TaskRunning, whichever of Kill or wait gets there first.
	active int
	tasks  map[string]*BackgroundTask
	order  []string
}

func NewTaskManager() *TaskManager {
	return &TaskManager{
		tasks: make(map[string]*BackgroundTask),
	}
}

func (tm *TaskManager) Start(workDir, command string) (*TaskSnapshot, error) {
	return tm.StartWithSession(workDir, "", command, sandbox.ModeWorkspaceWrite)
}

// SetSession attributes later Start, StartWithSandbox and blank-session
// StartWithSession calls to sessionID.
func (tm *TaskManager) SetSession(sessionID string) {
	tm.mu.Lock()
	tm.sessionID = sessionID
	tm.mu.Unlock()
}

// Session returns the session bound with SetSession, or "" when none is.
func (tm *TaskManager) Session() string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.sessionID
}

func (tm *TaskManager) StartWithSandbox(workDir, command string, mode sandbox.Mode) (*TaskSnapshot, error) {
	return tm.StartWithSession(workDir, "", command, mode)
}

// StartWithSession spawns command in the background under sessionID, falling
// back to the session bound with SetSession when sessionID is blank.
func (tm *TaskManager) StartWithSession(workDir, sessionID, command string, mode sandbox.Mode) (*TaskSnapshot, error) {
	return tm.start(workDir, sessionID, command, mode, nil)
}

func (tm *TaskManager) start(workDir, sessionID, command string, mode sandbox.Mode, audit FinalAudit) (*TaskSnapshot, error) {
	mode, err := sandbox.ParseMode(string(mode))
	if err != nil {
		return nil, err
	}
	cmd, err := sandbox.BuildBackgroundCommand(mode, workDir, command)
	if err != nil {
		return nil, err
	}
	if err := tm.configureShell(cmd, sessionID, mode); err != nil {
		return nil, err
	}
	cmd.WaitDelay = shellWaitDelay
	outBuf := newBoundedBuffer(maxShellOutputBytes)
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf

	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.active >= MaxBackgroundTasks {
		return nil, fmt.Errorf("background task limit reached (%d/%d running); kill one with manage_task and retry", MaxBackgroundTasks, MaxBackgroundTasks)
	}
	if sessionID == "" {
		sessionID = tm.sessionID
	}
	if tm.owner != nil && sessionID != tm.owner.session {
		return nil, errors.New("background session changed")
	}
	if tm.nextID >= math.MaxInt-1 {
		return nil, errors.New("background task IDs exhausted")
	}
	tm.nextID++
	id := fmt.Sprintf("task-%d", tm.nextID)
	bt := &BackgroundTask{
		ID:        id,
		Command:   command,
		WorkDir:   workDir,
		SessionID: sessionID,
		StartedAt: time.Now().UTC(),
		Status:    TaskRunning,
		doneCh:    make(chan struct{}), audit: audit,
		cmd:    cmd,
		output: outBuf,
	}
	tm.tasks[id] = bt
	tm.order = append(tm.order, id)
	if err := tm.saveLocked(); err != nil {
		delete(tm.tasks, id)
		tm.order = tm.order[:len(tm.order)-1]
		return nil, err
	}
	tm.active++
	bt.closeJob, err = sandbox.StartBackground(cmd)
	if err != nil {
		tm.finishLocked(bt, TaskFailed, -1, "start")
		return nil, err
	}
	bt.PID = cmd.Process.Pid
	go tm.wait(bt)

	snap := bt.snapshot(false)
	return &snap, nil
}

// wait records how a started task ended. Kill may have claimed the transition already.
func (tm *TaskManager) wait(bt *BackgroundTask) {
	err := bt.cmd.Wait()
	if bt.closeJob != nil {
		bt.closeJob()
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	status, code := TaskDone, 0
	if err != nil {
		status = TaskFailed
		if bt.cmd.ProcessState != nil {
			code = bt.cmd.ProcessState.ExitCode()
		}
		if code == 0 {
			code = 1
		}
	}
	tm.finishLocked(bt, status, code, "monitor")
}

func (tm *TaskManager) finishLocked(bt *BackgroundTask, status TaskStatus, code int, origin string) {
	if bt.Status != TaskRunning {
		return
	}
	bt.mu.Lock()
	bt.Status = status
	bt.ExitCode = code
	bt.EndedAt = time.Now().UTC()
	tm.active--
	tm.pruneCompletedLocked()
	if err := tm.saveLocked(); err != nil {
		logging.Error("background.persist_failed")
	}
	defer bt.mu.Unlock()
	bt.writeFinal(bt.audit, origin)
	close(bt.doneCh)
}

// pruneCompletedLocked drops finished tasks beyond MaxCompletedBackgroundTasks,
// least recently finished first, so a long-running task that started before the
// kept ones still survives its own completion. All transitions hold tm.mu.
func (tm *TaskManager) pruneCompletedLocked() {
	type finishedTask struct {
		id      string
		endedAt time.Time
	}
	var finished []finishedTask
	for _, id := range tm.order {
		bt := tm.tasks[id]
		if bt == nil {
			continue
		}
		endedAt, running := bt.EndedAt, bt.Status == TaskRunning
		if !running {
			finished = append(finished, finishedTask{id, endedAt})
		}
	}
	if len(finished) <= MaxCompletedBackgroundTasks {
		return
	}
	slices.SortStableFunc(finished, func(a, b finishedTask) int { return a.endedAt.Compare(b.endedAt) })
	drop := make(map[string]bool)
	for _, f := range finished[:len(finished)-MaxCompletedBackgroundTasks] {
		drop[f.id] = true
		delete(tm.tasks, f.id)
	}
	tm.order = slices.DeleteFunc(tm.order, func(id string) bool { return drop[id] })
}

func (bt *BackgroundTask) snapshot(includeOutput bool) TaskSnapshot {
	bt.mu.Lock()
	defer bt.mu.Unlock()
	s := TaskSnapshot{
		AuditWritten: bt.auditWritten,
		ID:           bt.ID,
		Command:      bt.Command,
		SessionID:    bt.SessionID,
		WorkDir:      bt.WorkDir,
		Status:       bt.Status,
		ExitCode:     bt.ExitCode,
		PID:          bt.PID,
		StartedAt:    bt.StartedAt,
		EndedAt:      bt.EndedAt,
	}
	if includeOutput && bt.output != nil {
		s.Output = bt.output.Output()
	}
	return s
}

func (tm *TaskManager) List() []TaskSnapshot {
	tm.mu.Lock()
	ids := append([]string(nil), tm.order...)
	tasks := make([]*BackgroundTask, 0, len(ids))
	for _, id := range ids {
		if t, ok := tm.tasks[id]; ok {
			tasks = append(tasks, t)
		}
	}
	tm.mu.Unlock()

	out := make([]TaskSnapshot, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, t.snapshot(false))
	}
	return out
}

func (tm *TaskManager) Status(id string) (*TaskSnapshot, error) {
	tm.mu.Lock()
	bt, ok := tm.tasks[id]
	tm.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("task %q not found", id)
	}
	snap := bt.snapshot(true)
	return &snap, nil
}

func (tm *TaskManager) Kill(id string) error {
	_, err := tm.stop(id, "kill")
	return err
}

func (tm *TaskManager) stop(id, origin string) (TaskSnapshot, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	bt, ok := tm.tasks[id]
	if !ok {
		return TaskSnapshot{}, fmt.Errorf("task %q not found", id)
	}
	tm.stopLocked(bt, origin)
	return bt.snapshot(false), nil
}

func (tm *TaskManager) stopLocked(bt *BackgroundTask, origin string) {
	if bt.Status == TaskRunning {
		if bt.closeJob != nil {
			bt.closeJob()
		} else if bt.PID > 0 {
			_ = osport.Kill(bt.PID)
		}
		tm.finishLocked(bt, TaskKilled, 0, origin)
	}
}

func (tm *TaskManager) KillAll() {
	defer tm.cleanupTemps()
	for _, s := range tm.List() {
		if s.Status == TaskRunning {
			_, _ = tm.stop(s.ID, "clear")
		}
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.subOwner != nil {
		tm.subOwner.close()
		tm.subOwner = nil
	}
	if tm.owner != nil && tm.active == 0 {
		tm.owner.close()
		tm.owner = nil
	}
}

// --- background_run ---

type BackgroundRunTool struct{}

func (t *BackgroundRunTool) Name() string                       { return "background_run" }
func (t *BackgroundRunTool) Capability() permissions.Capability { return permissions.CapShell }
func (t *BackgroundRunTool) Description() string {
	return "Start a long-running shell command asynchronously in the background and return its task_id."
}
func (t *BackgroundRunTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {` + shellPermissionsSchema + `
			"command": {"type": "string", "description": "Shell command to run in the background."}
		},
		"required": ["command"]
	}`)
}

func (t *BackgroundRunTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	args, err := executableShell(raw, env)
	if err != nil {
		return "", err
	}
	if env == nil || env.Tasks == nil {
		return "", errors.New("task manager not initialized")
	}
	sbMode := sandbox.ModeWorkspaceWrite
	if env.Sandbox != "" {
		sbMode = env.Sandbox
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	snap, err := env.Tasks.start(env.Workspace, env.SessionID, args.Command, sbMode, env.FinalAudit)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("started %s (pid=%d): %s", snap.ID, snap.PID, snap.Command), nil
}

// --- manage_task ---

type ManageTaskTool struct{}

func (t *ManageTaskTool) Name() string                       { return "manage_task" }
func (t *ManageTaskTool) Capability() permissions.Capability { return permissions.CapShell }
func (t *ManageTaskTool) Description() string {
	return "List, inspect, wait for, kill or clear background tasks. Verify stopped tasks with file checks. Exit code, process_running or window_title alone are not business verification."
}
func (t *ManageTaskTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"action": {"type": "string", "enum": ["list", "status", "kill","clear","wait","verify","subagents"]},
   "timeout_secs":{"type":"integer","default":10,"maximum":60},
   "path":{"type":"string"},"sha256":{"type":"string"},
   "checks":{"type":"array","minItems":1,"maxItems":16,"items":{"type":"object","required":["kind"],"properties":{"kind":{"enum":["exit_code","non_empty","file_size","file_exists","sha256","regex","json_field","process_running","window_title"]},"path":{"type":"string"},"expected":{},"pattern":{"type":"string","description":"Regex over the file, or over visible top-level window titles for window_title; a window_title check fails where titles cannot be read."},"name":{"type":"string","minLength":1,"maxLength":128,"description":"Executable name only, without paths or control characters."},"min_bytes":{"type":"integer"},"max_bytes":{"type":"integer"},"pointer":{"type":"string"},"exists":{"type":"boolean"},"equals":{}}}},
			"task_id": {"type": "string"}
		},
		"required": ["action"]
	}`)
}

func (t *ManageTaskTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args ManageArgs
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	if env == nil || env.Tasks == nil {
		return "", errors.New("task manager not initialized")
	}

	switch args.Action {
	case "subagents":
		return env.Tasks.listSubagents(env.SessionID)
	case "verify":
		return args.verify(env)
	case "wait":
		seconds := args.TimeoutSecs
		if seconds <= 0 {
			seconds = 10
		}
		s, err := env.Tasks.Wait(ctx, args.TaskID, time.Duration(min(seconds, 60))*time.Second)
		if err != nil {
			return "", err
		}
		return taskReply(s, s.Status == TaskRunning)
	case "clear":
		return env.Tasks.clear(args.TaskID)
	case "list":
		list := env.Tasks.List()
		if len(list) == 0 {
			return "(no background tasks)", nil
		}
		var out strings.Builder
		for _, s := range list {
			fmt.Fprintf(&out, "%s [%s] pid=%d cmd=%q\n", s.ID, s.Status, s.PID, s.Command)
		}
		return out.String(), nil
	case "status":
		if args.TaskID == "" {
			return "", errors.New("task_id is required for status")
		}
		s, err := env.Tasks.Status(args.TaskID)
		if err != nil {
			return "", err
		}
		if s.Status == TaskInterrupted || (s.AuditWritten != nil && !*s.AuditWritten) {
			return taskReply(s, false)
		}
		out := strings.TrimSpace(s.Output)
		if out == "" {
			out = "(no output yet)"
		}
		return fmt.Sprintf("%s [%s] exit=%d pid=%d\n%s", s.ID, s.Status, s.ExitCode, s.PID, out), nil
	case "kill":
		if args.TaskID == "" {
			return "", errors.New("task_id is required for kill")
		}
		s, err := env.Tasks.stop(args.TaskID, "kill")
		if err != nil {
			return "", err
		}
		if s.AuditWritten != nil && !*s.AuditWritten {
			return taskReply(&s, false)
		}
		return fmt.Sprintf("killed %s", args.TaskID), nil
	default:
		return "", fmt.Errorf("unknown action %q", args.Action)
	}
}

func taskReply(s *TaskSnapshot, timedOut bool) (string, error) {
	result := map[string]any{"task_id": s.ID, "status": s.Status, "exit_code": s.processCode(), "timed_out": timedOut}
	if s.Status == TaskInterrupted {
		result["finished_at"] = nil
	}
	if s.AuditWritten != nil {
		result["audit_written"] = *s.AuditWritten
	}
	b, err := json.Marshal(result)
	return string(b), err
}

func (s TaskSnapshot) processCode() *int {
	if s.Status != TaskDone && s.Status != TaskFailed {
		return nil
	}
	return &s.ExitCode
}

func (tm *TaskManager) Wait(ctx context.Context, id string, timeout time.Duration) (*TaskSnapshot, error) {
	tm.mu.Lock()
	bt := tm.tasks[id]
	tm.mu.Unlock()
	if bt == nil {
		return nil, fmt.Errorf("task %q not found", id)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-bt.doneCh:
	case <-timer.C:
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	s := bt.snapshot(false)
	return &s, nil
}

func (tm *TaskManager) clear(id string) (string, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if id != "" && tm.tasks[id] == nil {
		return "", errors.New("task not found")
	}
	ok := true
	for _, key := range slices.Clone(tm.order) {
		bt := tm.tasks[key]
		if bt == nil || id != "" && key != id {
			continue
		}
		tm.stopLocked(bt, "clear")
		if bt.auditWritten != nil && !*bt.auditWritten {
			ok = false
		}
	}
	tm.order = slices.DeleteFunc(tm.order, func(k string) bool {
		if id != "" && k != id {
			return false
		}
		delete(tm.tasks, k)
		return true
	})
	if err := tm.saveLocked(); err != nil {
		return "", err
	}
	return fmt.Sprintf(`{"status":"cleared","audit_written":%t}`, ok), nil
}
