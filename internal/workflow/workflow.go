package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/king-ly01/lyonex/internal/osport"
	"github.com/king-ly01/lyonex/internal/sandbox"
)

const (
	maxNodeOutputBytes    = 64 * 1024
	defaultTimeoutSecs    = 120
	maxTimeoutSecs        = 3600
	defaultMaxConcurrency = 4
	maxConcurrencyLimit   = 16
)

type NodeKind string

const (
	KindShell    NodeKind = "shell"
	KindAgent    NodeKind = "agent"
	KindApproval NodeKind = "approval"
)

func parseNodeKind(raw string) (NodeKind, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "shell":
		return KindShell, nil
	case "agent", "llm":
		return KindAgent, nil
	case "approval", "gate":
		return KindApproval, nil
	default:
		return "", fmt.Errorf("unsupported workflow node kind: %q", raw)
	}
}

type Spec struct {
	Name           string `json:"name"`
	MaxConcurrency int    `json:"max_concurrency,omitempty"`
	Nodes          []Node `json:"nodes"`
}

type Node struct {
	ID          string   `json:"id"`
	Kind        NodeKind `json:"kind,omitempty"`
	DependsOn   []string `json:"depends_on,omitempty"`
	Command     string   `json:"command,omitempty"`
	Prompt      string   `json:"prompt,omitempty"`
	Agent       string   `json:"agent,omitempty"`
	TimeoutSecs int      `json:"timeout_secs,omitempty"`
	Description string   `json:"description,omitempty"`
}

type NodeStatus string

const (
	StatusPending          NodeStatus = "pending"
	StatusCompleted        NodeStatus = "completed"
	StatusFailed           NodeStatus = "failed"
	StatusAwaitingApproval NodeStatus = "awaiting_approval"
)

type NodeRunState struct {
	Status    NodeStatus `json:"status"`
	Output    string     `json:"output"`
	ElapsedMS int64      `json:"elapsed_ms"`
}

type RunState struct {
	RunID       string                  `json:"run_id"`
	Name        string                  `json:"name"`
	Workspace   string                  `json:"workspace,omitempty"`
	SandboxMode sandbox.Mode            `json:"sandbox_mode,omitempty"`
	Spec        Spec                    `json:"spec"`
	Nodes       map[string]NodeRunState `json:"nodes"`
	UpdatedMS   int64                   `json:"updated_ms"`
}

type AgentRunner func(node Node, renderedPrompt string) (string, error)

type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func canonicalWS(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	if real, err := filepath.EvalSymlinks(clean); err == nil {
		return real
	}
	return clean
}

func WorkflowsRoot() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "lyonex", "workflows")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "lyonex", "workflows")
	}
	return filepath.Join(".lyonex", "workflows")
}

func utf8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

func truncateOutput(s string) string {
	if len(s) <= maxNodeOutputBytes {
		return s
	}
	return utf8Prefix(s, maxNodeOutputBytes) + "...[truncated]"
}

func expandDepTemplates(tmpl string, deps map[string]string) string {
	out := tmpl
	for id, val := range deps {
		placeholder := "{{dep." + id + "}}"
		if strings.Contains(out, placeholder) {
			out = strings.ReplaceAll(out, placeholder, utf8Prefix(val, 4096))
		}
	}
	return out
}

func TopologicalWaves(spec Spec) ([][]string, error) {
	if len(spec.Nodes) == 0 {
		return nil, errors.New("workflow has no nodes")
	}
	ids := map[string]bool{}
	indegree := map[string]int{}
	dependents := map[string][]string{}
	for _, n := range spec.Nodes {
		if strings.TrimSpace(n.ID) == "" {
			return nil, errors.New("workflow node id cannot be empty")
		}
		if _, err := parseNodeKind(string(n.Kind)); err != nil {
			return nil, err
		}
		if ids[n.ID] {
			return nil, fmt.Errorf("duplicate workflow node id: %s", n.ID)
		}
		ids[n.ID] = true
		indegree[n.ID] = 0
	}
	for _, n := range spec.Nodes {
		for _, dep := range n.DependsOn {
			if !ids[dep] {
				return nil, fmt.Errorf("node %q depends on unknown node %q", n.ID, dep)
			}
			indegree[n.ID]++
			dependents[dep] = append(dependents[dep], n.ID)
		}
	}

	var queue []string
	for id, deg := range indegree {
		if deg == 0 {
			queue = append(queue, id)
		}
	}
	sort.Strings(queue)

	var waves [][]string
	visited := 0
	for len(queue) > 0 {
		wave := append([]string(nil), queue...)
		sort.Strings(wave)
		visited += len(wave)
		waves = append(waves, wave)
		var next []string
		for _, id := range wave {
			for _, child := range dependents[id] {
				indegree[child]--
				if indegree[child] == 0 {
					next = append(next, child)
				}
			}
		}
		sort.Strings(next)
		queue = next
	}
	if visited != len(spec.Nodes) {
		return nil, errors.New("workflow cycle detected")
	}
	return waves, nil
}

