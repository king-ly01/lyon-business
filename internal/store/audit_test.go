//go:build unix

package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestExecutionAuditPrivate(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	event := AuditEvent{Tool: "shell", Stage: "result", Outcome: "succeeded", Session: "secret-session", Operation: "CANARY /secret/command"}
	path := filepath.Join(dir, "execution-audit")
	for range 3 {
		if err = s.Audit(event); err != nil {
			t.Fatal(err)
		}
	}
	files, err := os.ReadDir(path)
	if err != nil || len(files) != 3 {
		t.Fatal(files, err)
	}
	for _, f := range files {
		info, _ := f.Info()
		if !regexp.MustCompile(`^\d+-\d+-\d+\.jsonl$`).MatchString(f.Name()) || info.Mode() != 0600 {
			t.Fatal(f)
		}
		data, err := os.ReadFile(filepath.Join(path, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var row AuditEvent
		if bytes.Contains(data, []byte("secret")) || bytes.Contains(data, []byte("CANARY")) || bytes.Count(data, []byte("\n")) != 1 || json.Unmarshal(data, &row) != nil {
			t.Fatal(string(data))
		}
		for raw, hash := range map[string]string{event.Session: row.Session, event.Operation: row.Operation, fmt.Sprintf("uid:%d", os.Geteuid()): row.Principal} {
			if fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))[:16] != hash {
				t.Fatal(hash)
			}
		}
	}
	if err = os.Chmod(path, 0755); err != nil {
		t.Fatal(err)
	}
	if s.Audit(event) == nil {
		t.Fatal("accepted 0755")
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0755 {
		t.Fatal("changed existing directory")
	}
	if err = os.Rename(path, path+"-old"); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(t.TempDir(), path); err != nil {
		t.Fatal(err)
	}
	if s.Audit(event) == nil {
		t.Fatal("accepted symlink")
	}
}
