package tools

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/store"
)

type ManageArgs struct {
	Action      string      `json:"action"`
	TaskID      string      `json:"task_id"`
	TimeoutSecs int         `json:"timeout_secs"`
	Path        string      `json:"path"`
	SHA256      string      `json:"sha256"`
	Checks      []Assertion `json:"checks"`
}

type Assertion struct {
	Kind     string          `json:"kind"`
	Path     string          `json:"path"`
	Name     string          `json:"name"`
	Expected json.RawMessage `json:"expected"`
	Min      *uint64         `json:"min_bytes"`
	Max      *uint64         `json:"max_bytes"`
	Pattern  string          `json:"pattern"`
	Pointer  *string         `json:"pointer"`
	Exists   *bool           `json:"exists"`
	Equals   json.RawMessage `json:"equals"`
	pattern  *regexp.Regexp
	code     int
	want     bool
	digest   string
}

var fields = map[string][]string{
	"exit_code": {"expected"}, "non_empty": {"path"}, "file_exists": {"path", "expected"},
	"file_size": {"path", "min_bytes", "max_bytes"}, "regex": {"path", "pattern", "expected"},
	"sha256": {"path", "expected"}, "json_field": {"path", "pointer", "exists", "equals"},
	"process_running": {"name", "expected"}, "window_title": {"pattern", "expected"},
}

// artifactKind reports whether a check reads a file the task produced. Only such a
// check establishes that the task did its business: an exit code, a process being
// alive or a window title says nothing about the artifacts, and a verification made
// of those alone is never business_verified, however well it passes.
func artifactKind(kind string) bool {
	switch kind {
	case "file_exists", "file_size", "non_empty", "sha256", "regex", "json_field":
		return true
	}
	return false
}

var invalidCheck = errors.New("invalid verification check")
var deniedPath = errors.New("verification path denied")

func (c *Assertion) UnmarshalJSON(data []byte) error {
	type wire Assertion
	var keys map[string]json.RawMessage
	if json.Unmarshal(data, &keys) != nil || json.Unmarshal(data, (*wire)(c)) != nil {
		return invalidCheck
	}
	for k, v := range keys {
		if k != "kind" && !slices.Contains(fields[c.Kind], k) || k != "equals" && string(v) == "null" {
			return invalidCheck
		}
	}
	return c.validate()
}

func (c *Assertion) validate() error {
	if !artifactKind(c.Kind) && c.Kind != "exit_code" && c.Kind != "process_running" && c.Kind != "window_title" && strings.TrimSpace(c.Path) == "" {
		return invalidCheck
	}
	switch c.Kind {
	case "exit_code":
		if json.Unmarshal(c.Expected, &c.code) != nil {
			return invalidCheck
		}
	case "process_running":
		// An executable name, never a path or a pattern: the lookup is exact.
		if c.Name == "" || utf8.RuneCountInString(c.Name) > 128 || strings.ContainsAny(c.Name, "/\\") || strings.ContainsFunc(c.Name, unicode.IsControl) {
			return invalidCheck
		}
		c.want = true
		if c.Expected != nil && json.Unmarshal(c.Expected, &c.want) != nil {
			return invalidCheck
		}
	case "non_empty":
	case "file_size":
		if c.Min == nil && c.Max == nil || c.Min != nil && c.Max != nil && *c.Min > *c.Max {
			return invalidCheck
		}
	case "sha256":
		if json.Unmarshal(c.Expected, &c.digest) != nil || len(c.digest) != 64 {
			return invalidCheck
		}
		if _, err := hex.DecodeString(c.digest); err != nil {
			return invalidCheck
		}
	case "regex", "file_exists", "window_title":
		c.want = true
		if c.Expected != nil && json.Unmarshal(c.Expected, &c.want) != nil {
			return invalidCheck
		}
		if c.Kind != "file_exists" {
			if c.Pattern == "" || len(c.Pattern) > 65536 {
				return invalidCheck
			}
			re, err := regexp.Compile(c.Pattern)
			if err != nil {
				return invalidCheck
			}
			c.pattern = re
		}
	case "json_field":
		if c.Pointer == nil || c.Exists == nil && c.Equals == nil || c.Exists != nil && !*c.Exists && c.Equals != nil {
			return invalidCheck
		}
		p := *c.Pointer
		if p != "" && p[0] != '/' {
			return invalidCheck
		}
		for i := 0; i < len(p); i++ {
			if p[i] == '~' {
				i++
				if i == len(p) || p[i] != '0' && p[i] != '1' {
					return invalidCheck
				}
			}
		}
	default:
		return invalidCheck
	}
	return nil
}

