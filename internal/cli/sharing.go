package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sharing"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
	"github.com/king-ly01/lyon-business/internal/ui"
)

type sharedTurnJob struct {
	ctx  context.Context
	req  sharing.TurnRequest
	done chan struct{}
}

type sharedCompactResult struct {
	before int
	after  int
	err    error
}

type sharedCompactJob struct {
	ctx    context.Context
	actor  string
	result chan sharedCompactResult
}

type clientRenderState struct {
	sp              *liveStreamPrinter
	turnActive      bool
	anyText         bool
	needsNewline    bool
	cancelPrinted   bool
	lastRenderedSeq uint64
}

type liveStreamPrinter struct {
	showFn         func() bool
	sp             *ui.StreamPrinter
	lastShow       bool
	activeThinking bool
}

func newLiveStreamPrinter(term *ui.Terminal, lang string, showFn func() bool) *liveStreamPrinter {
	show := showFn != nil && showFn()
	return &liveStreamPrinter{
		showFn:   showFn,
		sp:       ui.NewStreamPrinter(term, lang, show),
		lastShow: show,
	}
}

func (a *app) livePrinter(term *ui.Terminal) *liveStreamPrinter {
	p := newLiveStreamPrinter(term, a.lang, a.showThinkingEnabled)
	p.sp.SetCollapseTools(term != nil && term.CanReadKeys() && !a.verboseTools.Load())
	return p
}

func (p *liveStreamPrinter) currentShow() bool {
	return p.showFn != nil && p.showFn()
}

func (p *liveStreamPrinter) syncShow() {
	show := p.currentShow()
	if show == p.lastShow {
		return
	}
	if p.activeThinking {
		p.sp.OnThinkingDone(0, 0)
		p.activeThinking = false
	}
	p.sp.SetShowThinking(show)
	p.lastShow = show
}

func (p *liveStreamPrinter) OnThinkingDelta(delta string) {
	p.syncShow()
	if delta != "" {
		p.activeThinking = true
	}
	p.sp.OnThinkingDelta(delta)
}

func (p *liveStreamPrinter) OnThinkingDone(totalChars int, elapsed time.Duration) {
	show := p.currentShow()
	if show != p.lastShow {
		if p.activeThinking && p.lastShow && !show {
			p.sp.OnThinkingDone(totalChars, elapsed)
			p.activeThinking = false
			p.sp.SetShowThinking(show)
			p.lastShow = show
			return
		}
		p.sp.SetShowThinking(show)
		p.lastShow = show
	}
	p.activeThinking = false
	p.sp.OnThinkingDone(totalChars, elapsed)
}

func (p *liveStreamPrinter) OnTextDelta(delta string) {
	p.activeThinking = false
	p.syncShow()
	p.sp.OnTextDelta(delta)
}

func (p *liveStreamPrinter) OnToolStart(name, args string) {
	p.activeThinking = false
	p.syncShow()
	p.sp.OnToolStart(name, args)
}

func (p *liveStreamPrinter) OnToolEnd(name, output string, err error) {
	p.activeThinking = false
	p.sp.OnToolEnd(name, output, err)
}

func (p *liveStreamPrinter) OnUsage(u model.Usage) {
	p.sp.OnUsage(u)
}

func (a *app) isAttachedClient() bool {
	return a != nil && a.shareClient != nil
}

func (a *app) showThinkingEnabled() bool {
	if a == nil {
		return false
	}
	return a.showThinking.Load()
}

func (a *app) setShowThinking(show bool) {
	if a == nil {
		return
	}
	a.showThinking.Store(show)
}

func (a *app) wakeForeground() {
	if a.foregroundWake == nil {
		return
	}
	select {
	case a.foregroundWake <- struct{}{}:
	default:
	}
}

func (a *app) enqueueNotice(lines ...string) {
	a.noticeMu.Lock()
	for _, line := range lines {
		if line != "" {
			a.pendingNotices = append(a.pendingNotices, line)
		}
	}
	a.noticeMu.Unlock()
	a.wakeForeground()
}

func (a *app) flushNotices() {
	a.noticeMu.Lock()
	if len(a.pendingNotices) == 0 {
		a.noticeMu.Unlock()
		return
	}
	lines := append([]string(nil), a.pendingNotices...)
	a.pendingNotices = nil
	a.noticeMu.Unlock()
	for _, line := range lines {
		fmt.Fprintln(a.stdout, line)
	}
}

func maxUsage(a, b model.Usage) model.Usage {
	return model.Usage{
		PromptTokens:     max(a.PromptTokens, b.PromptTokens),
		CompletionTokens: max(a.CompletionTokens, b.CompletionTokens),
		TotalTokens:      max(a.TotalTokens, b.TotalTokens),
	}
}

func (a *app) effectiveUsage() model.Usage {
	var u model.Usage
	if a == nil {
		return u
	}
	if a.engine != nil {
		u = a.engine.SnapshotUsage()
	}
	if a.shareClient != nil {
		u = maxUsage(u, a.shareClient.TotalUsage())
	}
	return u
}

func (a *app) syncEngineUsage(target model.Usage) {
	if a == nil || a.engine == nil {
		return
	}
	cur := a.engine.SnapshotUsage()
	var delta model.Usage
	if target.PromptTokens > cur.PromptTokens {
		delta.PromptTokens = target.PromptTokens - cur.PromptTokens
	}
	if target.CompletionTokens > cur.CompletionTokens {
		delta.CompletionTokens = target.CompletionTokens - cur.CompletionTokens
	}
	if target.TotalTokens > cur.TotalTokens {
		delta.TotalTokens = target.TotalTokens - cur.TotalTokens
	}
	if delta.PromptTokens > 0 || delta.CompletionTokens > 0 || delta.TotalTokens > 0 {
		a.engine.AddUsage(delta)
	}
}

func (a *app) persistSessionUsage() {
	if a == nil {
		return
	}
	a.persistUsage(a.engine, a.isAttachedClient())
}

// persistUsage records the usage a turn accumulated on eng under that engine's
// own session, however the session that replaced it looks now.
func (a *app) persistUsage(eng *agent.Engine, attached bool) {
	if a == nil || a.store == nil || eng == nil || attached || eng.ReadOnlyHistory {
		return
	}
	sessionID := strings.TrimSpace(eng.SessionID)
	if sessionID == "" {
		return
	}
	u := eng.SnapshotUsage()
	if u.PromptTokens == 0 && u.CompletionTokens == 0 && u.TotalTokens == 0 {
		return
	}
	if err := a.store.UpdateUsage(sessionID, u); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(a.stderr, "warning: update session usage: %v\n", err)
	}
}