// validRunID accepts the identifiers Lyonex generates (`wf-<unix-ms>`) and simple
// test names: letters, digits, `-` and `_`, nothing that could name a path outside
// the runs directory.
func validRunID(runID string) bool {
	if runID == "" || len(runID) > 128 {
		return false
	}
	for _, r := range runID {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func errInvalidRunID(runID string) error {
	return fmt.Errorf("invalid workflow run id %q", runID)
}

func SaveRun(dir string, st RunState) error {
	if !validRunID(st.RunID) {
		return errInvalidRunID(st.RunID)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, st.RunID+".json.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, st.RunID+".json"))
}

func LoadRun(dir, runID string) (RunState, error) {
	if !validRunID(runID) {
		return RunState{}, errInvalidRunID(runID)
	}
	raw, err := os.ReadFile(filepath.Join(dir, runID+".json"))
	if err != nil {
		return RunState{}, err
	}
	var st RunState
	if err := json.Unmarshal(raw, &st); err != nil {
		return RunState{}, err
	}
	if st.RunID != runID {
		return RunState{}, errInvalidRunID(runID)
	}
	if st.Nodes == nil {
		st.Nodes = map[string]NodeRunState{}
	}
	return st, nil
}

func ListRuns(dir string) []RunState {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var runs []RunState
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if !validRunID(id) {
			continue
		}
		if r, err := LoadRun(dir, id); err == nil {
			runs = append(runs, r)
		}
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].UpdatedMS > runs[j].UpdatedMS })
	return runs
}

// CheckApprove reports whether nodeID of st can be approved from expectedCwd,
// without changing st. ApproveNode applies the same check before it writes.
func CheckApprove(st RunState, nodeID, expectedCwd string) error {
	if err := st.CheckWorkspace(expectedCwd); err != nil {
		return err
	}
	entry, ok := st.Nodes[nodeID]
	if !ok {
		return fmt.Errorf("workflow node %q not found in run %q", nodeID, st.RunID)
	}
	if entry.Status != StatusAwaitingApproval {
		return fmt.Errorf("workflow node %q is not awaiting approval (status: %s)", nodeID, entry.Status)
	}
	return nil
}

func ApproveNode(dir, runID, nodeID, expectedCwd string) (RunState, error) {
	st, err := LoadRun(dir, runID)
	if err != nil {
		return RunState{}, err
	}
	if err := CheckApprove(st, nodeID, expectedCwd); err != nil {
		return RunState{}, err
	}
	entry := st.Nodes[nodeID]
	entry.Status = StatusCompleted
	entry.Output = "approved"
	st.Nodes[nodeID] = entry
	st.UpdatedMS = time.Now().UnixMilli()
	if err := SaveRun(dir, st); err != nil {
		return RunState{}, err
	}
	return st, nil
}

func (st RunState) CheckWorkspace(cwd string) error {
	if st.Workspace != "" && canonicalWS(st.Workspace) != canonicalWS(cwd) {
		return fmt.Errorf("workflow %q belongs to workspace %q; refusing cross-workspace resume from %q", st.RunID, st.Workspace, cwd)
	}
	return nil
}

// RunnableShellNodes lists the shell nodes the next execution of st may run, in
// execution order. A wave that holds an approval node halts the run, so nothing
// behind the first gate that has not completed can run yet. assumeApproved names
// a gate the caller is about to approve, which lifts that halt for this call.
func RunnableShellNodes(st RunState, assumeApproved string) ([]Node, error) {
	waves, err := TopologicalWaves(st.Spec)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Node, len(st.Spec.Nodes))
	for _, n := range st.Spec.Nodes {
		byID[n.ID] = n
	}
	var pending []Node
	for _, wave := range waves {
		gate := false
		for _, id := range wave {
			if id == assumeApproved || st.Nodes[id].Status == StatusCompleted {
				continue
			}
			n := byID[id]
			if kind, _ := parseNodeKind(string(n.Kind)); kind == KindApproval || kind == KindAgent {
				gate = true
			} else if kind == KindShell {
				pending = append(pending, n)
			}
		}
		if gate {
			break
		}
	}
	return pending, nil
}

