package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/king-ly01/lyonex/internal/agent"
	"github.com/king-ly01/lyonex/internal/agents"
	"github.com/king-ly01/lyonex/internal/config"
	"github.com/king-ly01/lyonex/internal/hooks"
	"github.com/king-ly01/lyonex/internal/i18n"
	"github.com/king-ly01/lyonex/internal/logging"
	"github.com/king-ly01/lyonex/internal/mcp"
	"github.com/king-ly01/lyonex/internal/model"
	"github.com/king-ly01/lyonex/internal/permissions"
	"github.com/king-ly01/lyonex/internal/sandbox"
	"github.com/king-ly01/lyonex/internal/sharing"
	"github.com/king-ly01/lyonex/internal/skills"
	"github.com/king-ly01/lyonex/internal/store"
	"github.com/king-ly01/lyonex/internal/telemetry"
	"github.com/king-ly01/lyonex/internal/tools"
	"github.com/king-ly01/lyonex/internal/ui"
)

const Version = "0.14.0"

var newModelClient = model.NewClient

type cliOptions struct {
	Inline       bool
	Sandbox      string
	SandboxSet   bool
	Version      bool
	Help         bool
	Prompt       string
	PromptSet    bool
	StrictVerify bool
	Plan         bool
	AcceptEdits  bool
	AllowWrite   bool
	AllowShell   bool
	AllowWeb     bool
	AllowMCP     bool
	Auto         bool
	Model        string
	Profile      string
	BaseURL      string
	API          string
	Effort       string
	Resume       string
	Continue     bool
	ShowThinking bool
	Workdir      string
	OutputFormat string
	JSONOutput   bool
	MaxSteps     int
	MaxToolCalls int
	RuntimeInfo  bool
	ListModels   bool
	Probe        bool
	Vision       bool
	Quality      string
	Verify       string
	VisionModel  string
	ReviewModel  string
	Fallback     []string
	MaxReadCalls *int
}

type app struct {
	opts               cliOptions
	term               *ui.Terminal
	docked             bool
	stdout             io.Writer
	stderr             io.Writer
	lang               string
	workspace          string
	store              *store.Store
	perms              *permissions.Manager
	engine             *agent.Engine
	registry           *tools.Registry
	tasks              *tools.TaskManager
	mcp                *mcp.Manager
	profile            config.Profile
	client             *model.Client
	skills             []skills.Skill
	hooks              *hooks.Manager
	agents             []agents.AgentDef
	activeAgent        string
	preAgentEffort     string
	hasPreAgentEffort  bool
	boostActive        bool
	preBoostEffort     string
	preBoostMaxSteps   int
	undoStack          []undoRecord
	redoStack          []undoRecord
	history            []string
	signals            *turnSignalState
	bgCtx              context.Context
	bgWG               sync.WaitGroup
	bgMu               sync.Mutex
	bgInFlight         map[string]struct{}
	updateWG           sync.WaitGroup
	updateCtx          context.Context
	updateCancel       context.CancelFunc
	noticeMu           sync.Mutex
	pendingNotices     []string
	foregroundWake     chan struct{}
	showThinking       atomic.Bool
	fgLoopActive       atomic.Bool
	engineOpMu         sync.Mutex
	mcpFingerprint     string
	mcpLoaded          bool
	shareHost          *sharing.Host
	shareClient        *sharing.AttachClient
	shareSubCancel     context.CancelFunc
	shareSubWG         sync.WaitGroup
	shareEvents        chan sharing.Event
	shareErrs          chan error
	shareRender        clientRenderState
	hostTurnJobs       chan sharedTurnJob
	hostCompactJobs    chan sharedCompactJob
	clientPromptMu     sync.Mutex
	clientPromptID     string
	clientPromptCancel context.CancelFunc
	activeTurnMu       sync.Mutex
	activeTurnSeq      uint64
	activeTurnDone     chan struct{}
	activeTurnCancel   context.CancelFunc
	activeTurnSkip     atomic.Uint64
	bgTurnsMu          sync.Mutex
	bgTurns            map[string]context.CancelFunc
	// cacheWarned is only touched on the foreground goroutine.
	cacheWarned bool
}

func (a *app) beginActiveTurn(cancel context.CancelFunc) (uint64, chan struct{}) {
	if a == nil {
		return 0, nil
	}
	a.activeTurnMu.Lock()
	a.activeTurnSeq++
	seq := a.activeTurnSeq
	done := make(chan struct{})
	a.activeTurnDone = done
	a.activeTurnCancel = cancel
	a.activeTurnMu.Unlock()
	return seq, done
}

func (a *app) endActiveTurn(seq uint64, done chan struct{}) {
	if a == nil || done == nil {
		return
	}
	a.activeTurnMu.Lock()
	if a.activeTurnSeq == seq {
		a.activeTurnDone = nil
		a.activeTurnCancel = nil
	}
	a.activeTurnMu.Unlock()
	close(done)
}

func (a *app) isTurnActive() bool {
	if a == nil {
		return false
	}
	a.activeTurnMu.Lock()
	active := a.activeTurnDone != nil
	a.activeTurnMu.Unlock()
	return active
}

func (a *app) isTurnSuppressed(seq uint64) bool {
	if a == nil || seq == 0 {
		return false
	}
	return a.activeTurnSkip.Load() == seq
}

// cancelActiveTurnForSwitch cancels any in-flight turn or compact operation,
// suppresses its remaining output/state mutations, and waits for it to finish
// before the caller switches sessions.

