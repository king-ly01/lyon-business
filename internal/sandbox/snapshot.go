package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Snapshot refusals. copySnapshot fails on the first entry it will not copy: an error
// that wraps one of these names the kind of problem, and the message names the entry.
var (
	errSnapshotLink     = errors.New("refusing to copy a link, junction or reparse point")
	errSnapshotHardlink = errors.New("refusing to copy a hard link")
	errSnapshotSpecial  = errors.New("refusing to copy a special file")
	errSnapshotLimit    = errors.New("snapshot limit exceeded")
	errSnapshotOverlap  = errors.New("snapshot destination overlaps the workspace")
	errSnapshotNotEmpty = errors.New("snapshot destination is not empty")
	errSnapshotChanged  = errors.New("file changed while being copied")
)

// snapshotLimits bound the copy so a hostile or accidental workspace cannot exhaust the
// temporary directory's space or inodes or the process's stack.
type snapshotLimits struct {
	// entries counts every regular file and directory written to the copy.
	entries int64
	// bytes is the total file content copied.
	bytes int64
	// depth is the number of path components allowed below the workspace root.
	depth int
}

func defaultSnapshotLimits() snapshotLimits {
	return snapshotLimits{entries: 50_000, bytes: 1 << 30, depth: 64}
}

// orDefaults replaces a zero or negative limit with the default, so a caller that only
// wants to lower one limit can leave the others unset.
func (l snapshotLimits) orDefaults() snapshotLimits {
	d := defaultSnapshotLimits()
	if l.entries <= 0 {
		l.entries = d.entries
	}
	if l.bytes <= 0 {
		l.bytes = d.bytes
	}
	if l.depth <= 0 {
		l.depth = d.depth
	}
	return l
}

// snapshotReadDirChunk bounds how many directory entries are held at once; a directory
// with millions of entries must not be read whole before the entry limit applies.
const snapshotReadDirChunk = 128

// copySnapshot copies the workspace at src into dst, an already created, empty, private
// temporary directory, for a trial run that must not touch src. Both trees are opened
// as os.Root handles: nothing is read outside src, nothing is written outside dst, and
// src is never written to. Every name is inspected with Lstat before it is copied, and
// a symbolic link, junction, other reparse point, hard link or special file ends the
// copy with an error, because each can carry content from outside the workspace or
// behave differently from a file in the copy. Version-control and agent state, .env
// files and common credential files are left out instead (see snapshotExcluded). On
// error the copy is incomplete and the caller must discard dst.
func copySnapshot(ctx context.Context, src, dst string, limits snapshotLimits) error {
	return copySnapshotWithBaseline(ctx, src, dst, limits, nil)
}

type BaselineEntry struct {
	SHA256 string
	Size   int64
}

func copySnapshotWithBaseline(ctx context.Context, src, dst string, limits snapshotLimits, baseline map[string]BaselineEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkSnapshotDisjoint(src, dst); err != nil {
		return err
	}
	srcRoot, err := os.OpenRoot(src)
	if err != nil {
		return fmt.Errorf("snapshot: %s: %w", src, err)
	}
	defer srcRoot.Close()
	dstRoot, err := os.OpenRoot(dst)
	if err != nil {
		return fmt.Errorf("snapshot: %s: %w", dst, err)
	}
	defer dstRoot.Close()

	copier := &snapshotCopy{ctx: ctx, src: srcRoot, dst: dstRoot, limits: limits.orDefaults(), baseline: baseline}
	if err := copier.checkDestinationEmpty(); err != nil {
		return err
	}
	return copier.walkDir(".", 0, nil)
}

// checkSnapshotDisjoint refuses a destination inside the workspace and a workspace
// inside the destination: copying a tree into itself recurses until the disk fills, and
// a destination containing the workspace would overwrite it. Both paths are resolved
// first so a link cannot hide the overlap.
func checkSnapshotDisjoint(src, dst string) error {
	absSrc, err := filepath.Abs(src)
	if err != nil {
		return fmt.Errorf("snapshot: %s: %w", src, err)
	}
	absDst, err := filepath.Abs(dst)
	if err != nil {
		return fmt.Errorf("snapshot: %s: %w", dst, err)
	}
	realSrc, err := filepath.EvalSymlinks(absSrc)
	if err != nil {
		return fmt.Errorf("snapshot: %s: %w", src, err)
	}
	realDst, err := filepath.EvalSymlinks(absDst)
	if err != nil {
		return fmt.Errorf("snapshot: %s: %w", dst, err)
	}
	if snapshotWithin(realDst, realSrc) || snapshotWithin(realSrc, realDst) {
		return fmt.Errorf("snapshot: %w: %s and %s", errSnapshotOverlap, src, dst)
	}
	return nil
}

