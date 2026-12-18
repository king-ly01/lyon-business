package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/king-ly01/lyonex/internal/osport"
)

type Spec struct {
	Name  string `json:"name"`
	Nodes []Node `json:"nodes"`
}

type Node struct {
	ID          string   `json:"id"`
	DependsOn   []string `json:"depends_on,omitempty"`
	Command     string   `json:"command"`
	Description string   `json:"description,omitempty"`
}

type NodeStatus string

const (
	StatusPending   NodeStatus = "pending"
	StatusCompleted NodeStatus = "completed"
	StatusFailed    NodeStatus = "failed"
)

type NodeRunState struct {
	Status    NodeStatus `json:"status"`
	Output    string     `json:"output"`
	ElapsedMS int64      `json:"elapsed_ms"`
}

type RunState struct {
	RunID     string                  `json:"run_id"`
	Name      string                  `json:"name"`
	Spec      Spec                    `json:"spec"`
	Nodes     map[string]NodeRunState `json:"nodes"`
	UpdatedMS int64                   `json:"updated_ms"`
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

func SaveRun(dir string, st RunState) error {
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
	raw, err := os.ReadFile(filepath.Join(dir, runID+".json"))
	if err != nil {
		return RunState{}, err
	}
	var st RunState
	if err := json.Unmarshal(raw, &st); err != nil {
		return RunState{}, err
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
		if r, err := LoadRun(dir, id); err == nil {
			runs = append(runs, r)
		}
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].UpdatedMS > runs[j].UpdatedMS })
	return runs
}

func ExecuteOrResume(dir, runID string, spec Spec, cwd string) (RunState, error) {
	waves, err := TopologicalWaves(spec)
	if err != nil {
		return RunState{}, err
	}
	nodeMap := map[string]Node{}
	for _, n := range spec.Nodes {
		nodeMap[n.ID] = n
	}
	state, err := LoadRun(dir, runID)
	if err != nil {
		state = RunState{
			RunID:     runID,
			Name:      spec.Name,
			Spec:      spec,
			Nodes:     map[string]NodeRunState{},
			UpdatedMS: time.Now().UnixMilli(),
		}
		for _, n := range spec.Nodes {
			state.Nodes[n.ID] = NodeRunState{Status: StatusPending}
		}
	}

	for _, wave := range waves {
		var toRun []Node
		for _, id := range wave {
			if state.Nodes[id].Status != StatusCompleted {
				toRun = append(toRun, nodeMap[id])
			}
		}
		if len(toRun) == 0 {
			continue
		}

		var mu sync.Mutex
		var wg sync.WaitGroup
		waveFailed := false
		for _, node := range toRun {
			wg.Add(1)
			go func(n Node) {
				defer wg.Done()
				start := time.Now()
				cmd := osport.Shell(n.Command)
				cmd.Dir = cwd
				out, runErr := cmd.CombinedOutput()
				elapsed := time.Since(start).Milliseconds()
				st := NodeRunState{
					Status:    StatusCompleted,
					Output:    strings.TrimSpace(string(out)),
					ElapsedMS: elapsed,
				}
				if runErr != nil {
					st.Status = StatusFailed
					if st.Output == "" {
						st.Output = runErr.Error()
					}
				}
				mu.Lock()
				state.Nodes[n.ID] = st
				if st.Status == StatusFailed {
					waveFailed = true
				}
				mu.Unlock()
			}(node)
		}
		wg.Wait()
		state.UpdatedMS = time.Now().UnixMilli()
		if err := SaveRun(dir, state); err != nil {
			return state, err
		}
		if waveFailed {
			return state, nil
		}
	}
	return state, nil
}

func FormatRun(st RunState) string {
	done, failed := 0, 0
	names := make([]string, 0, len(st.Nodes))
	for id, n := range st.Nodes {
		names = append(names, id)
		if n.Status == StatusCompleted {
			done++
		} else if n.Status == StatusFailed {
			failed++
		}
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "Workflow %s [run_id: %s] · %d/%d completed", st.Name, st.RunID, done, len(st.Nodes))
	if failed > 0 {
		fmt.Fprintf(&b, " · %d failed (resume with /workflow resume %s)", failed, st.RunID)
	}
	for _, id := range names {
		n := st.Nodes[id]
		icon := "○"
		if n.Status == StatusCompleted {
			icon = "✓"
		} else if n.Status == StatusFailed {
			icon = "✗"
		}
		fmt.Fprintf(&b, "\n  %s %s (%dms)", icon, id, n.ElapsedMS)
	}
	return b.String()
}