// parkActiveTurnForSwitch detaches any in-flight turn into the background so /resume
// and /new switch sessions immediately without killing the running task. A fresh Engine
// clone is swapped into a.engine so the background goroutine finishes saving to Store
// completely race-free.
func (a *app) parkActiveTurnForSwitch() bool {
	if a == nil {
		return false
	}
	a.activeTurnMu.Lock()
	seq := a.activeTurnSeq
	done := a.activeTurnDone
	cancel := a.activeTurnCancel
	if done == nil {
		a.activeTurnMu.Unlock()
		return false
	}
	a.activeTurnSkip.Store(seq)
	a.activeTurnDone = nil
	a.activeTurnCancel = nil
	a.activeTurnMu.Unlock()

	oldEng := a.engine
	oldSID := ""
	if oldEng != nil {
		oldSID = oldEng.SessionID
		fresh := &agent.Engine{
			Scheduler:        oldEng.DelegateScheduler(),
			Client:           oldEng.CurrentClient(),
			HooksManager:     oldEng.HooksManager,
			Agents:           oldEng.Agents,
			Perms:            oldEng.Perms,
			Store:            oldEng.Store,
			Registry:         oldEng.Registry,
			LazyToolResolver: oldEng.LazyToolResolver,
			Approve:          oldEng.Approve,
			Model:            oldEng.CurrentModel(),
			ReasoningEffort:  oldEng.CurrentReasoningEffort(),
			Quality:          oldEng.Quality,
			Verify:           oldEng.Verify,
			VisionModel:      oldEng.VisionModel,
			ReviewModel:      oldEng.ReviewModel,
			Workspace:        oldEng.Workspace,
			Lang:             oldEng.Lang,
			Skills:           oldEng.Skills,
			Tasks:            oldEng.Tasks,
			ExtraDirs:        oldEng.ExtraDirsSnapshot(),
		}
		fresh.MaxStepOverride = oldEng.MaxStepOverride
		fresh.MaxToolCallsOverride = oldEng.MaxToolCallsOverride
		fresh.MaxReadCalls = oldEng.MaxReadCalls
		fresh.PlanOnly = oldEng.PlanOnly
		a.engine = fresh
	}
	if oldSID != "" && cancel != nil {
		a.bgTurnsMu.Lock()
		if a.bgTurns == nil {
			a.bgTurns = make(map[string]context.CancelFunc)
		}
		a.bgTurns[oldSID] = cancel
		a.bgTurnsMu.Unlock()
		go func(sid string, ch <-chan struct{}) {
			<-ch
			a.bgTurnsMu.Lock()
			delete(a.bgTurns, sid)
			a.bgTurnsMu.Unlock()
			a.enqueueNotice(fmt.Sprintf("后台会话已结束 · /resume %s", sid))
		}(oldSID, done)
	}
	return true
}

func (a *app) cancelBackgroundTurns() {
	if a == nil {
		return
	}
	a.bgTurnsMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(a.bgTurns))
	for k, fn := range a.bgTurns {
		cancels = append(cancels, fn)
		delete(a.bgTurns, k)
	}
	a.bgTurnsMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (a *app) cancelActiveTurnForSwitch() bool {
	if a == nil {
		return false
	}
	a.activeTurnMu.Lock()
	seq := a.activeTurnSeq
	done := a.activeTurnDone
	cancel := a.activeTurnCancel
	if done != nil {
		a.activeTurnSkip.Store(seq)
	}
	a.activeTurnMu.Unlock()
	if cancel != nil {
		cancel()
	} else if a.signals != nil {
		a.signals.cancelActive()
	}
	if done != nil {
		<-done
		return true
	}
	return false
}

type turnSignalState struct {
	mu         sync.Mutex
	cancel     context.CancelFunc
	terminated bool
}

func (s *turnSignalState) setCancel(cancel context.CancelFunc) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.cancel = cancel
	s.mu.Unlock()
}

func (s *turnSignalState) clearCancel() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.cancel = nil
	s.mu.Unlock()
}

func (s *turnSignalState) cancelActive() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *turnSignalState) terminate() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.terminated = true
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *turnSignalState) isTerminated() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terminated
}

// Main runs the CLI against the process standard streams and returns an exit code.
func Main(args []string) int {
	return Run(args, ui.NewStdTerminal(), os.Stdout, os.Stderr)
}

