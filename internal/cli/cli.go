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

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/agents"
	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/hooks"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/logging"
	"github.com/king-ly01/lyon-business/internal/mcp"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/sharing"
	"github.com/king-ly01/lyon-business/internal/skills"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/telemetry"
	"github.com/king-ly01/lyon-business/internal/tools"
	"github.com/king-ly01/lyon-business/internal/ui"
)

const Version = "0.22.0"

var newModelClient = model.NewClient

type cliOptions struct {
	Detach, DetachedTurn, ListRuns bool
	FollowRun, CancelRun           string
	workerArgs                     []string
	Inline                         bool
	Sandbox                        string
	SandboxSet                     bool
	Version                        bool
	Help                           bool
	Prompt                         string
	PromptSet                      bool
	PromptStdin                    bool
	StrictVerify                   bool
	Plan                           bool
	AcceptEdits                    bool
	AllowRead                      bool
	AllowWrite                     bool
	AllowShell                     bool
	AllowWeb                       bool
	AllowMCP                       bool
	Auto                           bool
	Model                          string
	Profile                        string
	BaseURL                        string
	API                            string
	APISet                         bool
	APIVersion                     string
	AWSRegion                      string
	Effort                         string
	Resume                         string
	Continue                       bool
	ShowThinking                   bool
	Workdir                        string
	OutputFormat                   string
	JSONOutput                     bool
	MaxSteps                       int
	CompactBytes                   int
	MaxToolCalls                   int
	RuntimeInfo                    bool
	Doctor                         bool
	Install                        bool
	InstallDir                     string
	ListModels                     bool
	Probe                          bool
	Vision                         bool
	Quality                        string
	Verify                         string
	VisionModel                    string
	ReviewModel                    string
	Fallback                       []string
	MaxReadCalls                   *int
}

type app struct {
	board             *agentBoard // protected by activeTurnMu
	clipboard         func(string) string
	opts              cliOptions
	term              *ui.Terminal
	docked            bool
	screenCols        int
	screenRows        int
	stdout            io.Writer
	stderr            io.Writer
	lang              string
	workspace         string
	store             *store.Store
	perms             *permissions.Manager
	engine            *agent.Engine
	registry          *tools.Registry
	tasks             *tools.TaskManager
	mcp               *mcp.Manager
	profile           config.Profile
	client            *model.Client
	skills            []skills.Skill
	nextDraft         string
	hooks             *hooks.Manager
	agents            []agents.AgentDef
	activeAgent       string
	preAgentEffort    string
	hasPreAgentEffort bool
	boostActive       bool
	preBoostEffort    string
	preBoostMaxSteps  int
	undoStack         []undoRecord
	redoStack         []undoRecord
	history           []string
	signals           *turnSignalState
	bgCtx             context.Context
	bgWG              sync.WaitGroup
	bgMu              sync.Mutex
	bgInFlight        map[string]struct{}
	updateWG          sync.WaitGroup
	updateCtx         context.Context
	updateCancel      context.CancelFunc
	noticeMu          sync.Mutex
	pendingNotices    []string
	foregroundWake    chan struct{}
	showThinking      atomic.Bool
	verboseTools      atomic.Bool
	fgLoopActive      atomic.Bool
	// keysMu hands the terminal's input to one owner at a time while a turn
	// runs: the busy-command reader yields it between keys, and an approval,
	// a question or the dispatched command holds it for as long as it reads.
	keysMu         sync.Mutex
	mcpFingerprint string
	mcpLoaded      bool
	// shareHost is the sharing host of the session in the foreground, read and
	// replaced under shareHostMu: a turn parked into the background keeps asking
	// it for approvals and answers from its own goroutine while /new, /resume and
	// /fork install the next session's. Every access goes through
	// currentShareHost, setShareHost or closeShareHost.
	shareHostMu        sync.Mutex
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
	// activePark is closed by parkActiveTurnForSwitch so the goroutine a
	// foreground turn blocks can return to the interactive loop at once.
	activePark chan struct{}
	// activeDetach, guarded by activeTurnMu, cuts the active turn's context
	// from the context that dispatched it. parkActiveTurnForSwitch calls it
	// before the switch goes on: the turn then goes on running in the
	// background whatever happens to its dispatcher, the sharing host of the
	// session left behind included.
	activeDetach   func()
	activeTurnSkip atomic.Uint64
	// pendingModel, guarded by activeTurnMu, is a model selected while the
	// foreground turn was running; it reaches the engine when that turn ends.
	pendingModel *pendingModel
	bgTurnsMu    sync.Mutex
	// bgTurns holds every turn parked by a busy /new, /resume or /fork until
	// it has ended after its last store write. Entries are keyed by a
	// monotonic ID, never by session: one session can be parked twice before
	// its first turn ends (a fork of a fork), and the second entry must not
	// overwrite the first nor be deleted by the first turn's cleanup.
	bgTurns map[uint64]parkedTurn
	// nextBgTurnID, guarded by bgTurnsMu, numbers each parked turn.
	nextBgTurnID uint64
	// cacheWarned is only touched on the foreground goroutine.
	cacheWarned bool
}

