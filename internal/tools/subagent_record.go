package tools

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"time"

	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/store"
)

type SubagentRecord struct {
	ID            string                  `json:"id"`
	TaskHash      string                  `json:"task_hash"`
	Agent         string                  `json:"agent"`
	PermissionCap permissions.DelegateCap `json:"permission_cap"`
	Status        string                  `json:"status"`
	WorktreePath  string                  `json:"worktree_path,omitempty"`
	Branch        string                  `json:"branch,omitempty"`
	StartedAt     int64                   `json:"started_at"`
	FinishedAt    *int64                  `json:"finished_at"`
	TimeoutSecs   int                     `json:"timeout_secs"`
	VerifyPassed  *bool                   `json:"verify_passed"`
	VerifyRounds  int                     `json:"verify_rounds"`
}

const maxSubagents = 64
const maxSubagentBytes = 128 << 10

var agentLabel = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,64}$`)
var taskDigest = regexp.MustCompile(`^[0-9a-f]{16}$`)

func NewSubagentRecord(prompt, agent string, seconds int, p *permissions.Manager) SubagentRecord {
	hash := sha256.Sum256([]byte(prompt))
	if !agentLabel.MatchString(agent) {
		agent = "default"
	}
	return SubagentRecord{
		TaskHash: fmt.Sprintf("%x", hash[:8]), Agent: agent, StartedAt: time.Now().UnixMilli(),
		Status: "running", TimeoutSecs: seconds,
		PermissionCap: permissions.DelegateCap{
			Mode: p.EffectiveMode(), Sandbox: p.EffectiveSandbox(),
			Read: p.EffectiveRule(permissions.CapRead), Write: p.EffectiveRule(permissions.CapWrite), Shell: p.EffectiveRule(permissions.CapShell),
		},
	}
}

func readSubagents(path string) ([]SubagentRecord, error) {
	f, err := OpenReadNoFollow(path)
	if errors.Is(err, os.ErrNotExist) {
		return []SubagentRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err = store.CheckPrivateFile(f); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSubagentBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSubagentBytes {
		return nil, os.ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	var rows []SubagentRecord
	if d.Decode(&rows) != nil || rows == nil || len(rows) > maxSubagents || d.Decode(new(any)) != io.EOF {
		return nil, os.ErrInvalid
	}
	for i, r := range rows {
		if r.ID != fmt.Sprintf("sub-%d", i+1) || !taskDigest.MatchString(r.TaskHash) || !r.PermissionCap.Valid() || !agentLabel.MatchString(r.Agent) || r.TimeoutSecs < 1 || r.TimeoutSecs > 600 || r.VerifyRounds < 0 || r.VerifyRounds > 4 {
			return nil, os.ErrInvalid
		}
		switch r.Status {
		case "running", "completed", "verified", "verification_failed", "failed", "interrupted", "timed_out", "cancelled":
		default:
			return nil, os.ErrInvalid
		}
	}
	return rows, nil
}

func (r SubagentRecord) Audit(s *store.Store, session, origin string) error {
	return s.Audit(store.AuditEvent{Stage: "subagent_final", Origin: origin, Tool: "delegate", Session: session, Operation: r.TaskHash, TaskID: r.ID, Status: r.Status, Outcome: r.Status, Policy: string(r.PermissionCap.Sandbox), Passed: r.VerifyPassed, BusinessVerified: r.VerifyPassed})
}

func (tm *TaskManager) RecoverSubagents(s *store.Store, session string) error {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.bindSubagents(s, session)
}

func (tm *TaskManager) bindSubagents(s *store.Store, session string) error {
	if o := tm.subOwner; o != nil && o.session == session && o.store == s {
		return nil
	}
	path, err := s.SubagentPath(session)
	if err != nil {
		return err
	}
	lock, err := claimRecord(path + ".lock")
	if err != nil {
		return err
	}
	o := &taskOwner{s, session, lock}
	rows, err := readSubagents(path)
	if err != nil {
		o.close()
		return err
	}
	var changed []SubagentRecord
	for i := range rows {
		r := &rows[i]
		if r.Status == "running" {
			r.Status = "interrupted"
			r.FinishedAt = nil
			changed = append(changed, *r)
		}
	}
	if len(changed) > 0 {
		if err = writePrivateRecord(path, rows); err != nil {
			o.close()
			return err
		}
	}
	if tm.subOwner != nil {
		tm.subOwner.close()
	}
	tm.subOwner = o
	for _, r := range changed {
		err = errors.Join(err, r.Audit(s, session, "recovery"))
	}
	return err
}

func (tm *TaskManager) SaveSubagent(s *store.Store, session string, r *SubagentRecord) error {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if err := tm.bindSubagents(s, session); err != nil {
		return err
	}
	path, err := s.SubagentPath(session)
	if err != nil {
		return err
	}
	rows, err := readSubagents(path)
	if err != nil {
		return err
	}
	if r.ID == "" {
		if len(rows) >= maxSubagents {
			return errors.New("subagent record limit reached")
		}
		r.ID = fmt.Sprintf("sub-%d", len(rows)+1)
		rows = append(rows, *r)
	} else {
		for i := range rows {
			if rows[i].ID == r.ID && rows[i].Status == "running" && rows[i].TaskHash == r.TaskHash {
				rows[i] = *r
				return writePrivateRecord(path, rows)
			}
		}
		return os.ErrInvalid
	}
	return writePrivateRecord(path, rows)
}

func (tm *TaskManager) listSubagents(session string) (string, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	o := tm.subOwner
	if o == nil || o.session != session {
		return "", errors.New("subagent session unavailable")
	}
	path, err := o.store.SubagentPath(session)
	if err != nil {
		return "", err
	}
	rows, err := readSubagents(path)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(rows)
	return string(data), err
}