// Run executes the CLI with the provided terminal and output streams.
func Run(args []string, term *ui.Terminal, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if term == nil {
		term = ui.NewTerminal(nil, stdout, ^uintptr(0), ^uintptr(0))
	}

	opts, code, done := parseFlags(args, stdout, stderr)
	if done {
		return code
	}
	workspace, err := resolveWorkspace(opts.Workdir)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	perms, err := permissions.NewManager(workspace, permissions.CLIOverrides{
		AcceptEdits: opts.AcceptEdits,
		Plan:        opts.Plan,
		Sandbox:     sandbox.Mode(opts.Sandbox),
		AllowWrite:  opts.AllowWrite || opts.Auto,
		AllowShell:  opts.AllowShell || opts.Auto,
		AllowWeb:    opts.AllowWeb || opts.Auto,
		AllowMCP:    opts.AllowMCP || opts.Auto,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: initialize permissions: %v\n", err)
		return 1
	}

	if opts.Profile != "" || (opts.Model != "" && opts.BaseURL == "") {
		if err := selectModel(&opts); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	if opts.RuntimeInfo {
		return printRuntimeInfo(opts, perms, stdout, stderr)
	}

	telemetry.SpawnDailyPing(Version)
	lang := config.LoadLanguage()
	profile, apiKey, configured := config.SelectedConnection(opts.Profile, opts.BaseURL, opts.Model, opts.API)
	if !configured && strings.TrimSpace(profile.BaseURL) != "" && strings.TrimSpace(profile.Model) != "" {
		fmt.Fprintln(stderr, errModelCredential)
		return 1
	}
	var client *model.Client
	if configured {
		client = modelClient(profile, apiKey, lang)
	}

	st, err := store.Open()
	if err != nil {
		fmt.Fprintf(stderr, "error: open session store: %v\n", err)
		return 1
	}

	loadedSkills, err := skills.Discover(workspace)
	if err != nil {
		fmt.Fprintf(stderr, "warning: discover skills: %v\n", err)
	}

	hooksMgr, herr := hooks.LoadWithTrust(workspace, perms.IsTrusted())
	if herr != nil {
		fmt.Fprintf(stderr, "warning: load hooks: %v\n", herr)
		var gerr error
		hooksMgr, gerr = hooks.LoadGlobal(workspace)
		if gerr != nil && gerr.Error() != herr.Error() {
			fmt.Fprintf(stderr, "warning: load hooks: %v\n", gerr)
		}
	}
	if hooksMgr == nil {
		hooksMgr = &hooks.Manager{}
		hooksMgr.SetWorkspace(workspace)
	}
	hooksMgr.SetTrustCheck(perms.IsTrusted)
	loadedAgents, aerr := agents.Discover(workspace)
	if aerr != nil {
		fmt.Fprintf(stderr, "warning: discover agents: %v\n", aerr)
	}
	tasks := tools.NewTaskManager()
	defer tasks.KillAll()

	meta, _, err := resolveInitialSession(st, workspace, profile.Model, opts.Resume, opts.Continue)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	interactiveTTY := !opts.PromptSet && term.FullScreen()
	printSession := func(id string) {
		fmt.Fprintf(stderr, "Session ID: %s · Resume: lyonex --resume %s -p \"continue\"\n", id, id)
	}
	if !interactiveTTY {
		printSession(meta.ID)
	}
	perms.SetSessionID(meta.ID)
	tasks.SetSession(meta.ID)

	modelName := profile.Model
	if strings.TrimSpace(modelName) == "" && meta != nil {
		modelName = meta.Model
	}

	schedule, scheduleErr := config.LoadSchedule()
	if scheduleErr != nil {
		fmt.Fprintf(stderr, "agent-scheduler.json: %v (using auto)\n", scheduleErr)
	}
	engine := &agent.Engine{
		Scheduler:       agent.NewScheduler(schedule),
		Client:          client,
		MaxStepOverride: opts.MaxSteps, MaxToolCallsOverride: opts.MaxToolCalls, MaxReadCalls: opts.MaxReadCalls, PlanOnly: opts.Plan,
		HooksManager:    hooksMgr,
		Agents:          loadedAgents,
		Perms:           perms,
		Store:           st,
		SessionID:       meta.ID,
		StoreRevision:   meta.Revision,
		Model:           modelName,
		ReasoningEffort: opts.Effort,
		Quality:         opts.Quality,
		Verify:          opts.Verify,
		VisionModel:     opts.VisionModel,
		ReviewModel:     opts.ReviewModel,
		Workspace:       workspace,
		Lang:            lang,
		Skills:          loadedSkills,
		Tasks:           tasks,
	}
	if meta != nil && meta.TotalUsage != nil {
		engine.TotalUsage = *meta.TotalUsage
	}

	a := &app{
		opts:            opts,
		term:            term,
		stdout:          stdout,
		stderr:          stderr,
		lang:            lang,
		workspace:       workspace,
		store:           st,
		perms:           perms,
		engine:          engine,
		hooks:           hooksMgr,
		agents:          loadedAgents,
		tasks:           tasks,
		profile:         profile,
		client:          client,
		skills:          loadedSkills,
		foregroundWake:  make(chan struct{}, 1),
		hostTurnJobs:    make(chan sharedTurnJob, 8),
		hostCompactJobs: make(chan sharedCompactJob, 8),
	}
	a.showThinking.Store(opts.ShowThinking)

	if err := a.syncMCP(true); err != nil {
		fmt.Fprintf(stderr, "warning: %v\n", err)
	}
	defer func() {
		if a.registry != nil {
			_ = a.registry.Close()
		}
		_ = a.mcp.Close()
	}()
	if opts.PromptSet {
		return a.runHeadless(opts.Prompt)
	}
	if interactiveTTY {
		defer func() { printSession(a.engine.SessionID) }()
		a.docked = true
		if !opts.Inline {
			defer term.EnterScreen()()
		}
	}
	return a.runInteractive()
}

func parseFlags(args []string, stdout, stderr io.Writer) (cliOptions, int, bool) {
	var opts cliOptions
	fs := flag.NewFlagSet("lyonex", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}

	fs.BoolVar(&opts.Version, "v", false, "print version")
	fs.BoolVar(&opts.Version, "V", false, "print version")
	fs.BoolVar(&opts.Version, "version", false, "print version")
	fs.BoolVar(&opts.Help, "h", false, "show help")
	fs.BoolVar(&opts.Help, "help", false, "show help")
	fs.StringVar(&opts.Prompt, "p", "", "run a single prompt headlessly")
	fs.StringVar(&opts.Prompt, "prompt", "", "run a single prompt headlessly")
	fs.StringVar(&opts.Sandbox, "sandbox", "", "filesystem sandbox policy")
	var execution string
	fs.StringVar(&execution, "mode", "auto", "execution mode: auto, plan, or accept-edits")
	fs.BoolVar(&opts.Plan, "plan", false, "start in read-only plan mode")
	fs.BoolVar(&opts.AllowWrite, "allow-write", false, "allow write tools without asking")
	fs.BoolVar(&opts.AllowShell, "allow-shell", false, "allow shell tools without asking")
	fs.BoolVar(&opts.AllowWeb, "allow-web", false, "allow web tools without asking")
	fs.BoolVar(&opts.AllowMCP, "allow-mcp", false, "allow MCP tools without asking")
	fs.BoolVar(&opts.Auto, "auto", false, "auto-allow write, shell, web, and MCP tools for this process only; does not disable the sandbox")
	fs.BoolVar(&opts.Auto, "yolo", false, "alias for --auto")
	fs.BoolVar(&opts.Auto, "dangerously-skip-permissions", false, "alias for --auto")
	fs.StringVar(&opts.Profile, "profile", "", "select a saved model profile")
	fs.StringVar(&opts.Model, "m", "", "model override")
	fs.StringVar(&opts.Model, "model", "", "model override")
	fs.StringVar(&opts.BaseURL, "base-url", "", "base URL override")
	fs.StringVar(&opts.API, "api", "", "API mode override (chat or responses)")
	fs.StringVar(&opts.Effort, "effort", "", "reasoning effort (none, low, medium, high)")
	fs.StringVar(&opts.Resume, "s", "", "resume session by ID or prefix")
	fs.StringVar(&opts.Resume, "session", "", "resume session by ID or prefix")
	fs.StringVar(&opts.Resume, "r", "", "resume session by ID or prefix")
	fs.StringVar(&opts.Resume, "resume", "", "resume session by ID or prefix")
	fs.BoolVar(&opts.Continue, "c", false, "continue the most recent session")
	fs.BoolVar(&opts.Continue, "continue", false, "continue the most recent session")
	fs.BoolVar(&opts.ShowThinking, "show-thinking", false, "show full model thinking text")
	fs.StringVar(&opts.Workdir, "C", "", "workspace directory")
	fs.StringVar(&opts.Workdir, "cd", "", "workspace directory")
	fs.StringVar(&opts.Workdir, "workdir", "", "workspace directory")
	fs.StringVar(&opts.OutputFormat, "output-format", "text", "headless output format (text, json, stream-json)")
	fs.BoolVar(&opts.JSONOutput, "json", false, "alias for --output-format stream-json")
	fs.IntVar(&opts.MaxSteps, "max-steps", 0, "override max agent steps per turn (up to 512)")
	fs.IntVar(&opts.MaxToolCalls, "max-tool-calls", 0, "override max tool calls per turn (up to 2000)")
	fs.Func("max-read-calls", "limit exploration reads (0 blocks all; omit for the default limit)", func(raw string) error {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return errors.New("must be a non-negative integer")
		}
		opts.MaxReadCalls = &n
		return nil
	})
	fs.Func("fallback-model", "ordered comma-separated fallback model IDs", func(raw string) error { opts.Fallback = strings.Split(raw, ","); return nil })
	fs.BoolVar(&opts.RuntimeInfo, "runtime-info", false, "print local runtime settings and exit")
	fs.StringVar(&opts.Quality, "quality", "standard", "quality (fast, standard, thorough)")
	fs.StringVar(&opts.Verify, "verify", "auto", "verification (auto, game, visual, e2e, code)")
	fs.BoolVar(&opts.StrictVerify, "strict-verify", false, "require a PASS verdict for exit code 0 (-p only)")
	fs.StringVar(&opts.VisionModel, "vision-model", "", "vision model ID on the current endpoint")
	fs.StringVar(&opts.ReviewModel, "review-model", "", "review model ID on the current endpoint")
	fs.BoolVar(&opts.Vision, "vision", false, "probe vision with a random image")
	fs.BoolVar(&opts.Probe, "probe", false, "test listed models")
	fs.BoolVar(&opts.ListModels, "list-models", false, "list configured and cached models non-interactively and exit")

	parseErr := fs.Parse(args)
	if parseErr == nil && (fs.Arg(0) == "inline" || fs.Arg(0) == "alternate") {
		opts.Inline = fs.Arg(0) == "inline"
		parseErr = fs.Parse(fs.Args()[1:])
	}
	if parseErr != nil {
		if errors.Is(parseErr, flag.ErrHelp) {
			printHelp(stdout)
			return opts, 0, true
		}
		return opts, 2, true
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected argument: %s\n", fs.Arg(0))
		return opts, 2, true
	}

	fs.Visit(func(f *flag.Flag) {
		if f.Name == "sandbox" {
			opts.SandboxSet = true
		}
		if f.Name == "p" || f.Name == "prompt" {
			opts.PromptSet = true
		}
	})

	switch execution {
	case "auto":
		// Preserve explicit permissions; --mode auto is not --auto.
	case "plan":
		opts.Plan = true
	case "accept-edits":
		if opts.Plan {
			fmt.Fprintln(stderr, "--mode accept-edits conflicts with --plan")
			return opts, 2, true
		}
		opts.AcceptEdits = true
	default:
		fmt.Fprintf(stderr, "invalid --mode %q: expected auto, plan, or accept-edits\n", execution)
		return opts, 2, true
	}

	if opts.SandboxSet || opts.Sandbox != "" {
		mode, err := sandbox.ParseMode(opts.Sandbox)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return opts, 2, true
		}
		opts.Sandbox = string(mode)
	}
	if strings.TrimSpace(opts.Effort) != "" {
		norm, ok := normalizeEffort(opts.Effort)
		if !ok {
			fmt.Fprintf(stderr, "invalid reasoning effort %q (want none, low, medium, or high)\n", opts.Effort)
			return opts, 2, true
		}
		opts.Effort = norm
	}
	if opts.Version {
		fmt.Fprintf(stdout, "Lyonex %s (%s/%s)\n", Version, runtime.GOOS, runtime.GOARCH)
		return opts, 0, true
	}
	if opts.MaxSteps < 0 || opts.MaxSteps > 512 || opts.MaxToolCalls < 0 || opts.MaxToolCalls > 2000 {
		fmt.Fprintln(stderr, "--max-steps must be 0..512 and --max-tool-calls 0..2000")
		return opts, 2, true
	}
	opts.Quality = strings.ToLower(strings.TrimSpace(opts.Quality))
	switch opts.Quality {
	case "fast", "standard", "thorough":
	default:
		fmt.Fprintln(stderr, "--quality must be fast, standard or thorough")
		return opts, 2, true
	}
	opts.Verify = strings.ToLower(strings.TrimSpace(opts.Verify))
	switch opts.Verify {
	case "auto", "game", "visual", "e2e", "code":
	default:
		fmt.Fprintln(stderr, "--verify must be auto, game, visual, e2e or code")
		return opts, 2, true
	}
	opts.VisionModel = strings.TrimSpace(opts.VisionModel)
	opts.ReviewModel = strings.TrimSpace(opts.ReviewModel)
	for _, id := range []string{opts.VisionModel, opts.ReviewModel} {
		if strings.Contains(id, "://") || strings.ContainsAny(id, "?#,\r\n\t ") {
			fmt.Fprintln(stderr, "--vision-model and --review-model require a single model ID on the current endpoint")
			return opts, 2, true
		}
	}
	if opts.StrictVerify && (!opts.PromptSet || opts.ListModels) {
		fmt.Fprintln(stderr, "--strict-verify requires -p/--prompt and cannot be used with --list-models")
		return opts, 2, true
	}
	if opts.RuntimeInfo && (opts.ListModels || opts.PromptSet) {
		fmt.Fprintln(stderr, "--runtime-info cannot be combined with --list-models or --prompt")
		return opts, 2, true
	}
	if opts.Vision && !(opts.Probe && opts.ListModels) {
		fmt.Fprintln(stderr, "--vision requires --list-models --probe")
		return opts, 2, true
	}
	if opts.Probe && !opts.ListModels {
		fmt.Fprintln(stderr, "--probe requires --list-models")
		return opts, 2, true
	}
	if opts.ListModels {
		return opts, printModels(opts, stdout, stderr), true
	}
	if opts.Help {
		printHelp(stdout)
		return opts, 0, true
	}
	return opts, 0, false
}

