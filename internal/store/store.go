package store

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/king-ly01/lyon-business/internal/osport"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/model"
)

type SessionMeta struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	WorkDir      string    `json:"work_dir"`
	Model        string    `json:"model"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	MessageCount int       `json:"message_count"`
	// Revision counts the transcript rewrites. Create sets it to 1, every
	// append or ReplaceMessages adds one, and a session the index does not
	// list (or one saved before the field existed) reads as 0. It is the
	// token ReplaceMessages compares against.
	Revision   int64        `json:"revision,omitempty"`
	TotalUsage *model.Usage `json:"total_usage,omitempty"`
}

// ErrRevisionConflict is returned by ReplaceMessages when the session's
// index revision no longer equals the expected one, so a stale writer loses
// before touching any file.
var ErrRevisionConflict = errors.New("session store revision conflict")

type Store struct {
	dir string
	mu  sync.Mutex
}

func (s *Store) Dir() string { return s.dir }

// Open opens the session store under $XDG_DATA_HOME/lyon-business/sessions.
func Open() (*Store, error) {
	dataDir, err := config.DataDir()
	if err != nil {
		return nil, err
	}
	return OpenDir(filepath.Join(dataDir, "sessions"))
}

// OpenDir opens a session store at a specific directory.
func OpenDir(dir string) (*Store, error) {
	if err := config.EnsureDir(dir); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

// lockFileName is the flock target of a store directory. The file is never
// removed: unlinking a flock'd file lets two processes lock different inodes.
const lockFileName = ".lock"

func (s *Store) lockPath() string {
	return filepath.Join(s.dir, lockFileName)
}

// withFileLock runs fn while holding an exclusive advisory lock on the
// store's .lock file, so concurrent processes and goroutines serialize on
// every read and write of index.json, the transcripts and the WALs.
func (s *Store) withFileLock(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := config.EnsureDir(s.dir); err != nil {
		return err
	}
	f, err := os.OpenFile(s.lockPath(), os.O_CREATE|os.O_RDWR, config.FileMode)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		err := osport.Lock(int(f.Fd()), osport.Exclusive)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
	defer osport.Lock(int(f.Fd()), osport.Unlock)
	return fn()
}

func newSessionID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s", time.Now().UTC().Format("20060102-150405"), hex.EncodeToString(b[:]))
}

func (s *Store) indexPath() string {
	return filepath.Join(s.dir, "index.json")
}

// validateID rejects session ids that are empty or could escape the store
// directory (separators, backslashes and "..").
func validateID(id string) error {
	if id == "" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return errors.New("invalid session id")
	}
	return nil
}

func (s *Store) sessionPath(id string) (string, error) {
	if err := validateID(id); err != nil {
		return "", err
	}
	return filepath.Join(s.dir, id+".jsonl"), nil
}

// writeFileAtomic durably replaces path with data: config.WriteFileSecure
// writes a 0600 temp file in the same directory, fsyncs and closes it, then
// renames it over path; the directory is then fsynced (best effort) so the
// rename survives a crash.
func writeFileAtomic(path string, data []byte) error {
	if err := config.WriteFileSecure(path, data); err != nil {
		return err
	}
	fsyncDir(filepath.Dir(path))
	return nil
}

// fsyncDir flushes directory entries of dir. Failures are ignored: callers
// only use it to make an already-atomic rename or removal durable.
func fsyncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func (s *Store) loadIndexLocked() ([]SessionMeta, error) {
	data, err := os.ReadFile(s.indexPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []SessionMeta
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	return list, nil
}

func (s *Store) saveIndexLocked(list []SessionMeta) error {
	sort.Slice(list, func(i, j int) bool {
		return list[i].UpdatedAt.After(list[j].UpdatedAt)
	})
	path := s.indexPath()
	err := config.WriteSecureStream(path, func(f *os.File) error {
		enc := json.NewEncoder(f)
		enc.SetIndent("", "  ")
		return enc.Encode(list)
	})
	if err == nil {
		fsyncDir(filepath.Dir(path))
	}
	return err
}

// Create creates a new session and adds it to index.json.
func (s *Store) Create(workDir, modelName, title string) (*SessionMeta, error) {
	var meta SessionMeta
	err := s.withFileLock(func() error {
		now := time.Now().UTC()
		meta = SessionMeta{
			ID:        newSessionID(),
			Title:     strings.TrimSpace(title),
			WorkDir:   workDir,
			Model:     modelName,
			CreatedAt: now,
			UpdatedAt: now,
			Revision:  1,
		}
		if meta.Title == "" {
			meta.Title = "New Session"
		}

		p, err := s.sessionPath(meta.ID)
		if err != nil {
			return err
		}
		if err := writeFileAtomic(p, nil); err != nil {
			return err
		}

		list, err := s.loadIndexLocked()
		if err != nil {
			return err
		}
		list = append(list, meta)
		return s.saveIndexLocked(list)
	})
	if err != nil {
		return nil, err
	}
	return &meta, nil
}

// AppendMessage appends a message line to the session JSONL, fsyncs it and updates index metadata.
func (s *Store) AppendMessage(id string, msg model.Message) error {
	_, err := s.AppendMessageWithRevision(id, msg)
	return err
}

// AppendMessageWithRevision is AppendMessage returning the session's new index
// revision: one more than the revision stored there, or 1 when the index
// lists the session without a revision or does not list it at all.
func (s *Store) AppendMessageWithRevision(id string, msg model.Message) (int64, error) {
	p, err := s.sessionPath(id)
	if err != nil {
		return 0, err
	}
	var rev int64
	err = s.withFileLock(func() error {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, config.FileMode)
		if err != nil {
			return err
		}
		if err := json.NewEncoder(f).Encode(&msg); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}

		list, err := s.loadIndexLocked()
		if err != nil {
			return err
		}
		rev = 1
		if i := indexOfSession(list, id); i >= 0 {
			list[i].UpdatedAt = time.Now().UTC()
			list[i].MessageCount++
			list[i].Revision++
			rev = list[i].Revision
			if (list[i].Title == "" || list[i].Title == "New Session") && msg.Role == "user" && msg.Content != "" {
				list[i].Title = truncateRunes(msg.Content, 48)
			}
		}
		return s.saveIndexLocked(list)
	})
	if err != nil {
		return 0, err
	}
	return rev, nil
}

// ReplaceMessages atomically rewrites the session JSONL (used by /compact)
// and updates index metadata, but only while the session's index revision
// still equals expectedRevision. It returns the new revision, one higher. A
// stale expectation fails with ErrRevisionConflict before any file is
// written; a session the index does not list has revision 0.
func (s *Store) ReplaceMessages(id string, msgs []model.Message, expectedRevision int64) (int64, error) {
	if _, err := s.sessionPath(id); err != nil {
		return 0, err
	}
	var rev int64
	err := s.withFileLock(func() error {
		var err error
		rev, err = s.replaceMessagesLocked(id, msgs, expectedRevision)
		return err
	})
	if err != nil {
		return 0, err
	}
	return rev, nil
}

// replaceMessagesLocked is ReplaceMessages' body; the caller holds the file lock.
func (s *Store) replaceMessagesLocked(id string, msgs []model.Message, expectedRevision int64) (int64, error) {
	p, err := s.sessionPath(id)
	if err != nil {
		return 0, err
	}
	// The index is read first so a broken one leaves the transcript untouched,
	// and the revision is checked before anything is written.
	list, err := s.loadIndexLocked()
	if err != nil {
		return 0, err
	}
	i := indexOfSession(list, id)
	if i < 0 {
		if expectedRevision != 0 {
			return 0, fmt.Errorf("%w: session missing (got 0, want %d)", ErrRevisionConflict, expectedRevision)
		}
	} else if cur := list[i].Revision; cur != expectedRevision {
		return 0, fmt.Errorf("%w: got %d, want %d", ErrRevisionConflict, cur, expectedRevision)
	}
	err = config.WriteSecureStream(p, func(f *os.File) error {
		buf := bufio.NewWriter(f)
		enc := json.NewEncoder(buf)
		for i := range msgs {
			if err := enc.Encode(&msgs[i]); err != nil {
				return err
			}
		}
		return buf.Flush()
	})
	if err != nil {
		return 0, err
	}
	fsyncDir(filepath.Dir(p))

	newRev := expectedRevision + 1
	now := time.Now().UTC()
	if i < 0 {
		list = append(list, SessionMeta{ID: id, Title: "New Session", CreatedAt: now, UpdatedAt: now, MessageCount: len(msgs), Revision: newRev})
	} else {
		list[i].UpdatedAt = now
		list[i].MessageCount = len(msgs)
		list[i].Revision = newRev
	}
	return newRev, s.saveIndexLocked(list)
}

// indexOfSession returns the position of id in the index, or -1.
func indexOfSession(list []SessionMeta, id string) int {
	for i := range list {
		if list[i].ID == id {
			return i
		}
	}
	return -1
}

// revisionLocked returns the session's index revision, 0 for a session the
// index does not list; the caller holds the file lock.
func (s *Store) revisionLocked(id string) (int64, error) {
	list, err := s.loadIndexLocked()
	if err != nil {
		return 0, err
	}
	if i := indexOfSession(list, id); i >= 0 {
		return list[i].Revision, nil
	}
	return 0, nil
}

// updateSessionMeta validates id, locks the store, finds the exact session in
// index.json, applies mutate, and saves the index. A missing session (including
// prefix matches) returns os.ErrNotExist.
func (s *Store) updateSessionMeta(id string, mutate func(*SessionMeta)) error {
	if err := validateID(id); err != nil {
		return err
	}
	return s.withFileLock(func() error {
		list, err := s.loadIndexLocked()
		if err != nil {
			return err
		}
		i := indexOfSession(list, id)
		if i < 0 {
			return os.ErrNotExist
		}
		mutate(&list[i])
		return s.saveIndexLocked(list)
	})
}

// UpdateModel records the model a session now runs on and refreshes UpdatedAt
// so a live switch shows in /sessions and survives a later resume. The
// transcript is untouched. A missing session returns os.ErrNotExist.
func (s *Store) UpdateModel(id, modelName string) error {
	return s.updateSessionMeta(id, func(m *SessionMeta) {
		m.Model = modelName
		m.UpdatedAt = time.Now().UTC()
	})
}

// UpdateTitle records a trimmed non-empty title for the session identified by
// exact ID and refreshes UpdatedAt without altering the transcript or revision.
// Empty/whitespace titles return an error; missing or prefix IDs return os.ErrNotExist.
func (s *Store) UpdateTitle(id, title string) error {
	if err := validateID(id); err != nil {
		return err
	}
	clean := strings.TrimSpace(title)
	if clean == "" {
		return errors.New("session title cannot be empty")
	}
	return s.updateSessionMeta(id, func(m *SessionMeta) {
		m.Title = clean
		m.UpdatedAt = time.Now().UTC()
	})
}

// UpdateUsage records cumulative session token usage in index metadata and
// refreshes UpdatedAt without modifying the transcript or revision. Zero usage
// clears the stored field so it remains omitted from JSON.
func (s *Store) UpdateUsage(id string, usage model.Usage) error {
	return s.updateSessionMeta(id, func(m *SessionMeta) {
		if usage.PromptTokens == 0 && usage.CompletionTokens == 0 && usage.TotalTokens == 0 {
			m.TotalUsage = nil
		} else {
			u := usage
			m.TotalUsage = &u
		}
		m.UpdatedAt = time.Now().UTC()
	})
}

// LoadMessages reads all messages from a session JSONL file.
func (s *Store) LoadMessages(id string) ([]model.Message, error) {
	if _, err := s.sessionPath(id); err != nil {
		return nil, err
	}
	var msgs []model.Message
	err := s.withFileLock(func() error {
		var err error
		msgs, err = s.loadMessagesLocked(id)
		return err
	})
	return msgs, err
}

// LoadMessagesWithRevision is LoadMessages returning the session's index
// revision read under the same lock, so the pair is one snapshot that
// ReplaceMessages can compare against. A session the index does not list has
// revision 0. A broken index is an error: the revision is unknown, so a
// later compare-and-swap could not be trusted.
func (s *Store) LoadMessagesWithRevision(id string) ([]model.Message, int64, error) {
	if _, err := s.sessionPath(id); err != nil {
		return nil, 0, err
	}
	var msgs []model.Message
	var rev int64
	err := s.withFileLock(func() error {
		var err error
		msgs, err = s.loadMessagesLocked(id)
		if err != nil {
			return err
		}
		rev, err = s.revisionLocked(id)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	return msgs, rev, nil
}

func (s *Store) loadMessagesLocked(id string) ([]model.Message, error) {
	p, err := s.sessionPath(id)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	// bufio.Reader has no line limit, so a long reasoning or tool output
	// line never fails the read, and a final line without a newline counts.
	var msgs []model.Message
	r := bufio.NewReader(f)
	for {
		line, rerr := r.ReadBytes('\n')
		if m, ok := parseMessageLine(line); ok {
			msgs = append(msgs, m)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return msgs, rerr
		}
	}
	return msgs, nil
}

// parseMessageLine decodes one transcript line. Blank and corrupt lines are
// skipped.
func parseMessageLine(line []byte) (model.Message, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return model.Message{}, false
	}
	var m model.Message
	if err := json.Unmarshal(line, &m); err != nil {
		return model.Message{}, false
	}
	return m, true
}

// List returns all sessions sorted by UpdatedAt descending.
func (s *Store) List() ([]SessionMeta, error) {
	var list []SessionMeta
	err := s.withFileLock(func() error {
		var err error
		list, err = s.listLocked()
		return err
	})
	return list, err
}

// listLocked loads and sorts the index; the caller holds the file lock.
func (s *Store) listLocked() ([]SessionMeta, error) {
	list, err := s.loadIndexLocked()
	if err != nil {
		return nil, err
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].UpdatedAt.After(list[j].UpdatedAt)
	})
	return list, nil
}

// Get returns metadata for a single session by ID (or prefix match).
func (s *Store) Get(idOrPrefix string) (*SessionMeta, error) {
	var meta *SessionMeta
	err := s.withFileLock(func() error {
		list, err := s.listLocked()
		if err != nil {
			return err
		}
		for i := range list {
			if list[i].ID == idOrPrefix {
				meta = &list[i]
				return nil
			}
		}
		for i := range list {
			if strings.HasPrefix(list[i].ID, idOrPrefix) {
				meta = &list[i]
				return nil
			}
		}
		return os.ErrNotExist
	})
	if err != nil {
		return nil, err
	}
	return meta, nil
}

// truncateRunes collapses newlines and caps s at maxRunes runes, ending with an ellipsis when cut.
func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	cut, n := 0, 0
	for i := range s {
		if n == maxRunes {
			s = s[:cut] + "…"
			break
		}
		cut = i
		n++
	}
	return strings.ReplaceAll(s, "\n", " ")
}

// LoadSystemPrompt reads the frozen initial system prompt saved for a session so
// resumed (-c / --resume) turns keep a byte-identical KV cache prefix across processes.
func (s *Store) LoadSystemPrompt(id string) string {
	if s == nil || strings.TrimSpace(id) == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(filepath.Join(s.dir, id+".sysprompt"))
	if err != nil {
		return ""
	}
	return string(data)
}

// SaveSystemPrompt persists the frozen initial system prompt for a session.
func (s *Store) SaveSystemPrompt(id, prompt string) {
	if s == nil || strings.TrimSpace(id) == "" || prompt == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = os.WriteFile(filepath.Join(s.dir, id+".sysprompt"), []byte(prompt), 0o600)
}
