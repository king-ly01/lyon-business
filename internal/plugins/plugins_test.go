package plugins

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInstallVerifyUpdateRemove(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "src-pack")
	root := filepath.Join(base, "plugins")
	if err := os.MkdirAll(filepath.Join(src, "skills", "hello"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "plugin.json"), []byte(`{"name":"demo-pack","version":"1.2.3"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "skills", "hello", "SKILL.md"), []byte("# Hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "mcp.json"), []byte(`{"servers":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	entry, err := InstallFromSource(root, src)
	if err != nil {
		t.Fatalf("InstallFromSource: %v", err)
	}
	if entry.Name != "demo-pack" || entry.Version != "1.2.3" || entry.Skills != 1 || !entry.MCP {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	if len(InstalledSkillDirs(root)) != 1 {
		t.Fatalf("expected 1 verified skill dir, got %v", InstalledSkillDirs(root))
	}

	checks, err := VerifyLockfile(root)
	if err != nil || len(checks) != 1 || !checks[0].OK {
		t.Fatalf("verify failed: %+v %v", checks, err)
	}

	// Tamper detection AND load-time refusal!
	if err := os.WriteFile(filepath.Join(root, "demo-pack", "mcp.json"), []byte(`{"tampered":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	tampered, err := VerifyLockfile(root)
	if err != nil || len(tampered) != 1 || tampered[0].OK {
		t.Fatalf("expected tamper failure: %+v %v", tampered, err)
	}
	if len(InstalledSkillDirs(root)) != 0 {
		t.Fatal("tampered plugin must be refused at load time")
	}

	// Safe uninstall: reject path traversal and untracked directories
	if _, err := RemovePlugin(root, "../escape"); err == nil {
		t.Fatal("expected error for ../escape")
	}
	untracked := filepath.Join(root, "untracked")
	if err := os.MkdirAll(untracked, 0o755); err != nil {
		t.Fatal(err)
	}
	if ok, err := RemovePlugin(root, "untracked"); err != nil || ok {
		t.Fatalf("expected untracked remove to return false, got %v %v", ok, err)
	}
	if _, err := os.Stat(untracked); err != nil {
		t.Fatal("untracked dir must not be deleted")
	}

	// Update restores clean SHA-256 and re-enables verified skill discovery
	updated, err := UpdatePlugin(root, "demo-pack")
	if err != nil || updated.SHA256 != entry.SHA256 {
		t.Fatalf("update failed: %+v %v", updated, err)
	}
	if len(InstalledSkillDirs(root)) != 1 {
		t.Fatal("expected verified skill dir after update")
	}

	removed, err := RemovePlugin(root, "demo-pack")
	if err != nil || !removed {
		t.Fatalf("remove failed: %v %v", removed, err)
	}
	if len(LoadLockfile(root).Plugins) != 0 {
		t.Fatal("expected empty lockfile after remove")
	}
}