func printHelp(w io.Writer) {
	chinese := strings.HasPrefix(config.LoadLanguage(), "zh")
	text := func(zh, en string) string {
		if chinese {
			return zh
		}
		return en
	}
	option := func(spec, zh, en string) {
		indent := "  "
		if strings.HasPrefix(spec, "--") {
			indent = "      "
		}
		fmt.Fprintf(w, "%s%s\n          %s\n", indent, spec, text(zh, en))
	}

	fmt.Fprintln(w, text("Lyonex · Go 终端与编程助手", fmt.Sprintf("Lyonex %s - AI coding agent CLI", Version)))
	fmt.Fprintln(w, "\nUsage: lyonex [OPTIONS] [MODE]\n\nArguments:")
	fmt.Fprintf(w, "  [MODE]  %s [default: alternate] [possible values: alternate, inline]\n", text("inline 使用原生滚动历史，不进入备用屏幕", "Use inline for native scrollback without the alternate screen"))
	fmt.Fprintln(w, "\nOptions:")
	option("-s, --session <SESSION>", "按 ID 或前缀恢复会话 [aliases: -r, --resume]", "Resume a session by ID or prefix [aliases: -r, --resume]")
	option("-c, --continue", "继续最近一次会话", "Continue the most recent session")
	option("-p, --prompt <PROMPT>", "以非交互方式执行一次提示并输出回复", "Run one prompt headlessly and print the response")
	option("--base-url <BASE_URL>", "指定服务提供商的基础 URL", "Override the provider base URL")
	option("--profile <PROFILE>", "指定模型配置", "Select a saved model profile")
	option("-m, --model <MODEL>", "指定模型 ID", "Override the model ID")
	option("--vision-model <VISION_MODEL>", "指定当前端点的视觉模型", "Select a vision model on the current endpoint")
	option("--review-model <REVIEW_MODEL>", "指定当前端点的审查模型", "Select a review model on the current endpoint")
	option("--quality <fast|standard|thorough>", "设置质量级别（默认 standard）", "Set quality (default: standard)")
	option("--verify <auto|game|visual|e2e|code>", "选择验证方式（默认 auto）", "Select verification (default: auto)")
	option("--strict-verify", "仅用于 -p，验证结果不是 PASS 时以状态码 1 退出", "With -p, exit 1 unless the engine verdict is PASS")
	option("--api <chat|responses>", "指定 API 模式", "Override the API mode")
	option("--allow-write", "允许写入工具，无需确认", "Allow write tools without asking")
	option("--allow-shell", "允许 Shell 工具，无需确认", "Allow shell tools without asking")
	option("--allow-web", "允许网络工具，无需确认", "Allow web tools without asking")
	option("--allow-mcp", "允许 MCP 工具，无需确认", "Allow MCP tools without asking")
	option("--dangerously-skip-permissions",
		"仅在当前进程中自动允许写入、Shell、网络和 MCP 工具。不禁用沙箱，也不覆盖 --plan。 [aliases: --auto, --yolo]",
		"Auto-allow write, shell, web, and MCP for this process only. Does not disable the sandbox or override --plan. [aliases: --auto, --yolo]")
	option("--effort <none|low|medium|high>", "设置推理强度", "Set reasoning effort")
	option("--mode <EXECUTION>",
		"设置执行模式：auto（默认）保留现有权限，plan 等同于 --plan，accept-edits 自动批准待询问的写入，不覆盖拒绝",
		"Set execution mode: auto (default) preserves permissions, plan is equivalent to --plan, and accept-edits approves writes unless denied")
	option("--plan", "以只读计划模式启动", "Start in read-only plan mode")
	option("--sandbox <workspace-write|read-only|off>", "设置文件系统沙箱策略", "Set the filesystem sandbox policy")
	option("--show-thinking", "显示模型的完整思考内容", "Show full model thinking output")
	option("--max-steps <N>", "限制每轮步数（1..512）", "Limit steps per turn (1..512)")
	option("--max-tool-calls <N>", "限制每轮工具调用次数（1..2000）", "Limit tool calls per turn (1..2000)")
	option("--max-read-calls <N>", "限制探索性读取次数（0 表示禁止，省略则使用默认限制）", "Limit exploration reads (0 blocks all; omit for the default limit)")
	option("--runtime-info", "离线显示本地运行设置并退出，支持 --output-format json", "Show local runtime settings offline and exit (supports --output-format json)")
	option("--list-models", "列出已配置和缓存的模型并退出，支持 --json", "List configured and cached models and exit (supports --json)")
	option("--probe", "与 --list-models 一起测试模型可用性（缓存 24 小时，可能产生费用）", "Test availability with --list-models (24h cache; charges may apply)")
	option("--vision", "与 --list-models --probe 一起用随机图片测试视觉能力（独立缓存 24 小时，可能产生费用）", "Test a random image with --list-models --probe (separate 24h cache; charges may apply)")
	option("--fallback-model <MODEL,...>", "为 -p 指定按顺序尝试的备用模型，以逗号分隔", "Try comma-separated fallback models in order for -p")
	option("-C, --cd <WORKDIR>", "设置工作目录 [aliases: --workdir]", "Set the workspace directory [aliases: --workdir]")
	option("--output-format <text|json|stream-json>", "设置非交互输出格式", "Set the headless output format")
	option("--json", "非交互模式下等同于 --output-format stream-json", "Alias for --output-format stream-json in headless mode")
	option("-h, --help", "显示帮助", "Show this help")
	option("-V, --version", "显示版本和平台 [aliases: -v]", "Print version and platform [aliases: -v]")

	fmt.Fprintln(w, text("\n交互命令：", "\nInteractive commands:"))
	fmt.Fprintln(w, text("  /permissions once [cancel]  强制审批下一条命令；按 5 仅本次无沙箱执行（如可用）", "  /permissions once [cancel]  Review the next command; press 5 to run unsandboxed once when available"))
	fmt.Fprintln(w, `  /help /connect /models /effort /thinking /permissions /trust /language /mode
  /new /sessions /resume /theme /density /compact /diff /cd /tasks /skills /clear /status /exit
  /hooks /agents /mcps (/mcp) /swarm /plugins /workflow /memory /remember /forget
  /undo /redo /fork /pin /unpin /export /worktrees /update
  /btw /rename /handoff /timeline /context /usage /add-dir /boost /review
  /models [refresh | default [<profile>/<model> | <model>] | <profile>/<model> | <model>]`)
	fmt.Fprintln(w, text(
		"      跨配置选择缓存的模型，刷新模型缓存（model-cache.json），切换并记住上次模型，或显式设置默认配置。",
		"      Pick cached models across profiles, refresh the model cache (model-cache.json), remember the last selection, or set a default profile."))
}

