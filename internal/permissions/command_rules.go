package permissions

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/osport"
)

const commandFile = "permission-rules.json"

// Rule kinds that restrict a tool by the path it targets. The other kinds
// (command, background_run, command_prefix) restrict shell commands.
const (
	ruleReadFile  = "read_file"
	ruleViewImage = "view_image"
	ruleListDir   = "list_dir"
	ruleWriteFile = "write_file"
	ruleEditFile  = "edit_file"
)

var simpleCommand = regexp.MustCompile(`^[a-zA-Z0-9._+,/: -]+$`)
var invalidCommands = errors.New("invalid permission-rules.json; shell blocked")

// ErrSnapshotReads is returned by CheckSnapshotReads when a rule file forbids a trial
// run that copies the workspace. The error names the rule.
var ErrSnapshotReads = errors.New("sandbox trial denied by policy")

// windowsPaths selects the comparison that matches the filesystem: Windows ignores
// case and strips trailing dots and spaces from each name. It is a variable so the
// comparison can be tested on any system.
var windowsPaths = runtime.GOOS == "windows"

// ruleClass groups rule kinds that protect the same thing, so a file protected by
// one tool cannot be reached through another that returns the same data. The values
// are bits so a tool can be subject to several classes.
type ruleClass uint8

const (
	classRead  ruleClass = 1 << iota // read_file, view_image: the content of a file
	classList                        // list_dir: the names inside a directory
	classWrite                       // write_file, edit_file: the content of a file
)

const classNone ruleClass = 0

func classOf(kind string) ruleClass {
	switch kind {
	case ruleReadFile, ruleViewImage:
		return classRead
	case ruleListDir:
		return classList
	case ruleWriteFile, ruleEditFile:
		return classWrite
	}
	return classNone
}

// fileRule is one path rule. path is cleaned; a relative path is resolved against the
// active workspace and "~/..." against the home directory when the rule is applied.
type fileRule struct {
	dec   Decision
	kind  string
	class ruleClass
	path  string
}

// ruleFile is a parsed permission-rules.json.
type ruleFile struct {
	commands map[Decision][]string
	files    []fileRule
}

// toolClasses returns the rule classes that apply to tool. A tool that walks a
// directory (second result true) matches a rule when either path lies inside the
// other; every other tool matches a rule at or above its target.
func toolClasses(tool string) (ruleClass, bool) {
	switch tool {
	case "read_file", "view_image", "manage_task":
		return classRead, false
	case "list_dir":
		return classList, false
	case "write_file", "office_create", "edit_file", "apply_patch", "browser":
		return classWrite, false
	case "grep_search":
		return classRead | classList, true
	case "find_files":
		return classList, true
	}
	return classNone, false
}

// readRuleBytes reads a rule file whole. A missing file is nil. Any other failure,
// a non-regular file or a body over the limit is invalidCommands, the error every
// tool acts on by refusing the call.
func readRuleBytes(path string) ([]byte, error) {
	f, err := osport.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, invalidCommands
	}
	data, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil || len(data) > 1<<20 || !utf8.Valid(data) || !json.Valid(data) {
		return nil, invalidCommands
	}
	return data, nil
}

// loadRuleFile reads and fully validates a rule file. A missing file is nil. Every
// entry must be a known kind with a usable value; an "allow" entry for a path kind is
// invalid because path rules can only deny or require review, never grant.
func loadRuleFile(path string) (*ruleFile, error) {
	data, err := readRuleBytes(path)
	if err != nil || data == nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, invalidCommands
	}
	rf := &ruleFile{commands: map[Decision][]string{}}
	seen := map[Decision]bool{}
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		level := Decision(name)
		if err != nil || !ok || !validDecision(level) || seen[level] {
			return nil, invalidCommands
		}
		seen[level] = true
		var entries []string
		if dec.Decode(&entries) != nil || entries == nil {
			return nil, invalidCommands
		}
		for _, entry := range entries {
			if err := rf.add(level, entry); err != nil {
				return nil, err
			}
		}
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return nil, invalidCommands
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, invalidCommands
	}
	return rf, nil
}

func ruleEntry(entry string) (kind, value string, err error) {
	kind, value, ok := strings.Cut(entry, "(")
	value, end := strings.CutSuffix(value, ")")
	if !ok || !end || len(value) > 4096 || strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\x00\n\r") {
		return "", "", invalidCommands
	}
	return kind, value, nil
}