func depEnvKey(dep string) string {
	var b strings.Builder
	b.WriteString("LYONEX_WF_DEP_")
	for _, r := range dep {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return strings.ToUpper(b.String())
}

func ExecuteOrResume(dir, runID string, spec Spec, cwd string, mode sandbox.Mode) (RunState, error) {
	return ExecuteOrResumeWithRunner(dir, runID, spec, cwd, mode, nil)
}

// ExecuteOrResumeWithRunner runs hybrid DAG nodes (`shell`, `agent`, `approval`) under
// sandbox.BuildShellCommand, enforcing bounded concurrency, per-node timeouts, and
// per-node atomic persistence.
func ExecuteOrResumeWithRunner(dir, runID string, spec Spec, cwd string, mode sandbox.Mode, runner AgentRunner) (RunState, error) {
	state, err := LoadRun(dir, runID)
	if err != nil && !os.IsNotExist(err) {
		return RunState{}, err
	}
	state.Spec = spec
	return executeSnapshot(dir, runID, state, cwd, mode, runner, "", nil)
}

// Use the reviewed snapshot throughout. Reloading after approval could substitute another command.
func ExecuteReviewed(dir, runID string, state RunState, cwd string, mode sandbox.Mode, gate string, check func(Node) error) (RunState, error) {
	return executeSnapshot(dir, runID, state, cwd, mode, nil, gate, check)
}

func executeSnapshot(dir, runID string, state RunState, cwd string, mode sandbox.Mode, runner AgentRunner, gate string, check func(Node) error) (RunState, error) {
	spec := state.Spec

	if !validRunID(runID) || (state.RunID != "" && state.RunID != runID) {
		return RunState{}, errInvalidRunID(runID)
	}
	waves, err := TopologicalWaves(spec)
	if err != nil {
		return RunState{}, err
	}
	parsedMode, err := sandbox.ParseMode(string(mode))
	if err != nil {
		return RunState{}, err
	}
	maxConc := spec.MaxConcurrency
	if maxConc <= 0 {
		maxConc = defaultMaxConcurrency
	}
	if maxConc > maxConcurrencyLimit {
		maxConc = maxConcurrencyLimit
	}

	nodeMap := map[string]Node{}
	for _, n := range spec.Nodes {
		nodeMap[n.ID] = n
	}
	if state.RunID == "" {
		state = RunState{
			RunID:       runID,
			Name:        spec.Name,
			Workspace:   canonicalWS(cwd),
			SandboxMode: parsedMode,
			Spec:        spec,
			Nodes:       map[string]NodeRunState{},
			UpdatedMS:   time.Now().UnixMilli(),
		}
		for _, n := range spec.Nodes {
			state.Nodes[n.ID] = NodeRunState{Status: StatusPending}
		}
	}

	effectiveMode := parsedMode
	if state.SandboxMode != "" {
		effectiveMode = sandbox.Stricter(parsedMode, state.SandboxMode)
	}
	state.SandboxMode = effectiveMode
	if err := state.CheckWorkspace(cwd); err != nil {
		return RunState{}, err
	}
	if state.Workspace == "" {
		state.Workspace = canonicalWS(cwd)
	}

	if gate != "" {
		if err := CheckApprove(state, gate, cwd); err != nil {
			return RunState{}, err
		}
		entry := state.Nodes[gate]
		entry.Status = StatusCompleted
		entry.Output = "approved"
		state.Nodes[gate] = entry
		state.UpdatedMS = time.Now().UnixMilli()
		if err := SaveRun(dir, state); err != nil {
			return RunState{}, err
		}
	}
	var mu sync.Mutex
	for _, wave := range waves {
		var toRun []Node
		depOutputs := map[string]string{}
		mu.Lock()
		for _, id := range wave {
			if state.Nodes[id].Status != StatusCompleted {
				toRun = append(toRun, nodeMap[id])
			}
		}
		for k, v := range state.Nodes {
			if v.Status == StatusCompleted {
				depOutputs[k] = v.Output
			}
		}
		mu.Unlock()
		if len(toRun) == 0 {
			continue
		}

		sem := make(chan struct{}, maxConc)
		var wg sync.WaitGroup
		waveHalted := false
		var saveErr error

		for _, node := range toRun {
			wg.Add(1)
			go func(n Node) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				start := time.Now()
				kind, _ := parseNodeKind(string(n.Kind))
				var st NodeRunState

				switch kind {
				case KindApproval:
					msg := n.Description
					if msg == "" {
						msg = "awaiting manual approval"
					}
					st = NodeRunState{
						Status:    StatusAwaitingApproval,
						Output:    msg,
						ElapsedMS: 0,
					}
				case KindAgent:
					rendered := expandDepTemplates(n.Prompt, depOutputs)
					if runner == nil {
						st = NodeRunState{
							Status:    StatusFailed,
							Output:    "agent runner unavailable (no active model configured)",
							ElapsedMS: time.Since(start).Milliseconds(),
						}
					} else {
						out, runErr := runner(n, rendered)
						if runErr != nil {
							st = NodeRunState{
								Status:    StatusFailed,
								Output:    runErr.Error(),
								ElapsedMS: time.Since(start).Milliseconds(),
							}
						} else {
							st = NodeRunState{
								Status:    StatusCompleted,
								Output:    truncateOutput(strings.TrimSpace(out)),
								ElapsedMS: time.Since(start).Milliseconds(),
							}
						}
					}
				default:
					if check != nil {
						if err := check(n); err != nil {
							st = NodeRunState{Status: StatusFailed, Output: err.Error()}
							break
						}
					}
					timeoutSecs := n.TimeoutSecs
					if timeoutSecs <= 0 {
						timeoutSecs = defaultTimeoutSecs
					}
					if timeoutSecs > maxTimeoutSecs {
						timeoutSecs = maxTimeoutSecs
					}
					cmd, buildErr := sandbox.BuildShellCommand(effectiveMode, cwd, n.Command)
					if buildErr != nil {
						st = NodeRunState{
							Status:    StatusFailed,
							Output:    buildErr.Error(),
							ElapsedMS: time.Since(start).Milliseconds(),
						}
					} else {
						env := cmd.Env
						if len(env) == 0 {
							env = os.Environ()
						}
						for _, dep := range n.DependsOn {
							if val, ok := depOutputs[dep]; ok {
								env = append(env, depEnvKey(dep)+"="+utf8Prefix(val, 4096))
							}
						}
						cmd.Env = env

						outBuf := &limitedBuffer{max: maxNodeOutputBytes + 1024}
						cmd.Stdout = outBuf
						cmd.Stderr = outBuf
						if startErr := cmd.Start(); startErr != nil {
							st = NodeRunState{
								Status:    StatusFailed,
								Output:    startErr.Error(),
								ElapsedMS: time.Since(start).Milliseconds(),
							}
						} else {
							ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSecs)*time.Second)
							defer cancel()
							waitCh := make(chan error, 1)
							go func() {
								waitCh <- cmd.Wait()
							}()
							select {
							case waitErr := <-waitCh:
								st = NodeRunState{
									Status:    StatusCompleted,
									Output:    truncateOutput(strings.TrimSpace(outBuf.String())),
									ElapsedMS: time.Since(start).Milliseconds(),
								}
								if waitErr != nil {
									st.Status = StatusFailed
									if st.Output == "" {
										st.Output = waitErr.Error()
									}
								}
							case <-ctx.Done():
								if cmd.Process != nil {
									_ = osport.Kill(cmd.Process.Pid)
									_ = cmd.Process.Kill()
								}
								select {
								case <-waitCh:
								case <-time.After(500 * time.Millisecond):
								}
								st = NodeRunState{
									Status:    StatusFailed,
									Output:    fmt.Sprintf("workflow node timed out after %ds", timeoutSecs),
									ElapsedMS: time.Since(start).Milliseconds(),
								}
							}
						}
					}
				}

				mu.Lock()
				state.Nodes[n.ID] = st
				state.UpdatedMS = time.Now().UnixMilli()
				if st.Status == StatusFailed || st.Status == StatusAwaitingApproval {
					waveHalted = true
				}
				if err := SaveRun(dir, state); err != nil && saveErr == nil {
					saveErr = fmt.Errorf("failed to persist workflow state: %w", err)
				}
				mu.Unlock()
			}(node)
		}
		wg.Wait()
		if saveErr != nil {
			return state, saveErr
		}
		if waveHalted {
			return state, nil
		}
	}
	return state, nil
}

