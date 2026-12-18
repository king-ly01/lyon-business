package tools

import (
	"errors"
	"fmt"
	"github.com/king-ly01/lyonex/internal/osport"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ResolveSafePath resolves targetPath relative to workspaceRoot and guarantees it stays inside
// workspaceRoot without escaping via ".." or symlinks.
func ResolveSafePath(workspaceRoot, targetPath string) (string, error) {
	if workspaceRoot == "" {
		return "", errors.New("workspace root is empty")
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return "", err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("resolve workspace root: %w", err)
	}

	p := strings.TrimSpace(targetPath)
	if p == "" {
		p = "."
	}
	var candidate string
	if filepath.IsAbs(p) {
		candidate = filepath.Clean(p)
	} else {
		candidate = filepath.Clean(filepath.Join(realRoot, p))
	}

	// Quick lexical check first
	if !isWithin(realRoot, candidate) {
		return "", fmt.Errorf("path %q escapes workspace root", targetPath)
	}

	// Check symlinks on every existing component
	if err := checkNoSymlinkEscape(realRoot, candidate); err != nil {
		return "", err
	}
	return candidate, nil
}

func isWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func checkNoSymlinkEscape(realRoot, candidate string) error {
	// Walk up until we find an existing path, then EvalSymlinks it.
	cur := candidate
	for {
		info, err := os.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("symlink not allowed: %q", cur)
			}
			resolved, rerr := filepath.EvalSymlinks(cur)
			if rerr != nil {
				return rerr
			}
			if !isWithin(realRoot, resolved) {
				return fmt.Errorf("resolved path %q escapes workspace root", resolved)
			}
			// Also ensure no intermediate component between realRoot and cur is a symlink
			rel, err := filepath.Rel(realRoot, cur)
			if err != nil {
				return err
			}
			if rel != "." {
				parts := strings.Split(rel, string(filepath.Separator))
				walk := realRoot
				for _, part := range parts {
					walk = filepath.Join(walk, part)
					li, lerr := os.Lstat(walk)
					if lerr != nil {
						return lerr
					}
					if li.Mode()&os.ModeSymlink != 0 {
						return fmt.Errorf("symlink component not allowed: %q", walk)
					}
				}
			}
			return nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return fmt.Errorf("cannot resolve path %q", candidate)
		}
		cur = parent
	}
}

// OpenReadNoFollow opens a regular file for reading with O_NOFOLLOW to avoid TOCTOU symlink races.
func OpenReadNoFollow(path string) (*os.File, error) {
	return osport.Open(path)
}

// AtomicWriteFile writes content to path atomically via temp file + rename in the same directory.
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".lyonex-write-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