func (rf *ruleFile) add(level Decision, entry string) error {
	kind, value, err := ruleEntry(entry)
	if err != nil {
		return err
	}
	if class := classOf(kind); class != classNone {
		if level == Allow {
			return invalidCommands
		}
		rf.files = append(rf.files, fileRule{dec: level, kind: kind, class: class, path: filepath.Clean(strings.TrimSpace(value))})
		return nil
	}
	switch kind {
	case "command", "background_run":
	case "command_prefix":
		if !simpleCommand.MatchString(value) || len(strings.Fields(value)) > 16 {
			return invalidCommands
		}
	default:
		return invalidCommands
	}
	rf.commands[level] = append(rf.commands[level], entry)
	return nil
}

var literalWords = strings.NewReplacer(`'`, "", `"`, "", `\`, "", "^", "")

func commandSegments(command string) [][]string {
	var segments [][]string
	for _, part := range strings.FieldsFunc(command, func(r rune) bool { return strings.ContainsRune(";|&<>\r\n()`", r) }) {
		words := strings.Fields(part)
		for len(words) > 0 && strings.Contains(words[0], "=") {
			words = words[1:]
		}
		if len(words) == 0 {
			continue
		}
		words = words[:min(16, len(words))]
		for i, w := range words {
			words[i] = literalWords.Replace(w)
		}
		segments = append(segments, words)
	}
	return segments
}

func matchCommand(path, tool, command string, allow bool) (Decision, error) {
	rf, err := loadRuleFile(path)
	if err != nil {
		return Deny, err
	}
	if rf == nil || len(rf.commands) == 0 {
		return "", nil
	}
	action := "command"
	if tool == "background_run" {
		action = tool
	}
	segments := commandSegments(command)
	plain := simpleCommand.MatchString(command)
	var result Decision
	for level, entries := range rf.commands {
		equal := func(a, b string) bool {
			return a == b || (runtime.GOOS == "windows" && level != Allow && strings.EqualFold(a, b))
		}
		for _, entry := range entries {
			kind, value, err := ruleEntry(entry)
			if err != nil {
				return Deny, err
			}
			var match bool
			switch kind {
			case "command", "background_run":
				match = kind == action && equal(command, value)
			case "command_prefix":
				prefix := strings.Fields(value)
				if level != Allow || plain {
					for _, words := range segments {
						if len(words) >= len(prefix) && slices.EqualFunc(words[:len(prefix)], prefix, equal) {
							match = true
							break
						}
					}
				}
			default:
				return Deny, invalidCommands
			}
			if match && (level != Allow || allow) && (result == "" || decisionStrictness(level) > decisionStrictness(result)) {
				result = level
			}
		}
	}
	return result, nil
}

// The second result marks a mandatory, non-reusable question, independent of auto approval.
func (m *Manager) EvaluateCommand(tool, command string) (Decision, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.evaluateCommandRLocked(tool, command)
}

func (m *Manager) evaluateCommandRLocked(tool, command string) (Decision, bool, error) {
	base, _ := m.evaluateRLocked(CapShell)
	if base == Deny {
		return Deny, false, nil
	}
	var level Decision
	if m.autoApprovePath != "" {
		var err error
		level, err = matchCommand(filepath.Join(filepath.Dir(m.autoApprovePath), commandFile), tool, command, true)
		if err != nil {
			return Deny, false, err
		}
	}
	for _, root := range []string{m.parentRuleRoot, m.workspace} {
		if root == "" {
			continue
		}
		// Workspace tools can edit project files. Only the user config can grant access.
		local, err := matchCommand(filepath.Join(root, ".lyon-business", commandFile), tool, command, false)
		if err != nil {
			return Deny, false, err
		}
		if local != "" {
			level = stricterDecision(level, local)
		}
	}
	if level != Deny && (m.preset == PresetAutoSafe || m.inheritedGuard) {
		if blocked, _, _ := EvaluateDanger(command); blocked {
			return Deny, false, nil
		}
	}
	if level == "" {
		return base, false, nil
	}
	if m.forbidEscalation {
		level = stricterDecision(base, level)
	}
	return level, level == Ask, nil
}

// ErrStricterRule reports that a deny or ask rule already covers the call an
// allow rule was to be saved for.
var ErrStricterRule = errors.New("a stricter rule now applies")

