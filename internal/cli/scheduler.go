package cli

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/ui"
)

const scheduleUsage = "/agents schedule auto|eco|balanced|performance|turbo|manual N|batch N|tasks N|requests N|tokens N|reset\n  /agents model status | explore|core|audit ID"

func (a *app) printSchedule() {
	cfg, active, waiting, target := a.engine.DelegateScheduler().Snapshot()
	fmt.Fprintf(a.stdout, "Scheduler / 调度: %s • active=%d queued=%d slots=%d start=%d max=%d batch=%d requests=%d tokens=%d\n  explore=%s core=%s audit=%s\n  %s\n", cfg.Mode, active, waiting, target, cfg.Concurrency, cfg.Ceiling(), cfg.Batch, cfg.Requests, cfg.Tokens, cmp.Or(cfg.Explore, "inherit"), cmp.Or(cfg.Core, "inherit"), cmp.Or(cfg.Audit, "inherit"), scheduleUsage)
}

func (a *app) cmdSchedule(args []string) error {
	if len(args) == 0 || (len(args) == 1 && args[0] == "status") || (len(args) == 2 && args[0] == "model" && args[1] == "status") {
		a.printSchedule()
		return nil
	}
	scheduler := a.engine.DelegateScheduler()
	cfg, _, _, _ := scheduler.Snapshot()
	cmd := strings.ToLower(args[0])
	switch {
	case len(args) == 1 && cmd == "reset":
		cfg = config.DefaultSchedule()
	case len(args) == 1:
		if err := cfg.SetMode(cmd, 0); err != nil {
			return err
		}
	case len(args) == 2 && (cmd == "manual" || cmd == "batch" || cmd == "tasks" || cmd == "requests" || cmd == "tokens"):
		n, err := strconv.Atoi(args[1])
		if err != nil {
			return err
		}
		switch cmd {
		case "requests":
			cfg.Requests = n
		case "tokens":
			cfg.Tokens = n
		case "batch", "tasks":
			cfg.Batch = n
		default:
			if err = cfg.SetMode(cmd, n); err != nil {
				return err
			}
		}
	case len(args) == 3 && cmd == "model":
		id := args[2]
		if id == "inherit" || id == "off" {
			id = ""
		}
		switch args[1] {
		case "explore":
			cfg.Explore = id
		case "core":
			cfg.Core = id
		case "audit":
			cfg.Audit = id
		default:
			return errors.New(scheduleUsage)
		}
	default:
		return errors.New(scheduleUsage)
	}
	if err := config.SaveSchedule(cfg); err != nil {
		return err
	}
	if err := scheduler.Configure(cfg); err != nil {
		return err
	}
	a.printSchedule()
	return nil
}

func (a *app) scheduleMenu() error {
	if a.term == nil || !a.term.TTY() {
		return nil
	}
	cfg, _, _, _ := a.engine.DelegateScheduler().Snapshot()
	items := []ui.SelectItem{{Label: "Done / 返回", Value: "done"}}
	for _, mode := range []string{"auto", "eco", "balanced", "performance", "turbo", "manual", "batch", "requests", "tokens", "explore", "core", "audit"} {
		desc := "Model ID / inherit"
		switch mode {
		case "manual":
			desc = "1..128"
		case "batch":
			desc = "1..512"
		case "requests":
			desc = "HTTP attempts per turn (≥1)"
		case "tokens":
			desc = "Usage tokens per turn (0 = unlimited)"
		case "auto":
			desc = "4 → 16"
		default:
			var p config.AgentSchedule
			if p.SetMode(mode, 0) == nil {
				desc = strconv.Itoa(p.Concurrency)
			}
		}
		items = append(items, ui.SelectItem{Label: mode, Value: mode, Selected: mode == cfg.Mode, Description: desc})
	}
	_, item, cancel, err := a.term.SelectOne("Scheduler / 调度设置", items, false)
	if cancel || err != nil || item.Value == "done" {
		return err
	}
	args := []string{item.Value}
	switch item.Value {
	case "manual", "batch", "requests", "tokens", "explore", "core", "audit":
		value, cancel, err := a.term.ReadLine(item.Value+" ("+item.Description+"): ", "", false)
		if cancel || err != nil || strings.TrimSpace(value) == "" {
			return err
		}
		if item.Value == "explore" || item.Value == "core" || item.Value == "audit" {
			args = []string{"model", item.Value}
		}
		args = append(args, strings.TrimSpace(value))
	}
	return a.cmdSchedule(args)
}
