package agent

import (
	"context"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
)

type turnBudgetKey struct{}

// Reserve a prefix before dispatch so sibling batches cannot each spend the
// parent's remaining calls. Local ledgers still enforce smaller child caps.
type turnBudget struct {
	mu           sync.Mutex
	tools, reads int
}

func (b *turnBudget) reserve(calls []activity) (int, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, a := range calls {
		if b.tools == 0 {
			return i, "tool_limit"
		}
		if a.read && b.reads == 0 {
			return i, "read_limit"
		}
		b.tools--
		if a.read && b.reads > 0 {
			b.reads--
		}
	}
	return len(calls), ""
}

// One admission gate per session, shared by every delegate depth. Shrinking
// stops new admissions; it never cancels a worker holding a worktree.
type Scheduler struct {
	mu                                 sync.Mutex
	settings                           config.AgentSchedule
	active, waiting, target, successes int
	exclusive                          bool
	cooldown                           time.Time
	nextPressureCheck                  time.Time
	changed                            chan struct{}
}

func NewScheduler(cfg config.AgentSchedule) *Scheduler {
	if cfg.Validate() != nil {
		cfg = config.DefaultSchedule()
	}
	return &Scheduler{settings: cfg, target: cfg.Concurrency, changed: make(chan struct{})}
}

func (e *Engine) DelegateScheduler() *Scheduler {
	if e == nil {
		return NewScheduler(config.DefaultSchedule())
	}
	e.schedulerOnce.Do(func() {
		if e.Scheduler == nil {
			e.Scheduler = NewScheduler(config.DefaultSchedule())
		}
	})
	return e.Scheduler
}

func (s *Scheduler) Snapshot() (config.AgentSchedule, int, int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings, s.active, s.waiting, s.target
}

func (s *Scheduler) Configure(cfg config.AgentSchedule) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settings, s.target, s.successes = cfg, cfg.Concurrency, 0
	s.cooldown = time.Time{}
	s.signal()
	return nil
}

func (s *Scheduler) signal() { close(s.changed); s.changed = make(chan struct{}) }

func lowMemory() bool {
	data, _ := os.ReadFile("/proc/meminfo")
	for line := range strings.Lines(string(data)) {
		if rest, ok := strings.CutPrefix(line, "MemAvailable:"); ok {
			kb, err := strconv.ParseUint(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 10, 64)
			if err == nil && kb < 512*1024 {
				return true
			}
			break
		}
	}
	read := func(name string) (uint64, error) {
		data, _ := os.ReadFile("/sys/fs/cgroup/memory." + name)
		return strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	}
	limit, err := read("max")
	if err != nil {
		return false
	}
	used, err := read("current")
	return err == nil && (used >= limit || limit-used < 256<<20)
}

func (s *Scheduler) acquire(ctx context.Context, exclusive bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waiting++
	defer func() { s.waiting-- }()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if runtime.GOOS == "linux" && s.settings.Mode == "auto" && time.Now().After(s.nextPressureCheck) {
			s.nextPressureCheck = time.Now().Add(time.Second)
			if lowMemory() {
				s.target, s.successes = min(s.target, 2), 0
				s.cooldown = time.Now().Add(5 * time.Second)
			}
		}
		if !s.exclusive && s.active < s.target && (!exclusive || s.active == 0) {
			s.active++
			s.exclusive = exclusive
			return nil
		}
		ch := s.changed
		s.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
		}
		s.mu.Lock()
	}
}

func (s *Scheduler) limited() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().After(s.cooldown) {
		s.target = max(1, s.target/2)
	}
	s.successes = 0
	s.cooldown = time.Now().Add(2 * time.Second)
}

func (s *Scheduler) release(success bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active--
	s.exclusive = false
	if success && time.Now().After(s.cooldown) && (s.waiting > 0 || s.target < s.settings.Concurrency) {
		s.successes++
		if s.successes >= s.target {
			// Recover conservatively after throttling. Healthy auto batches
			// can fill 4 → 8 → 16 without creating slots beyond demand.
			if s.target < s.settings.Concurrency {
				s.target++
			} else if s.settings.Mode == "auto" {
				s.target = max(s.target, min(s.target*2, s.settings.Ceiling(), s.active+s.waiting))
			}
			s.successes = 0
		}
	}
	if s.active == 0 && s.waiting == 0 && s.target > s.settings.Concurrency {
		s.target = s.settings.Concurrency
		s.successes = 0
	}
	s.signal()
}

type delegateWaveKey struct{}
type delegateWave struct {
	mu    sync.Mutex
	reads map[string]*delegateResult
}
type delegateResult struct {
	done chan struct{}
	out  string
	err  error
}

func withDelegateWave(ctx context.Context) context.Context {
	return context.WithValue(ctx, delegateWaveKey{}, &delegateWave{reads: make(map[string]*delegateResult)})
}

func (w *delegateWave) invalidate() {
	w.mu.Lock()
	clear(w.reads)
	w.mu.Unlock()
}

func (w *delegateWave) run(ctx context.Context, key string, run func() (string, error)) (string, error) {
	if key == "" {
		w.invalidate()
		defer w.invalidate()
		return run()
	}
	w.mu.Lock()
	if prev := w.reads[key]; prev != nil {
		w.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-prev.done:
			return prev.out, prev.err
		}
	}
	r := &delegateResult{done: make(chan struct{})}
	w.reads[key] = r
	w.mu.Unlock()
	r.out, r.err = run()
	w.mu.Lock()
	if (r.err != nil || len(w.reads) > 64 || len(r.out) > 65536) && w.reads[key] == r {
		delete(w.reads, key)
	}
	close(r.done)
	w.mu.Unlock()
	return r.out, r.err
}
