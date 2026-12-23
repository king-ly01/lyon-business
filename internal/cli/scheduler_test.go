package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/config"
)

func TestSchedulerPersistence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	a := &app{stdout: new(bytes.Buffer), engine: &agent.Engine{}}
	for _, arg := range []string{"scheduler eco", "scheduler balanced", "scheduler performance", "scheduler turbo", "scheduler manual 24", "scheduler batch 72", "scheduler model audit org/id"} {
		if err := a.cmdAgents(arg); err != nil {
			t.Fatal(arg, err)
		}
	}
	for _, arg := range []string{"scheduler manual 0", "scheduler manual 129", "scheduler batch -1", "scheduler model unknown xyz"} {
		if a.cmdAgents(arg) == nil {
			t.Fatal(arg)
		}
	}
	cfg, err := config.LoadSchedule()
	if err != nil || cfg.Concurrency != 24 || cfg.Batch != 72 || cfg.Audit != "org/id" {
		t.Fatal(cfg, err)
	}
	st, err := os.Stat(filepath.Join(dir, "lyon-business", "agent-scheduler.json"))
	if err != nil || st.Mode().Perm()&0077 != 0 {
		t.Fatal(st, err)
	}
	if err := a.cmdAgents("scheduler reset"); err != nil {
		t.Fatal(err)
	}
	if cfg, err = config.LoadSchedule(); err != nil || cfg != config.DefaultSchedule() {
		t.Fatal(cfg, err)
	}
}

func TestSchedulerBudgetsAndModelIDs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	var out bytes.Buffer
	a := &app{stdout: &out, engine: &agent.Engine{}}
	for _, arg := range []string{"schedule requests 10", "schedule tasks 7", "schedule tokens 300", "model explore My  Model v2", "model status"} {
		if err := a.cmdAgents(arg); err != nil {
			t.Fatal(err)
		}
	}
	for _, arg := range []string{"schedule requests 0", "schedule tokens -1", "model audit sk-example123456", "model audit Bearer abc", "model core A\tB", "model core foo\x00bar"} {
		if a.cmdAgents(arg) == nil {
			t.Fatal("accepted", arg)
		}
	}
	cfg, err := config.LoadSchedule()
	if err != nil || cfg.Requests != 10 || cfg.Tokens != 300 || cfg.Batch != 7 || cfg.Explore != "My  Model v2" || cfg.Core != "" || cfg.Audit != "" {
		t.Fatal(cfg, err)
	}
	for _, invalid := range []string{`{"mode":"bad","core":"unsafe"}`, `{"tokens":null,"audit":"unsafe"}`, `{"requests":0,"core":"unsafe"}`, `{"explore":"sk-test123456","audit":"unsafe"}`, `{"core":"unsafe","requests":"1"}`, `{"core":"unsafe","typo":1}`} {
		if err := os.WriteFile(filepath.Join(dir, "lyon-business", "agent-scheduler.json"), []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if cfg, err := config.LoadSchedule(); err == nil || cfg != config.DefaultSchedule() {
			t.Fatal(cfg, err)
		}
	}
}
