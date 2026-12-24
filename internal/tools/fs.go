package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/skills"
)

const (
	maxReadBytes     = 256 * 1024
	outlineThreshold = 400
)

// --- read_file ---

const maxImageBytes = 4 * 1024 * 1024

// imageKind describes one image format keyed by file extension. match is the
// authoritative magic-header check; unknownSniff is the one other content type
// http.DetectContentType may report for the format. Its WebP signature needs
// 14 bytes ("WEBPVP"), so a shorter RIFF/WEBP header reports application/octet-stream.
type imageKind struct {
	mime         string
	match        func([]byte) bool
	unknownSniff string
}

var imageKinds = map[string]imageKind{
	".png":  {mime: "image/png", match: hasSig("\x89PNG\r\n\x1a\n")},
	".jpg":  {mime: "image/jpeg", match: hasSig("\xff\xd8\xff")},
	".jpeg": {mime: "image/jpeg", match: hasSig("\xff\xd8\xff")},
	".webp": {mime: "image/webp", match: isWebP, unknownSniff: "application/octet-stream"},
	".gif":  {mime: "image/gif", match: isGIF},
}

func hasSig(sig string) func([]byte) bool {
	prefix := []byte(sig)
	return func(data []byte) bool { return bytes.HasPrefix(data, prefix) }
}

func isGIF(data []byte) bool {
	return bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))
}

func isWebP(data []byte) bool {
	return len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && string(data[8:12]) == "WEBP"
}

type ReadFileTool struct{}

type ExtraDir struct {
	Alias, Path string
	Identity    os.FileInfo
}

// attachedDir reports whether target names "@alias/name" inside an attached
// directory and returns that directory with name. name may still be invalid; an
// unknown alias is no match, and the caller then resolves target against the
// workspace like any other.
func (env *Env) attachedDir(target string) (ExtraDir, string, bool) {
	alias, name, slash := strings.Cut(filepath.ToSlash(target), "/")
	if !slash || !strings.HasPrefix(alias, "@") {
		return ExtraDir{}, "", false
	}
	for _, dir := range env.ExtraDirs {
		if strings.EqualFold(alias, "@"+strings.TrimPrefix(dir.Alias, "@")) {
			return dir, name, true
		}
	}
	return ExtraDir{}, "", false
}

func (env *Env) openRead(target string) (*os.File, error) {
	if dir, name, ok := env.attachedDir(target); ok {
		if !fs.ValidPath(name) || !filepath.IsLocal(name) {
			return nil, errors.New("invalid path in attached directory")
		}
		root, err := os.OpenRoot(dir.Path)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		info, err := root.Stat(".")
		if err != nil || dir.Identity == nil || !os.SameFile(info, dir.Identity) {
			return nil, errors.New("attached directory changed; attach it again")
		}
		file, err := root.Lstat(name)
		if err != nil || !file.Mode().IsRegular() {
			return nil, errors.New("expected a regular file in attached directory")
		}
		f, err := root.Open(name)
		if err != nil {
			return nil, err
		}
		if err := RejectHardLink(f, target); err != nil {
			_ = f.Close()
			return nil, err
		}
		return f, nil
	}
	p, err := resolveReadPath(env.Workspace, target)
	if err != nil {
		return nil, err
	}
	f, err := OpenReadNoFollow(p)
	if err != nil {
		return nil, err
	}
	if err := RejectHardLink(f, target); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// RejectHardLink refuses a regular file with more than one directory entry. A
// hard link placed inside the workspace exposes a file from outside it, which
// no symlink check can catch. Other file kinds are left to the caller.
func RejectHardLink(f *os.File, path string) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Mode().IsRegular() && !singleLink(f, info) {
		return fmt.Errorf("%q is a hard-linked file; hint: the file is linked to one outside the workspace, ask the user to copy it into the workspace", path)
	}
	return nil
}

