package tools

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/osport"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
		return "", fmt.Errorf("path %q escapes workspace root; %s", targetPath, outsideHint)
	}

	// Check symlinks on every existing component
	if err := checkNoSymlinkEscape(realRoot, candidate); err != nil {
		return "", err
	}
	return candidate, nil
}

func resolveWritePath(workspace, target string) (string, error) {
	p, err := ResolveSafePath(workspace, target)
	if err != nil {
		return "", err
	}
	base, _, _ := strings.Cut(filepath.Base(p), ":")
	name := strings.ToLower(strings.TrimRight(base, " ."))
	switch name {
	case "permissions.json", "permission-rules.json", "auto-approve", "trusted.json":
		dir := filepath.Dir(p)
		if strings.EqualFold(strings.TrimRight(filepath.Base(dir), " ."), ".lyon-business") {
			return "", errors.New("permission settings cannot be changed by file tools")
		}
		cfg, err := config.ConfigDir()
		if err != nil {
			return "", err
		}
		cfg, err = filepath.Abs(cfg)
		if err != nil {
			return "", err
		}
		if real, err := filepath.EvalSymlinks(cfg); err == nil {
			cfg = real
		}
		if strings.EqualFold(filepath.Clean(cfg), dir) {
			return "", errors.New("permission settings cannot be changed by file tools")
		}
	}
	return p, nil
}

// PathCandidates lists the absolute paths that a file tool may touch for target, so a
// permission rule matches however the user spelled it. read_file and view_image open
// "@alias/name" inside an attached directory; every other tool, and an unknown alias,
// resolves against the workspace. Every spelling is listed: the lexical path, its
// symlink-resolved form when it exists, and for a workspace-relative target the path
// ResolveSafePath returns. "~/..." is listed under the home directory and under the
// workspace, since read tools take the former and the other tools the latter. A target
// the tools cannot resolve yields nothing; the tool then fails on its own.
func (env *Env) PathCandidates(tool, target string) []string {
	if tool == "read_file" || tool == "view_image" {
		if dir, name, ok := env.attachedDir(target); ok {
			root, err := filepath.Abs(dir.Path)
			if err != nil {
				return nil
			}
			return lexicalAndResolved(filepath.Join(root, filepath.FromSlash(name)))
		}
	}
	p := strings.TrimSpace(target)
	if p == "" {
		p = "."
	}
	var lex string
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return nil
		}
		lex = filepath.Join(strings.TrimSpace(home), rest)
	} else if filepath.IsAbs(p) {
		lex = filepath.Clean(p)
	} else {
		ws, err := filepath.Abs(env.Workspace)
		if err != nil {
			return nil
		}
		lex = filepath.Join(ws, p)
	}
	out := lexicalAndResolved(lex)
	if resolved, err := ResolveSafePath(env.Workspace, p); err == nil && !slices.Contains(out, resolved) {
		out = append(out, resolved)
	}
	return out
}

// lexicalAndResolved lists lex and, when it exists, its symlink-resolved spelling.
func lexicalAndResolved(lex string) []string {
	out := []string{lex}
	if real, err := filepath.EvalSymlinks(lex); err == nil && !slices.Contains(out, real) {
		out = append(out, real)
	}
	return out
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
				return fmt.Errorf("resolved path %q escapes workspace root; %s", resolved, outsideHint)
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

// WorkspaceRoot is the workspace opened as an os.Root. The file tools create,
// write and remove through it: os.Root resolves every component of a name
// itself and refuses to leave the root, so a directory swapped for a symlink
// after ResolveSafePath validated the path cannot redirect the operation
// outside the workspace.
type WorkspaceRoot struct {
	root *os.Root
	real string
}

// OpenWorkspaceRoot opens workspace for rooted file operations. The root is
// the symlink-resolved workspace, the base ResolveSafePath returns paths in.
func OpenWorkspaceRoot(workspace string) (*WorkspaceRoot, error) {
	if workspace == "" {
		return nil, errors.New("workspace root is empty")
	}
	absRoot, err := filepath.Abs(workspace)
	if err != nil {
		return nil, err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root: %w", err)
	}
	root, err := os.OpenRoot(realRoot)
	if err != nil {
		return nil, err
	}
	return &WorkspaceRoot{root: root, real: realRoot}, nil
}

func (w *WorkspaceRoot) Close() error { return w.root.Close() }

// Name turns the absolute path ResolveSafePath returned into a name inside
// the root. The root directory itself is never a file target.
func (w *WorkspaceRoot) Name(abs string) (string, error) {
	rel, err := filepath.Rel(w.real, abs)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("path %q is not inside the workspace", abs)
	}
	return rel, nil
}

func (w *WorkspaceRoot) Lstat(name string) (fs.FileInfo, error) { return w.root.Lstat(name) }
func (w *WorkspaceRoot) Open(name string) (*os.File, error)     { return w.root.Open(name) }
func (w *WorkspaceRoot) Remove(name string) error               { return w.root.Remove(name) }

// WriteFile atomically replaces name with data through the root, creating
// missing parent directories as AtomicWriteFile does: the temporary file is
// created beside name, synced and renamed into place, every step inside the
// root.
func (w *WorkspaceRoot) WriteFile(name string, data []byte, perm os.FileMode) error {
	if err := w.mkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	tmp, tmpName, err := w.createTemp(name)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = w.root.Remove(tmpName)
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
	if err := w.rename(tmpName, name); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// createTemp creates a uniquely named private file beside name inside the root
// and returns it with that name.
func (w *WorkspaceRoot) createTemp(name string) (*os.File, string, error) {
	dir, _ := filepath.Split(name)
	for attempt := 0; attempt < 10000; attempt++ {
		var rnd [6]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, "", err
		}
		tmpName := filepath.Join(dir, ".lyon-business-write-"+hex.EncodeToString(rnd[:]))
		f, err := w.root.OpenFile(tmpName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return nil, "", err
		}
		return f, tmpName, nil
	}
	return nil, "", errors.New("no usable temporary file name beside " + name)
}

// mkdirAll creates name and its missing parents inside the root.
func (w *WorkspaceRoot) mkdirAll(name string, perm os.FileMode) error {
	if name == "" || name == "." {
		return nil
	}
	if info, err := w.root.Stat(name); err == nil {
		if info.IsDir() {
			return nil
		}
		return &os.PathError{Op: "mkdir", Path: name, Err: errors.New("not a directory")}
	}
	if err := w.mkdirAll(filepath.Dir(name), perm); err != nil {
		return err
	}
	if err := w.root.Mkdir(name, perm); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

// AtomicWriteFile writes content to path atomically via temp file + rename in the same directory.
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".lyon-business-write-*")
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
