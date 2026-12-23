package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/king-ly01/lyon-business/internal/logging"
	"github.com/king-ly01/lyon-business/internal/osport"
	"github.com/king-ly01/lyon-business/internal/store"
)

type backgroundRecord struct {
	Version int          `json:"version"`
	Next    int          `json:"next"`
	Tasks   []recordTask `json:"tasks"`
}
type recordTask struct {
	ID         string     `json:"id"`
	Status     TaskStatus `json:"status"`
	ExitCode   *int       `json:"exit_code"`
	StartedAt  int64      `json:"started_at"`
	FinishedAt *int64     `json:"finished_at"`
}

type taskOwner struct {
	store   *store.Store
	session string
	lock    *os.File
}

func (o *taskOwner) close() {
	_ = osport.Lock(int(o.lock.Fd()), osport.Unlock)
	_ = o.lock.Close()
}

func claimRecord(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if errors.Is(err, os.ErrExist) {
		f, err = OpenReadNoFollow(path)
	}
	if err != nil {
		return nil, err
	}
	if err = store.CheckPrivateFile(f); err == nil {
		err = osport.Lock(int(f.Fd()), osport.Exclusive|osport.Nonblock)
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("background ownership unavailable: %w", err)
	}
	return f, nil
}

func readRecord(path string) (backgroundRecord, error) {
	var r backgroundRecord
	f, err := OpenReadNoFollow(path)
	if errors.Is(err, os.ErrNotExist) {
		return backgroundRecord{Version: 1, Next: 1}, nil
	}
	if err != nil {
		return r, err
	}
	defer f.Close()
	if err = store.CheckPrivateFile(f); err != nil {
		return r, err
	}
	data, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil {
		return r, err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	invalid := errors.New("invalid background record; refusing to reset task IDs")
	if len(data) > 65536 || d.Decode(&r) != nil || d.Decode(new(any)) != io.EOF || r.Version != 1 || r.Next < 1 || r.Tasks == nil {
		return r, invalid
	}
	seen := map[string]bool{}
	for i := range r.Tasks {
		t := &r.Tasks[i]
		n, err := strconv.Atoi(strings.TrimPrefix(t.ID, "task-"))
		if err != nil || n < 1 || n == math.MaxInt || t.ID != fmt.Sprintf("task-%d", n) || seen[t.ID] {
			return r, invalid
		}
		seen[t.ID] = true
		r.Next = max(r.Next, n+1)
		switch t.Status {
		case "exited":
			if t.ExitCode == nil {
				return r, invalid
			}
			t.Status = TaskDone
			if *t.ExitCode != 0 {
				t.Status = TaskFailed
			}
		case TaskDone, TaskFailed:
			if t.ExitCode == nil {
				return r, invalid
			}
		case TaskRunning, TaskInterrupted, TaskKilled:
		default:
			return r, invalid
		}
	}
	return r, nil
}

func (o *taskOwner) write(r backgroundRecord) error {
	path, err := o.store.BackgroundPath(o.session)
	if err != nil {
		return err
	}
	return writePrivateRecord(path, r)
}

func writePrivateRecord(path string, r any) error {
	if f, err := OpenReadNoFollow(path); err == nil {
		err = store.CheckPrivateFile(f)
		f.Close()
		if err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, subagents := r.([]SubagentRecord); subagents && len(data) > maxSubagentBytes {
		return os.ErrInvalid
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".record-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = store.CheckPrivateFile(f); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

type FinalAudit func(id string, status TaskStatus, exitCode *int, origin string) error

func (tm *TaskManager) BindBackground(s *store.Store, session string, recovery FinalAudit) error {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.owner != nil && tm.owner.store == s && tm.owner.session == session {
		return nil
	}
	if tm.active != 0 {
		return errors.New("another background session is active")
	}
	path, err := s.BackgroundPath(session)
	if err != nil {
		return err
	}
	lock, err := claimRecord(path + ".lock")
	if err != nil {
		return err
	}
	o := &taskOwner{s, session, lock}
	r, err := readRecord(path)
	if err != nil {
		o.close()
		return err
	}
	recovered := map[string]bool{}
	for i := range r.Tasks {
		t := &r.Tasks[i]
		if t.Status == TaskRunning {
			t.Status = TaskInterrupted
			t.FinishedAt = nil
			t.ExitCode = nil
			recovered[t.ID] = true
		}
	}
	if len(recovered) > 0 {
		if err = o.write(r); err != nil {
			o.close()
			return err
		}
	}
	if tm.owner != nil {
		tm.owner.close()
	}
	tm.owner = o
	tm.sessionID = session
	tm.nextID = r.Next - 1
	tm.tasks = make(map[string]*BackgroundTask)
	tm.order = nil
	for _, t := range r.Tasks {
		bt := &BackgroundTask{
			ID: t.ID, SessionID: session, Status: t.Status, StartedAt: time.UnixMilli(t.StartedAt).UTC(),
			ExitCode: -1, doneCh: make(chan struct{}),
		}
		if t.FinishedAt != nil {
			bt.EndedAt = time.UnixMilli(*t.FinishedAt).UTC()
		}
		if t.ExitCode != nil {
			bt.ExitCode = *t.ExitCode
		}
		if recovered[t.ID] {
			bt.writeFinal(recovery, "recovery")
		}
		close(bt.doneCh)
		tm.tasks[t.ID] = bt
		tm.order = append(tm.order, t.ID)
	}
	tm.pruneCompletedLocked()
	return nil
}

func (tm *TaskManager) saveLocked() error {
	if tm.owner == nil {
		return nil
	}
	r := backgroundRecord{Version: 1, Next: tm.nextID + 1, Tasks: make([]recordTask, 0, len(tm.order))}
	for _, id := range tm.order {
		bt := tm.tasks[id]
		t := recordTask{ID: id, Status: bt.Status, StartedAt: bt.StartedAt.UnixMilli()}
		if bt.Status == TaskDone || bt.Status == TaskFailed {
			t.ExitCode = &bt.ExitCode
		}
		if !bt.EndedAt.IsZero() {
			ms := bt.EndedAt.UnixMilli()
			t.FinishedAt = &ms
		}
		r.Tasks = append(r.Tasks, t)
	}
	return tm.owner.write(r)
}

func (bt *BackgroundTask) writeFinal(audit FinalAudit, origin string) {
	if bt.auditWritten != nil || audit == nil {
		return
	}
	var exitCode *int
	if bt.Status == TaskDone || bt.Status == TaskFailed {
		code := bt.ExitCode
		exitCode = &code
	}
	ok := audit(bt.ID, bt.Status, exitCode, origin) == nil
	bt.auditWritten = &ok
	if !ok {
		logging.Error("background.audit_failed")
	}
}