// snapshotWithin reports whether path is dir itself or lies beneath it.
func snapshotWithin(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

type snapshotCopy struct {
	baseline map[string]BaselineEntry
	inspect  func(string, *os.File, os.FileInfo) error
	ctx      context.Context
	src, dst *os.Root
	limits   snapshotLimits
	entries  int64
	bytes    int64
}

// checkDestinationEmpty refuses a destination that already holds something: the copy
// is meant for a fresh private directory, and merging into a populated one could
// overwrite files the caller did not mean to replace.
func (s *snapshotCopy) checkDestinationEmpty() error {
	d, err := s.dst.Open(".")
	if err != nil {
		return fmt.Errorf("snapshot: %s: %w", s.dst.Name(), err)
	}
	defer d.Close()
	entries, err := d.ReadDir(1)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("snapshot: %s: %w", s.dst.Name(), err)
	}
	if len(entries) != 0 {
		return fmt.Errorf("snapshot: %s: %w", s.dst.Name(), errSnapshotNotEmpty)
	}
	return nil
}

// Both passes use the same bounded traversal and handle checks. Only the initial
// copy skips excluded names; newly introduced excluded paths must fail the diff.
func (s *snapshotCopy) walkDir(rel string, depth int, expected os.FileInfo) error {
	d, err := s.src.Open(rel)
	if err != nil {
		return fmt.Errorf("snapshot: %s: %w", rel, err)
	}
	defer d.Close()
	if expected != nil {
		actual, err := d.Stat()
		if err != nil || !actual.IsDir() || !os.SameFile(actual, expected) {
			return fmt.Errorf("snapshot: %s: %w", rel, errSnapshotChanged)
		}
	}
	for {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		entries, err := d.ReadDir(snapshotReadDirChunk)
		for _, entry := range entries {
			if err := s.ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			if s.inspect == nil && snapshotExcluded(name) {
				continue
			}
			if (s.baseline != nil || s.inspect != nil) && !validApplySegment(name) {
				return fmt.Errorf("invalid v4 path segment %q in %q", name, rel)
			}
			if err := s.walkEntry(filepath.Join(rel, name), depth+1); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("snapshot: %s: %w", rel, err)
		}
	}
}

func (s *snapshotCopy) walkEntry(rel string, depth int) error {
	if depth > s.limits.depth {
		return fmt.Errorf("snapshot: %s: %w (deeper than %d levels)", rel, errSnapshotLimit, s.limits.depth)
	}
	// Lstat, not Stat: the entry is judged as it is, not as whatever it points to.
	info, err := s.src.Lstat(rel)
	if err != nil {
		return fmt.Errorf("snapshot: %s: %w", rel, err)
	}
	mode := info.Mode()
	switch {
	case mode&(os.ModeSymlink|os.ModeIrregular) != 0:
		// Windows sets ModeSymlink for symlinks and junctions and ModeIrregular for
		// the other reparse points (cloud placeholders, WSL device nodes, app
		// execution aliases); none of them is a file to run a trial on.
		return fmt.Errorf("snapshot: %s: %w", rel, errSnapshotLink)
	case mode.IsDir():
		if err := s.countEntry(rel); err != nil {
			return err
		}
		if s.inspect == nil {
			if err := s.dst.Mkdir(rel, snapshotDirMode(mode)); err != nil {
				return fmt.Errorf("snapshot: %s: %w", rel, err)
			}
		}
		return s.walkDir(rel, depth, info)
	case mode.IsRegular():
		if err := s.countEntry(rel); err != nil {
			return err
		}
		return s.visitFile(rel, info)
	default:
		return fmt.Errorf("snapshot: %s: %w (type %s)", rel, errSnapshotSpecial, mode.Type())
	}
}

func (s *snapshotCopy) countEntry(rel string) error {
	s.entries++
	if s.entries > s.limits.entries {
		return fmt.Errorf("snapshot: %s: %w (more than %d files and directories)", rel, errSnapshotLimit, s.limits.entries)
	}
	return nil
}

type snapshotReader struct {
	ctx context.Context
	r   io.Reader
}