func (a ManageArgs) Paths() []string {
	if a.Action != "verify" {
		return nil
	}
	var paths []string
	if a.Path != "" {
		paths = append(paths, a.Path)
	}
	for _, c := range a.Checks {
		if c.Path != "" && !slices.Contains(paths, c.Path) {
			paths = append(paths, c.Path)
		}
	}
	return paths
}

func assertionFile(ws, path string) (*os.File, error) {
	if path != strings.TrimSpace(path) || slices.Contains(strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }), "..") {
		return nil, deniedPath
	}
	abs, err := ResolveSafePath(ws, path)
	if err != nil {
		return nil, deniedPath
	}
	root, err := filepath.Abs(ws)
	if err != nil {
		return nil, deniedPath
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, deniedPath
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, deniedPath
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, deniedPath
	}
	defer dir.Close()
	var before os.FileInfo
	part := ""
	for _, name := range strings.Split(rel, string(filepath.Separator)) {
		part = filepath.Join(part, name)
		before, err = dir.Lstat(part)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil || before.Mode()&os.ModeSymlink != 0 {
			return nil, deniedPath
		}
	}
	if !before.Mode().IsRegular() {
		return nil, deniedPath
	}
	f, err := dir.OpenFile(rel, store.ReadNoFollow, 0)
	if err != nil {
		return nil, deniedPath
	}
	info, err := f.Stat()
	if err != nil || !os.SameFile(before, info) || !store.SingleLink(f, info) {
		f.Close()
		return nil, deniedPath
	}
	return f, nil
}

func (a ManageArgs) verify(env *Env) (string, error) {
	s, err := env.Tasks.Status(a.TaskID)
	if err != nil {
		return "", err
	}
	if s.Status == TaskRunning {
		return "", errors.New("task still running; wait before verification")
	}
	if a.Checks == nil && a.Path != "" && a.SHA256 != "" {
		expected, _ := json.Marshal(a.SHA256)
		c := Assertion{Kind: "sha256", Path: a.Path, Expected: expected}
		if err := c.validate(); err != nil {
			return "", err
		}
		a.Checks = []Assertion{c}
	}
	if len(a.Checks) < 1 || len(a.Checks) > 16 {
		return "", errors.New("verify requires 1 to 16 checks")
	}
	files := map[string]*os.File{}
	for _, path := range a.Paths() {
		f, err := assertionFile(env.Workspace, path)
		if err != nil {
			return "", deniedPath
		}
		if f != nil {
			defer f.Close()
		}
		files[path] = f
	}
	code := s.processCode()
	business, checksOK, all := false, true, true
	results := make([]map[string]any, 0, len(a.Checks))
	for _, c := range a.Checks {
		pass, detail := c.evaluate(files[c.Path], code)
		business = business || artifactKind(c.Kind)
		if c.Kind != "exit_code" {
			checksOK = checksOK && pass
		}
		all = all && pass
		result := map[string]any{"kind": c.Kind, "passed": pass}
		if detail != "" {
			result["detail"] = detail
		}
		results = append(results, result)
	}
	verified := business && checksOK
	out, err := json.Marshal(map[string]any{
		"task_id": s.ID, "status": "verified",
		"process":           map[string]any{"status": s.Status, "exit_code": code, "exited_ok": s.Status == TaskDone && s.ExitCode == 0},
		"business_verified": verified, "passed": verified && all, "provenance_verified": false, "results": results,
	})
	return string(out), err
}

