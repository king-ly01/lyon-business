package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/king-ly01/lyon-business/internal/permissions"
)

const memoryRelPath = ".lyon-business/memory.json"
const legacyMemoryRelPath = ".lyonex/memory.json"

var memoryFileMu sync.Mutex

type MemoryEntry struct {
	Key       string    `json:"key"`
	Content   string    `json:"content"`
	Tags      []string  `json:"tags,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// memoryFile is the project memory inside .lyon-business/memory.json, reached only
// through the workspace root: reads and the atomic rewrite both stay inside
// the workspace whatever a swapped path component points at.
type memoryFile struct {
	root    *WorkspaceRoot
	name    string
	entries []MemoryEntry
}

func openMemory(workspace string) (*memoryFile, error) {
	p, err := ResolveSafePath(workspace, memoryRelPath)
	if err == nil {
		if _, statErr := os.Stat(p); statErr != nil {
			if lp, lerr := ResolveSafePath(workspace, legacyMemoryRelPath); lerr == nil {
				if _, lstatErr := os.Stat(lp); lstatErr == nil {
					p = lp
				}
			}
		}
	}
	if err != nil {
		return nil, err
	}
	root, err := OpenWorkspaceRoot(workspace)
	if err != nil {
		return nil, err
	}
	name, err := root.Name(p)
	if err != nil {
		root.Close()
		return nil, err
	}
	f, err := root.Open(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &memoryFile{root: root, name: name}, nil
		}
		root.Close()
		return nil, err
	}
	defer f.Close()
	if err := requireRegularFile(f, memoryRelPath); err != nil {
		root.Close()
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, 1024*1024))
	if err != nil {
		root.Close()
		return nil, err
	}
	m := &memoryFile{root: root, name: name}
	if len(strings.TrimSpace(string(data))) == 0 {
		return m, nil
	}
	if err := json.Unmarshal(data, &m.entries); err != nil {
		root.Close()
		return nil, fmt.Errorf("parse %s: %w", memoryRelPath, err)
	}
	return m, nil
}

func (m *memoryFile) Close() error { return m.root.Close() }

func (m *memoryFile) write(entries []MemoryEntry) error {
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	return m.root.WriteFile(m.name, append(data, '\n'), 0o600)
}

// --- remember ---

type RememberTool struct{}

func (t *RememberTool) Name() string                       { return "remember" }
func (t *RememberTool) Capability() permissions.Capability { return permissions.CapWrite }
func (t *RememberTool) Description() string {
	return "Save, update, or delete a persistent project memory entry inside .lyon-business/memory.json."
}
func (t *RememberTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"key": {"type": "string", "description": "Unique identifier for this memory entry."},
			"content": {"type": "string", "description": "Fact, preference, or decision to remember (required unless delete=true)."},
			"tags": {"type": "array", "items": {"type": "string"}, "description": "Optional searchable tags."},
			"delete": {"type": "boolean", "description": "Delete the entry with this key instead of saving."}
		},
		"required": ["key"]
	}`)
}

func (t *RememberTool) Execute(_ context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		Key     string   `json:"key"`
		Content string   `json:"content"`
		Tags    []string `json:"tags"`
		Delete  bool     `json:"delete"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	key := strings.TrimSpace(args.Key)
	if key == "" {
		return "", errors.New("key cannot be empty")
	}
	if !args.Delete && strings.TrimSpace(args.Content) == "" {
		return "", errors.New("content cannot be empty")
	}
	if env == nil {
		return "", errors.New("workspace environment is required")
	}

	memoryFileMu.Lock()
	defer memoryFileMu.Unlock()

	mem, err := openMemory(env.Workspace)
	if err != nil {
		return "", err
	}
	defer mem.Close()
	entries := mem.entries

	if args.Delete {
		filtered := entries[:0]
		removed := false
		for _, e := range entries {
			if strings.EqualFold(e.Key, key) {
				removed = true
				continue
			}
			filtered = append(filtered, e)
		}
		if !removed {
			return fmt.Sprintf("memory key %q not found", key), nil
		}
		if err := mem.write(filtered); err != nil {
			return "", err
		}
		return fmt.Sprintf("deleted memory %q", key), nil
	}

	var cleanTags []string
	for _, tag := range args.Tags {
		if trimmed := strings.TrimSpace(tag); trimmed != "" {
			cleanTags = append(cleanTags, trimmed)
		}
	}
	entry := MemoryEntry{
		Key:       key,
		Content:   strings.TrimSpace(args.Content),
		Tags:      cleanTags,
		UpdatedAt: time.Now().UTC(),
	}
	updated := false
	for i := range entries {
		if strings.EqualFold(entries[i].Key, key) {
			entries[i] = entry
			updated = true
			break
		}
	}
	if !updated {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Key < entries[j].Key
	})

	if err := mem.write(entries); err != nil {
		return "", err
	}
	return fmt.Sprintf("remembered %q (%d entries total)", key, len(entries)), nil
}

// --- recall_memory ---

type RecallMemoryTool struct{}

func (t *RecallMemoryTool) Name() string                       { return "recall_memory" }
func (t *RecallMemoryTool) Capability() permissions.Capability { return permissions.CapRead }
func (t *RecallMemoryTool) Description() string {
	return "Read or search persistent project memories stored in .lyon-business/memory.json."
}
func (t *RecallMemoryTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"key": {"type": "string", "description": "Optional exact key to fetch."},
			"query": {"type": "string", "description": "Optional case-insensitive filter across keys, content, and tags."}
		}
	}`)
}

func (t *RecallMemoryTool) Execute(_ context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		Key   string `json:"key"`
		Query string `json:"query"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	if env == nil {
		return "", errors.New("workspace environment is required")
	}

	memoryFileMu.Lock()
	mem, err := openMemory(env.Workspace)
	var entries []MemoryEntry
	if err == nil {
		entries = mem.entries
		_ = mem.Close()
	}
	memoryFileMu.Unlock()
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "(no matching memories)", nil
	}

	keyFilter := strings.TrimSpace(args.Key)
	queryFilter := strings.ToLower(strings.TrimSpace(args.Query))
	var matched []MemoryEntry
	for _, e := range entries {
		if keyFilter != "" && !strings.EqualFold(e.Key, keyFilter) {
			continue
		}
		if queryFilter != "" {
			haystack := strings.ToLower(e.Key + "\n" + e.Content + "\n" + strings.Join(e.Tags, " "))
			if !strings.Contains(haystack, queryFilter) {
				continue
			}
		}
		matched = append(matched, e)
	}
	if len(matched) == 0 {
		return "(no matching memories)", nil
	}

	var b strings.Builder
	for _, e := range matched {
		fmt.Fprintf(&b, "- [%s]", e.Key)
		if len(e.Tags) > 0 {
			fmt.Fprintf(&b, " (tags: %s)", strings.Join(e.Tags, ", "))
		}
		fmt.Fprintf(&b, ": %s\n", e.Content)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}