func (r snapshotReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func (s *snapshotCopy) visitFile(rel string, info os.FileInfo) error {
	remaining := s.limits.bytes - s.bytes
	if s.inspect == nil && info.Size() > remaining {
		return fmt.Errorf("snapshot: %s: %w (more than %d bytes)", rel, errSnapshotLimit, s.limits.bytes)
	}
	in, err := s.src.Open(rel)
	if err != nil {
		return fmt.Errorf("snapshot: %s: %w", rel, err)
	}
	defer in.Close()
	if err := checkSnapshotHandle(in, rel, info); err != nil {
		return err
	}
	if s.inspect != nil {
		if err := s.inspect(filepath.ToSlash(rel), in, info); err != nil {
			return err
		}
		return checkSnapshotHandle(in, rel, info)
	}
	// O_EXCL: the copy never replaces anything that is already in the destination.
	out, err := s.dst.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, snapshotFileMode(info.Mode()))
	if err != nil {
		return fmt.Errorf("snapshot: %s: %w", rel, err)
	}
	// One byte past the budget detects a file that grew since Lstat without writing
	// more than the budget allows.
	r := io.LimitReader(in, remaining+1)
	h := sha256.New()
	if s.baseline != nil {
		r = io.TeeReader(r, h)
	}
	n, copyErr := io.Copy(out, snapshotReader{s.ctx, r})
	if closeErr := out.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return fmt.Errorf("snapshot: %s: %w", rel, copyErr)
	}
	if n > remaining {
		return fmt.Errorf("snapshot: %s: %w (more than %d bytes)", rel, errSnapshotLimit, s.limits.bytes)
	}
	if n != info.Size() {
		return fmt.Errorf("snapshot: %s: %w", rel, errSnapshotChanged)
	}
	if err := checkSnapshotHandle(in, rel, info); err != nil {
		return err
	}
	s.bytes += n
	if s.baseline != nil {
		s.baseline[filepath.ToSlash(rel)] = BaselineEntry{hex.EncodeToString(h.Sum(nil)), n}
	}
	return nil
}

// checkSnapshotHandle verifies the file that was actually opened, not the Lstat
// result: the two can differ if the workspace changes underneath the copy, and only
// the handle tells a hard link, whose other name may be outside the workspace.
func checkSnapshotHandle(f *os.File, rel string, expected os.FileInfo) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("snapshot: %s: %w", rel, err)
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, expected) || info.Size() != expected.Size() || !info.ModTime().Equal(expected.ModTime()) {
		return fmt.Errorf("snapshot: %s: %w (type %s)", rel, errSnapshotChanged, info.Mode().Type())
	}
	return checkSnapshotLinks(f, info, rel)
}

// snapshotExcludedNames are left out of the copy wherever they appear, as a file or a
// directory, matched without regard to case: agent and version-control state and the
// credential files developers keep next to a project. Only names are matched; a
// secret under an ordinary name is copied like any other file.
var snapshotExcludedNames = map[string]bool{
	".git":                                 true,
	".lyon":                                true,
	".codex":                               true,
	".config":                              true,
	".kube":                                true,
	".gnupg-private-keys-v1.d":             true,
	".lyon-business":                       true,
	".lyon-business-tmp":                   true,
	".lyonex":                              true,
	".lyonex-tmp":                          true,
	".ssh":                                 true,
	".gnupg":                               true,
	".aws":                                 true,
	".azure":                               true,
	".docker":                              true,
	".netrc":                               true,
	"_netrc":                               true,
	".npmrc":                               true,
	".pypirc":                              true,
	".htpasswd":                            true,
	".pgpass":                              true,
	".git-credentials":                     true,
	"credentials":                          true,
	"credentials.json":                     true,
	"credentials.xml":                      true,
	"auth.json":                            true,
	"service-account.json":                 true,
	"service-account-key.json":             true,
	"application_default_credentials.json": true,
	// SSH private keys as ssh-keygen names them; the matching .pub files are public.
	"id_rsa":        true,
	"id_dsa":        true,
	"id_ecdsa":      true,
	"id_ecdsa_sk":   true,
	"id_ed25519":    true,
	"id_ed25519_sk": true,
}

// snapshotExcludedSuffixes match private key and keystore files by extension.
var snapshotExcludedSuffixes = []string{".pem", ".key", ".p12", ".pfx", ".pkcs12", ".jks", ".keystore", ".kdbx", ".ppk", ".keytab"}

// snapshotExcluded reports whether an entry named name is left out: .git, .lyon-business,
// every .env variant, the names in snapshotExcludedNames and the suffixes in
// snapshotExcludedSuffixes.
func snapshotExcluded(name string) bool {
	lower := strings.ToLower(strings.TrimRight(name, " ."))
	if snapshotExcludedNames[lower] || strings.HasPrefix(lower, ".env") {
		return true
	}
	for _, suffix := range snapshotExcludedSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

const (
	maxApplyOps    = 64
	maxApplyFile   = 8 << 20
	maxApplyBytes  = 32 << 20
	maxApplyOutput = 64 << 10
)

func validApplySegment(name string) bool {
	if name == "" || !utf8.ValidString(name) || strings.TrimRight(name, " .") != name ||
		strings.ContainsAny(name, `\/:*?"<>|`) || strings.IndexFunc(name, unicode.IsControl) >= 0 || snapshotExcluded(name) {
		return false
	}
	stem, _, _ := strings.Cut(name, ".")
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	if strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT") {
		digit, n := utf8.DecodeRuneInString(stem[3:])
		return len(stem) != 3+n || !strings.ContainsRune("123456789¹²³", digit)
	}
	return true
}