// evaluate runs one check: f is the artifact opened for its path, nil when the file is
// missing, and code the task's exit code when it has one. The platform inspections
// fail closed: when the host cannot look, the check does not pass, whatever is expected,
// and detail says so.
func (c *Assertion) evaluate(f *os.File, code *int) (pass bool, detail string) {
	switch c.Kind {
	case "exit_code":
		return code != nil && *code == c.code, ""
	case "process_running":
		running, ok := processRunning(c.Name)
		if !ok {
			return false, "process inspection unavailable"
		}
		return running == c.want, ""
	case "window_title":
		found, ok := windowTitle(c.pattern)
		if !ok {
			return false, "window inspection unavailable"
		}
		return found == c.want, ""
	}
	return c.inspect(f), ""
}

func (c Assertion) inspect(f *os.File) bool {
	if c.Kind == "file_exists" {
		return (f != nil) == c.want
	}
	if f == nil {
		return false
	}
	st, err := f.Stat()
	if err != nil || !store.SingleLink(f, st) {
		return false
	}
	size := uint64(st.Size())
	switch c.Kind {
	case "file_size":
		return (c.Min == nil || size >= *c.Min) && (c.Max == nil || size <= *c.Max)
	case "sha256":
		if size > 64<<20 {
			return false
		}
		hash := sha256.New()
		n, err := io.Copy(hash, io.NewSectionReader(f, 0, (64<<20)+1))
		return err == nil && n == st.Size() && strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), c.digest)
	}
	if size > 4<<20 {
		return false
	}
	data, err := io.ReadAll(io.NewSectionReader(f, 0, (4<<20)+1))
	if err != nil || uint64(len(data)) != size {
		return false
	}
	switch c.Kind {
	case "non_empty":
		return len(bytes.TrimSpace(data)) > 0
	case "regex":
		return c.pattern.Match(data) == c.want
	}
	if !json.Valid(data) {
		return false
	}
	value, found := lookupPointer(jsonValue(data), *c.Pointer)
	if c.Exists != nil && *c.Exists != found {
		return false
	}
	return c.Equals == nil || found && reflect.DeepEqual(value, jsonValue(c.Equals))
}

func jsonValue(b []byte) any {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	_ = d.Decode(&v)
	return v
}

func lookupPointer(v any, pointer string) (any, bool) {
	for _, key := range strings.Split(pointer, "/")[1:] {
		key = strings.ReplaceAll(strings.ReplaceAll(key, "~1", "/"), "~0", "~")
		switch obj := v.(type) {
		case map[string]any:
			var ok bool
			v, ok = obj[key]
			if !ok {
				return nil, false
			}
		case []any:
			i, err := strconv.Atoi(key)
			if err != nil || i < 0 || i >= len(obj) || strconv.Itoa(i) != key {
				return nil, false
			}
			v = obj[i]
		default:
			return nil, false
		}
	}
	return v, true
}

func VerifyDelegate(workspace string, checks []Assertion) ([]string, error) {
	files := map[string]*os.File{}
	for _, path := range (ManageArgs{Action: "verify", Checks: checks}).Paths() {
		f, err := assertionFile(workspace, path)
		if err != nil {
			return nil, deniedPath
		}
		if f != nil {
			defer f.Close()
		}
		files[path] = f
	}
	var failures []string
	hasArtifact := false
	for i, c := range checks {
		if c.validate() != nil {
			return nil, invalidCheck
		}
		pass, _ := c.evaluate(files[c.Path], nil)
		hasArtifact = hasArtifact || artifactKind(c.Kind)
		if c.Kind == "exit_code" || !pass {
			failures = append(failures, fmt.Sprintf("#%d %s", i+1, c.Kind))
		}
	}
	// A delegate is verified by what it produced. Signals alone (a process
	// alive, a window title) say nothing about the artifacts, so however well
	// they pass they never amount to business_verified.
	if !hasArtifact {
		failures = append(failures, "delegate verification requires at least one artifact assertion")
	}
	return failures, nil
}
