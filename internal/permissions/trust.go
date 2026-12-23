package permissions

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/king-ly01/lyon-business/internal/config"
)

// trustMu serializes every trusted.json read and read-modify-write cycle in this process.
var trustMu sync.Mutex

// trustFile is the on-disk shape of ConfigDir/trusted.json.
type trustFile struct {
	Workspaces []string `json:"workspaces"`
}

func trustFilePath() (string, error) {
	dir, err := config.ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "trusted.json"), nil
}

// canonicalWorkspace returns the absolute, cleaned path with symlinks resolved.
// A path that does not exist yet keeps its Abs/Clean form so a workspace can be
// trusted before it is created. Blank paths and unresolvable links are errors.
func canonicalWorkspace(workspace string) (string, error) {
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		return "", errors.New("workspace path cannot be empty")
	}
	abs, err := filepath.Abs(ws)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return abs, nil
		}
		return "", err
	}
	return resolved, nil
}

// loadTrustLocked reads trusted.json into canonical form. The caller holds trustMu.
func loadTrustLocked() ([]string, error) {
	path, err := trustFilePath()
	if err != nil {
		return nil, err
	}
	return loadTrustFromPath(path)
}

// loadTrustFromPath reads path into canonical form: blank entries and entries
// that cannot be canonicalized are dropped, and the result is sorted and unique.
// A missing file is an empty list.
func loadTrustFromPath(path string) ([]string, error) {
	f, err := openPolicyFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	var tf trustFile
	if err := json.Unmarshal(data, &tf); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	seen := make(map[string]struct{}, len(tf.Workspaces))
	out := make([]string, 0, len(tf.Workspaces))
	for _, ws := range tf.Workspaces {
		canonical, err := canonicalWorkspace(ws)
		if err != nil {
			continue
		}
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}
		out = append(out, canonical)
	}
	slices.Sort(out)
	return out, nil
}

// saveTrustToPathUnlocked writes the trusted list as a file only its owner may read or
// change, 0600 where mode bits exist.
// Callers must hold trustMu and config.WithTargetLock(path, ...).
func saveTrustToPathUnlocked(path string, workspaces []string) error {
	data, err := json.MarshalIndent(trustFile{Workspaces: workspaces}, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFile(path, append(data, '\n'))
}

func updateTrust(workspace string, mutate func(list []string, canonical string) ([]string, bool)) error {
	trustMu.Lock()
	defer trustMu.Unlock()
	canonical, err := canonicalWorkspace(workspace)
	if err != nil {
		return err
	}
	path, err := trustFilePath()
	if err != nil {
		return err
	}
	return config.WithTargetLock(path, func() error {
		list, err := loadTrustFromPath(path)
		if err != nil {
			return err
		}
		next, changed := mutate(list, canonical)
		if !changed {
			return nil
		}
		return saveTrustToPathUnlocked(path, next)
	})
}

// IsWorkspaceTrusted reports whether workspace, or any symlink to it, is in the trusted
// list. A blank path or an unreadable trust store returns an error.
func IsWorkspaceTrusted(workspace string) (bool, error) {
	trustMu.Lock()
	defer trustMu.Unlock()
	canonical, err := canonicalWorkspace(workspace)
	if err != nil {
		return false, err
	}
	list, err := loadTrustLocked()
	if err != nil {
		return false, err
	}
	return slices.Contains(list, canonical), nil
}

// TrustedWorkspaces returns the canonical, sorted, unique trusted list.
func TrustedWorkspaces() ([]string, error) {
	trustMu.Lock()
	defer trustMu.Unlock()
	return loadTrustLocked()
}

// TrustWorkspace adds workspace to the trusted list. Adding an entry that is already
// present leaves the file untouched.
func TrustWorkspace(workspace string) error {
	return updateTrust(workspace, func(list []string, canonical string) ([]string, bool) {
		if slices.Contains(list, canonical) {
			return nil, false
		}
		list = append(list, canonical)
		slices.Sort(list)
		return list, true
	})
}

// RevokeWorkspace removes workspace from the trusted list. Removing an entry that is
// not present leaves the file untouched.
func RevokeWorkspace(workspace string) error {
	return updateTrust(workspace, func(list []string, canonical string) ([]string, bool) {
		kept := make([]string, 0, len(list))
		for _, ws := range list {
			if ws != canonical {
				kept = append(kept, ws)
			}
		}
		if len(kept) == len(list) {
			return nil, false
		}
		return kept, true
	})
}

// IsTrusted reports whether the active workspace is trusted. It fails closed: an empty
// workspace or an unreadable trust store reports false.
func (m *Manager) IsTrusted() bool {
	trusted, err := IsWorkspaceTrusted(m.workspace)
	return err == nil && trusted
}

// TrustCurrent adds the active workspace to the trusted list.
func (m *Manager) TrustCurrent() error {
	return TrustWorkspace(m.workspace)
}

// RevokeCurrent removes the active workspace from the trusted list.
func (m *Manager) RevokeCurrent() error {
	return RevokeWorkspace(m.workspace)
}