func validApplyPath(path string) bool {
	parts := strings.Split(path, "/")
	if len(parts) > 64 {
		return false
	}
	for _, part := range parts {
		if !validApplySegment(part) {
			return false
		}
	}
	return true
}

type applyOp struct {
	Op         string `json:"op"`
	Path       string `json:"path"`
	BaseSHA256 string `json:"base_sha256,omitempty"`
	NewSHA256  string `json:"new_sha256,omitempty"`
	Size       int64  `json:"size"`
	blob       []byte
}

func inspectSnapshot(ctx context.Context, dst string, inspect func(string, *os.File, os.FileInfo) error) error {
	info, err := os.Lstat(dst)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return fmt.Errorf("snapshot: %s: %w", dst, errSnapshotLink)
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()
	s := snapshotCopy{ctx: ctx, src: root, limits: defaultSnapshotLimits(), inspect: inspect}
	return s.walkDir(".", 0, info)
}

func buildApplyDiff(ctx context.Context, dst string, baseline map[string]BaselineEntry) ([]applyOp, error) {
	missing := make(map[string]BaselineEntry, len(baseline))
	for path, entry := range baseline {
		if !validApplyPath(path) {
			return nil, fmt.Errorf("invalid v4 baseline path %q", path)
		}
		missing[path] = entry
	}
	ops := make([]applyOp, 0)
	total := 0
	add := func(op applyOp) error {
		if len(ops) >= maxApplyOps {
			return fmt.Errorf("v4: more than 64 changes at %q", op.Path)
		}
		total += len(op.blob)
		if total > maxApplyBytes {
			return fmt.Errorf("v4: payload exceeds 32 MiB at %q", op.Path)
		}
		ops = append(ops, op)
		return nil
	}
	err := inspectSnapshot(ctx, dst, func(path string, f *os.File, info os.FileInfo) error {
		base, exists := baseline[path]
		delete(missing, path)
		size := info.Size()
		r := snapshotReader{ctx, io.LimitReader(f, size+1)}
		if size > maxApplyFile {
			// Large unchanged inputs are not payloads. Hash them without buffering.
			if exists && size == base.Size {
				h := sha256.New()
				n, err := io.Copy(h, r)
				if err != nil {
					return err
				}
				if n == size && hex.EncodeToString(h.Sum(nil)) == base.SHA256 {
					return nil
				}
			}
			return fmt.Errorf("v4: %q exceeds 8 MiB", path)
		}
		data := make([]byte, int(size))
		if _, err := io.ReadFull(r, data); err != nil {
			return fmt.Errorf("v4: read %q: %w", path, err)
		}
		digest := fmt.Sprintf("%x", sha256.Sum256(data))
		if exists && base.Size == size && base.SHA256 == digest {
			return nil
		}
		op := applyOp{Op: "create", Path: path, NewSHA256: digest, Size: size, blob: data}
		if exists {
			op.Op, op.BaseSHA256 = "modify", base.SHA256
		}
		return add(op)
	})
	if err != nil {
		return nil, err
	}
	for path, base := range missing {
		if err := add(applyOp{Op: "delete", Path: path, BaseSHA256: base.SHA256}); err != nil {
			return nil, err
		}
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].Path < ops[j].Path })
	return ops, nil
}

// After "snapshot ready v4\n" and host byte 0x01, stdout is exactly:
// LE32(exit), LE32(JSON byte count), UTF-8 JSON, raw blobs, LE32(output byte
// count), combined output. No padding, delimiters or blob lengths on the wire.
// For exit 0 consume size bytes per create/modify in ops order; delete has
// size 0. Nonzero exit omits both JSON and blobs. See TestApplyWireVectors.
func writeApplyFrame(w io.Writer, code uint32, ops []applyOp, output string) error {
	var manifest []byte
	if code == 0 {
		if ops == nil {
			ops = []applyOp{}
		}
		var err error
		manifest, err = json.Marshal(struct {
			Version int       `json:"version"`
			Ops     []applyOp `json:"ops"`
		}{4, ops})
		if err != nil {
			return err
		}
	} else {
		ops = nil
	}
	if err := binary.Write(w, binary.LittleEndian, [2]uint32{code, uint32(len(manifest))}); err != nil {
		return err
	}
	if _, err := w.Write(manifest); err != nil {
		return err
	}
	for _, op := range ops {
		if _, err := w.Write(op.blob); err != nil {
			return err
		}
	}
	output = output[:min(len(output), maxApplyOutput)]
	if err := binary.Write(w, binary.LittleEndian, uint32(len(output))); err != nil {
		return err
	}
	_, err := io.WriteString(w, output)
	return err
}