func (a *app) hostConfig(sessionID string) sharing.HostConfig {
	var currentUsage func() model.Usage
	if a != nil && a.engine != nil {
		currentUsage = a.engine.SnapshotUsage
	}
	return sharing.HostConfig{
		SessionID:    sessionID,
		Version:      Version,
		OnTurn:       a.runSharedHostTurn,
		OnCancel:     a.signals.cancelActive,
		OnCompact:    a.runSharedHostCompact,
		OnEffort:     a.runSharedHostEffort,
		CurrentUsage: currentUsage,
	}
}

func (a *app) electSessionHost(sessionID string) (*sharing.Link, []model.Message, []store.WALEntry, int64, error) {
	a.leaveSessionSharing()
	if a.bgCtx == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil, nil, 0, errors.New("session sharing unavailable")
	}
	if a.hostTurnJobs == nil {
		a.hostTurnJobs = make(chan sharedTurnJob, 8)
	}
	if a.hostCompactJobs == nil {
		a.hostCompactJobs = make(chan sharedCompactJob, 8)
	}

	var msgs []model.Message
	var recovered []store.WALEntry
	var rev int64
	// Acquire the session host lock via AcquireOrAttach before replaying WAL
	// so attaching clients never race or mutate JSONL logs.
	link, err := sharing.AcquireOrAttach(a.bgCtx, sessionID, 1200*time.Millisecond, func() (*sharing.Host, error) {
		if a.store != nil {
			var rerr error
			msgs, recovered, rev, rerr = a.store.RecoverWALWithRevision(sessionID)
			if rerr != nil {
				return nil, rerr
			}
		}
		return sharing.NewHost(a.hostConfig(sessionID))
	})
	if err != nil {
		return nil, nil, nil, 0, err
	}
	if link.Mode == sharing.ModeHost {
		return link, msgs, recovered, rev, nil
	}
	if a.store != nil {
		msgs, rev, err = a.store.LoadMessagesWithRevision(sessionID)
		if err != nil {
			return nil, nil, nil, 0, err
		}
	}
	return link, msgs, nil, rev, nil
}

func (a *app) joinSessionSharing() {
	a.leaveSessionSharing()
	if a.bgCtx == nil || a.engine == nil || strings.TrimSpace(a.engine.SessionID) == "" {
		return
	}
	link, msgs, recovered, rev, err := a.electSessionHost(a.engine.SessionID)
	if err != nil {
		fmt.Fprintf(a.stderr, "warning: session sharing: %v\n", err)
		a.engine.Approve = a.approveTool
		a.engine.AskQuestion = a.defaultAskQuestion
		return
	}
	if a.store != nil {
		a.engine.Messages = msgs
		a.engine.Todos = tools.RestoreTodos(msgs)
		a.engine.StoreRevision = rev
	}
	a.engine.ReadOnlyHistory = link.Mode == sharing.ModeClient
	if len(recovered) > 0 {
		fmt.Fprintf(a.stderr, "Recovered %d interrupted tool WAL record(s) into session %s.\n", len(recovered), a.engine.SessionID)
	}
	a.applyShareLink(link, false)
}

// currentShareHost is the sharing host of the session in the foreground, taken
// once under the lock: the host checked against nil is the host then used, open
// or closed, never one cleared in between by the session switch that parked
// the turn asking.
func (a *app) currentShareHost() *sharing.Host {
	a.shareHostMu.Lock()
	defer a.shareHostMu.Unlock()
	return a.shareHost
}

// setShareHost installs the sharing host of the session in the foreground, nil
// when the session is not shared as a host.
func (a *app) setShareHost(host *sharing.Host) {
	a.shareHostMu.Lock()
	defer a.shareHostMu.Unlock()
	a.shareHost = host
}

// closeShareHost closes the sharing host of the session in the foreground, if
// there is one, and clears it.
func (a *app) closeShareHost() {
	a.shareHostMu.Lock()
	host := a.shareHost
	a.shareHost = nil
	a.shareHostMu.Unlock()
	if host != nil {
		_ = host.Close()
	}
}

// turnShareHostKey carries the sharing host a turn asks through: the one in
// place when the turn began, so a session switch while it runs, which closes
// that host and installs another, never sends its approvals and questions to
// the session that replaced it.
type turnShareHostKey struct{}

func withTurnShareHost(ctx context.Context, host *sharing.Host) context.Context {
	return context.WithValue(ctx, turnShareHostKey{}, host)
}

// turnShareHost is the host the turn in ctx asks through: the one it began with,
// or for a caller outside any turn of this app the current one.
func (a *app) turnShareHost(ctx context.Context) *sharing.Host {
	if host, ok := ctx.Value(turnShareHostKey{}).(*sharing.Host); ok {
		return host
	}
	return a.currentShareHost()
}

func (a *app) applyShareLink(link *sharing.Link, isTakeover bool) {
	if link == nil {
		return
	}
	if link.Mode == sharing.ModeHost {
		a.setShareHost(link.Host)
		a.shareClient = nil
		a.engine.ReadOnlyHistory = false
		a.engine.Approve = a.sharedApproveTool
		a.engine.AskQuestion = a.sharedAskQuestion
		if link.Host != nil && a.engine != nil {
			link.Host.SetTotalUsage(a.engine.SnapshotUsage())
		}
		if isTakeover {
			fmt.Fprintln(a.stdout, i18n.T(a.lang, "session_sharing_takeover", link.Descriptor.Addr))
		}
		return
	}
	a.setShareHost(nil)
	a.shareClient = link.Client
	a.engine.ReadOnlyHistory = true
	if link.Client != nil {
		a.syncEngineUsage(link.Client.TotalUsage())
	}
	a.startShareSubscription()
	hostPID, hostVer := hostIdentity(link.Descriptor, link.Client)
	fmt.Fprintln(a.stdout, i18n.T(a.lang, "session_sharing_attached", a.engine.SessionID, hostPID, link.Descriptor.Addr))
	if hostVer != Version {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "session_sharing_version_mismatch", hostVer, hostPID, Version))
	}
}

