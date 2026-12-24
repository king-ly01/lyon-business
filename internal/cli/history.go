package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/tools"
)

type undoRecord struct {
	before, after []model.Message
	files         []fileChange
}

type fileChange struct {
	path          string
	before, after fileState
}

type fileState struct {
	exists bool
	mode   os.FileMode
	data   []byte
}

type turnFiles struct {
	mu        sync.Mutex
	workspace string
	before    map[string]fileState
	failed    map[string]error
}

func cloneMessages(msgs []model.Message) []model.Message {
	out := slices.Clone(msgs)
	for i := range out {
		out[i].ToolCalls = slices.Clone(msgs[i].ToolCalls)
		out[i].ContentParts = slices.Clone(msgs[i].ContentParts)
	}
	return out
}

func persistableMessages(msgs []model.Message) []model.Message {
	out := make([]model.Message, 0, len(msgs))
	for _, msg := range msgs {
		if len(msg.ContentParts) == 0 {
			out = append(out, msg)
			continue
		}
		hasImage := false
		var summary []string
		for _, cp := range msg.ContentParts {
			switch cp.Type {
			case "text":
				if strings.TrimSpace(cp.Text) != "" {
					summary = append(summary, cp.Text)
				}
			case "image_url":
				hasImage = true
				summary = append(summary, "[image omitted from persisted session history]")
			}
		}
		if !hasImage {
			out = append(out, msg)
			continue
		}
		clean := msg
		clean.ContentParts = nil
		if strings.TrimSpace(clean.Content) == "" {
			clean.Content = strings.Join(summary, " ")
		}
		out = append(out, clean)
	}
	return out
}

func snapshot(path string) (fileState, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fileState{}, nil
	}
	if err != nil {
		return fileState{}, err
	}
	if !info.Mode().IsRegular() {
		return fileState{}, fmt.Errorf("not a regular file: %s", path)
	}
	f, err := tools.OpenReadNoFollow(path)
	if err != nil {
		return fileState{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	return fileState{true, info.Mode().Perm(), data}, err
}

func (s fileState) equal(other fileState) bool {
	return s.exists == other.exists && s.mode == other.mode && bytes.Equal(s.data, other.data)
}

func (s fileState) restore(path string) error {
	if !s.exists {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return tools.AtomicWriteFile(path, s.data, s.mode)
}

func patchTargets(patch string) []string {
	var paths []string
	lines := strings.Split(patch, "\n")
	if strings.Contains(patch, "*** Begin Patch") {
		for _, line := range lines {
			for _, prefix := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: "} {
				if path, ok := strings.CutPrefix(line, prefix); ok {
					paths = append(paths, strings.TrimSpace(path))
				}
			}
		}
		return paths
	}
	clean := func(header string) string {
		path, _, _ := strings.Cut(strings.TrimSpace(header[4:]), "\t")
		return strings.TrimPrefix(strings.TrimPrefix(path, "a/"), "b/")
	}
	for i := 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i-1], "--- ") && strings.HasPrefix(lines[i], "+++ ") {
			path := clean(lines[i])
			if path == "/dev/null" {
				path = clean(lines[i-1])
			}
			paths = append(paths, path)
		}
	}
	return paths
}

const memoryPath = ".lyon-business/memory.json"

func (t *turnFiles) capture(name string, raw json.RawMessage) {
	var args struct{ Path, Patch string }
	var paths []string
	switch name {
	case "remember":
		paths = []string{memoryPath}
	case "write_file", "office_create", "edit_file", "apply_patch":
		if json.Unmarshal(raw, &args) != nil {
			return
		}
		if name == "apply_patch" {
			paths = patchTargets(args.Patch)
		} else {
			paths = []string{args.Path}
		}
	default:
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, target := range paths {
		path, err := tools.ResolveSafePath(t.workspace, target)
		if err != nil {
			continue
		}
		if _, seen := t.before[path]; seen || t.failed[path] != nil {
			continue
		}
		state, err := snapshot(path)
		if err != nil {
			if t.failed == nil {
				t.failed = make(map[string]error)
			}
			t.failed[path] = err
			continue
		}
		t.before[path] = state
	}
}

func (t *turnFiles) changes(stderr io.Writer) []fileChange {
	t.mu.Lock()
	defer t.mu.Unlock()
	var changes []fileChange
	for _, err := range t.failed {
		fmt.Fprintf(stderr, "warning: unavailable for undo: %v\n", err)
	}
	for path, before := range t.before {
		if _, err := tools.ResolveSafePath(t.workspace, path); err != nil {
			fmt.Fprintln(stderr, err)
			continue
		}
		after, err := snapshot(path)
		if err != nil {
			fmt.Fprintln(stderr, err)
			continue
		}
		if !before.equal(after) {
			changes = append(changes, fileChange{path, before, after})
		}
	}
	return changes
}

func (a *app) cmdHistory(redo bool) error {
	from, to := &a.undoStack, &a.redoStack
	action := "Undo"
	if redo {
		from, to = to, from
		action = "Redo"
	}
	if a.isAttachedClient() || (a.engine != nil && a.engine.ReadOnlyHistory) {
		return fmt.Errorf("cannot %s: %w", strings.ToLower(action), agent.ErrReadOnlySession)
	}
	n := len(*from)
	if n == 0 {
		fmt.Fprintln(a.stdout, "Nothing to "+strings.ToLower(action))
		return nil
	}
	record := (*from)[n-1]
	msgs := record.before
	changes := slices.Clone(record.files)
	if redo {
		msgs = record.after
	} else {
		for i := range changes {
			c := &changes[i]
			c.before, c.after = c.after, c.before
		}
	}
	for _, c := range changes {
		if _, err := tools.ResolveSafePath(a.workspace, c.path); err != nil {
			return err
		}
		current, err := snapshot(c.path)
		if err != nil {
			return err
		}
		if !current.equal(c.before) {
			return fmt.Errorf("file changed since turn: %s", c.path)
		}
	}
	rollback := func(applied []fileChange, err error) error {
		for _, c := range applied {
			err = errors.Join(err, c.before.restore(c.path))
		}
		return err
	}
	for i, c := range changes {
		if err := c.after.restore(c.path); err != nil {
			return rollback(changes[:i], err)
		}
	}
	if a.store != nil && a.engine.SessionID != "" {
		rev, err := a.store.ReplaceMessages(a.engine.SessionID, persistableMessages(msgs), a.engine.StoreRevision)
		if err != nil {
			return rollback(changes, err)
		}
		a.engine.StoreRevision = rev
	}
	a.engine.Messages = cloneMessages(msgs)
	a.engine.Todos = tools.RestoreTodos(msgs)
	*from = slices.Delete(*from, n-1, n)
	*to = append(*to, record)
	fmt.Fprintf(a.stdout, "%s complete (%d files, %d messages)\n", action, len(changes), len(msgs))
	return nil
}