// requireRegularFile refuses everything but a regular file, then applies
// RejectHardLink. Files about to be rewritten or removed must be plain files.
func requireRegularFile(f *os.File, path string) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("%q is a directory", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%q is not a regular file", path)
	}
	return RejectHardLink(f, path)
}

var _ RichTool = (*ReadFileTool)(nil)

func (t *ReadFileTool) Name() string                       { return "read_file" }
func (t *ReadFileTool) Capability() permissions.Capability { return permissions.CapRead }
func (t *ReadFileTool) Description() string {
	return "Read a workspace file, or a file inside the global skill directories. Text files always include 1-indexed line numbers, even when start_line and end_line are omitted. Over 400 lines: defaults to an outline (first 60 lines and up to 200 declarations). Use full=true or a line range. Read DOCX/XLSX/PPTX/ODT/ODS/ODP, PDF text or page images, audio/video metadata and video frames. Local images (.png, .jpg, .jpeg, .webp, .gif, up to 4 MiB) are returned directly as multimodal visual input."
}
func (t *ReadFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "File path relative to the workspace, or a file inside the global skill directories."},
			"full": {"type":"boolean"},
        "sheet_index":{"type":"integer","minimum":1},"visible_cells":{"type":"string","description":"A1:D20"},
        "start_page":{"type":"integer","minimum":1},"end_page":{"type":"integer","minimum":1},
        "content_layers":{"type":"array","items":{"enum":["data","formulas","page_text","page_image","metadata","frame"]}},"frame_seconds":{"type":"number","minimum":0},
			"start_line": {"type": "integer", "description": "1-indexed start line (inclusive)."},
			"end_line": {"type": "integer", "description": "1-indexed end line (inclusive)."}
		},
		"required": ["path"]
	}`)
}

func (t *ReadFileTool) ExecuteRich(ctx context.Context, raw json.RawMessage, env *Env) (RichOutput, error) {
	if env == nil {
		return RichOutput{}, errors.New("workspace environment is required")
	}
	var args struct {
		mediaOptions
		Path      string `json:"path"`
		Full      bool   `json:"full"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return RichOutput{}, err
	}
	f, err := env.openRead(args.Path)
	if err != nil {
		return RichOutput{}, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return RichOutput{}, err
	}
	if info.IsDir() {
		return RichOutput{}, fmt.Errorf("%q is a directory", args.Path)
	}

	if kind, ok := imageKinds[strings.ToLower(filepath.Ext(f.Name()))]; ok {
		return readImage(f, args.Path, info, kind)
	}
	if out, handled, err := readMedia(ctx, f, info, args.mediaOptions); handled {
		return out, err
	}
	if env.StoreDir != "" {
		return t.readSpillable(env, f, info.Size(), args.StartLine, args.EndLine)
	}

	start := args.StartLine
	start = max(start, 1)
	end := args.EndLine

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)

	outline := !args.Full && args.StartLine == 0 && end == 0
	var out, head, declarations strings.Builder
	lineNum, shown, nDecl := 0, 0, 0
	truncated := false
	for scanner.Scan() {
		lineNum++
		if lineNum < start {
			continue
		}
		if end > 0 && lineNum > end {
			break
		}
		if outline {
			if lineNum <= 60 {
				fmt.Fprintf(&head, "%d: %s\n", lineNum, clipLine(scanner.Text(), 1024))
			} else if nDecl < 200 && outlineDecl.Match(scanner.Bytes()) {
				fmt.Fprintf(&declarations, "%d: %s\n", lineNum, clipLine(scanner.Text(), 768))
				nDecl++
			}
			if lineNum > outlineThreshold {
				continue
			}
		}
		if truncated || out.Len()+len(scanner.Bytes())+12 > maxReadBytes {
			truncated = true
			if outline {
				continue
			}
			break
		}
		fmt.Fprintf(&out, "%d: %s\n", lineNum, scanner.Text())
		shown++
	}
	if outline && lineNum > outlineThreshold && scanner.Err() == nil {
		return RichOutput{Text: fmt.Sprintf("Outline: %d lines (use full=true or start_line/end_line)\nFirst 60 lines:\n%sDeclarations and headings:\n%s", lineNum, head.String(), declarations.String())}, nil
	}
	if err := scanner.Err(); err != nil {
		return RichOutput{}, err
	}
	if truncated {
		fmt.Fprintf(&out, "... (truncated at line %d; pass start_line/end_line to read more)\n", start+shown)
	}
	if shown == 0 {
		return RichOutput{Text: "(empty or out of range)"}, nil
	}
	return RichOutput{Text: out.String()}, nil
}