func resolveWorkspace(workdir string) (string, error) {
	raw := strings.TrimSpace(workdir)
	if raw == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
		raw = wd
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("resolve workspace %q: %w", raw, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("workspace %q: %w", raw, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace %q is not a directory", raw)
	}
	return abs, nil
}

func resolveInitialSession(st *store.Store, workspace, modelName, resumeID string, continueLast bool) (*store.SessionMeta, bool, error) {
	if trimmed := strings.TrimSpace(resumeID); trimmed != "" {
		meta, err := st.Get(trimmed)
		if err != nil {
			return nil, false, fmt.Errorf("resume session %q: %w", resumeID, err)
		}
		return meta, true, nil
	}
	if continueLast {
		list, err := st.List()
		if err != nil {
			return nil, false, fmt.Errorf("list sessions: %w", err)
		}
		cleanWS := filepath.Clean(workspace)
		for _, item := range list {
			if strings.TrimSpace(item.WorkDir) != "" && filepath.Clean(item.WorkDir) == cleanWS {
				meta := item
				return &meta, true, nil
			}
		}
	}
	meta, err := st.Create(workspace, modelName, "")
	if err != nil {
		return nil, false, fmt.Errorf("create session: %w", err)
	}
	return meta, false, nil
}

func cachedVisionFallback(profile config.Profile, primary string, fallback []string) string {
	if len(fallback) == 0 {
		return ""
	}
	cache := readProbes(probePath(true))
	scope := profile.ModelScope()
	for id, result := range cache {
		if scope == "" || result.Scope != scope {
			delete(cache, id)
		}
	}
	if cachedVisionStatus(cache, profile, primary) != "mismatch" {
		return ""
	}
	for _, id := range fallback {
		id = strings.TrimSpace(id)
		if cachedVisionStatus(cache, profile, id) == "ok" {
			return id
		}
	}
	return ""
}

func (a *app) runHeadless(prompt string) int {
	startedAt := time.Now()
	outFmt := strings.ToLower(strings.TrimSpace(a.opts.OutputFormat))
	if a.opts.JSONOutput {
		outFmt = "stream-json"
	}
	isJSON := outFmt == "json" || outFmt == "stream-json"
	emitJSON := func(v map[string]any) {
		v["ts_ms"] = time.Now().UnixMilli()
		if a.engine != nil && strings.TrimSpace(a.engine.SessionID) != "" {
			v["session"] = a.engine.SessionID
		}
		if raw, err := json.Marshal(v); err == nil {
			_, _ = a.stdout.Write(append(raw, '\n'))
		}
	}
	logging.Info("headless_start", "workspace", a.workspace, "model", a.profile.Model, "format", outFmt)
	if sessionID := strings.TrimSpace(a.engine.SessionID); sessionID != "" {
		releaseLock, err := sharing.AcquireHostLock(sessionID)
		if err != nil {
			fmt.Fprintf(a.stderr, "error: session %s: %v\n", sessionID, err)
			return 1
		}
		defer func() { _ = releaseLock() }()

		if a.engine.CurrentClient() == nil {
			fmt.Fprintln(a.stderr, i18n.T(a.lang, "no_model_hint"))
			return 1
		}

		msgs, recovered, rev, err := a.store.RecoverWALWithRevision(sessionID)
		if err != nil {
			fmt.Fprintf(a.stderr, "error: load session %q: %v\n", sessionID, err)
			return 1
		}
		if len(recovered) > 0 {
			fmt.Fprintf(a.stderr, "Recovered %d interrupted tool WAL record(s) into session %s.\n", len(recovered), sessionID)
		}
		a.engine.Messages = msgs
		a.engine.StoreRevision = rev
		a.engine.ReadOnlyHistory = false
	} else if a.engine.CurrentClient() == nil {
		fmt.Fprintln(a.stderr, i18n.T(a.lang, "no_model_hint"))
		return 1
	}

	if a.hooks != nil {
		_, _ = a.hooks.RunLifecycle(context.Background(), hooks.EventSessionStart, map[string]any{
			"session_id": a.engine.SessionID,
			"mode":       "headless",
		}, a.workspace, false)
	}

	if notice := a.untrustedProjectNotice(); notice != "" {
		fmt.Fprintln(a.stderr, "warning: "+notice)
	}

	a.engine.Approve = func(context.Context, string, permissions.Capability, json.RawMessage) (agent.ApprovalChoice, error) {
		return agent.ApproveDeny, nil
	}
	a.engine.AskQuestion = func(context.Context, tools.QuestionRequest) (tools.QuestionResponse, error) {
		return tools.QuestionResponse{Canceled: true}, nil
	}

	stderrTerm := ui.NewTerminal(nil, a.stderr, ^uintptr(0), ^uintptr(0))
	sp := ui.NewDiagnostics(stderrTerm, a.lang, a.showThinkingEnabled())

	wroteText := false
	endsWithNewline := true
	beforeUsage := a.engine.SnapshotUsage()
	if a.engine.Perms != nil && a.engine.Registry != nil {
		if d, _ := a.engine.Perms.Evaluate(permissions.CapShell); d != permissions.Allow {
			a.engine.Registry = a.engine.Registry.CloneWithout("shell", "background_run")
		}
	}
	toolStartTimes := make(map[string]time.Time)
	toolCounts := map[agent.ToolStatus]int{
		agent.ToolSucceeded: 0, agent.ToolFailed: 0, agent.ToolBlocked: 0, agent.ToolUnknown: 0,
	}
	if outFmt == "stream-json" {
		emitJSON(map[string]any{
			"type":      "session.started",
			"model":     a.engine.CurrentModel(),
			"workspace": a.workspace,
		})
	}
	hooks := agent.Hooks{
		OnThinkingDelta: func(delta string) {
			if outFmt == "stream-json" {
				if delta != "" {
					emitJSON(map[string]any{"type": "thinking", "text": delta})
				}
				return
			}
			if !isJSON {
				sp.OnThinkingDelta(delta)
			}
		},
		OnThinkingDone: func(totalChars int, elapsed time.Duration) {
			if outFmt == "stream-json" {
				emitJSON(map[string]any{"type": "thinking_done", "elapsed_ms": elapsed.Milliseconds(), "chars": totalChars})
				return
			}
			if !isJSON {
				sp.OnThinkingDone(totalChars, elapsed)
			}
		},
		OnTextDelta: func(delta string) {
			if delta == "" {
				return
			}
			if outFmt == "stream-json" {
				emitJSON(map[string]any{"type": "delta", "text": delta})
				wroteText = true
				return
			}
			if isJSON {
				wroteText = true
				return
			}
			_, _ = io.WriteString(a.stdout, delta)
			wroteText = true
			endsWithNewline = strings.HasSuffix(delta, "\n")
		},
		OnToolStart: func(name string, args json.RawMessage) {
			if !isJSON {
				sp.OnToolStart(name, a.toolDisplay(string(args)))
			}
		},
		OnToolEnd: func(name, output string, err error) {
			if !isJSON {
				sp.OnToolEnd(name, a.toolDisplay(output), a.toolDisplayError(err))
			}
		},
		OnToolCall: func(call agent.ToolCallEvent) {
			if outFmt != "stream-json" {
				return
			}
			toolStartTimes[call.CallID] = time.Now()
			var parsed any
			if display := a.toolDisplay(string(call.Args)); display == "[redacted]" {
				parsed = map[string]string{"detail": display}
			} else {
				_ = json.Unmarshal(call.Args, &parsed)
			}
			emitJSON(map[string]any{"type": "tool_call", "call_id": call.CallID, "name": call.Name, "args": parsed})
		},
		OnToolResult: func(result agent.ToolOutcome) {
			toolCounts[result.Status]++
			if outFmt != "stream-json" {
				return
			}
			var elapsedMS int64
			if start, ok := toolStartTimes[result.CallID]; ok {
				elapsedMS = time.Since(start).Milliseconds()
				delete(toolStartTimes, result.CallID)
			}
			ev := map[string]any{
				"type":       "tool_result",
				"call_id":    result.CallID,
				"name":       result.Name,
				"status":     result.Status,
				"ok":         result.Status == agent.ToolSucceeded,
				"elapsed_ms": elapsedMS,
				"output":     agent.TrimHeadTail(a.toolDisplay(result.Output), 4096),
			}
			if result.Err != nil {
				ev["error"] = a.toolDisplay(result.Err.Error())
			}
			emitJSON(ev)
		},
		OnUsage: func(u model.Usage) {

			if outFmt == "stream-json" {
				emitJSON(map[string]any{"type": "usage", "usage": u})
				return
			}
			if !isJSON {
				if u.PromptTokens > 0 || u.CompletionTokens > 0 || u.TotalTokens > 0 {
					_, _ = io.WriteString(a.stderr, "\n")
				}
				sp.OnUsage(u)
			}
		},
	}

	runCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fallback := a.profile.Fallback
	if a.opts.Fallback != nil {
		fallback = a.opts.Fallback
	}
	primary := a.engine.CurrentModel()
	if a.engine.VisionModel == "" {
		a.engine.VisionModel = cachedVisionFallback(a.profile, primary, fallback)
	}
	client := a.engine.CurrentClient()
	client.ConfigureFallback(primary, fallback, func(from, to string) {
		a.engine.SetModel(to)
		fmt.Fprintf(a.stderr, "Fallback: %s -> %s (session %s)\n", from, to, a.engine.SessionID)
	}, func() { suggestAlternative(a.stderr, a.profile, fallback) })
	res, err := a.engine.RunTurn(runCtx, prompt, hooks)
	turnUsage := a.engine.SnapshotUsage()
	turnUsage.PromptTokens -= beforeUsage.PromptTokens
	turnUsage.CachedTokens -= beforeUsage.CachedTokens
	turnUsage.CompletionTokens -= beforeUsage.CompletionTokens
	turnUsage.ReasoningTokens -= beforeUsage.ReasoningTokens
	turnUsage.TotalTokens -= beforeUsage.TotalTokens
	a.persistSessionUsage()
	elapsedMS := time.Since(startedAt).Milliseconds()
	if err != nil {
		if !isJSON {
			sp.Clear()
		}
		logging.Error("headless_failed", "session", a.engine.SessionID, "elapsed_ms", elapsedMS, "error", err.Error())
		if isJSON {
			emitJSON(map[string]any{
				"type":       "error",
				"ok":         false,
				"model":      a.engine.CurrentModel(),
				"elapsed_ms": elapsedMS,
				"usage":      turnUsage,
				"tools":      toolCounts,
				"message":    err.Error(),
			})
			return 1
		}
		var quotaErr *model.QuotaError
		if errors.As(err, &quotaErr) {
			fmt.Fprintln(a.stderr, quotaErr.Error())
			return 1
		}
		fmt.Fprintln(a.stderr, err.Error())
		return 1
	}
	if res == nil {
		res = &agent.TurnResult{Verification: "UNVERIFIED"}
	}
	logging.Info("headless_finished", "session", a.engine.SessionID, "elapsed_ms", elapsedMS, "tokens", turnUsage.TotalTokens, "stop_reason", res.StopReason)
	if isJSON {
		result := map[string]any{
			"type":         "result",
			"ok":           res.StopReason == "",
			"verification": res.Verification,
			"model":        a.engine.CurrentModel(),
			"elapsed_ms":   elapsedMS,
			"usage":        turnUsage,
			"tools":        toolCounts,
			"text":         res.Response,
		}
		if res.StopReason != "" {
			result["stop_reason"] = res.StopReason
		}
		emitJSON(result)
	} else {
		if !wroteText && strings.TrimSpace(res.Response) != "" {
			_, _ = io.WriteString(a.stdout, res.Response)
			wroteText = true
			endsWithNewline = strings.HasSuffix(res.Response, "\n")
		}
		if wroteText && !endsWithNewline {
			fmt.Fprintln(a.stdout)
		}
	}
	if res.StopReason != "" {
		fmt.Fprintf(a.stderr, "[lyonex] %s: incomplete; resume with lyonex -s %s -p \"continue\"\n", res.StopReason, a.engine.SessionID)
		return 1
	}
	if a.opts.StrictVerify && res.Verification != "PASS" {
		return 1
	}
	return 0
}

func (a *app) defaultAskQuestion(_ context.Context, req tools.QuestionRequest) (tools.QuestionResponse, error) {
	return a.term.AskQuestion(req, a.lang)
}

func (a *app) runInteractive() int {
	a.engine.Approve = a.approveTool
	a.engine.AskQuestion = a.defaultAskQuestion

	signals := &turnSignalState{}
	a.signals = signals

	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	stopSignals := make(chan struct{})
	var signalWG sync.WaitGroup
	signalWG.Add(1)
	go func() {
		defer signalWG.Done()
		for {
			select {
			case sig := <-sigCh:
				if sig == syscall.SIGTERM {
					signals.terminate()
				} else {
					signals.cancelActive()
				}
			case <-stopSignals:
				return
			}
		}
	}()
	defer func() {
		signal.Stop(sigCh)
		close(stopSignals)
		signalWG.Wait()
	}()

	// Background model-cache refreshes live no longer than the session: cancel
	// them first and wait so Run never returns with a worker still running.
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	a.bgCtx = sessionCtx
	updateCtx, updateCancel := context.WithCancel(context.Background())
	a.updateCtx = updateCtx
	a.updateCancel = updateCancel
	defer func() {
		a.leaveSessionSharing()
		if signals.isTerminated() {
			updateCancel()
		}
		a.updateWG.Wait()
		a.flushNotices()
		sessionCancel()
		a.bgWG.Wait()
	}()

	link, msgs, recovered, rev, err := a.electSessionHost(a.engine.SessionID)
	if err != nil {
		fmt.Fprintf(a.stderr, "error: session %s: %v\n", a.engine.SessionID, err)
		return 1
	}
	a.engine.Messages = msgs
	a.engine.StoreRevision = rev
	a.engine.ReadOnlyHistory = link.Mode == sharing.ModeClient
	if len(recovered) > 0 {
		fmt.Fprintf(a.stderr, "Recovered %d interrupted tool WAL record(s) into session %s.\n", len(recovered), a.engine.SessionID)
	}
	if a.hooks != nil {
		_, _ = a.hooks.RunLifecycle(sessionCtx, hooks.EventSessionStart, map[string]any{
			"session_id": a.engine.SessionID,
			"mode":       "interactive",
		}, a.workspace, false)
	}

	fmt.Fprint(a.stdout, ui.RenderBanner(a.bannerInfo(), a.term.Color()))
	if a.docked && a.opts.Inline {
		fmt.Fprintln(a.stdout)
	}
	if notice := a.untrustedProjectNotice(); notice != "" {
		fmt.Fprintln(a.stdout, "Notice: "+notice)
	}
	if len(a.engine.Messages) > 0 {
		renderSessionReplay(a.stdout, a.lang, a.engine.Messages, a.term.Color())
	}
	a.applyShareLink(link, false)
	a.refreshStaleModelsAtStartup()

	a.fgLoopActive.Store(true)
	defer a.fgLoopActive.Store(false)

	draft := ""
	for {
		a.drainForegroundEvents()
		for a.shareClient != nil && a.shareRender.turnActive {
			if signals.isTerminated() {
				return 0
			}
			select {
			case <-sessionCtx.Done():
				return 0
			case <-a.foregroundWake:
				a.drainForegroundEvents()
			case <-time.After(150 * time.Millisecond):
				a.drainForegroundEvents()
			}
		}
		if signals.isTerminated() {
			return 0
		}
		promptCtx, promptCancel := context.WithCancel(sessionCtx)
		promptDone := make(chan struct{})
		go func() {
			select {
			case <-promptDone:
			case <-sessionCtx.Done():
				promptCancel()
			case <-a.foregroundWake:
				promptCancel()
			}
		}()
		label := "lyonex> "
		if a.term.FullScreen() {
			label = "› "
			a.term.SetStatus(a.dockStatus())
		}
		line, canceled, eof, err := a.term.ReadPromptDraft(promptCtx, label, draft, a.slashCommands(), a.history, a.lang)
		close(promptDone)
		promptErr := promptCtx.Err()
		promptCancel()
		if err != nil && errors.Is(err, context.Canceled) && promptErr != nil {
			draft = line
			a.drainForegroundEvents()
			continue
		}
		draft = ""
		if err != nil {
			fmt.Fprintln(a.stderr, err.Error())
			return 1
		}
		if eof {
			return 0
		}
		if canceled {
			continue
		}
		if line == "" {
			continue
		}
		a.history = append(a.history, line)

		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "/") {
			if a.handleSlashCommand(trimmed) {
				return 0
			}
			a.flushNotices()
			if signals.isTerminated() {
				return 0
			}
			continue
		}

		a.runAgentTurn(line)
		a.flushNotices()
	}
}

