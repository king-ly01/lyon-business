package store

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync/atomic"
	"time"
)

type AuditEvent struct {
	TimeMS              int64  `json:"time_ms"`
	Attempt             uint64 `json:"attempt"`
	Stage               string `json:"stage"`
	Tool                string `json:"tool"`
	Session             string `json:"session"`
	Operation           string `json:"operation"`
	Outcome             string `json:"outcome"`
	TaskID              string `json:"task_id,omitempty"`
	Status              string `json:"status,omitempty"`
	ExitCode            *int   `json:"exit_code,omitempty"`
	RequestedEscalation bool   `json:"requested_escalation"`
	Source              string `json:"source,omitempty"`
	UnsandboxedSession  bool   `json:"unsandboxed_session"`
	UnsandboxedOnce     bool   `json:"unsandboxed_once"`
	Policy              string `json:"policy"`
	Network             string `json:"network"`
	Principal           string `json:"host_principal_hash"`
	Origin              string `json:"origin,omitempty"`
	BusinessVerified    *bool  `json:"business_verified,omitempty"`
	Passed              *bool  `json:"passed,omitempty"`
}

var auditSequence atomic.Uint64

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", sum[:8])
}

func (s *Store) privateDir(name string) (string, error) {
	path := filepath.Join(s.dir, name)
	if err := mkdirPrivate(path); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || !privateMode(path, info, 0700) {
		return "", os.ErrPermission
	}
	return path, nil
}

var backgroundSession = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func (s *Store) BackgroundPath(session string) (string, error) {
	if !backgroundSession.MatchString(session) || !filepath.IsLocal(session+".json") {
		return "", errors.New("invalid background session")
	}
	dir, err := s.privateDir("background")
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, session+".json"), nil
}

func CheckPrivateFile(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !privateMode(f.Name(), info, 0600) || !SingleLink(f, info) {
		return os.ErrPermission
	}
	return nil
}

func (s *Store) Audit(event AuditEvent) error {
	dir, err := s.privateDir("execution-audit")
	if err != nil {
		return err
	}
	principal, err := hostPrincipal()
	if err != nil {
		return err
	}
	event.Principal = shortHash(principal)
	event.Session = shortHash(event.Session)
	event.Operation = shortHash(event.Operation)
	event.TimeMS = time.Now().UnixMilli()
	name := fmt.Sprintf("%d-%d-%d.jsonl", event.TimeMS, os.Getpid(), auditSequence.Add(1))
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil || !privateMode(dir, info, 0700) {
		return os.ErrPermission
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|noFollow, 0600)
	if err != nil {
		return err
	}
	if err = CheckPrivateFile(f); err == nil {
		err = json.NewEncoder(f).Encode(event)
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func (s *Store) SubagentPath(session string) (string, error) {
	if !backgroundSession.MatchString(session) || !filepath.IsLocal(session+".json") {
		return "", errors.New("invalid subagent session")
	}
	dir, err := s.privateDir("subagents")
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, session+".json"), nil
}