func (t *ReadFileTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	out, err := t.ExecuteRich(ctx, raw, env)
	return out.Text, err
}

func (t *ReadFileTool) readSpillable(env *Env, f *os.File, size int64, start, end int) (RichOutput, error) {
	r := bufio.NewReader(f)
	var out spillBuffer
	if start <= 1 && end <= 0 && size > 0 {
		// Allow for line numbers, without reserving an entire large or sparse file.
		hint := int(min(size, 256<<10))
		out.buf.Grow(hint + hint/8)
	}
	continued := false
	for n := 1; end <= 0 || n <= end; {
		line, more, err := r.ReadLine()
		if err == io.EOF {
			break
		}
		if err != nil {
			return RichOutput{}, err
		}
		if n >= start {
			if !continued {
				fmt.Fprintf(&out, "%d: ", n)
			}
			out.Write(line)
			if !more {
				out.Write([]byte{'\n'})
			}
		}
		continued = more
		if !more {
			n++
		}
	}
	if out.total == 0 {
		return RichOutput{Text: "(empty or out of range)"}, nil
	}
	if result, large := out.summary(env, "read_file"); large {
		return RichOutput{Text: result}, nil
	}
	return RichOutput{Text: out.buf.String()}, nil
}

const outsideHint = "hint: path is outside workspace; do not retry via shell, ask user to run /add-dir <dir>"

func readImage(f *os.File, path string, info fs.FileInfo, kind imageKind) (RichOutput, error) {
	if size := info.Size(); size > maxImageBytes {
		return RichOutput{}, fmt.Errorf("%s: image is %d bytes, exceeding the 4 MiB limit", path, size)
	} else if info.Mode().IsRegular() && size == 0 {
		return RichOutput{}, fmt.Errorf("%s: image is empty (0 bytes)", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxImageBytes+1))
	if err != nil {
		return RichOutput{}, err
	}
	if len(data) > maxImageBytes {
		return RichOutput{}, fmt.Errorf("%s: image exceeds the 4 MiB limit", path)
	}
	if len(data) == 0 {
		return RichOutput{}, fmt.Errorf("%s: image is empty (0 bytes)", path)
	}
	sniffed := http.DetectContentType(data)
	if !kind.match(data) || (sniffed != kind.mime && sniffed != kind.unknownSniff) {
		return RichOutput{}, fmt.Errorf("%s: not a valid %s file (detected %s)", path, kind.mime, sniffed)
	}
	return RichOutput{
		Text:   fmt.Sprintf("[image: %s (%s, %d bytes%s)]", path, kind.mime, len(data), imageSize(data)),
		Images: []ImageAttachment{{MIMEType: kind.mime, Base64Data: base64.StdEncoding.EncodeToString(data)}},
	}, nil
}

// resolveReadPath keeps read_file inside the workspace. A "~/..." target is
// never workspace-relative (ResolveSafePath would only join it to the root), and
// any target ResolveSafePath rejects is outside the workspace; both may only
// resolve inside the global skill directories.
func resolveReadPath(workspace, target string) (string, error) {
	p, err := ResolveSafePath(workspace, target)
	if err == nil && !strings.HasPrefix(strings.TrimSpace(target), "~/") {
		return p, nil
	}
	skillPath, skillErr := globalSkillReadPath(target)
	if skillErr != nil {
		if err != nil {
			return "", err
		}
		return "", fmt.Errorf("%w; %s", skillErr, outsideHint)
	}
	return skillPath, nil
}