func (a *app) runAgentTurnDirect(userPrompt string) {
	a.executeTurnOnForeground(context.Background(), sharing.TurnRequest{Actor: "host", Prompt: userPrompt, Local: true})
}

func (a *app) localApproval(ctx context.Context, toolName string, cap permissions.Capability, args json.RawMessage) (int, error) {
	detail := a.approvalPreview(args)
	eligible := agent.CanApproveUnsandboxed(ctx)
	if eligible && detail != "[redacted]" {
		// Match the tool's decoder and show control characters and the entire command locally.
		var input struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(args, &input) == nil {
			detail = a.toolDisplay(fmt.Sprintf("%q", input.Command))
		}
	}
	return a.term.SelectLocalApproval(ctx, toolName, cap, detail, a.lang, eligible)
}

func (a *app) approveTool(ctx context.Context, toolName string, cap permissions.Capability, args json.RawMessage) (agent.ApprovalChoice, error) {
	choice, err := a.localApproval(ctx, toolName, cap, args)
	if err != nil {
		return agent.ApproveDeny, err
	}
	switch choice {
	case 0:
		return agent.ApproveOnce, nil
	case 1:
		return agent.ApproveSession, nil
	case 5:
		return agent.ApproveUnsandboxedOnce, nil
	default:
		return agent.ApproveDeny, nil
	}
}

