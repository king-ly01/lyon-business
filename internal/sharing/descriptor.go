package sharing

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/king-ly01/lyon-business/internal/osport"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/king-ly01/lyon-business/internal/config"
)

// ErrHostLockHeld means another live process owns the session's host lock.
var ErrHostLockHeld = errors.New("session host lock held by another live process")

type Descriptor struct {
	SessionID string    `json:"session_id"`
	PID       int       `json:"pid"`
	Version   string    `json:"version,omitempty"`
	Addr      string    `json:"addr"`
	Token     string    `json:"token"`
	StartedAt time.Time `json:"started_at"`
}

func RuntimeDir() (string, error) {
	data, err := config.DataDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(data, "runtime", "sessions")
	return dir, config.EnsureDir(dir)
}

func validateSessionID(id string) error {
	if id == "" || strings.IndexFunc(id, unicode.IsSpace) >= 0 || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return errors.New("invalid session ID")
	}
	return nil
}

func descriptorPath(dir, sessionID string) string { return filepath.Join(dir, sessionID+".json") }
func hostLockPath(dir, sessionID string) string   { return filepath.Join(dir, sessionID+".host.lock") }

// flock applies how to fd, retrying only when a signal interrupts the call.
func flock(fd, how int) error {
	for {
		err := osport.Lock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// releaseLockFile unlocks f before closing it, so the kernel drops the lock
// exactly once. A nil f owns nothing.
func releaseLockFile(f *os.File) error {
	if f == nil {
		return nil
	}
	unlockErr := flock(int(f.Fd()), osport.Unlock)
	closeErr := f.Close()
	return errors.Join(unlockErr, closeErr)
}

func WithSessionLock(sessionID string, fn func(dir string) error) error {
	if err := validateSessionID(sessionID); err != nil {
		return err
	}
	dir, err := RuntimeDir()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, sessionID+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer releaseLockFile(f)
	if err := flock(int(f.Fd()), osport.Exclusive); err != nil {
		return err
	}
	return fn(dir)
}

// tryAcquireHostLockLocked takes the session's host lock without blocking and
// returns the file that holds it until releaseLockFile. Callers that also read
// or write the descriptor hold the session lock, which orders the two.
func tryAcquireHostLockLocked(dir, sessionID string) (*os.File, error) {
	if err := validateSessionID(sessionID); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(hostLockPath(dir, sessionID), os.O_CREATE|os.O_RDWR, config.FileMode)
	if err != nil {
		return nil, err
	}
	if err := flock(int(f.Fd()), osport.Exclusive|osport.Nonblock); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrHostLockHeld
		}
		return nil, err
	}
	return f, nil
}

// AcquireHostLock claims the session's host lock without hosting, so other
// processes treat the session as live. The returned release is idempotent.
func AcquireHostLock(sessionID string) (release func() error, err error) {
	if err := validateSessionID(sessionID); err != nil {
		return nil, err
	}
	dir, err := RuntimeDir()
	if err != nil {
		return nil, err
	}
	f, err := tryAcquireHostLockLocked(dir, sessionID)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	var releaseErr error
	return func() error {
		once.Do(func() { releaseErr = releaseLockFile(f) })
		return releaseErr
	}, nil
}

// IsHostLockHeld reports whether a live process holds the session's host lock.
// A session that never hosted is not held.
func IsHostLockHeld(sessionID string) (bool, error) {
	if err := validateSessionID(sessionID); err != nil {
		return false, err
	}
	dir, err := RuntimeDir()
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(hostLockPath(dir, sessionID)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	f, err := tryAcquireHostLockLocked(dir, sessionID)
	if errors.Is(err, ErrHostLockHeld) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, releaseLockFile(f)
}

func SaveDescriptorLocked(dir string, desc Descriptor) error {
	if err := validateSessionID(desc.SessionID); err != nil {
		return err
	}
	data, err := json.Marshal(desc)
	if err != nil {
		return err
	}
	return config.WriteFileSecure(descriptorPath(dir, desc.SessionID), data)
}

func LoadDescriptorLocked(dir, sessionID string) (Descriptor, error) {
	var d Descriptor
	if err := validateSessionID(sessionID); err != nil {
		return d, err
	}
	data, err := os.ReadFile(descriptorPath(dir, sessionID))
	if err != nil {
		return d, err
	}
	err = json.Unmarshal(data, &d)
	return d, err
}

func LoadDescriptor(sessionID string) (Descriptor, error) {
	var d Descriptor
	err := WithSessionLock(sessionID, func(dir string) error {
		var err error
		d, err = LoadDescriptorLocked(dir, sessionID)
		return err
	})
	return d, err
}

func RemoveDescriptorIfMatchLocked(dir, sessionID, token string) error {
	d, err := LoadDescriptorLocked(dir, sessionID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || d.Token != token {
		return err
	}
	err = os.Remove(descriptorPath(dir, sessionID))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func ProbeDescriptor(ctx context.Context, desc Descriptor) (*StateSnapshot, bool) {
	snap, err := (&AttachClient{desc: desc}).State(ctx)
	if err != nil || snap.SessionID != desc.SessionID {
		return nil, false
	}
	return snap, true
}