// globalSkillReadPath resolves target inside the global skill directories, the
// only place read_file may reach outside the workspace. The target must be
// absolute or start with "~/" (never cwd-relative), must sit strictly inside
// one directory of skills.CompatGlobalDirs(), and must not sit under a
// dot-prefixed top-level entry such as .system, .git or .DS_Store. A root that
// is itself a symlink (symlinked HOME or XDG_CONFIG_HOME) is followed, but no
// symlink below it is, so nothing can escape the real root.
func globalSkillReadPath(target string) (string, error) {
	p := strings.TrimSpace(target)
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = strings.TrimSpace(home)
		if home == "" {
			return "", errors.New("home directory is empty")
		}
		p = filepath.Join(home, strings.TrimPrefix(p, "~/"))
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q is not inside the workspace or a global skill directory", target)
	}
	p = filepath.Clean(p)
	for _, root := range skills.CompatGlobalDirs() {
		absRoot, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		realRoot, err := filepath.EvalSymlinks(absRoot)
		if err != nil {
			continue
		}
		base := absRoot
		if !isWithin(absRoot, p) {
			base = realRoot // target given through the real location of a symlinked root
			if !isWithin(realRoot, p) {
				continue
			}
		}
		rel, err := filepath.Rel(base, p)
		if err != nil {
			continue
		}
		// The root itself, or a hidden top-level entry such as .system, .git or .DS_Store.
		if top, _, _ := strings.Cut(rel, string(filepath.Separator)); strings.HasPrefix(top, ".") {
			continue
		}
		candidate := filepath.Join(realRoot, rel)
		if err := checkNoSymlinkEscape(realRoot, candidate); err != nil {
			continue
		}
		return candidate, nil
	}
	return "", fmt.Errorf("path %q is not inside the workspace or a global skill directory", target)
}

// --- write_file ---

type WriteFileTool struct{}

func (t *WriteFileTool) Name() string                       { return "write_file" }
func (t *WriteFileTool) Capability() permissions.Capability { return permissions.CapWrite }
func (t *WriteFileTool) Description() string {
	return "Create or overwrite a file inside the workspace atomically."
}
func (t *WriteFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "File path relative to workspace."},
			"content": {"type": "string", "description": "Full content to write."}
		},
		"required": ["path", "content"]
	}`)
}

func (t *WriteFileTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	root, name, err := openWriteTarget(env.Workspace, args.Path)
	if err != nil {
		return "", err
	}
	defer root.Close()
	perm := os.FileMode(0o644)
	stat := ""
	if info, err := root.Lstat(name); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("refusing to write through symlink")
		}
		perm = info.Mode().Perm()
	} else if errors.Is(err, fs.ErrNotExist) {
		stat = fmt.Sprintf(" +%d -0", textLines(args.Content))
	}
	if err := root.WriteFile(name, []byte(args.Content), perm); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(args.Content), args.Path) + stat, nil
}

// --- edit_file ---

type EditFileTool struct{}

func (t *EditFileTool) Name() string                       { return "edit_file" }
func (t *EditFileTool) Capability() permissions.Capability { return permissions.CapWrite }
func (t *EditFileTool) Description() string {
	return "Replace a unique target or apply edits in order (unique whitespace fallback). Alternatively replace whole lines start_line through end_line inclusive, optionally verifying target. Do not combine a range with edits."
}
func (t *EditFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "File path relative to workspace."},
			"start_line":{"type":"integer","minimum":1}, "end_line":{"type":"integer","minimum":1},
			"target": {"type": "string", "description": "Exact text to replace."},
			"replacement": {"type": "string", "description": "Replacement text."},
			"edits": {
				"type": "array",
				"description": "List of {target, replacement} pairs to apply.",
				"items": {
					"type": "object",
					"properties": {
						"target": {"type": "string"},
						"replacement": {"type": "string"}
					},
					"required": ["target", "replacement"]
				}
			}
		},
		"required": ["path"]
	}`)
}