func hostIdentity(d sharing.Descriptor, client *sharing.AttachClient) (int, string) {
	hostPID := d.PID
	hostVer := strings.TrimSpace(d.Version)
	if client != nil {
		if pid := client.HostPID(); pid > 0 {
			hostPID = pid
		}
		if v := strings.TrimSpace(client.HostVersion()); v != "" {
			hostVer = v
		}
	}
	hostVer = strings.TrimPrefix(hostVer, "v")
	if hostVer == "" {
		hostVer = "<0.16.2"
	}
	return hostPID, hostVer
}

func (a *app) leaveSessionSharing() {
	if a.shareSubCancel != nil {
		a.shareSubCancel()
		a.shareSubCancel = nil
	}
	a.shareSubWG.Wait()
	a.cancelAllClientPrompts()
	a.shareEvents = nil
	a.shareErrs = nil
	a.shareRender = clientRenderState{}

	a.closeShareHost()
	a.shareClient = nil
	for a.hostTurnJobs != nil {
		select {
		case job := <-a.hostTurnJobs:
			close(job.done)
		default:
			goto drainedTurns
		}
	}
drainedTurns:
	for a.hostCompactJobs != nil {
		select {
		case job := <-a.hostCompactJobs:
			job.result <- sharedCompactResult{err: sharing.ErrHostClosed}
		default:
			goto drainedCompacts
		}
	}
drainedCompacts:
	if a.engine != nil {
		a.engine.Approve = a.approveTool
		a.engine.AskQuestion = a.defaultAskQuestion
	}
}

func (a *app) startShareSubscription() {
	if a.shareClient == nil || a.bgCtx == nil {
		return
	}
	subCtx, subCancel := context.WithCancel(a.bgCtx)
	a.shareSubCancel = subCancel
	events := make(chan sharing.Event, 128)
	errs := make(chan error, 1)
	a.shareEvents = events
	a.shareErrs = errs
	rawEvents, rawErrs := a.shareClient.Subscribe(subCtx)
	a.shareSubWG.Add(1)
	go func() {
		defer a.shareSubWG.Done()
		defer close(errs)
		defer close(events)
		for rawEvents != nil || rawErrs != nil {
			select {
			case ev, ok := <-rawEvents:
				if !ok {
					rawEvents = nil
					continue
				}
				switch ev.Type {
				case sharing.EventApprovalResolved:
					if ev.Approval != nil {
						a.cancelPendingClientPrompt(ev.Approval.ID)
					}
				case sharing.EventQuestionResolved:
					if ev.Question != nil {
						a.cancelPendingClientPrompt(ev.Question.ID)
					}
				case sharing.EventHostClosing, sharing.EventCancel:
					a.cancelAllClientPrompts()
				}
				select {
				case events <- ev:
					a.wakeForeground()
				case <-subCtx.Done():
					return
				}
			case err, ok := <-rawErrs:
				if !ok {
					rawErrs = nil
					continue
				}
				if err != nil {
					a.cancelAllClientPrompts()
					select {
					case errs <- err:
						a.wakeForeground()
					default:
					}
				}
			}
		}
	}()
}

func (a *app) registerPendingClientPrompt(id string, cancel context.CancelFunc) {
	a.clientPromptMu.Lock()
	a.clientPromptID = id
	a.clientPromptCancel = cancel
	a.clientPromptMu.Unlock()
}

func (a *app) cancelPendingClientPrompt(id string) {
	a.clientPromptMu.Lock()
	var cancel context.CancelFunc
	if a.clientPromptID == id {
		cancel = a.clientPromptCancel
		a.clientPromptID = ""
		a.clientPromptCancel = nil
	}
	a.clientPromptMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *app) clearPendingClientPrompt(id string) {
	a.clientPromptMu.Lock()
	if a.clientPromptID == id {
		a.clientPromptID = ""
		a.clientPromptCancel = nil
	}
	a.clientPromptMu.Unlock()
}

func (a *app) cancelAllClientPrompts() {
	a.clientPromptMu.Lock()
	cancel := a.clientPromptCancel
	a.clientPromptID = ""
	a.clientPromptCancel = nil
	a.clientPromptMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *app) runSharedHostTurn(ctx context.Context, req sharing.TurnRequest) {
	job := sharedTurnJob{ctx: ctx, req: req, done: make(chan struct{})}
	select {
	case a.hostTurnJobs <- job:
		a.wakeForeground()
	case <-ctx.Done():
		return
	}
	select {
	case <-job.done:
	case <-ctx.Done():
	}
}

func (a *app) runSharedHostCompact(ctx context.Context, actor string) (int, int, error) {
	if !a.fgLoopActive.Load() || a.hostCompactJobs == nil {
		return a.executeCompact(ctx, actor)
	}
	job := sharedCompactJob{ctx: ctx, actor: actor, result: make(chan sharedCompactResult, 1)}
	select {
	case a.hostCompactJobs <- job:
		a.wakeForeground()
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	}
	select {
	case res := <-job.result:
		return res.before, res.after, res.err
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	}
}

func (a *app) runSharedHostEffort(effort string) error {
	if a == nil || a.engine == nil {
		return errors.New("engine unavailable")
	}
	if a.engine.ReadOnlyHistory {
		return agent.ErrReadOnlySession
	}
	norm, ok := normalizeEffort(effort)
	if !ok {
		return fmt.Errorf("invalid reasoning effort %q (want none, low, medium, high)", effort)
	}
	a.engine.SetReasoningEffort(norm)
	a.enqueueNotice(i18n.T(a.lang, "effort_switched", norm))
	return nil
}

func (a *app) executeCompact(ctx context.Context, actor string) (int, int, error) {
	if a == nil || a.engine == nil {
		return 0, 0, errors.New("engine unavailable")
	}
	if a.engine.ReadOnlyHistory {
		return 0, 0, agent.ErrReadOnlySession
	}
	eng := a.engine
	eng.LockOps()
	before, after, err := eng.Compact(ctx)
	eng.UnlockOps()
	if err == nil {
		a.persistSessionUsage()
	}
	if err == nil && strings.TrimSpace(actor) != "" && actor != "host" {
		fmt.Fprintf(a.stdout, "[%s] %s\n", actor, i18n.T(a.lang, "compact_done", before, after))
	}
	return before, after, err
}