// pendingModel is a selection made during a turn: the client only when the
// profile changed, plus the model name.
type pendingModel struct {
	client *model.Client
	model  string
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
	a.activeDetach = nil
	a.activePark = make(chan struct{})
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
		a.activeDetach = nil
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

// isTurnSuppressed reports whether the turn with this identity was parked or
// cancelled for a session switch. Sequence numbers only grow, so every turn at
// or below the last parked one has lost the foreground, even when a later
// turn was parked after it.
func (a *app) isTurnSuppressed(seq uint64) bool {
	if a == nil || seq == 0 {
		return false
	}
	return seq <= a.activeTurnSkip.Load()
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
	detach := a.activeDetach
	if done == nil {
		a.activeTurnMu.Unlock()
		return false
	}
	a.activeTurnSkip.Store(seq)
	if a.board != nil {
		a.board.draw(a.term, true)
	}
	a.activeTurnDone = nil
	a.activeTurnCancel = nil
	a.activeDetach = nil
	// First, under the lock and before the switch does anything else: the
	// caller closes the sharing host that dispatched the turn right after
	// this returns, and the turn must not hear of it.
	if detach != nil {
		detach()
	}
	if a.activePark != nil {
		close(a.activePark)
		a.activePark = nil
	}
	a.activeTurnMu.Unlock()

	oldEng := a.engine
	oldSID := ""
	if oldEng != nil {
		oldSID = oldEng.SessionID
		fresh := &agent.Engine{
			Scheduler:        oldEng.DelegateScheduler(),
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
		fresh.CompactBytesOverride = oldEng.CompactBytesOverride
		fresh.MaxToolCallsOverride = oldEng.MaxToolCallsOverride
		fresh.MaxReadCalls = oldEng.MaxReadCalls
		fresh.PlanOnly = oldEng.PlanOnly
		// The foreground engine gets a clone, never the parked engine's own
		// client: a /language on the foreground writes c.Lang while the
		// parked turn is still streaming through the original.
		if old := oldEng.CurrentClient(); old != nil {
			fresh.Client = old.CloneWithMaxRetries(old.MaxRetries)
		}
		a.engine = fresh
		// A model chosen during the parked turn belongs to the session that
		// replaces it, never to the engine still finishing in the background.
		a.applyPendingModel()
	}
	if oldSID != "" && cancel != nil {
		a.bgTurnsMu.Lock()
		a.nextBgTurnID++
		id := a.nextBgTurnID
		if a.bgTurns == nil {
			a.bgTurns = make(map[uint64]parkedTurn)
		}
		a.bgTurns[id] = parkedTurn{sid: oldSID, cancel: cancel, done: done}
		a.bgTurnsMu.Unlock()
		go func(id uint64, sid string, ch <-chan struct{}) {
			<-ch
			a.bgTurnsMu.Lock()
			delete(a.bgTurns, id)
			a.bgTurnsMu.Unlock()
			a.enqueueNotice(fmt.Sprintf("后台会话已结束 · /resume %s", sid))
		}(id, oldSID, done)
	}
	return true
}

// parkedTurn is a turn parked by a busy /new, /resume or /fork: cancel stops
// it, and done is closed once it has ended after its last store write.
type parkedTurn struct {
	sid    string
	cancel context.CancelFunc
	done   <-chan struct{}
}

// cancelBackgroundTurns cancels every parked background turn. Their entries
// stay in bgTurns until each turn has ended: parkActiveTurnForSwitch removes
// an entry once the turn's done channel closes, after its last store write, so
// an empty map means no parked turn is still writing.
func (a *app) cancelBackgroundTurns() {
	if a == nil {
		return
	}
	a.bgTurnsMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(a.bgTurns))
	for _, turn := range a.bgTurns {
		cancels = append(cancels, turn.cancel)
	}
	a.bgTurnsMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

// backgroundTurnExitWait bounds the exit barrier: a parked turn that answers
// its cancellation is waited for to its last write; one stuck in a tool that
// ignores its context does not hold the exit forever.
const backgroundTurnExitWait = 10 * time.Second

// waitForBackgroundTurns blocks until every turn parked at the time of the
// call has ended, each after its last store write, or until the wait runs out.
// It reports whether all of them had ended by then.
func (a *app) waitForBackgroundTurns(wait time.Duration) bool {
	if a == nil {
		return true
	}
	a.bgTurnsMu.Lock()
	parked := make([]<-chan struct{}, 0, len(a.bgTurns))
	for _, turn := range a.bgTurns {
		parked = append(parked, turn.done)
	}
	a.bgTurnsMu.Unlock()
	deadline := time.Now().Add(wait)
	for _, done := range parked {
		select {
		case <-done:
		case <-time.After(time.Until(deadline)):
			return false
		}
	}
	return true
}

// settleBackgroundTurns is the exit barrier. A turn parked by a busy /new,
// /resume or /fork runs on a context of its own, so the session's cancellation
// never reaches it: on exit every parked turn is cancelled and waited for, and
// Run returns only once each has written its last message, a cancelled turn's
// marker included, instead of the process exiting over a write still pending.
func (a *app) settleBackgroundTurns() bool {
	return a.settleBackgroundTurnsWith(backgroundTurnExitWait)
}

func (a *app) settleBackgroundTurnsWith(wait time.Duration) bool {
	a.cancelBackgroundTurns()
	return a.waitForBackgroundTurns(wait)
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
		if a.board != nil {
			a.board.draw(a.term, true)
		}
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
func Run(args []string, term *ui.Terminal, stdout, stderr io.Writer) (exit int) {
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
	if opts.DetachedTurn {
		lock, err := adoptDetachedLock()
		if err != nil {
			ui.PrintError(stderr, err.Error())
			return 1
		}
		defer lock.Close()
		defer func() {
			if _, err := fmt.Fprintf(stdout, "{\"type\":\"run_end\",\"ok\":%t}\n", exit == 0); err != nil || flushRun(stdout) != nil {
				exit = 1
			}
		}()
	}
	if opts.PromptStdin {
		data, err := io.ReadAll(io.LimitReader(os.Stdin, 4<<20+1))
		if err != nil || len(data) > 4<<20 || !utf8.Valid(data) || strings.TrimSpace(string(data)) == "" {
			ui.PrintError(stderr, "--prompt-stdin requires a nonempty UTF-8 message up to 4 MiB")
			return 2
		}
		opts.Prompt = string(data)
	}
	if opts.ListRuns || opts.FollowRun != "" || opts.CancelRun != "" {
		if err := runControl(opts, stdout); err != nil {
			ui.PrintError(stderr, err.Error())
			return 1
		}
		return 0
	}
	workspace, err := resolveWorkspace(opts.Workdir)
	if err != nil && !opts.Doctor {
		fmt.Fprintf(ui.ErrorWriter(stderr), "error: %v\n", err)
		return 1
	}

	perms, err := permissions.NewManager(workspace, permissions.CLIOverrides{
		AcceptEdits: opts.AcceptEdits,
		Detached:    opts.DetachedTurn,
		Plan:        opts.Plan,
		Sandbox:     sandbox.Mode(opts.Sandbox),
		AllowRead:   opts.AllowRead,
		AllowWrite:  opts.AllowWrite || opts.Auto,
		AllowShell:  opts.AllowShell || opts.Auto,
		AllowWeb:    opts.AllowWeb || opts.Auto,
		AllowMCP:    opts.AllowMCP || opts.Auto,
	})
	if err != nil {
		if opts.Doctor {
			return printRuntimeInfo(opts, workspace, nil, stdout, stderr)
		}
		ui.PrintError(stderr, "error: initialize permissions: "+err.Error())
		return 1
	}

	if opts.Detach || opts.DetachedTurn {
		if perms.EffectiveSandbox() == sandbox.ModeOff || perms.GlobalAutoApprove() {
			ui.PrintError(stderr, "detached runs require sandbox and local approvals")
			return 2
		}
		if opts.Detach {
			if err := runControl(opts, stdout); err != nil {
				ui.PrintError(stderr, err.Error())
				return 1
			}
			return 0
		}
	}
	if opts.Profile != "" || (opts.Model != "" && opts.BaseURL == "") {
		if err := selectModel(&opts); err != nil {
			if opts.Doctor {
				return printRuntimeInfo(opts, workspace, perms, stdout, stderr)
			}
			ui.PrintError(stderr, err.Error())
			return 1
		}
	}
	if opts.RuntimeInfo || opts.Doctor {
		return printRuntimeInfo(opts, workspace, perms, stdout, stderr)
	}

	if !opts.DetachedTurn {
		telemetry.SpawnDailyPing(Version)
	}
	lang := config.StartupLanguage()
	profile, apiKey, configured, err := config.ResolveConnectionWithRegion(opts.Profile, opts.BaseURL, opts.Model, opts.API, opts.AWSRegion)
	if err != nil {
		ui.PrintError(stderr, err.Error())
		return 1
	}
	if !configured && strings.TrimSpace(profile.BaseURL) != "" && strings.TrimSpace(profile.Model) != "" {
		ui.PrintError(stderr, errModelCredential.Error())
		return 1
	}
	var client *model.Client
	if configured {
		tuning, err := opts.tuning(profile)
		if err != nil {
			ui.PrintError(stderr, err.Error())
			return 1
		}
		if client, err = buildModelClient(profile, apiKey, lang, tuning); err != nil {
			ui.PrintError(stderr, err.Error())
			return 1
		}
	}

	st, err := store.Open()
	if err != nil {
		ui.PrintError(stderr, "error: open session store: "+err.Error())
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
		fmt.Fprintf(ui.ErrorWriter(stderr), "error: %v\n", err)
		return 1
	}
	interactiveTTY := !opts.PromptSet && term.FullScreen()
	printSession := func(id string) {
		fmt.Fprintf(stderr, "Session ID: %s · Resume: lyon-business --resume %s -p \"continue\"\n", id, id)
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
	initialEffort := opts.Effort
	if initialEffort == "" {
		initialEffort = profile.EffectiveEffort(modelName)
	}
	engine := &agent.Engine{
		Scheduler:       agent.NewScheduler(schedule),
		Client:          client,
		MaxStepOverride: opts.MaxSteps, MaxToolCallsOverride: opts.MaxToolCalls, MaxReadCalls: opts.MaxReadCalls, PlanOnly: opts.Plan,
		CompactBytesOverride: opts.CompactBytes,
		HooksManager:         hooksMgr,
		Agents:               loadedAgents,
		Perms:                perms,
		Store:                st,
		SessionID:            meta.ID,
		StoreRevision:        meta.Revision,
		Model:                modelName,
		ReasoningEffort:      initialEffort,
		Quality:              opts.Quality,
		Verify:               opts.Verify,
		VisionModel:          opts.VisionModel,
		ReviewModel:          opts.ReviewModel,
		Workspace:            workspace,
		Lang:                 lang,
		Skills:               loadedSkills,
		Tasks:                tasks,
	}
	if err := engine.RecoverBackground(); err != nil {
		fmt.Fprintln(stderr, "background recovery unavailable:", err)
	}
	if meta != nil && meta.TotalUsage != nil {
		engine.TotalUsage = *meta.TotalUsage
	}

	a := &app{
		opts:            opts,
		term:            term,
		stdout:          ui.NewTranscriptWriter(term, stdout),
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
		} else if ui.PinnedDockEnabled() {
			defer term.EnterPrimaryDock()()
		}
	}
	return a.runInteractive()
}

func parseFlags(args []string, stdout, stderr io.Writer) (cliOptions, int, bool) {
	stderr = ui.ErrorWriter(stderr)
	opts := cliOptions{Inline: true}
	fs := flag.NewFlagSet("lyon-business", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}

	fs.BoolVar(&opts.Detach, "detach", false, "")
	fs.BoolVar(&opts.DetachedTurn, "detached-turn", false, "")
	fs.BoolVar(&opts.ListRuns, "list-runs", false, "")
	fs.StringVar(&opts.FollowRun, "follow-run", "", "")
	fs.StringVar(&opts.CancelRun, "cancel-run", "", "")
	fs.BoolVar(&opts.Version, "v", false, "print version")
	fs.BoolVar(&opts.Version, "V", false, "print version")
	fs.BoolVar(&opts.Version, "version", false, "print version")
	fs.BoolVar(&opts.Help, "h", false, "show help")
	fs.BoolVar(&opts.Help, "help", false, "show help")
	fs.StringVar(&opts.Prompt, "p", "", "run a single prompt headlessly")
	fs.BoolVar(&opts.PromptStdin, "prompt-stdin", false, "read a single UTF-8 prompt from stdin (max 4 MiB)")
	fs.StringVar(&opts.Prompt, "prompt", "", "run a single prompt headlessly")
	fs.StringVar(&opts.Sandbox, "sandbox", "", "filesystem sandbox policy")
	var execution string
	fs.StringVar(&execution, "mode", "auto", "execution mode: auto, plan, or accept-edits")
	fs.BoolVar(&opts.Plan, "plan", false, "start in read-only plan mode")
	fs.BoolVar(&opts.AllowRead, "allow-read", false, "allow read tools without asking")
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
	fs.StringVar(&opts.API, "api", "", "API protocol override (chat, responses, anthropic, gemini, azure, azure-responses, ollama, bedrock, or auto)")
	fs.StringVar(&opts.APIVersion, "api-version", "", "Azure API version override (YYYY-MM-DD with an optional -preview suffix)")
	fs.StringVar(&opts.AWSRegion, "aws-region", "", "AWS region for Bedrock (signing region; names the runtime root without a base URL). Also read from LYON_BUSINESS_AWS_REGION, AWS_REGION, AWS_DEFAULT_REGION")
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
	fs.IntVar(&opts.CompactBytes, "compact-bytes", 0, "auto-compact byte threshold (0 uses the default budget)")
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
	fs.BoolVar(&opts.Doctor, "doctor", false, "check workspace, sandbox, permissions, audit storage, model config and desktop environment, then exit (exit 1 on any FAIL)")
	fs.BoolVar(&opts.Install, "install", false, "copy this executable into the user bin directory, add it to PATH and exit (also: lyon-business install [--dir <path>])")
	fs.StringVar(&opts.InstallDir, "dir", "", "install directory for install (default: ~/.local/bin)")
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
	if parseErr == nil && fs.Arg(0) == "install" {
		opts.Install = true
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
		if f.Name == "api" {
			opts.APISet = true
		}
	})
	if opts.APISet {
		// The selector is trimmed and lowercased; a blank or unknown value
		// is refused here with fixed text, before anything reads a profile.
		opts.API = strings.ToLower(strings.TrimSpace(opts.API))
		if opts.API == "" {
			fmt.Fprintln(stderr, "--api requires a protocol label or auto")
			return opts, 2, true
		}
		if !model.ValidSelector(opts.API) {
			fmt.Fprintln(stderr, model.ErrUnknownAPI)
			return opts, 2, true
		}
	}
	if opts.APIVersion != "" && !model.ValidAPIVersion(opts.APIVersion) {
		fmt.Fprintln(stderr, "invalid --api-version: want a date YYYY-MM-DD with an optional -preview suffix")
		return opts, 2, true
	}
	if opts.AWSRegion != "" && !model.ValidAWSRegion(opts.AWSRegion) {
		fmt.Fprintln(stderr, "invalid --aws-region: want an AWS region such as us-east-1")
		return opts, 2, true
	}

	if opts.PromptStdin {
		if opts.PromptSet || opts.ListModels {
			fmt.Fprintln(stderr, "--prompt-stdin conflicts with --prompt and --list-models")
			return opts, 2, true
		}
		opts.PromptSet = true
	}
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
	if opts.ListRuns || opts.FollowRun != "" || opts.CancelRun != "" {
		alone := len(args) == 1 && (args[0] == "--list-runs" || strings.HasPrefix(args[0], "--follow-run=") || strings.HasPrefix(args[0], "--cancel-run=")) ||
			len(args) == 2 && (args[0] == "--follow-run" || args[0] == "--cancel-run")
		if !alone {
			fmt.Fprintln(stderr, "run commands must be used alone")
			return opts, 2, true
		}
	}
	if opts.Detach || opts.DetachedTurn {
		invalid := opts.Detach == opts.DetachedTurn || opts.Auto || opts.AcceptEdits || opts.Sandbox == "off" || opts.RuntimeInfo || opts.Doctor || opts.ListModels || opts.Help || opts.Version || !opts.PromptSet || opts.JSONOutput
		if opts.Detach {
			invalid = invalid || args[0] != "--detach" || !opts.PromptStdin && (strings.TrimSpace(opts.Prompt) == "" || len(opts.Prompt) > 4<<20 || !utf8.ValidString(opts.Prompt))
			opts.workerArgs = []string{"--detached-turn", "--output-format", "stream-json", "--prompt-stdin"}
		} else {
			invalid = invalid || args[0] != "--detached-turn" || !opts.PromptStdin || opts.OutputFormat != "stream-json"
		}
		if invalid {
			fmt.Fprintln(stderr, "detached execution requires a single prompt, local approvals and sandbox")
			return opts, 2, true
		}
	}
	invalidRun := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "follow-run", "cancel-run", "list-runs":
			invalidRun = !(opts.ListRuns || opts.FollowRun != "" || opts.CancelRun != "")
		case "output-format":
			invalidRun = invalidRun || opts.Detach
		case "detach", "detached-turn", "p", "prompt", "prompt-stdin":
		default:
			if opts.Detach {
				value := f.Value.String()
				switch f.Name {
				case "max-read-calls":
					value = strconv.Itoa(*opts.MaxReadCalls)
				case "fallback-model":
					value = strings.Join(opts.Fallback, ",")
				}
				opts.workerArgs = append(opts.workerArgs, "--"+f.Name+"="+value)
			}
		}
	})
	if invalidRun {
		fmt.Fprintln(stderr, "invalid run arguments")
		return opts, 2, true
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
		fmt.Fprintf(stdout, "Lyon Business %s (%s/%s)\n", Version, runtime.GOOS, runtime.GOARCH)
		return opts, 0, true
	}
	if opts.Install {
		exe, err := executablePath()
		if err != nil {
			fmt.Fprintf(stderr, "cannot locate the running executable: %v\n", err)
			return opts, 1, true
		}
		code, _ := installSelf(exe, opts.InstallDir, stdout, stderr)
		return opts, code, true
	}
	if opts.InstallDir != "" {
		fmt.Fprintln(stderr, "--dir requires install")
		return opts, 2, true
	}
	if opts.CompactBytes < 0 {
		fmt.Fprintln(stderr, "--compact-bytes must be non-negative")
		return opts, 2, true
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
	if opts.Doctor && (opts.ListModels || opts.PromptSet || opts.RuntimeInfo) {
		fmt.Fprintln(stderr, "--doctor cannot be combined with --list-models, --prompt or --runtime-info")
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
	chinese := strings.HasPrefix(config.StartupLanguage(), "zh")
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

	fmt.Fprintln(w, text("Lyon Business · Go 终端与编程助手", fmt.Sprintf("Lyon Business %s - AI coding agent CLI", Version)))
	fmt.Fprintln(w, "\nUsage: lyon-business [OPTIONS] [MODE]\n\nArguments:")
	fmt.Fprintf(w, "  [MODE]  %s [default: inline] [possible values: inline, alternate]\n", text("默认 inline 保留原生滚动条与滚轮缩放，传 alternate 进入备用全屏", "Default inline keeps native scrollbar and wheel zoom; pass alternate for full-screen"))
	fmt.Fprintln(w, "\nOptions:")
	option("-s, --session <SESSION>", "按 ID 或前缀恢复会话 [aliases: -r, --resume]", "Resume a session by ID or prefix [aliases: -r, --resume]")
	option("-c, --continue", "继续最近一次会话", "Continue the most recent session")
	option("-p, --prompt <PROMPT>", "以非交互方式执行一次提示并输出回复", "Run one prompt headlessly and print the response")
	option("--prompt-stdin", "从标准输入读取单轮 UTF-8 消息（最多 4 MiB）", "Read one UTF-8 prompt from stdin (max 4 MiB)")
	option("--base-url <BASE_URL>", "指定服务提供商的基础 URL", "Override the provider base URL")
	option("--profile <PROFILE>", "指定模型配置", "Select a saved model profile")
	option("-m, --model <MODEL>", "指定模型 ID", "Override the model ID")
	option("--vision-model <VISION_MODEL>", "指定当前端点的视觉模型", "Select a vision model on the current endpoint")
	option("--review-model <REVIEW_MODEL>", "指定当前端点的审查模型", "Select a review model on the current endpoint")
	option("--quality <fast|standard|thorough>", "设置质量级别（默认 standard）", "Set quality (default: standard)")
	option("--verify <auto|game|visual|e2e|code>", "选择验证方式（默认 auto）", "Select verification (default: auto)")
	option("--strict-verify", "仅用于 -p，验证结果不是 PASS 时以状态码 1 退出", "With -p, exit 1 unless the engine verdict is PASS")
	option("--api <chat|responses|anthropic|gemini|azure|azure-responses|ollama|bedrock|auto>", "指定 API 协议（auto 按端点和模型选择）", "Override the API protocol (auto reads the endpoint and model)")
	option("--api-version <YYYY-MM-DD[-preview]>", "指定 Azure API 版本（默认由协议决定）", "Override the Azure API version (the protocol default otherwise)")
	option("--aws-region <REGION>", "指定 Bedrock 的 AWS 区域（无 base URL 时据此推导运行时根地址）", "AWS region for Bedrock: the signing region, and the runtime root when no base URL is given")
	option("--allow-read", "允许读取工具，无需确认", "Allow read tools without asking")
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
	option("--compact-bytes <N>", "设置自动压缩的字节阈值（0 使用默认预算）", "Auto-compact above N bytes (0 uses the default budget)")
	option("--max-tool-calls <N>", "限制每轮工具调用次数（1..2000）", "Limit tool calls per turn (1..2000)")
	option("--max-read-calls <N>", "限制探索性读取次数（0 表示禁止，省略则使用默认限制）", "Limit exploration reads (0 blocks all; omit for the default limit)")
	option("--runtime-info", "离线显示本地运行设置并退出，支持 --output-format json", "Show local runtime settings offline and exit (supports --output-format json)")
	option("--doctor", "检查工作区、沙箱、权限、审计存储、模型配置和桌面环境后退出；任一项 FAIL 则退出码为 1，支持 --output-format json", "Check workspace, sandbox, permissions, audit storage, model config and desktop env, then exit (exit 1 on any FAIL; supports --output-format json)")
	option("install [--dir <PATH>]", "把当前可执行文件复制到用户 bin 目录（默认 ~/.local/bin）并加入 PATH 后退出；Windows 写入 HKCU\\Environment\\Path", "Copy this executable into the user bin directory (default ~/.local/bin), add it to PATH and exit; Windows updates HKCU\\Environment\\Path")
	option("--list-models", "列出已配置和缓存的模型并退出，支持 --json", "List configured and cached models and exit (supports --json)")
	option("--probe", "与 --list-models 一起测试模型可用性（缓存 24 小时，可能产生费用）", "Test availability with --list-models (24h cache; charges may apply)")
	option("--vision", "与 --list-models --probe 一起用随机图片测试视觉能力（独立缓存 24 小时，可能产生费用）", "Test a random image with --list-models --probe (separate 24h cache; charges may apply)")
	option("--fallback-model <MODEL,...>", "为 -p 指定按顺序尝试的备用模型，以逗号分隔", "Try comma-separated fallback models in order for -p")
	option("-C, --cd <WORKDIR>", "设置工作目录 [aliases: --workdir]", "Set the workspace directory [aliases: --workdir]")
	option("--output-format <text|json|stream-json>", "设置非交互输出格式", "Set the headless output format")
	option("--detach -p <prompt>", "后台运行单轮任务 (Linux)", "Run a detached turn (Linux)")
	option("--list-runs | --follow-run <ID> | --cancel-run <ID>", "管理后台运行", "Manage detached runs")
	option("--json", "非交互模式下等同于 --output-format stream-json", "Alias for --output-format stream-json in headless mode")
	option("-h, --help", "显示帮助", "Show this help")
	option("-V, --version", "显示版本和平台 [aliases: -v]", "Print version and platform [aliases: -v]")

	fmt.Fprintln(w, text("\n交互命令：", "\nInteractive commands:"))
	fmt.Fprintln(w, text("  /permissions once [cancel]  强制审批下一条命令；按 5 仅本次无沙箱执行（如可用）", "  /permissions once [cancel]  Review the next command; press 5 to run unsandboxed once when available"))
	fmt.Fprintln(w, `  /help /connect /models /effort /thinking /verbose /permissions /trust /language /mode
  /new /sessions /resume /theme /density /copy-mode /copy /compact /diff /cd /tasks /skills /clear /doctor /status /exit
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
			if a.opts.DetachedTurn {
				_ = flushRun(a.stdout)
			}
		}
	}
	logging.Info("headless_start", "workspace", a.workspace, "model", a.profile.Model, "format", outFmt)
	if sessionID := strings.TrimSpace(a.engine.SessionID); sessionID != "" {
		releaseLock, err := sharing.AcquireHostLock(sessionID)
		if err != nil {
			fmt.Fprintf(ui.ErrorWriter(a.stderr), "error: session %s: %v\n", sessionID, err)
			return 1
		}
		defer func() { _ = releaseLock() }()

		if a.engine.CurrentClient() == nil {
			fmt.Fprintln(a.stderr, i18n.T(a.lang, "no_model_hint"))
			return 1
		}

		msgs, recovered, rev, err := a.store.RecoverWALWithRevision(sessionID)
		if err != nil {
			fmt.Fprintf(ui.ErrorWriter(a.stderr), "error: load session %q: %v\n", sessionID, err)
			return 1
		}
		if len(recovered) > 0 {
			fmt.Fprintf(a.stderr, "Recovered %d interrupted tool WAL record(s) into session %s.\n", len(recovered), sessionID)
		}
		a.engine.Messages = msgs
		a.engine.Todos = tools.RestoreTodos(msgs)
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
		ThinkingVisible: func() bool { return false }, // Headless channels are not interactive thinking history.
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
			if result.Name == "update_tasks" && result.Status == agent.ToolSucceeded {
				tasks, done, progress := a.taskProgress()
				if a.term != nil {
					a.term.SetTaskProgress(progress)
					steps := make([]ui.TaskStep, 0, len(tasks))
					for _, t := range tasks {
						steps = append(steps, ui.TaskStep{Text: t.Text, Status: t.Status})
					}
					a.term.SetTaskSteps(steps)
				}
				emitJSON(map[string]any{"type": "tasks_updated", "tasks": tasks, "done": done, "total": len(tasks)})
			}
		},
		OnNotice: func(line string) {
			if outFmt == "stream-json" {
				emitJSON(map[string]any{"type": "notice", "text": line})
				return
			}
			if !isJSON {
				a.enqueueNotice(line)
			}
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
			ui.PrintError(a.stderr, quotaErr.Error())
			return 1
		}
		ui.PrintError(a.stderr, err.Error())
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
		fmt.Fprintf(a.stderr, "[lyon-business] %s: incomplete; resume with lyon-business -s %s -p \"continue\"\n", res.StopReason, a.engine.SessionID)
		return 1
	}
	if a.opts.StrictVerify && res.Verification != "PASS" {
		return 1
	}
	return 0
}

func (a *app) defaultAskQuestion(ctx context.Context, req tools.QuestionRequest) (tools.QuestionResponse, error) {
	release, ok := a.turnInput(ctx)
	if !ok {
		return tools.QuestionResponse{}, context.Canceled
	}
	defer release()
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
		a.settleBackgroundTurns()
		sessionCancel()
		a.bgWG.Wait()
	}()

	link, msgs, recovered, rev, err := a.electSessionHost(a.engine.SessionID)
	if err != nil {
		fmt.Fprintf(ui.ErrorWriter(a.stderr), "error: session %s: %v\n", a.engine.SessionID, err)
		return 1
	}
	a.engine.Messages = msgs
	a.engine.StoreRevision = rev
	a.engine.ReadOnlyHistory = link.Mode == sharing.ModeClient
	a.engine.Todos = tools.RestoreTodos(msgs)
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
		renderSessionReplay(a.stdout, a.lang, a.engine.Messages, a.term.Color(), a)
	}
	// From here the banner and replay are redrawn whenever the fullscreen grid
	// changes; an inline terminal keeps its scrollback and is left alone.
	a.screenCols, a.screenRows = a.term.Size()
	a.term.SetResizeHook(a.redrawScreen)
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
		label := "lyon-business> "
		if a.term.FullScreen() {
			label = "› "
			a.redrawScreen()
			a.term.SetStatus(a.dockStatus())
			// AGY-style ephemeral checklist: always clear the floating dock checklist
			// once a turn finishes/cancels (even at 3/4, failed, or skipped) so stale
			// rows never hang above `›`. Full history remains available via `/tasks`.
			a.term.SetTaskSteps(nil)
			a.term.SetTaskProgress("")
			a.term.ClearActivities()
		}
		if draft == "" && a.nextDraft != "" {
			draft = a.nextDraft
			a.nextDraft = ""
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
			ui.PrintError(a.stderr, err.Error())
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

func (a *app) localApproval(ctx context.Context, toolName string, cap permissions.Capability, args json.RawMessage) (int, error) {
	detail := a.approvalPreview(args)
	request := agent.ShellApprovalRequest(ctx)
	mode := ui.StandardApproval
	if agent.CanApproveUnsandboxed(ctx) && detail != "[redacted]" && a.toolDisplay(request.Command) != "[redacted]" {
		detail = fmt.Sprintf("%q", request.Command)
		mode = ui.OptionalUnsandboxed
	}
	if agent.RequiresUnsandboxed(ctx) {
		reason := a.toolDisplay(string(request.Justification))
		if mode != ui.OptionalUnsandboxed || reason == "[redacted]" || a.term == nil || !a.term.TTY() {
			return 2, nil
		}
		mode = ui.RequireUnsandboxed
		if agent.CanApproveUnsandboxedSession(ctx) {
			mode = ui.RequireUnsandboxedWithSession
		}
		if request.RequiresEscalation() {
			detail = fmt.Sprintf("command: %s\njustification: %q", detail, reason)
		}
	} else if agent.MandatoryFileReview(ctx) {
		if a.term == nil || !a.term.TTY() || a.toolDisplay(string(args)) == "[redacted]" {
			return 2, nil
		}
		mode = ui.OnceOnly
		detail = fmt.Sprintf("%q", string(args))
	} else if agent.MandatoryShellReview(ctx) {
		parsed, err := tools.ParseShellRequest(args)
		if err != nil || a.toolDisplay(parsed.Command) == "[redacted]" || a.term == nil || !a.term.TTY() {
			return 2, nil
		}
		detail = fmt.Sprintf("%q", parsed.Command)
		if mode == ui.OptionalUnsandboxed {
			mode = ui.OnceOrUnsandboxed
		} else {
			mode = ui.OnceOnly
		}
	} else if agent.MandatoryCallReview(ctx) {
		// /permissions once: a one-time local review with once or deny only.
		if a.term == nil || !a.term.TTY() {
			return 2, nil
		}
		mode = ui.OnceOnly
	} else if agent.CanRememberAlways(ctx) && a.toolDisplay(request.Command) != "[redacted]" {
		detail = fmt.Sprintf("%q", request.Command)
		if mode == ui.OptionalUnsandboxed {
			mode = ui.RememberUnsandboxedApproval
		} else {
			mode = ui.RememberApproval
		}
	}
	return a.term.SelectLocalApproval(ctx, toolName, cap, detail, a.lang, mode)
}

// turnInput takes the terminal's input for a prompt the running turn needs,
// an approval or a question, for as long as release is pending. It reports
// false when the turn no longer owns the local terminal because the session
// was switched away, so a background turn never prompts in the new session.
func (a *app) turnInput(ctx context.Context) (release func(), ok bool) {
	if !agent.LocalTurnActive(ctx) {
		return nil, false
	}
	a.keysMu.Lock()
	if !agent.LocalTurnActive(ctx) {
		a.keysMu.Unlock()
		return nil, false
	}
	return a.keysMu.Unlock, true
}

func (a *app) approveTool(ctx context.Context, toolName string, cap permissions.Capability, args json.RawMessage) (agent.ApprovalChoice, error) {
	release, ok := a.turnInput(ctx)
	if !ok {
		return agent.ApproveDeny, nil
	}
	defer release()
	choice, err := a.localApproval(ctx, toolName, cap, args)
	if err != nil {
		return agent.ApproveDeny, err
	}
	switch choice {
	case 0:
		return agent.ApproveOnce, nil
	case 1:
		return agent.ApproveSession, nil
	case 6:
		return agent.ApproveUnsandboxedSession, nil
	case 5:
		return agent.ApproveUnsandboxedOnce, nil
	case 4:
		return agent.ApproveAlways, nil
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
	return preview(s, 160, false)
}

func preview(s string, n int, more bool) string {
	text, cut := model.CutRunes(s, n)
	if cut || more {
		return text + "…"
	}
	return text
}

// applyPendingModel hands a selection made during the foreground turn to the
// engine that now holds the session, and forgets it. The caller runs when no
// turn is active on that engine, so the live switch is picked up by the next
// request instead of racing the current one.
func (a *app) applyPendingModel() {
	a.activeTurnMu.Lock()
	pending := a.pendingModel
	a.pendingModel = nil
	a.activeTurnMu.Unlock()
	if pending == nil || a.engine == nil {
		return
	}
	if pending.client != nil {
		a.engine.SetClient(pending.client)
	}
	a.engine.SetModel(pending.model)
	a.recordSessionModel(pending.model)
}

// Reflow the retained styled transcript, not a reconstruction from model history.
func (a *app) redrawScreen() {
	if !a.term.InAltScreen() {
		return
	}
	cols, rows := a.term.Size()
	if cols == a.screenCols && rows == a.screenRows {
		return
	}
	a.screenCols, a.screenRows = cols, rows
	a.term.ReflowTranscript()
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
	mode, sandboxMode := "", ""
	if a.perms != nil {
		mode, sandboxMode = a.opts.displayMode(a.perms), string(a.perms.EffectiveSandbox())
	}
	return ui.BannerInfo{Width: cols, Density: density, Theme: theme,
		Version:    Version,
		Provider:   a.profile.Provider,
		Model:      modelName,
		API:        a.profile.API,
		Workspace:  a.workspace,
		Mode:       mode,
		Sandbox:    sandboxMode,
		Docked:     a.docked,
		Tools:      a.bannerTools(),
		Lang:       a.lang,
		MCPCount:   mcpCount,
		SkillCount: len(a.skills),
		Configured: a.engine != nil && a.engine.CurrentClient() != nil,
	}
}

func flushRun(out io.Writer) error {
	if f, ok := out.(interface{ Flush() error }); ok {
		return f.Flush()
	}
	return nil
}