// ExactCommandRule is the rule that allows exactly this one command of tool
// ("shell" or "background_run"), or false when the command cannot be pinned
// down: a glob, anything a shell would expand, inline credentials, control
// characters the terminal could not show as is, or more than 4096 bytes.
func ExactCommandRule(tool, command string) (string, bool) {
	kind := "command"
	switch tool {
	case "shell", "background_run":
		if tool == "background_run" {
			kind = tool
		}
	default:
		return "", false
	}
	if strings.TrimSpace(command) == "" || len(command) > 4096 || strings.ContainsAny(command, "*\x00\r\n") {
		return "", false
	}
	for _, r := range command {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	// Shell arguments can carry inline credentials even without a recognizable key shape.
	if strings.ContainsAny(strings.ReplaceAll(command, "%T@", ""), "@?=") {
		return "", false
	}
	for _, word := range strings.Fields(command) {
		word = strings.Trim(word, `'";)`)
		switch {
		case word == "--user" || word == "--header" || word == "--auth":
			return "", false
		case strings.HasPrefix(word, "-u") || strings.HasPrefix(word, "-H"):
			return "", false
		case strings.HasPrefix(word, "-p") && word != "-print" && word != "-printf" && word != "-print0" && word != "-path" && word != "-prune":
			return "", false
		}
	}
	return kind + "(" + command + ")", true
}

// readRuleEntries reads a rule file as its entries by level, validating each the
// way loadRuleFile does, so a remembered rule is never appended to a file the
// tools would refuse. A missing file is an empty book.
func readRuleEntries(path string) (map[Decision][]string, error) {
	data, err := readRuleBytes(path)
	if err != nil {
		return nil, err
	}
	entries := map[Decision][]string{}
	if data == nil {
		return entries, nil
	}
	var raw map[Decision][]string
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, invalidCommands
	}
	check := &ruleFile{commands: map[Decision][]string{}}
	for level, list := range raw {
		if !validDecision(level) {
			return nil, invalidCommands
		}
		for _, entry := range list {
			if err := check.add(level, entry); err != nil {
				return nil, err
			}
		}
		entries[level] = append([]string(nil), list...)
	}
	return entries, nil
}

// RememberGlobalAllow saves an allow rule for exactly this command of tool in
// the user's own rule file, so later calls of the same command need no approval.
// A deny or ask rule that already covers the call, in the user's file or in a
// project's, refuses the save: the stricter rule stays in force. Nothing is
// ever written to a project's file, so an untrusted checkout cannot grant.
func (m *Manager) RememberGlobalAllow(tool, command string) error {
	rule, ok := ExactCommandRule(tool, command)
	if !ok {
		return errors.New("cannot persist this approval")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.autoApprovePath == "" {
		return errors.New("no configuration directory for permission rules")
	}
	level, mandatory, err := m.evaluateCommandRLocked(tool, command)
	if err != nil {
		return err
	}
	if level == Deny || mandatory {
		return ErrStricterRule
	}
	path := filepath.Join(filepath.Dir(m.autoApprovePath), commandFile)
	return config.WithTargetLock(path, func() error {
		entries, err := readRuleEntries(path)
		if err != nil {
			return err
		}
		if slices.Contains(entries[Allow], rule) {
			return nil
		}
		entries[Allow] = append(entries[Allow], rule)
		// Written the way the tools read it: indented, one line per entry, with
		// <, > and & kept as they are so a rule reads like its command.
		var compact bytes.Buffer
		enc := json.NewEncoder(&compact)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(entries); err != nil {
			return err
		}
		var buf bytes.Buffer
		if err := json.Indent(&buf, bytes.TrimSpace(compact.Bytes()), "", "  "); err != nil {
			return err
		}
		data := append(buf.Bytes(), '\n')
		if len(data) > 1<<20 {
			return fmt.Errorf("%s: exceeded 1 MiB", path)
		}
		return writePrivateFile(path, data)
	})
}

// pathKey is the comparison form of a path. Keys are built from absolute, cleaned
// paths so that ".", "..", repeated separators and a trailing separator never
// distinguish two spellings of one path. On Windows the comparison also ignores
// case and the trailing dots and spaces the filesystem strips from each name.
func pathKey(p string) string {
	if !windowsPaths {
		return filepath.Clean(p)
	}
	parts := strings.Split(path.Clean(strings.ReplaceAll(p, "\\", "/")), "/")
	for i, part := range parts {
		if i > 0 {
			part, _, _ = strings.Cut(part, ":")
		}
		if part != "." && part != ".." {
			parts[i] = strings.TrimRight(part, " .")
		}
	}
	return strings.ToLower(strings.Join(parts, "/"))
}

// within reports whether path is dir itself or lies beneath it. Both are keys.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ruleKey resolves a rule path the way a tool target is resolved: "~/..." against the
// home directory, anything else relative against the workspace. It is false when a
// relative rule has no workspace to resolve against; no file tool can run then either.
func ruleKey(path, workspace string) (string, bool) {
	if path == "~" || strings.HasPrefix(path, "~"+string(filepath.Separator)) {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return "", false
		}
		path = filepath.Join(strings.TrimSpace(home), strings.TrimPrefix(strings.TrimPrefix(path, "~"), string(filepath.Separator)))
	} else if !filepath.IsAbs(path) {
		if workspace == "" {
			return "", false
		}
		path = filepath.Join(workspace, path)
	}
	return pathKey(path), true
}