func (a *app) drainForegroundEvents() {
	a.flushNotices()
	for a.hostTurnJobs != nil {
		select {
		case job := <-a.hostTurnJobs:
			a.executeTurnOnForeground(job.ctx, job.req)
			close(job.done)
		default:
			goto afterHostJobs
		}
	}
afterHostJobs:
	for a.hostCompactJobs != nil {
		select {
		case job := <-a.hostCompactJobs:
			before, after, err := a.executeCompact(job.ctx, job.actor)
			job.result <- sharedCompactResult{before: before, after: after, err: err}
		default:
			goto afterCompactJobs
		}
	}
afterCompactJobs:
	for a.shareClient != nil && a.shareEvents != nil {
		select {
		case ev, ok := <-a.shareEvents:
			if !ok {
				a.handleClientHostLost()
				return
			}
			hostLost := a.renderSharedEvent(ev)
			if hostLost {
				a.handleClientHostLost()
				return
			}
		case err, ok := <-a.shareErrs:
			if !ok || err != nil {
				a.handleClientHostLost()
				return
			}
		default:
			return
		}
	}
}

func (a *app) runAgentTurn(userPrompt string) {
	if a.shareClient != nil {
		a.runRemoteClientTurn(userPrompt)
		return
	}
	if a.engine.ReadOnlyHistory {
		ui.PrintError(a.stdout, agent.ErrReadOnlySession.Error())
		return
	}
	if a.engine.CurrentClient() == nil {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "no_model_hint"))
		return
	}
	host := a.currentShareHost()
	if host == nil {
		a.executeTurnOnForeground(context.Background(), sharing.TurnRequest{Actor: "host", Prompt: userPrompt, Local: true})
		return
	}
	if err := host.SubmitLocalPrompt(userPrompt); err != nil {
		if errors.Is(err, sharing.ErrHostClosed) {
			a.executeTurnOnForeground(context.Background(), sharing.TurnRequest{Actor: "host", Prompt: userPrompt, Local: true})
			return
		}
		ui.PrintError(a.stdout, err.Error())
		return
	}
	for {
		select {
		case job := <-a.hostTurnJobs:
			a.executeTurnOnForeground(job.ctx, job.req)
			close(job.done)
			if job.req.Local && job.req.Prompt == userPrompt {
				return
			}
		case job := <-a.hostCompactJobs:
			before, after, err := a.executeCompact(job.ctx, job.actor)
			job.result <- sharedCompactResult{before: before, after: after, err: err}
		case <-a.bgCtx.Done():
			return
		}
	}
}

