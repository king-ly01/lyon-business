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

	"github.com/king-ly01/lyonex/internal/permissions"
	"github.com/king-ly01/lyonex/internal/skills"
)

const (
	maxReadBytes = 256 * 1024
	maxReadLines = 800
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

var _ RichTool = (*ReadFileTool)(nil)

func (t *ReadFileTool) Name() string                       { return "read_file" }
func (t *ReadFileTool) Capability() permissions.Capability { return permissions.CapRead }
func (t *ReadFileTool) Description() string {
	return "Read a workspace file, or a file inside the global skill directories. Text files always include 1-indexed line numbers, even when start_line and end_line are omitted. Local images (.png, .jpg, .jpeg, .webp, .gif, up to 4 MiB) are returned directly as multimodal visual input."
}
func (t *ReadFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "File path relative to the workspace, or a file inside the global skill directories."},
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
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return RichOutput{}, err
	}
	p, err := resolveReadPath(env.Workspace, args.Path)
	if err != nil {
		return RichOutput{}, err
	}
	f, err := OpenReadNoFollow(p)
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

	if kind, ok := imageKinds[strings.ToLower(filepath.Ext(p))]; ok {
		return readImage(f, args.Path, info, kind)
	}

	start := args.StartLine
	if start < 1 {
		start = 1
	}
	end := args.EndLine

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)

	var out strings.Builder
	lineNum := 0
	shown := 0
	truncated := false
	for scanner.Scan() {
		lineNum++
		if lineNum < start {
			continue
		}
		if end > 0 && lineNum > end {
			break
		}
		if shown >= maxReadLines || out.Len() >= maxReadBytes {
			truncated = true
			break
		}
		fmt.Fprintf(&out, "%d: %s\n", lineNum, scanner.Text())
		shown++
	}
	if err := scanner.Err(); err != nil {
		return RichOutput{}, err
	}
	if truncated {
		fmt.Fprintf(&out, "... (truncated at line %d; pass start_line/end_line to read more)\n", lineNum)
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
		Text:   fmt.Sprintf("[image: %s (%s, %d bytes)]", path, kind.mime, len(data)),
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
		return "", skillErr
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
	p, err := ResolveSafePath(env.Workspace, args.Path)
	if err != nil {
		return "", err
	}
	perm := os.FileMode(0o644)
	if info, err := os.Lstat(p); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("refusing to write through symlink")
		}
		perm = info.Mode().Perm()
	}
	if err := AtomicWriteFile(p, []byte(args.Content), perm); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(args.Content), args.Path), nil
}

// --- edit_file ---

type EditFileTool struct{}

