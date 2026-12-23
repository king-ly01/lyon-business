package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/king-ly01/lyon-business/internal/permissions"
)

type ApplyPatchTool struct{}

func (t *ApplyPatchTool) Name() string                       { return "apply_patch" }
func (t *ApplyPatchTool) Capability() permissions.Capability { return permissions.CapWrite }
func (t *ApplyPatchTool) Description() string {
	return "Apply a multi-file structured patch (Codex-style '*** Begin Patch' or standard unified diff) atomically across workspace files."
}
func (t *ApplyPatchTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"patch": {"type": "string", "description": "Patch text in Codex format (*** Begin Patch ... *** End Patch) or unified diff format."}
		},
		"required": ["patch"]
	}`)
}

type patchOpKind int

const (
	opAdd patchOpKind = iota
	opUpdate
	opDelete
)

type hunkLine struct {
	prefix byte // ' ', '+', '-'
	text   string
}

type patchHunk struct {
	lines []hunkLine
}

type filePatchOp struct {
	kind     patchOpKind
	relPath  string
	absPath  string
	addLines []string
	hunks    []patchHunk
}

type plannedChange struct {
	name        string
	relPath     string
	kind        patchOpKind
	newContent  []byte
	hadOriginal bool
	origContent []byte
	origPerm    os.FileMode
}

func parseFilePatch(text string) ([]filePatchOp, error) {
	if strings.Contains(text, "*** Begin Patch") {
		return parseCodexPatch(text)
	}
	return parseUnifiedPatch(text)
}

func PatchTargets(text string) []string {
	ops, err := parseFilePatch(text)
	if err != nil {
		return nil
	}
	paths := make([]string, len(ops))
	for i, op := range ops {
		paths[i] = op.relPath
	}
	return paths
}

func (t *ApplyPatchTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var args struct {
		Patch string `json:"patch"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	if strings.TrimSpace(args.Patch) == "" {
		return "", errors.New("patch cannot be empty")
	}

	ops, err := parseFilePatch(args.Patch)
	if err != nil {
		return "", err
	}
	if len(ops) == 0 {
		return "", errors.New("no file operations found in patch")
	}

	// Every read, write and remove below goes through the workspace root, so a
	// path component swapped for a symlink after validation cannot move the
	// commit or the delete outside the workspace.
	root, err := OpenWorkspaceRoot(env.Workspace)
	if err != nil {
		return "", err
	}
	defer root.Close()

	// Stage & validate all changes in memory first
	planned := make([]plannedChange, 0, len(ops))
	var added, removed int
	for _, op := range ops {
		abs, err := resolveWritePath(env.Workspace, op.relPath)
		if err != nil {
			return "", fmt.Errorf("path %q: %w", op.relPath, err)
		}
		name, err := root.Name(abs)
		if err != nil {
			return "", fmt.Errorf("path %q: %w", op.relPath, err)
		}
		pc := plannedChange{
			name:     name,
			relPath:  op.relPath,
			kind:     op.kind,
			origPerm: 0o644,
		}

		switch op.kind {
		case opAdd:
			if _, err := root.Lstat(name); err == nil {
				return "", fmt.Errorf("add file %q: file already exists", op.relPath)
			}
			added += len(op.addLines)
			content := strings.Join(op.addLines, "\n")
			if len(op.addLines) > 0 {
				content += "\n"
			}
			pc.newContent = []byte(content)

		case opDelete:
			orig, perm, err := readNoFollowAll(root, name)
			if err != nil {
				return "", fmt.Errorf("delete file %q: %w", op.relPath, err)
			}
			removed += textLines(string(orig))
			if len(op.hunks) > 0 {
				var expectedLines []string
				for _, h := range op.hunks {
					for _, hl := range h.lines {
						if hl.prefix == '-' || hl.prefix == ' ' {
							expectedLines = append(expectedLines, hl.text)
						}
					}
				}
				actualNorm := strings.TrimSuffix(strings.ReplaceAll(string(orig), "\r\n", "\n"), "\n")
				expectedNorm := strings.Join(expectedLines, "\n")
				if actualNorm != expectedNorm {
					return "", fmt.Errorf("delete file %q: content mismatch (file was modified locally)", op.relPath)
				}
			}
			pc.hadOriginal = true
			pc.origContent = orig
			pc.origPerm = perm

		case opUpdate:
			orig, perm, err := readNoFollowAll(root, name)
			if err != nil {
				return "", fmt.Errorf("update file %q: %w", op.relPath, err)
			}
			updated, err := applyHunks(string(orig), op.hunks)
			if err != nil {
				return "", fmt.Errorf("update file %q: %w", op.relPath, err)
			}
			pc.hadOriginal = true
			pc.origContent = orig
			pc.origPerm = perm
			pc.newContent = []byte(updated)
			for _, h := range op.hunks {
				for _, line := range h.lines {
					switch line.prefix {
					case '+':
						added++
					case '-':
						removed++
					}
				}
			}
		}
		planned = append(planned, pc)
	}

	// Commit with rollback on failure
	applied := 0
	rollback := func() {
		for i := applied - 1; i >= 0; i-- {
			c := planned[i]
			if c.hadOriginal {
				_ = root.WriteFile(c.name, c.origContent, c.origPerm)
			} else {
				_ = root.Remove(c.name)
			}
		}
	}

	var summary []string
	for _, c := range planned {
		switch c.kind {
		case opAdd:
			if err := root.WriteFile(c.name, c.newContent, 0o644); err != nil {
				rollback()
				return "", fmt.Errorf("commit add %s: %w", c.relPath, err)
			}
			summary = append(summary, "A "+c.relPath)
		case opUpdate:
			if err := root.WriteFile(c.name, c.newContent, c.origPerm); err != nil {
				rollback()
				return "", fmt.Errorf("commit update %s: %w", c.relPath, err)
			}
			summary = append(summary, "M "+c.relPath)
		case opDelete:
			if err := root.Remove(c.name); err != nil {
				rollback()
				return "", fmt.Errorf("commit delete %s: %w", c.relPath, err)
			}
			summary = append(summary, "D "+c.relPath)
		}
		applied++
	}

	return fmt.Sprintf("applied patch to %d file(s): +%d -%d\n%s", len(summary), added, removed, strings.Join(summary, "\n")), nil
}