func (a *app) executeTurnOnForeground(parentCtx context.Context, req sharing.TurnRequest) {
	host := a.currentShareHost()
	if a.engine.ReadOnlyHistory {
		ui.PrintError(a.stdout, agent.ErrReadOnlySession.Error())
		if host != nil {
			host.Broadcast(sharing.Event{
				Type:  sharing.EventTurnDone,
				Actor: req.Actor,
				Error: agent.ErrReadOnlySession.Error(),
			})
		}
		return
	}
	if a.engine.CurrentClient() == nil {
		if !req.Local {
			fmt.Fprintf(a.stdout, "[peer %s] %s\n", req.Actor, req.Prompt)
		}
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "no_model_hint"))
		if host != nil {
			host.Broadcast(sharing.Event{
				Type:  sharing.EventTurnDone,
				Actor: req.Actor,
				Error: i18n.T(a.lang, "no_model_hint"),
			})
		}
		return
	}

	if !req.Local {
		actor := strings.TrimSpace(req.Actor)
		if actor == "" {
			actor = "peer"
		}
		fmt.Fprintf(a.stdout, "[%s] %s\n", actor, req.Prompt)
	}
	if host != nil {
		host.Broadcast(sharing.Event{
			Type:   sharing.EventUserMessage,
			Actor:  req.Actor,
			Prompt: req.Prompt,
		})
		host.Broadcast(sharing.Event{
			Type:  sharing.EventTurnStart,
			Actor: req.Actor,
		})
	}

	// The turn keeps its own engine, host and attachment for its whole life:
	// a session switch while it runs replaces a.engine and the sharing host for
	// the next session, and this turn must finish on what it started with. The
	// engine's approval and question callbacks reach the host through the turn
	// context for the same reason.
	eng := a.engine
	attached := a.isAttachedClient()
	signals := a.signals
	beforeMsgs := cloneMessages(eng.Messages)
	msgCount := len(eng.Messages)
	tracker := turnFiles{workspace: a.workspace, before: make(map[string]fileState)}
	sp := a.livePrinter(a.term)
	anyText := false
	needsTrailingNewline := false

	// The turn is cancelled by its own cancel and by the context that
	// dispatched it, the sharing host's for a prompt submitted through it,
	// only for as long as it is the foreground's: once parked it is cut from
	// that context, so the switch that parked it can close the host without
	// ending the turn, which goes on running in the background.
	turnCtx, cancel := context.WithCancel(context.WithoutCancel(parentCtx))
	stopParent := context.AfterFunc(parentCtx, cancel)
	defer stopParent()
	turnCtx = withTurnShareHost(turnCtx, host)
	var cancelBroadcastOnce sync.Once
	cancelTurn := func() {
		cancel()
		if host != nil {
			cancelBroadcastOnce.Do(func() {
				host.BroadcastCancel("host")
			})
		}
	}
	turnSeq, turnDone := a.beginActiveTurn(cancelTurn)
	board := new(agentBoard)
	a.activeTurnMu.Lock()
	a.board = board
	// Under the lock, before the busy reader exists: a park from here on
	// finds the detach in place, and none can have happened before.
	a.activeDetach = func() { stopParent() }
	parked := a.activePark
	a.activeTurnMu.Unlock()
	if req.Local && req.Actor == "host" && a.term.TTY() {
		turnCtx = agent.WithLocalTurn(turnCtx, func() bool {
			a.activeTurnMu.Lock()
			defer a.activeTurnMu.Unlock()
			return a.activeTurnDone == turnDone && a.term.TTY()
		})
	}

	thinking, activityFormat := "思考中", "子智能体 %d · 工具 %d"
	if a.lang == "en" {
		thinking, activityFormat = "thinking", "agents %d · tools %d"
	}
	a.term.ShowActivity(thinking)

	var activityMu sync.Mutex
	activeTools := make(map[string]string)
	toolLabel := func(name string, args json.RawMessage) string {
		label := name
		switch name {
		case "shell", "read_file", "write_file", "office_create", "edit_file", "list_dir":
			var preview struct{ Path, Command string }
			if json.Unmarshal(args, &preview) == nil {
				detail := preview.Path
				if name == "shell" {
					detail = preview.Command
				}
				if c := eng.CurrentClient(); c != nil && c.APIKey != "" {
					detail = strings.ReplaceAll(detail, c.APIKey, "***")
				}
				label += " " + activityText(detail)
			}
		}
		return dockText(label)
	}
	type activity struct {
		title   string
		started time.Time
		tools   map[string]string
	}
	var agents []*activity
	completed, failed := 0, 0
	scheduler := eng.DelegateScheduler()
	showActivity := func() {
		if a.isTurnSuppressed(turnSeq) {
			return
		}
		if len(activeTools) == 0 && len(agents) == 0 {
			a.term.ShowActivity(thinking)
			return
		}
		line := fmt.Sprintf(activityFormat, len(agents), len(activeTools))
		if len(agents) > 0 || completed+failed > 0 {
			cfg, _, waiting, target := scheduler.Snapshot()
			line += fmt.Sprintf(" · %s slots=%d queued=%d done=%d failed=%d", cfg.Mode, target, waiting, completed, failed)
		}
		if len(agents) == 0 {
			for _, label := range activeTools {
				line += " · " + label
				break
			}
		}
		for i, item := range agents {
			if i == 3 {
				line += fmt.Sprintf(" / +%d", len(agents)-i)
				break
			}
			tool := "…"
			for _, label := range item.tools {
				tool = label
				break
			}
			line += fmt.Sprintf(" / %ds %.32s · %.28s", int(time.Since(item.started).Seconds()), tool, item.title)
		}
		a.term.ShowActivity(line)
	}
	stopClock := make(chan struct{})
	clockDone := make(chan struct{})
	go func() {
		defer close(clockDone)
		ticker := time.NewTicker(125 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopClock:
				return
			case <-ticker.C:
				if !a.isTurnSuppressed(turnSeq) {
					board.draw(a.term, false)
				}
				activityMu.Lock()
				if len(agents) > 0 {
					showActivity()
				}
				activityMu.Unlock()
			}
		}
	}()

	hooks := agent.Hooks{
		OnAgentState: func(s agent.AgentState) {
			if c := eng.CurrentClient(); c != nil && c.APIKey != "" {
				s.Tail = strings.ReplaceAll(s.Tail, c.APIKey, "***")
				s.Model = strings.ReplaceAll(s.Model, c.APIKey, "***")
			}
			board.update(s)
		},
		OnAgentStart: func(title string) (agent.Hooks, func(bool)) {
			if c := eng.CurrentClient(); c != nil && c.APIKey != "" {
				title = strings.ReplaceAll(title, c.APIKey, "***")
			}
			item := &activity{title: activityText(title), started: time.Now(), tools: make(map[string]string)}
			activityMu.Lock()
			agents = append(agents, item)
			showActivity()
			activityMu.Unlock()
			childHooks := agent.Hooks{
				OnToolCall: func(call agent.ToolCallEvent) {
					activityMu.Lock()
					defer activityMu.Unlock()
					item.tools[call.CallID] = toolLabel(call.Name, call.Args)
					showActivity()
				},
				OnToolResult: func(result agent.ToolOutcome) {
					activityMu.Lock()
					defer activityMu.Unlock()
					delete(item.tools, result.CallID)
					showActivity()
				},
			}
			return childHooks, func(success bool) {
				activityMu.Lock()
				defer activityMu.Unlock()
				if success {
					completed++
				} else {
					failed++
				}
				for i, v := range agents {
					if v == item {
						agents = append(agents[:i], agents[i+1:]...)
						break
					}
				}
				showActivity()
			}
		},
		OnToolCall: func(call agent.ToolCallEvent) {
			activityMu.Lock()
			defer activityMu.Unlock()
			if _, exists := activeTools[call.CallID]; exists || a.isTurnSuppressed(turnSeq) {
				return
			}
			activeTools[call.CallID] = toolLabel(call.Name, call.Args)
			showActivity()
		},
		OnToolResult: func(result agent.ToolOutcome) {
			activityMu.Lock()
			defer activityMu.Unlock()
			_, exists := activeTools[result.CallID]
			if !exists || a.isTurnSuppressed(turnSeq) {
				return
			}
			delete(activeTools, result.CallID)
			if result.Name == "update_tasks" && result.Status == agent.ToolSucceeded {
				_, _, progress := a.taskProgressOf(eng)
				a.term.SetTaskProgress(progress)
			}
			showActivity()
		},
		ThinkingVisible: func() bool {
			d, _ := a.term.Display()
			return a.showThinkingEnabled() && !a.isTurnSuppressed(turnSeq) && d != "compact" && d != "plain"
		},
		OnThinkingDelta: func(delta string) {
			if a.isTurnSuppressed(turnSeq) {
				return
			}
			sp.OnThinkingDelta(delta)
			if host != nil && delta != "" {
				host.Broadcast(sharing.Event{Type: sharing.EventThinkingDelta, Delta: delta})
			}
		},
		OnThinkingDone: func(totalChars int, elapsed time.Duration) {
			if a.isTurnSuppressed(turnSeq) {
				return
			}
			sp.OnThinkingDone(totalChars, elapsed)
			needsTrailingNewline = false
			if host != nil {
				host.Broadcast(sharing.Event{
					Type:       sharing.EventThinkingDone,
					TotalChars: totalChars,
					ElapsedMS:  elapsed.Milliseconds(),
				})
			}
		},
		OnTextDelta: func(delta string) {
			if delta == "" || a.isTurnSuppressed(turnSeq) {
				return
			}
			sp.OnTextDelta(delta)
			anyText = true
			needsTrailingNewline = !strings.HasSuffix(delta, "\n")
			if host != nil {
				host.Broadcast(sharing.Event{Type: sharing.EventTextDelta, Delta: delta})
			}
		},
		OnToolStart: func(name string, args json.RawMessage) {
			if a.isTurnSuppressed(turnSeq) {
				return
			}
			tracker.capture(name, args)
			display := a.toolDisplayOf(eng, string(args))
			sp.OnToolStart(name, display)
			needsTrailingNewline = false
			if host != nil {
				host.Broadcast(sharing.Event{
					Type:     sharing.EventToolStart,
					ToolName: name,
					ToolArgs: display,
				})
			}
		},
		OnToolEnd: func(name, output string, err error) {
			if a.isTurnSuppressed(turnSeq) {
				return
			}
			output, err = a.toolDisplayOf(eng, output), a.toolDisplayError(err)
			sp.OnToolEnd(name, output, err)
			needsTrailingNewline = false
			if host != nil {
				ev := sharing.Event{
					Type:       sharing.EventToolEnd,
					ToolName:   name,
					ToolOutput: output,
					ToolErr:    err != nil,
				}
				if err != nil {
					ev.Error = err.Error()
				}
				host.Broadcast(ev)
			}
		},
		OnUsage: func(u model.Usage) {
			if a.isTurnSuppressed(turnSeq) {
				return
			}
			sp.OnUsage(u)
			if u.PromptTokens > 0 || u.CompletionTokens > 0 || u.TotalTokens > 0 {
				needsTrailingNewline = false
			}
			if host != nil {
				uc := u
				host.Broadcast(sharing.Event{Type: sharing.EventUsage, Usage: &uc})
			}
		},
	}

	signals.setCancel(cancelTurn)
	type runOutcome struct {
		res *agent.TurnResult
		err error
	}
	outcome := make(chan runOutcome, 1)
	go func() {
		// The lock belongs to this engine, so a turn parked in the background
		// never blocks the engine of the session that replaced it.
		eng.LockOps()
		res, err := eng.RunTurn(turnCtx, req.Prompt, hooks)
		eng.UnlockOps()
		outcome <- runOutcome{res: res, err: err}
	}()
	stopKeys := a.watchBusyInput(turnCtx, cancelTurn)

	// finish runs once, on the goroutine that sees the outcome: the
	// interactive goroutine when the turn ended, or the turn's own goroutine
	// when a busy command parked it behind another session.
	finish := func(out runOutcome) {
		res, turnErr := out.res, out.err
		suppressed := a.isTurnSuppressed(turnSeq)
		a.persistUsage(eng, attached)
		turnCancelled := turnCtx.Err() == context.Canceled
		if !suppressed {
			signals.clearCancel()
		}
		cancel()
		close(stopClock)
		<-clockDone
		if !suppressed {
			board.draw(a.term, true)
		}
		defer a.endActiveTurn(turnSeq, turnDone)
		if suppressed {
			// Nothing of the foreground is touched: the session that replaced
			// this turn owns the activity row, the undo stack, the cancel
			// signal and the stream printer by now.
			if host != nil {
				host.Broadcast(sharing.Event{Type: sharing.EventTurnDone, Actor: req.Actor, Error: i18n.T(a.lang, "cancelled")})
			}
			return
		}
		defer a.term.ShowActivity("")
		// A model chosen during the turn, however it ended, applies to the
		// next message; the engine is idle from here on.
		defer a.applyPendingModel()

		changes := tracker.changes(a.stderr)
		if turnErr == nil || len(eng.Messages) > msgCount || len(changes) > 0 {
			a.undoStack = append(a.undoStack, undoRecord{before: beforeMsgs, after: cloneMessages(eng.Messages), files: changes})
			a.redoStack = nil
		}
		if signals.isTerminated() {
			if host != nil {
				host.Broadcast(sharing.Event{Type: sharing.EventTurnDone, Actor: req.Actor, Error: i18n.T(a.lang, "cancelled")})
			}
			return
		}
		if turnErr != nil {
			sp.sp.Flush()
			var errText string
			var quotaErr *model.QuotaError
			switch {
			case errors.As(turnErr, &quotaErr):
				errText = quotaErr.Error()
			case turnCancelled || errors.Is(turnErr, context.Canceled):
				errText = i18n.T(a.lang, "cancelled")
			default:
				errText = turnErr.Error()
			}
			if turnCancelled || errors.Is(turnErr, context.Canceled) {
				fmt.Fprintln(a.stdout, errText)
			} else {
				ui.PrintError(a.stdout, errText)
			}
			if host != nil {
				host.Broadcast(sharing.Event{Type: sharing.EventTurnDone, Actor: req.Actor, Error: errText})
			}
			return
		}
		if !anyText && res != nil && strings.TrimSpace(res.Response) != "" {
			sp.OnTextDelta(res.Response + "\n")
			if host != nil {
				host.Broadcast(sharing.Event{Type: sharing.EventTextDelta, Delta: res.Response + "\n"})
			}
		} else if needsTrailingNewline {
			sp.OnTextDelta("\n")
			if host != nil {
				host.Broadcast(sharing.Event{Type: sharing.EventTextDelta, Delta: "\n"})
			}
		}
		a.bgTurnsMu.Lock()
		background := len(a.bgTurns)
		a.bgTurnsMu.Unlock()
		sp.sp.Finish(background)
		if host != nil {
			host.Broadcast(sharing.Event{Type: sharing.EventTurnDone, Actor: req.Actor})
		}
	}
	stopKeysOnce := sync.OnceFunc(func() {
		a.term.UnreadKeys(stopKeys())
	})
	select {
	case out := <-outcome:
		stopKeysOnce()
		finish(out)
	case <-parked:
		// A busy /new, /resume or /fork moved this turn to the background:
		// the interactive loop continues at once while the turn finishes on
		// its own goroutine, touching nothing of the session that replaced it.
		stopKeysOnce()
		go func() { finish(<-outcome) }()
	}
}