func (t *EditFileTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	type editPair struct {
		Target      string `json:"target"`
		Replacement string `json:"replacement"`
	}
	var args struct {
		Path        string     `json:"path"`
		Target      *string    `json:"target"`
		Replacement *string    `json:"replacement"`
		Start       *int       `json:"start_line"`
		End         *int       `json:"end_line"`
		Edits       []editPair `json:"edits"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	edits := args.Edits
	if args.Start != nil || args.End != nil {
		if args.Start == nil || *args.Start < 1 || edits != nil || args.Replacement == nil {
			return "", errors.New("line range requires positive start_line and replacement, without edits")
		}
		if args.End == nil {
			args.End = args.Start
		}
	} else if len(edits) == 0 {
		if args.Target == nil || args.Replacement == nil {
			return "", errors.New("target and replacement or edits required")
		}
		edits = []editPair{{*args.Target, *args.Replacement}}
	}
	root, name, err := openWriteTarget(env.Workspace, args.Path)
	if err != nil {
		return "", err
	}
	defer root.Close()
	f, err := root.Open(name)
	if err != nil {
		return "", err
	}
	info, err := f.Stat()
	if err == nil {
		err = requireRegularFile(f, args.Path)
	}
	if err != nil {
		_ = f.Close()
		return "", err
	}
	origBytes, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		return "", err
	}

	content := string(origBytes)
	var added, removed int
	count := len(edits)
	note := ""
	if args.Start != nil {
		content, err = replaceLines(content, *args.Start, *args.End, args.Target, *args.Replacement)
		if err != nil {
			return "", err
		}
		count = 1
		added, removed = textLines(*args.Replacement), *args.End-*args.Start+1
	}
	for i, e := range edits {
		if e.Target == "" {
			return "", fmt.Errorf("edit[%d]: empty target", i)
		}
		pos := strings.Index(content, e.Target)
		target, replacement := e.Target, e.Replacement
		if pos >= 0 {
			if strings.Contains(content[pos+1:], target) {
				return "", fmt.Errorf("edit[%d]: ambiguous target; %s", i, nearestLineHint(content, target))
			}
		} else {
			var ok bool
			pos, target, ok = fuzzyBlock(content, target)
			if !ok {
				return "", fmt.Errorf("edit[%d]: target not found in %s or ambiguous; %s", i, args.Path, nearestLineHint(content, e.Target))
			}
			replacement = reindentReplacement(target, e.Target, replacement)
			note = " (whitespace-normalized match)"
		}
		if target != replacement {
			added += textLines(replacement)
			removed += textLines(target)
		}
		content = content[:pos] + replacement + content[pos+len(target):]
	}
	if err := root.WriteFile(name, []byte(content), info.Mode().Perm()); err != nil {
		return "", err
	}
	return fmt.Sprintf("applied %d edit(s) (%d replacement(s)) to %s%s +%d -%d", count, count, args.Path, note, added, removed), nil
}

func textLines(s string) int {
	n := strings.Count(s, "\n")
	if s != "" && !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// --- list_dir ---

type ListDirTool struct{}

func (t *ListDirTool) Name() string                       { return "list_dir" }
func (t *ListDirTool) Capability() permissions.Capability { return permissions.CapRead }
func (t *ListDirTool) Description() string {
	return "List entries in a workspace directory."
}
func (t *ListDirTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "Directory path relative to workspace (default '.')."}
		}
	}`)
}

func (t *ListDirTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	p, err := ResolveSafePath(env.Workspace, args.Path)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		fmt.Fprintln(&out, name)
	}
	if out.Len() == 0 {
		return "(empty directory)", nil
	}
	return out.String(), nil
}

// --- find_files ---

type FindFilesTool struct{}