// readNoFollowAll reads name through the workspace root, refusing anything but
// a plain file: a file hard-linked elsewhere would carry content from outside
// the workspace into the patch.
func readNoFollowAll(root *WorkspaceRoot, name string) ([]byte, os.FileMode, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if err := requireRegularFile(f, name); err != nil {
		return nil, 0, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, 0, err
	}
	return data, info.Mode().Perm(), nil
}

func parseCodexPatch(patch string) ([]filePatchOp, error) {
	lines := strings.Split(strings.ReplaceAll(patch, "\r\n", "\n"), "\n")
	i := 0
	for i < len(lines) && strings.TrimSpace(lines[i]) != "*** Begin Patch" {
		i++
	}
	if i >= len(lines) {
		return nil, errors.New("missing '*** Begin Patch'")
	}
	i++

	var ops []filePatchOp
	for i < len(lines) {
		line := lines[i]
		if strings.TrimSpace(line) == "*** End Patch" {
			break
		}
		switch {
		case strings.HasPrefix(line, "*** Add File: "):
			rel := strings.TrimSpace(strings.TrimPrefix(line, "*** Add File: "))
			i++
			var addLines []string
			for i < len(lines) && !strings.HasPrefix(lines[i], "*** ") {
				if strings.HasPrefix(lines[i], "+") {
					addLines = append(addLines, lines[i][1:])
				} else if lines[i] != "" {
					addLines = append(addLines, lines[i])
				}
				i++
			}
			ops = append(ops, filePatchOp{kind: opAdd, relPath: rel, addLines: addLines})

		case strings.HasPrefix(line, "*** Delete File: "):
			rel := strings.TrimSpace(strings.TrimPrefix(line, "*** Delete File: "))
			i++
			ops = append(ops, filePatchOp{kind: opDelete, relPath: rel})

		case strings.HasPrefix(line, "*** Update File: "):
			rel := strings.TrimSpace(strings.TrimPrefix(line, "*** Update File: "))
			i++
			var hunks []patchHunk
			var cur *patchHunk
			for i < len(lines) && !strings.HasPrefix(lines[i], "*** ") {
				l := lines[i]
				if strings.HasPrefix(l, "@@") {
					if cur != nil && len(cur.lines) > 0 {
						hunks = append(hunks, *cur)
					}
					cur = &patchHunk{}
					i++
					continue
				}
				if len(l) > 0 && (l[0] == ' ' || l[0] == '+' || l[0] == '-') {
					if cur == nil {
						cur = &patchHunk{}
					}
					cur.lines = append(cur.lines, hunkLine{prefix: l[0], text: l[1:]})
				}
				i++
			}
			if cur != nil && len(cur.lines) > 0 {
				hunks = append(hunks, *cur)
			}
			ops = append(ops, filePatchOp{kind: opUpdate, relPath: rel, hunks: hunks})

		default:
			i++
		}
	}
	return ops, nil
}