// fileDecision returns the strictest rule in rf that covers tool targeting keys.
// An empty decision means no rule applies.
func (rf *ruleFile) fileDecision(tool string, keys []string, workspace string) Decision {
	classes, tree := toolClasses(tool)
	if classes == classNone || len(rf.files) == 0 || len(keys) == 0 {
		return ""
	}
	var result Decision
	for _, r := range rf.files {
		if r.class&classes == 0 {
			continue
		}
		key, ok := ruleKey(r.path, workspace)
		if !ok {
			continue
		}
		for _, target := range keys {
			if within(target, key) || (tree && within(key, target)) {
				result = stricterDecision(result, r.dec)
				break
			}
		}
	}
	return result
}

// rulePaths lists the rule files that apply, most trusted first: the user's own file
// when a config dir is known, then the parent workspace and the active workspace.
func (m *Manager) rulePaths() []string {
	var paths []string
	if m.autoApprovePath != "" {
		paths = append(paths, filepath.Join(filepath.Dir(m.autoApprovePath), commandFile))
	}
	for _, root := range []string{m.parentRuleRoot, m.workspace} {
		if root != "" {
			paths = append(paths, filepath.Join(root, ".lyon-business", commandFile))
		}
	}
	return paths
}

// targetKeys resolves the absolute paths a tool call targets into comparison keys.
func targetKeys(paths []string, workspace string) []string {
	var keys []string
	for _, p := range paths {
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) && workspace != "" {
			p = filepath.Join(workspace, p)
		}
		keys = append(keys, pathKey(p))
	}
	return keys
}

// EvaluateFile applies the path rules in permission-rules.json to a call of tool that
// targets the given absolute paths, like EvaluateCommand does for a shell command:
// the files are reread on each call and neither global auto approval nor a session
// grant is consulted, so an ask from a path rule is a mandatory question. Denial wins
// over ask. A rule covers its path and everything beneath it; read_file and view_image
// rules cover both tools, write_file and edit_file rules also cover apply_patch, and
// grep_search or find_files additionally match a rule inside the searched directory.
// An empty decision means no rule applies. An unreadable or invalid file is an error.
func (m *Manager) EvaluateFile(tool string, paths []string) (Decision, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.evaluateFileRLocked(tool, paths)
}

func (m *Manager) evaluateFileRLocked(tool string, paths []string) (Decision, bool, error) {
	keys := targetKeys(paths, m.workspace)
	if len(keys) == 0 {
		return "", false, nil
	}
	var result Decision
	for _, path := range m.rulePaths() {
		rf, err := loadRuleFile(path)
		if err != nil {
			return Deny, false, err
		}
		if rf == nil {
			continue
		}
		if d := rf.fileDecision(tool, keys, m.workspace); d != "" {
			result = stricterDecision(result, d)
		}
	}
	if result == "" {
		return "", false, nil
	}
	return result, result == Ask, nil
}

// CheckSnapshotReads reports whether a trial run may copy the whole workspace and
// hand the copy to a command: it fails when a rule file cannot be read or parsed, or
// when any rule restricts reading a file or listing a directory (read_file, view_image
// or list_dir at deny or ask). The copy would carry that content past the rule, which
// only the file tools consult. Write rules do not block a trial; the copy is discarded.
func (m *Manager) CheckSnapshotReads() error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, path := range m.rulePaths() {
		rf, err := loadRuleFile(path)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrSnapshotReads, path, err)
		}
		if rf == nil {
			continue
		}
		for _, r := range rf.files {
			if r.class == classRead || r.class == classList {
				return fmt.Errorf("%w: %s %s(%s) in %s", ErrSnapshotReads, r.dec, r.kind, r.path, path)
			}
		}
	}
	return nil
}