func argumentPreview(raw json.RawMessage) string {
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err == nil {
		for _, key := range []string{"command", "path", "url", "query", "pattern", "question", "action", "task_id", "content", "target"} {
			v, ok := parsed[key]
			if !ok || v == nil {
				continue
			}
			if s := collapsePreview(fmt.Sprint(v)); s != "" {
				return s
			}
		}
	}
	s := collapsePreview(string(raw))
	if s == "{}" {
		return ""
	}
	return s
}

func collapsePreview(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	const maxRunes = 160
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "…"
}

func (a *app) bannerInfo() ui.BannerInfo {
	mcpCount := 0
	if a.mcp != nil {
		for _, status := range a.mcp.ServerStatuses() {
			if status.Connected {
				mcpCount++
			}
		}
	}
	modelName := ""
	if a.engine != nil {
		modelName = a.engine.CurrentModel()
	}
	cols, _ := a.term.Size()
	density, theme := a.term.Display()
	return ui.BannerInfo{Width: cols, Density: density, Theme: theme,
		Version:    Version,
		Provider:   a.profile.Provider,
		Model:      modelName,
		API:        a.profile.API,
		Workspace:  a.workspace,
		Mode:       a.opts.displayMode(a.perms),
		Sandbox:    string(a.perms.EffectiveSandbox()),
		Docked:     a.docked,
		Tools:      a.bannerTools(),
		Lang:       a.lang,
		MCPCount:   mcpCount,
		SkillCount: len(a.skills),
		Configured: a.engine != nil && a.engine.CurrentClient() != nil,
	}
}