func (t *EditFileTool) Name() string                       { return "edit_file" }
func (t *EditFileTool) Capability() permissions.Capability { return permissions.CapWrite }
func (t *EditFileTool) Description() string {
	return "Edit an existing file using exact text replacement (single target/replacement or edits array)."
}
func (t *EditFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "File path relative to workspace."},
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
		Target      string     `json:"target"`
		Replacement string     `json:"replacement"`
		Edits       []editPair `json:"edits"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	edits := args.Edits
	if len(edits) == 0 {
		if args.Target == "" {
			return "", errors.New("either target or edits must be provided")
		}
		edits = []editPair{{Target: args.Target, Replacement: args.Replacement}}
	}

	p, err := ResolveSafePath(env.Workspace, args.Path)
	if err != nil {
		return "", err
	}
	f, err := OpenReadNoFollow(p)
	if err != nil {
		return "", err
	}
	info, err := f.Stat()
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
	// Validate all targets exist (exact or unique indentation-normalized match) before applying any edit
	resolvedTargets := make([]string, len(edits))
	resolvedReplacements := make([]string, len(edits))
	for i, e := range edits {
		if e.Target == "" {
			return "", fmt.Errorf("edit[%d]: empty target", i)
		}
		if strings.Contains(content, e.Target) {
			resolvedTargets[i] = e.Target
			resolvedReplacements[i] = e.Replacement
			continue
		}
		if matched, ok := fuzzyIndentMatch(content, e.Target); ok {
			resolvedTargets[i] = matched
			resolvedReplacements[i] = reindentReplacement(matched, e.Target, e.Replacement)
			continue
		}
		if hint := nearestLineHint(content, e.Target); hint != "" {
			return "", fmt.Errorf("edit[%d]: target not found in %s; %s", i, args.Path, hint)
		}
		return "", fmt.Errorf("edit[%d]: target not found in %s", i, args.Path)
	}
	totalReplacements := 0
	for i := range edits {
		count := strings.Count(content, resolvedTargets[i])
		content = strings.ReplaceAll(content, resolvedTargets[i], resolvedReplacements[i])
		totalReplacements += count
	}

	if err := AtomicWriteFile(p, []byte(content), info.Mode().Perm()); err != nil {
		return "", err
	}
	return fmt.Sprintf("applied %d edit(s) (%d replacement(s)) to %s", len(edits), totalReplacements, args.Path), nil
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
	hits := 0
	const maxHits = 100

	searchFile := func(fullPath string) {
		f, err := OpenReadNoFollow(fullPath)
		if err != nil {
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || info.IsDir() || info.Size() > 2*1024*1024 {
			return
		}
		rel, _ := filepath.Rel(env.Workspace, fullPath)
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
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
				dst := &out
				if args.Symbol && !decl.MatchString(line) {
					dst = &refs
					if refs.Len() >= 8192 {
						continue
					}
				}
				fmt.Fprintf(dst, "%s:%d: %s\n", rel, lineNum, line)
				hits++
				if hits >= maxHits {
					return
				}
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
			if ctx.Err() != nil || hits >= maxHits {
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
		return "Declarations:\n" + out.String() + "References:\n" + refs.String(), nil
	}
	if hits == 0 {
		return "(no matches)", nil
	}
	if hits >= maxHits {
		fmt.Fprintf(&out, "... (capped at %d matches)\n", maxHits)
	}
	return out.String(), nil
}

// fuzzyIndentMatch finds a unique line-aligned block in content whose trimmed lines
// match target's trimmed lines. Returns ("", false) if 0 or >1 matches exist.
func fuzzyIndentMatch(content, target string) (string, bool) {
	tLines := strings.Split(target, "\n")
	nonEmpty := false
	for _, l := range tLines {
		if strings.TrimSpace(l) != "" {
			nonEmpty = true
			break
		}
	}
	if !nonEmpty {
		return "", false
	}
	cLines := strings.Split(content, "\n")
	if len(tLines) > len(cLines) {
		return "", false
	}
	matchStart := -1
	for i := 0; i <= len(cLines)-len(tLines); i++ {
		ok := true
		for j, tl := range tLines {
			if strings.TrimSpace(cLines[i+j]) != strings.TrimSpace(tl) {
				ok = false
				break
			}
		}
		if ok {
			if matchStart != -1 {
				return "", false // ambiguous
			}
			matchStart = i
		}
	}
	if matchStart == -1 {
		return "", false
	}
	return strings.Join(cLines[matchStart:matchStart+len(tLines)], "\n"), true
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

func nearestLineHint(content, target string) string {
	firstLine := target
	if idx := strings.IndexByte(firstLine, '\n'); idx >= 0 {
		firstLine = firstLine[:idx]
	}
	needle := strings.TrimSpace(firstLine)
	if needle == "" {
		return ""
	}
	tokens := strings.Fields(needle)
	bestScore, bestLineNo := 0, 0
	bestLine := ""
	for i, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		score := 0
		switch {
		case trimmed == needle:
			score = 1000
		case strings.Contains(trimmed, needle) || strings.Contains(needle, trimmed):
			score = 500
		default:
			for _, tok := range tokens {
				if len(tok) >= 3 && strings.Contains(trimmed, tok) {
					score += 10
				}
			}
		}
		if score > bestScore {
			bestScore = score
			bestLineNo = i + 1
			bestLine = line
		}
	}
	if bestScore == 0 {
		return ""
	}
	if len(bestLine) > 100 {
		bestLine = bestLine[:100]
	}
	return fmt.Sprintf("nearest line L%d: %q (check exact indentation/whitespace or read_file around line %d)", bestLineNo, bestLine, bestLineNo)
}