func (a *app) sharedApproveTool(ctx context.Context, toolName string, cap permissions.Capability, args json.RawMessage) (agent.ApprovalChoice, error) {
	host := a.turnShareHost(ctx)
	if host == nil || agent.MandatoryShellReview(ctx) || agent.MandatoryFileReview(ctx) || agent.MandatoryCallReview(ctx) || agent.RequiresUnsandboxed(ctx) {
		return a.approveTool(ctx, toolName, cap, args)
	}
	detail := a.approvalPreview(args)
	var localPrompt func(context.Context) (int, error)
	if a.term != nil && a.term.TTY() {
		localPrompt = func(appCtx context.Context) (int, error) {
			release, ok := a.turnInput(appCtx)
			if !ok {
				return 2, nil
			}
			defer release()
			return a.localApproval(appCtx, toolName, cap, args)
		}
	}
	choice, actor, err := host.RequestApproval(ctx, toolName, cap, detail, localPrompt)
	if errors.Is(err, sharing.ErrHostClosed) {
		// The host this turn asks through was closed under it, by the session
		// switch that parked the turn: the local path then answers as it does
		// for any turn that no longer owns the terminal.
		return a.approveTool(ctx, toolName, cap, args)
	}
	if err != nil {
		return agent.ApproveDeny, err
	}
	// Remote decisions are limited to 0..2 by Host.respond.
	if choice == 5 || choice == 6 {
		if actor != "host" || !agent.CanApproveUnsandboxed(ctx) {
			return agent.ApproveDeny, nil
		}
		if choice == 6 {
			if !agent.CanApproveUnsandboxedSession(ctx) {
				return agent.ApproveDeny, nil
			}
			return agent.ApproveUnsandboxedSession, nil
		}
		return agent.ApproveUnsandboxedOnce, nil
	}
	if actor != "" && actor != "host" {
		label := "deny"
		switch choice {
		case 0:
			label = "allow once"
		case 1:
			label = "allow session"
		}
		fmt.Fprintf(a.stdout, "  [%s] %s: %s\n", actor, label, toolName)
	}
	switch choice {
	case 0:
		return agent.ApproveOnce, nil
	case 1:
		return agent.ApproveSession, nil
	case 4:
		// Saving a global rule is a local act; only the host terminal offers it.
		if actor == "host" && agent.CanRememberAlways(ctx) {
			return agent.ApproveAlways, nil
		}
		return agent.ApproveDeny, nil
	default:
		return agent.ApproveDeny, nil
	}
}