func parseUnifiedPatch(patch string) ([]filePatchOp, error) {
	lines := strings.Split(strings.ReplaceAll(patch, "\r\n", "\n"), "\n")
	var ops []filePatchOp
	i := 0
	for i < len(lines) {
		if !strings.HasPrefix(lines[i], "--- ") {
			i++
			continue
		}
		if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "+++ ") {
			i++
			continue
		}
		oldPath := cleanDiffPath(strings.TrimPrefix(lines[i], "--- "))
		newPath := cleanDiffPath(strings.TrimPrefix(lines[i+1], "+++ "))
		i += 2

		var hunks []patchHunk
		var cur *patchHunk
		for i < len(lines) {
			l := lines[i]
			if strings.HasPrefix(l, "--- ") || strings.HasPrefix(l, "diff --git ") {
				break
			}
			if strings.HasPrefix(l, "@@") {
				if cur != nil && len(cur.lines) > 0 {
					hunks = append(hunks, *cur)
				}
				cur = &patchHunk{}
				i++
				continue
			}
			if strings.HasPrefix(l, `\ No newline at end of file`) {
				i++
				continue
			}
			if cur != nil && len(l) > 0 && (l[0] == ' ' || l[0] == '+' || l[0] == '-') {
				cur.lines = append(cur.lines, hunkLine{prefix: l[0], text: l[1:]})
			}
			i++
		}
		if cur != nil && len(cur.lines) > 0 {
			hunks = append(hunks, *cur)
		}

		switch {
		case oldPath == "/dev/null" && newPath != "/dev/null":
			var addLines []string
			for _, h := range hunks {
				for _, hl := range h.lines {
					if hl.prefix == '+' {
						addLines = append(addLines, hl.text)
					}
				}
			}
			ops = append(ops, filePatchOp{kind: opAdd, relPath: newPath, addLines: addLines})
		case newPath == "/dev/null" && oldPath != "/dev/null":
			ops = append(ops, filePatchOp{kind: opDelete, relPath: oldPath, hunks: hunks})
		default:
			ops = append(ops, filePatchOp{kind: opUpdate, relPath: newPath, hunks: hunks})
		}
	}
	return ops, nil
}

func cleanDiffPath(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\t'); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimPrefix(s, "a/")
	s = strings.TrimPrefix(s, "b/")
	return s
}

func applyHunks(original string, hunks []patchHunk) (string, error) {
	if len(hunks) == 0 {
		return original, nil
	}
	hasTrailingNewline := strings.HasSuffix(original, "\n")
	rawLines := strings.Split(strings.TrimSuffix(original, "\n"), "\n")
	if original == "" {
		rawLines = nil
	}

	searchStart := 0
	for hi, h := range hunks {
		var oldBlock []string
		var newBlock []string
		for _, hl := range h.lines {
			switch hl.prefix {
			case ' ':
				oldBlock = append(oldBlock, hl.text)
				newBlock = append(newBlock, hl.text)
			case '-':
				oldBlock = append(oldBlock, hl.text)
			case '+':
				newBlock = append(newBlock, hl.text)
			}
		}

		if len(oldBlock) == 0 {
			// Pure insertion at searchStart
			updated := make([]string, 0, len(rawLines)+len(newBlock))
			updated = append(updated, rawLines[:searchStart]...)
			updated = append(updated, newBlock...)
			updated = append(updated, rawLines[searchStart:]...)
			rawLines = updated
			searchStart += len(newBlock)
			continue
		}

		idx := findLineSequence(rawLines, oldBlock, searchStart)
		if idx < 0 {
			idx = findLineSequence(rawLines, oldBlock, 0)
		}
		if idx < 0 {
			idx = uniqueBlock(rawLines, oldBlock)
			if idx < 0 {
				return "", fmt.Errorf("hunk %d did not match file content or ambiguous; %s", hi+1, nearestLineHint(strings.Join(rawLines, "\n"), strings.Join(oldBlock, "\n")))
			}
			// Keep context byte-for-byte; adjust added lines to the matched indentation.
			actual := rawLines[idx : idx+len(oldBlock)]
			newBlock = newBlock[:0]
			j := 0
			for _, hl := range h.lines {
				switch hl.prefix {
				case ' ':
					newBlock = append(newBlock, actual[j])
					j++
				case '-':
					j++
				case '+':
					newBlock = append(newBlock, reindentReplacement(strings.Join(actual, "\n"), strings.Join(oldBlock, "\n"), hl.text))
				}
			}
		}
		updated := make([]string, 0, len(rawLines)-len(oldBlock)+len(newBlock))
		updated = append(updated, rawLines[:idx]...)
		updated = append(updated, newBlock...)
		updated = append(updated, rawLines[idx+len(oldBlock):]...)
		rawLines = updated
		searchStart = idx + len(newBlock)
	}

	result := strings.Join(rawLines, "\n")
	if hasTrailingNewline || len(rawLines) > 0 {
		result += "\n"
	}
	return result, nil
}

func findLineSequence(haystack, needle []string, start int) int {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return -1
	}
	if start < 0 {
		start = 0
	}
	for i := start; i <= len(haystack)-len(needle); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}