func FormatRun(st RunState) string {
	done, failed := 0, 0
	var awaiting []string
	names := make([]string, 0, len(st.Nodes))
	for id, n := range st.Nodes {
		names = append(names, id)
		switch n.Status {
		case StatusCompleted:
			done++
		case StatusFailed:
			failed++
		case StatusAwaitingApproval:
			awaiting = append(awaiting, id)
		}
	}
	sort.Strings(names)
	sort.Strings(awaiting)
	var b strings.Builder
	fmt.Fprintf(&b, "Workflow %s [run_id: %s · sandbox: %s] · %d/%d completed",
		st.Name, st.RunID, st.SandboxMode, done, len(st.Nodes))
	if failed > 0 {
		fmt.Fprintf(&b, " · %d failed (resume with /workflow resume %s)", failed, st.RunID)
	}
	if len(awaiting) > 0 {
		fmt.Fprintf(&b, " · awaiting approval: %s (approve with /workflow approve %s <node_id>)", strings.Join(awaiting, ", "), st.RunID)
	}
	for _, id := range names {
		n := st.Nodes[id]
		icon := "○"
		switch n.Status {
		case StatusCompleted:
			icon = "✓"
		case StatusFailed:
			icon = "✗"
		case StatusAwaitingApproval:
			icon = "⏸"
		}
		fmt.Fprintf(&b, "\n  %s %s (%dms)", icon, id, n.ElapsedMS)
	}
	return b.String()
}