func (t *FindFilesTool) Name() string                       { return "find_files" }
func (t *FindFilesTool) Capability() permissions.Capability { return permissions.CapRead }
func (t *FindFilesTool) Description() string {
	return "Find files inside the workspace matching a glob pattern (matched against filename or relative path)."
}
func (t *FindFilesTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "Search root relative to workspace (default '.')."},
			"pattern": {"type": "string", "description": "Glob pattern such as '*.go' or '*test*'."}
		}
	}`)
}

func (t *FindFilesTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		Path    string `json:"path"`
		Pattern string `json:"pattern"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	root, err := ResolveSafePath(env.Workspace, args.Path)
	if err != nil {
		return "", err
	}
	pattern := strings.TrimSpace(args.Pattern)
	if pattern == "" {
		pattern = "*"
	}

	var matches []string
	const maxMatches = 200
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if werr != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		okName, _ := filepath.Match(pattern, d.Name())
		okRel, _ := filepath.Match(pattern, rel)
		if okName || okRel {
			matches = append(matches, rel)
			if len(matches) >= maxMatches {
				return filepath.SkipAll
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, filepath.SkipAll) {
		return "", err
	}
	sort.Strings(matches)
	if len(matches) == 0 {
		return "(no matching files)", nil
	}
	return strings.Join(matches, "\n") + "\n", nil
}

// --- grep_search ---

type GrepSearchTool struct{}