func (a *app) sharedAskQuestion(ctx context.Context, req tools.QuestionRequest) (tools.QuestionResponse, error) {
	host := a.turnShareHost(ctx)
	if host == nil {
		return a.defaultAskQuestion(ctx, req)
	}
	var localPrompt func(context.Context) (tools.QuestionResponse, error)
	if a.term != nil && a.term.TTY() {
		localPrompt = func(qCtx context.Context) (tools.QuestionResponse, error) {
			release, ok := a.turnInput(qCtx)
			if !ok {
				return tools.QuestionResponse{}, context.Canceled
			}
			defer release()
			return a.term.AskQuestionContext(qCtx, req, a.lang)
		}
	}
	resp, _, err := host.RequestQuestion(ctx, req, localPrompt)
	if errors.Is(err, sharing.ErrHostClosed) {
		return a.defaultAskQuestion(ctx, req)
	}
	return resp, err
}

func (a *app) runRemoteClientTurn(prompt string) {
	if a.shareClient == nil {
		return
	}
	sendCtx, sendCancel := context.WithTimeout(a.bgCtx, 5*time.Second)
	_, err := a.shareClient.SendPrompt(sendCtx, prompt)
	sendCancel()
	if err != nil {
		if errors.Is(err, sharing.ErrHostClosed) {
			a.handleClientHostLost()
			if a.currentShareHost() != nil || a.shareClient != nil {
				a.runAgentTurn(prompt)
			} else {
				ui.PrintError(a.stdout, agent.ErrReadOnlySession.Error())
			}
			return
		}
		ui.PrintError(a.stdout, err.Error())
		return
	}

	waitCtx, waitCancel := context.WithCancel(a.bgCtx)
	defer waitCancel()
	cancelActive := func() {
		waitCancel()
		cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = a.shareClient.Cancel(cctx)
		ccancel()
	}
	turnSeq, turnDone := a.beginActiveTurn(waitCancel)
	defer a.endActiveTurn(turnSeq, turnDone)
	a.signals.setCancel(cancelActive)
	defer a.signals.clearCancel()

	for a.shareClient != nil {
		if a.signals.isTerminated() || a.isTurnSuppressed(turnSeq) {
			return
		}
		select {
		case <-waitCtx.Done():
			return
		case ev, ok := <-a.shareEvents:
			if a.isTurnSuppressed(turnSeq) {
				return
			}
			if !ok {
				a.handleClientHostLost()
				return
			}
			hostLost := a.renderSharedEvent(ev)
			if hostLost {
				a.handleClientHostLost()
				return
			}
			if ev.Type == sharing.EventCancel || (ev.Type == sharing.EventTurnDone && (ev.Actor == "" || ev.Actor == a.shareClient.ActorID)) {
				return
			}
		case err, ok := <-a.shareErrs:
			if a.isTurnSuppressed(turnSeq) {
				return
			}
			if !ok || err != nil {
				a.handleClientHostLost()
				return
			}
		case <-a.bgCtx.Done():
			return
		}
	}
}

func (a *app) renderSharedEvent(ev sharing.Event) (hostLost bool) {
	if ev.Seq > 0 && ev.Seq <= a.shareRender.lastRenderedSeq && ev.Type != sharing.EventSnapshot {
		return false
	}
	if ev.Seq > 0 {
		a.shareRender.lastRenderedSeq = ev.Seq
	}
	ensurePrinter := func() *liveStreamPrinter {
		if a.shareRender.sp == nil {
			a.shareRender.sp = a.livePrinter(a.term)
		}
		return a.shareRender.sp
	}

	switch ev.Type {
	case sharing.EventSnapshot:
		a.shareRender.turnActive = ev.Busy
		if ev.TotalUsage != nil {
			a.syncEngineUsage(*ev.TotalUsage)
		}
		if ev.Approval != nil {
			a.handleClientApprovalRequest(ev.Approval)
		}
		if ev.Question != nil {
			a.handleClientQuestionRequest(ev.Question)
		}
	case sharing.EventUserMessage:
		if a.shareClient == nil || ev.Actor != a.shareClient.ActorID {
			actor := strings.TrimSpace(ev.Actor)
			if actor == "" {
				actor = "host"
			}
			fmt.Fprintf(a.stdout, "[%s] %s\n", actor, ev.Prompt)
		}
	case sharing.EventTurnStart:
		a.shareRender.sp = a.livePrinter(a.term)
		a.shareRender.turnActive = true
		a.shareRender.anyText = false
		a.shareRender.needsNewline = false
		a.shareRender.cancelPrinted = false
	case sharing.EventThinkingDelta:
		ensurePrinter().OnThinkingDelta(ev.Delta)
	case sharing.EventThinkingDone:
		ensurePrinter().OnThinkingDone(ev.TotalChars, time.Duration(ev.ElapsedMS)*time.Millisecond)
		a.shareRender.needsNewline = false
	case sharing.EventTextDelta:
		ensurePrinter().OnTextDelta(ev.Delta)
		a.shareRender.anyText = true
		a.shareRender.needsNewline = !strings.HasSuffix(ev.Delta, "\n")
	case sharing.EventToolStart:
		ensurePrinter().OnToolStart(ev.ToolName, ev.ToolArgs)
		a.shareRender.needsNewline = false
	case sharing.EventToolEnd:
		var toolErr error
		if ev.ToolErr {
			toolErr = errors.New(ev.Error)
		}
		ensurePrinter().OnToolEnd(ev.ToolName, ev.ToolOutput, toolErr)
		a.shareRender.needsNewline = false
	case sharing.EventUsage:
		if ev.Usage != nil {
			ensurePrinter().OnUsage(*ev.Usage)
			if ev.Usage.PromptTokens > 0 || ev.Usage.CompletionTokens > 0 || ev.Usage.TotalTokens > 0 {
				a.shareRender.needsNewline = false
			}
		}
	case sharing.EventApprovalRequest:
		if ev.Approval != nil {
			a.handleClientApprovalRequest(ev.Approval)
		}
	case sharing.EventApprovalResolved:
		if ev.Approval != nil {
			label := "deny"
			switch ev.Decision {
			case 5:
				label = "unsandboxed once"
			case 0:
				label = "allow once"
			case 1:
				label = "allow session"
			}
			actor := ev.Actor
			if actor == "" {
				actor = "peer"
			}
			fmt.Fprintf(a.stdout, "  [%s] %s: %s\n", actor, label, ev.Approval.ToolName)
		}
	case sharing.EventQuestionRequest:
		if ev.Question != nil {
			a.handleClientQuestionRequest(ev.Question)
		}
	case sharing.EventCancel:
		if ev.TotalUsage != nil {
			a.syncEngineUsage(*ev.TotalUsage)
		}
		if a.shareRender.needsNewline && a.shareRender.sp != nil {
			a.shareRender.sp.OnTextDelta("\n")
		}
		if a.shareRender.turnActive && !a.shareRender.cancelPrinted {
			fmt.Fprintln(a.stdout, i18n.T(a.lang, "cancelled"))
			a.shareRender.cancelPrinted = true
		}
		a.shareRender.turnActive = false
		a.shareRender.needsNewline = false
		a.shareRender.sp = nil
	case sharing.EventTurnDone:
		if ev.TotalUsage != nil {
			a.syncEngineUsage(*ev.TotalUsage)
		} else if a.shareClient != nil {
			a.syncEngineUsage(a.shareClient.TotalUsage())
		}
		if a.shareRender.needsNewline && a.shareRender.sp != nil {
			a.shareRender.sp.OnTextDelta("\n")
		}
		if a.shareRender.sp != nil {
			a.shareRender.sp.sp.Finish(0)
		}
		if ev.Error != "" && !a.shareRender.cancelPrinted {
			fmt.Fprintln(a.stdout, ev.Error)
		}
		a.shareRender.turnActive = false
		a.shareRender.needsNewline = false
		a.shareRender.cancelPrinted = false
		a.shareRender.sp = nil
	case sharing.EventHostClosing:
		if ev.TotalUsage != nil {
			a.syncEngineUsage(*ev.TotalUsage)
		}
		return true
	}
	return false
}