func (t *GrepSearchTool) Name() string                       { return "grep_search" }
func (t *GrepSearchTool) Capability() permissions.Capability { return permissions.CapRead }
func (t *GrepSearchTool) Description() string {
	return "Search workspace files using Go regex syntax (e.g. Foo|Bar) by default. Invalid patterns automatically match literal text. Set regex: false to force literal matching."
}
func (t *GrepSearchTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"symbol":{"type":"boolean","description":"Find an exact identifier, declarations first then references."},
 "query": {"type": "string", "description": "Go regex by default (e.g. Foo|Bar). Invalid patterns automatically fall back to literal matching."},
			"path": {"type": "string", "description": "Directory or file relative to workspace (default '.')."},
			"regex": {"type": "boolean", "default": true, "description": "Set regex: false to force literal substring matching."},
			"case_insensitive": {"type": "boolean", "description": "Case-insensitive search."}
		},
		"required": ["query"]
	}`)
}

func (t *GrepSearchTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		Symbol          bool
		Query           string `json:"query"`
		Path            string `json:"path"`
		Regex           *bool  `json:"regex"`
		CaseInsensitive bool   `json:"case_insensitive"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	if args.Query == "" {
		return "", errors.New("query cannot be empty")
	}
	root, err := ResolveSafePath(env.Workspace, args.Path)
	if err != nil {
		return "", err
	}

	var re *regexp.Regexp
	var decl *regexp.Regexp
	var refs strings.Builder
	if args.Symbol {
		if !regexp.MustCompile("^[a-zA-Z_][a-zA-Z_0-9]*$").MatchString(args.Query) {
			return "", errors.New("symbol requires an identifier")
		}
		prefix := ""
		if args.CaseInsensitive {
			prefix = "(?i)"
		}
		re = regexp.MustCompile(prefix + "\\b" + args.Query + "\\b")
		decl = regexp.MustCompile(prefix + "\\b(?:func(?:\\s*\\([^)]*\\))?|fn|def|class|struct|interface|type|trait|const|let|var|function|enum)\\s+" + args.Query + "\\b")
	} else if args.Regex == nil || *args.Regex {
		expr := args.Query
		if args.CaseInsensitive {
			expr = "(?i)" + expr
		}
		re, _ = regexp.Compile(expr) // A nil regexp selects literal matching below.
	}
	needle := args.Query
	if re == nil && args.CaseInsensitive {
		needle = strings.ToLower(needle)
	}

	var out strings.Builder
	if args.Symbol {
		out.WriteString("Declarations:\n")
	}
	hits := 0
	const maxHits = 200
	counts := map[string]int{}
	shown, clipped := 0, 0
	var full spillBuffer

	searchFile := func(fullPath string) {
		f, err := OpenReadNoFollow(fullPath)
		if err != nil {
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || info.IsDir() || info.Size() > 2*1024*1024 || !singleLink(f, info) {
			return
		}
		rel, _ := filepath.Rel(env.Workspace, fullPath)
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024+1)
		lineNum := 0
		for scanner.Scan() {
			lineNum++
			line := scanner.Text()
			if strings.ContainsRune(line, '\x00') {
				return // skip binary file
			}
			matched := false
			if re != nil {
				matched = re.MatchString(line)
			} else if args.CaseInsensitive {
				matched = strings.Contains(strings.ToLower(line), needle)
			} else {
				matched = strings.Contains(line, needle)
			}
			if matched {
				hits++
				if env.StoreDir != "" {
					fmt.Fprintf(&full, "%s:%d: %s\n", rel, lineNum, line)
				}
				counts[rel]++
				if shown >= maxHits || len(counts) > 50 {
					continue
				}
				dst := &out
				if args.Symbol && !decl.MatchString(line) {
					dst = &refs
				}
				short := clipLine(line, 300)
				if short != line {
					clipped++
				}
				fmt.Fprintf(dst, "%s:%d: %s\n", rel, lineNum, short)
				shown++
			}
		}
	}

	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		searchFile(root)
	} else {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
			if ctx.Err() != nil {
				return filepath.SkipAll
			}
			if werr != nil || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if d.IsDir() {
				name := d.Name()
				if name == ".git" || name == "node_modules" || name == "vendor" {
					return filepath.SkipDir
				}
				return nil
			}
			searchFile(path)
			return nil
		})
	}

	if args.Symbol && hits > 0 {
		out.WriteString("References:\n" + refs.String())
	}
	if hits == 0 {
		return "(no matches)", nil
	}
	if text, large := full.summary(env, "grep_search"); large {
		return text, nil
	}
	if hits > shown || clipped > 0 {
		files := make([]string, 0, len(counts))
		for f := range counts {
			files = append(files, f)
		}
		sort.Slice(files, func(i, j int) bool {
			a, b := files[i], files[j]
			if counts[a] == counts[b] {
				return a < b
			}
			return counts[a] > counts[b]
		})
		fmt.Fprintf(&out, "... truncated: %d matches in %d files; shown %d, omitted %d, clipped %d lines. Top 20 files:\n", hits, len(files), shown, hits-shown, clipped)
		for _, f := range files[:min(len(files), 20)] {
			fmt.Fprintf(&out, "%s: %d\n", f, counts[f])
		}
	}
	return out.String(), nil
}

func leadingIndent(line string) string {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	return line[:i]
}

func firstNonEmptyIndent(block string) string {
	for _, line := range strings.Split(block, "\n") {
		if strings.TrimSpace(line) != "" {
			return leadingIndent(line)
		}
	}
	return ""
}

func reindentReplacement(matched, target, replacement string) string {
	origIndent := firstNonEmptyIndent(matched)
	targetIndent := firstNonEmptyIndent(target)
	if origIndent == targetIndent {
		return replacement
	}
	rLines := strings.Split(replacement, "\n")
	for i, line := range rLines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.HasPrefix(line, targetIndent) {
			rLines[i] = origIndent + strings.TrimPrefix(line, targetIndent)
		}
	}
	return strings.Join(rLines, "\n")
}

// Resolve before opening, then keep all access relative to the pinned root.
func openWriteTarget(workspace, path string) (*WorkspaceRoot, string, error) {
	p, err := resolveWritePath(workspace, path)
	if err != nil {
		return nil, "", err
	}
	root, err := OpenWorkspaceRoot(workspace)
	if err != nil {
		return nil, "", err
	}
	name, err := root.Name(p)
	if err != nil {
		root.Close()
		return nil, "", err
	}
	return root, name, nil
}