func (a *app) handleClientApprovalRequest(req *sharing.PendingApproval) {
	if req == nil || a.shareClient == nil || a.term == nil || !a.term.TTY() {
		return
	}
	ctx, cancel := context.WithCancel(a.bgCtx)
	a.registerPendingClientPrompt(req.ID, cancel)
	choice, err := a.term.SelectApprovalContext(ctx, req.ToolName, req.Capability, req.Detail, a.lang)
	a.clearPendingClientPrompt(req.ID)
	cancel()
	if err != nil {
		return
	}
	sendCtx, sendCancel := context.WithTimeout(a.bgCtx, 5*time.Second)
	_ = a.shareClient.SendApproval(sendCtx, req.ID, choice)
	sendCancel()
}

func (a *app) handleClientQuestionRequest(req *sharing.PendingQuestion) {
	if req == nil || a.shareClient == nil || a.term == nil || !a.term.TTY() {
		return
	}
	ctx, cancel := context.WithCancel(a.bgCtx)
	a.registerPendingClientPrompt(req.ID, cancel)
	resp, err := a.term.AskQuestionContext(ctx, req.Request, a.lang)
	a.clearPendingClientPrompt(req.ID)
	cancel()
	if err != nil {
		return
	}
	sendCtx, sendCancel := context.WithTimeout(a.bgCtx, 5*time.Second)
	_ = a.shareClient.SendQuestion(sendCtx, req.ID, resp)
	sendCancel()
}

func (a *app) handleClientHostLost() {
	if a.shareClient == nil {
		return
	}
	inherited := a.effectiveUsage()
	sessionID := strings.TrimSpace(a.engine.SessionID)
	if a.store != nil && sessionID != "" {
		if meta, err := a.store.Get(sessionID); err == nil && meta != nil && meta.TotalUsage != nil {
			inherited = maxUsage(inherited, *meta.TotalUsage)
		}
	}
	a.syncEngineUsage(inherited)
	a.leaveSessionSharing()
	if a.signals != nil && a.signals.isTerminated() {
		return
	}
	if a.bgCtx == nil || a.bgCtx.Err() != nil {
		return
	}
	if sessionID == "" {
		return
	}
	var (
		link      *sharing.Link
		msgs      []model.Message
		recovered []store.WALEntry
		rev       int64
		err       error
	)
	deadline := time.Now().Add(2 * time.Second)
	for {
		link, msgs, recovered, rev, err = a.electSessionHost(sessionID)
		if !errors.Is(err, sharing.ErrHostLockHeld) || time.Now().After(deadline) {
			break
		}
		if (a.signals != nil && a.signals.isTerminated()) || a.bgCtx.Err() != nil {
			return
		}
		select {
		case <-time.After(25 * time.Millisecond):
		case <-a.bgCtx.Done():
			return
		}
	}
	if err != nil {
		a.engine.ReadOnlyHistory = true
		fmt.Fprintf(a.stderr, "warning: session sharing failover: %v\n", err)
		return
	}
	if a.store != nil {
		a.engine.Messages = msgs
		a.engine.Todos = tools.RestoreTodos(msgs)
		a.engine.StoreRevision = rev
	}
	if len(recovered) > 0 {
		fmt.Fprintf(a.stderr, "Recovered %d interrupted tool WAL record(s) into session %s.\n", len(recovered), sessionID)
	}
	a.applyShareLink(link, link.Mode == sharing.ModeHost)
}

func (a *app) sharingStatusLine() string {
	host := a.currentShareHost()
	switch {
	case host != nil:
		d := host.Descriptor()
		return fmt.Sprintf("host (%s, pid=%d)", d.Addr, d.PID)
	case a.shareClient != nil:
		d := a.shareClient.Descriptor()
		pid, ver := hostIdentity(d, a.shareClient)
		return fmt.Sprintf("attached (%s, host pid=%d, v%s)", d.Addr, pid, ver)
	default:
		return "local"
	}
}
