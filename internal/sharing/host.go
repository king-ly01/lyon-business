package sharing

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

var (
	ErrHostClosed = errors.New("host closed")
	ErrConflict   = errors.New("request no longer pending")
	ErrQueueFull  = errors.New("turn queue full")
)

type TurnRequest struct {
	Actor, Prompt string
	Local         bool
}

type HostConfig struct {
	SessionID    string
	Version      string
	OnTurn       func(ctx context.Context, req TurnRequest)
	OnCancel     func()
	OnCompact    func(ctx context.Context, actor string) (before, after int, err error)
	OnEffort     func(effort string) error
	CurrentUsage func() model.Usage
}

type Host struct {
	cfg       HostConfig
	desc      Descriptor
	server    *http.Server
	ctx       context.Context
	cancel    context.CancelFunc
	queue     chan TurnRequest
	closeOnce sync.Once
	closeErr  error

	mu       sync.Mutex
	workDone chan struct{}
	hostLock *os.File
	state    StateSnapshot
	usageGen uint64
	turns    int
	subs     map[chan []byte]struct{}
	pending  map[string]*pending
}

func NewHost(cfg HostConfig) (*Host, error) {
	if err := validateSessionID(cfg.SessionID); err != nil {
		return nil, err
	}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ver := strings.TrimSpace(cfg.Version)
	ctx, cancel := context.WithCancel(context.Background())
	h := &Host{cfg: cfg, ctx: ctx, cancel: cancel,
		desc:  Descriptor{SessionID: cfg.SessionID, PID: os.Getpid(), Version: ver, Addr: ln.Addr().String(), Token: hex.EncodeToString(key[:]), StartedAt: time.Now().UTC()},
		state: StateSnapshot{SessionID: cfg.SessionID, HostPID: os.Getpid(), HostVersion: ver},
		queue: make(chan TurnRequest, 16), subs: make(map[chan []byte]struct{}), pending: make(map[string]*pending),
		workDone: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/state", h.getState)
	mux.HandleFunc("GET /v1/events", h.events)
	mux.HandleFunc("POST /v1/messages", h.message)
	mux.HandleFunc("POST /v1/approvals", h.respond)
	mux.HandleFunc("POST /v1/questions", h.respond)
	mux.HandleFunc("POST /v1/compact", h.compact)
	mux.HandleFunc("POST /v1/effort", h.effort)
	mux.HandleFunc("POST /v1/cancel", h.cancelTurn)
	h.server = &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+h.desc.Token)) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})}
	go h.server.Serve(ln)
	go h.work()
	return h, nil
}

func (h *Host) Descriptor() Descriptor { return h.desc }
func (h *Host) SessionID() string      { return h.desc.SessionID }

// setHostLock hands the host the file holding the session's host lock, which
// Close releases after everything else has shut down.
func (h *Host) setHostLock(f *os.File) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hostLock = f
}

func nonZeroUsagePtr(u model.Usage) *model.Usage {
	if u.PromptTokens == 0 && u.CompletionTokens == 0 && u.TotalTokens == 0 {
		return nil
	}
	cp := u
	return &cp
}

func cloneUsagePtr(u *model.Usage) *model.Usage {
	if u == nil {
		return nil
	}
	cp := *u
	return &cp
}

// SetTotalUsage sets the cumulative session token usage exposed in state
// snapshots and terminal turn events when CurrentUsage is unset.
func (h *Host) SetTotalUsage(u model.Usage) {
	h.mu.Lock()
	h.state.TotalUsage = nonZeroUsagePtr(u)
	h.usageGen++
	h.mu.Unlock()
}

func (h *Host) SetBusy(b bool) {
	h.mu.Lock()
	h.state.Busy = b
	h.mu.Unlock()
}

func (h *Host) work() {
	defer close(h.workDone)
	for {
		select {
		case <-h.ctx.Done():
			return
		case req := <-h.queue:
			if h.ctx.Err() != nil {
				return
			}
			h.SetBusy(true)
			if h.cfg.OnTurn != nil {
				h.cfg.OnTurn(h.ctx, req)
			}
			h.mu.Lock()
			h.turns--
			h.state.Busy = false
			h.mu.Unlock()
		}
	}
}

func (h *Host) submit(req TurnRequest) (bool, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return false, errors.New("empty prompt")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() != nil {
		return false, ErrHostClosed
	}
	select {
	case h.queue <- req:
		queued := h.turns > 0 || h.state.Busy
		h.turns++
		return queued, nil
	default:
		return false, ErrQueueFull
	}
}

func (h *Host) SubmitLocalPrompt(prompt string) error {
	_, err := h.submit(TurnRequest{Actor: "host", Prompt: prompt, Local: true})
	return err
}

type message struct {
	Actor  string `json:"actor"`
	Prompt string `json:"prompt"`
}
type receipt struct {
	Accepted bool `json:"accepted"`
	Queued   bool `json:"queued"`
}

func (h *Host) message(w http.ResponseWriter, r *http.Request) {
	var m message
	if json.NewDecoder(r.Body).Decode(&m) != nil {
		w.WriteHeader(400)
		return
	}
	queued, err := h.submit(TurnRequest{Actor: m.Actor, Prompt: m.Prompt})
	switch err {
	case nil:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(receipt{Accepted: true, Queued: queued})
	case ErrHostClosed:
		w.WriteHeader(503)
	case ErrQueueFull:
		w.WriteHeader(429)
	default:
		w.WriteHeader(400)
	}
}

func (h *Host) snapshotStateAndSubscribe(subscribe bool) (StateSnapshot, chan []byte, error) {
	h.mu.Lock()
	if h.ctx.Err() != nil {
		h.mu.Unlock()
		return StateSnapshot{}, nil, ErrHostClosed
	}
	gen := h.usageGen
	getUsage := h.cfg.CurrentUsage
	if getUsage == nil {
		s := h.state
		s.TotalUsage = cloneUsagePtr(h.state.TotalUsage)
		var ch chan []byte
		if subscribe {
			ch = make(chan []byte, 256)
			h.subs[ch] = struct{}{}
		}
		h.mu.Unlock()
		return s, ch, nil
	}
	h.mu.Unlock()

	live := nonZeroUsagePtr(getUsage())

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() != nil {
		return StateSnapshot{}, nil, ErrHostClosed
	}
	s := h.state
	if h.usageGen == gen {
		s.TotalUsage = live
	} else {
		s.TotalUsage = cloneUsagePtr(h.state.TotalUsage)
	}
	var ch chan []byte
	if subscribe {
		ch = make(chan []byte, 256)
		h.subs[ch] = struct{}{}
	}
	return s, ch, nil
}

func (h *Host) getState(w http.ResponseWriter, r *http.Request) {
	state, _, err := h.snapshotStateAndSubscribe(false)
	if err != nil {
		w.WriteHeader(503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(state)
}

func (h *Host) applyUsageLocked(ev *Event, live *model.Usage, hasLive bool) {
	if ev.TotalUsage != nil {
		h.state.TotalUsage = nonZeroUsagePtr(*ev.TotalUsage)
		ev.TotalUsage = cloneUsagePtr(h.state.TotalUsage)
		h.usageGen++
		return
	}
	if hasLive {
		h.state.TotalUsage = live
		ev.TotalUsage = cloneUsagePtr(live)
		h.usageGen++
		return
	}
	if h.cfg.CurrentUsage == nil && ev.Type == EventUsage && ev.Usage != nil {
		var cur model.Usage
		if h.state.TotalUsage != nil {
			cur = *h.state.TotalUsage
		}
		cur.PromptTokens += ev.Usage.PromptTokens
		cur.CompletionTokens += ev.Usage.CompletionTokens
		cur.TotalTokens += ev.Usage.TotalTokens
		h.state.TotalUsage = nonZeroUsagePtr(cur)
		h.usageGen++
		return
	}
	if ev.Type == EventTurnDone || ev.Type == EventCancel || ev.Type == EventHostClosing {
		ev.TotalUsage = cloneUsagePtr(h.state.TotalUsage)
	}
}

// Broadcast sends ev to every subscriber. A turn end or cancel first fails any
// approval or question still waiting, since no answer can arrive in time.
func (h *Host) Broadcast(ev Event) {
	var live *model.Usage
	hasLive := false
	if ev.TotalUsage == nil && h.cfg.CurrentUsage != nil &&
		(ev.Type == EventTurnDone || ev.Type == EventCancel || ev.Type == EventHostClosing) {
		live = nonZeroUsagePtr(h.cfg.CurrentUsage())
		hasLive = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() != nil {
		return
	}
	if ev.Type == EventTurnDone || ev.Type == EventCancel {
		h.cancelPendingLocked(ev.Actor, context.Canceled)
	}
	h.applyUsageLocked(&ev, live, hasLive)
	h.broadcastLocked(ev)
}

// BroadcastCancel tells peers that actor cancelled the turn and fails every
// pending approval and question.
func (h *Host) BroadcastCancel(actor string) {
	h.Broadcast(Event{Type: EventCancel, Actor: actor})
}

// cancelPendingLocked resolves every pending approval and question with err.
func (h *Host) cancelPendingLocked(actor string, err error) {
	for id := range h.pending {
		h.resolveLocked(response{ID: id, Actor: actor, err: err})
	}
}

func (h *Host) broadcastLocked(ev Event) {
	h.state.LastSeq++
	ev.Seq = h.state.LastSeq
	ev.SessionID = h.SessionID()
	ev.Timestamp = time.Now().UTC()
	data, _ := json.Marshal(ev)
	for ch := range h.subs {
		select {
		case ch <- data:
		default:
			// Disconnect a stalled reader rather than silently skipping events.
			delete(h.subs, ch)
			close(ch)
		}
	}
}

func (h *Host) events(w http.ResponseWriter, r *http.Request) {
	s, ch, err := h.snapshotStateAndSubscribe(true)
	if err != nil {
		w.WriteHeader(503)
		return
	}
	defer func() { h.mu.Lock(); delete(h.subs, ch); h.mu.Unlock() }()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flush := http.NewResponseController(w)
	data, _ := json.Marshal(Event{
		Type:       EventSnapshot,
		Seq:        s.LastSeq,
		SessionID:  s.SessionID,
		Busy:       s.Busy,
		Approval:   s.PendingApproval,
		Question:   s.PendingQuestion,
		TotalUsage: s.TotalUsage,
		Timestamp:  time.Now().UTC(),
	})
	for {
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil || flush.Flush() != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case next, ok := <-ch:
			if !ok {
				return
			}
			data = next
		}
	}
}

type response struct {
	ID       string                  `json:"id"`
	Actor    string                  `json:"actor"`
	Decision *int                    `json:"decision,omitempty"`
	Answer   *tools.QuestionResponse `json:"answer,omitempty"`
	err      error
}

type pending struct {
	event  Event
	cancel context.CancelFunc
	result chan response
}

func (h *Host) respond(w http.ResponseWriter, r *http.Request) {
	var v response
	if json.NewDecoder(r.Body).Decode(&v) != nil {
		w.WriteHeader(400)
		return
	}
	approval := r.URL.Path == "/v1/approvals"
	if approval {
		if v.Decision == nil || *v.Decision < 0 || *v.Decision > 2 {
			w.WriteHeader(400)
			return
		}
		v.Answer = nil
	} else {
		if v.Answer == nil {
			w.WriteHeader(400)
			return
		}
		v.Decision = nil
	}
	h.mu.Lock()
	p := h.pending[v.ID]
	if p == nil || (p.event.Approval != nil) != approval {
		h.mu.Unlock()
		w.WriteHeader(409)
		return
	}
	h.resolveLocked(v)
	h.mu.Unlock()
	w.WriteHeader(200)
}

func (h *Host) resolveLocked(v response) {
	p := h.pending[v.ID]
	if p == nil {
		return
	}
	delete(h.pending, v.ID)
	p.cancel()
	ev := p.event
	ev.Actor = v.Actor
	if v.err != nil {
		ev.Error = v.err.Error()
	}
	if ev.Approval != nil {
		h.state.PendingApproval = nil
		ev.Type = EventApprovalResolved
		if v.Decision != nil {
			ev.Decision = *v.Decision
		}
	} else {
		h.state.PendingQuestion = nil
		ev.Type = EventQuestionResolved
		ev.Answer = v.Answer
	}
	h.broadcastLocked(ev)
	p.result <- v
}

type actorRequest struct {
	Actor string `json:"actor"`
}

type effortRequest struct {
	Effort string `json:"effort"`
}

// accepting reports whether the host still serves requests, writing 503 if not.
func (h *Host) accepting(w http.ResponseWriter) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return false
	}
	return true
}

// decodeBody reads v from the request body, writing 400 for malformed JSON
// and, unless allowEOF is set, for an empty body.
func decodeBody(w http.ResponseWriter, r *http.Request, v any, allowEOF bool) bool {
	dec := json.NewDecoder(r.Body)
	err := dec.Decode(v)
	if allowEOF && errors.Is(err, io.EOF) {
		return true
	}
	if err != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		w.WriteHeader(http.StatusBadRequest)
		return false
	}
	return true
}

func (h *Host) compact(w http.ResponseWriter, r *http.Request) {
	if !h.accepting(w) {
		return
	}
	var req actorRequest
	if !decodeBody(w, r, &req, true) {
		return
	}
	if h.cfg.OnCompact == nil {
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	// Compaction stops when the client disconnects or the host closes.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(h.ctx, cancel)()
	before, after, err := h.cfg.OnCompact(ctx, req.Actor)
	res := CompactResult{Before: before, After: after}
	if err != nil {
		res.Error = err.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(res)
}

func (h *Host) effort(w http.ResponseWriter, r *http.Request) {
	if !h.accepting(w) {
		return
	}
	var req effortRequest
	if !decodeBody(w, r, &req, false) {
		return
	}
	if h.cfg.OnEffort == nil {
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	if err := h.cfg.OnEffort(req.Effort); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// cancelTurn fails every pending approval or question and asks the host to stop
// the turn. Peers learn of the stop from the host's own cancel broadcast.
func (h *Host) cancelTurn(w http.ResponseWriter, r *http.Request) {
	if !h.accepting(w) {
		return
	}
	var req actorRequest
	if !decodeBody(w, r, &req, true) {
		return
	}
	h.mu.Lock()
	live := h.ctx.Err() == nil
	if live {
		h.cancelPendingLocked(req.Actor, context.Canceled)
	}
	h.mu.Unlock()
	if !live {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if h.cfg.OnCancel != nil {
		h.cfg.OnCancel()
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Host) request(ctx context.Context, id string, ev Event, local func(context.Context) response) response {
	h.mu.Lock()
	if err := ctx.Err(); err != nil {
		h.mu.Unlock()
		return response{err: err}
	}
	if h.ctx.Err() != nil {
		h.mu.Unlock()
		return response{err: ErrHostClosed}
	}
	if ev.Approval != nil && h.state.PendingApproval != nil || ev.Question != nil && h.state.PendingQuestion != nil {
		h.mu.Unlock()
		return response{err: ErrConflict}
	}
	promptCtx, cancel := context.WithCancel(ctx)
	p := &pending{event: ev, cancel: cancel, result: make(chan response, 1)}
	h.pending[id] = p
	if ev.Approval != nil {
		h.state.PendingApproval = ev.Approval
	} else {
		h.state.PendingQuestion = ev.Question
	}
	h.broadcastLocked(ev)
	h.mu.Unlock()
	finish := func(v response) {
		h.mu.Lock()
		v.ID = id
		h.resolveLocked(v)
		h.mu.Unlock()
	}
	var localDone chan struct{}
	if local != nil {
		localDone = make(chan struct{})
		go func() {
			defer close(localDone)
			v := local(promptCtx)
			if promptCtx.Err() == nil {
				v.Actor = "host"
				finish(v)
			}
		}()
	}
	var out response
	select {
	case out = <-p.result:
	case <-ctx.Done():
		finish(response{err: ctx.Err()})
		out = <-p.result
	}
	if localDone != nil {
		<-localDone
	}
	return out
}

func (h *Host) RequestApproval(ctx context.Context, toolName string, cap permissions.Capability, detail string, localPrompt func(context.Context) (int, error)) (int, string, error) {
	a := &PendingApproval{ID: rand.Text(), ToolName: toolName, Capability: cap, Detail: detail}
	var local func(context.Context) response
	if localPrompt != nil {
		local = func(c context.Context) response {
			d, err := localPrompt(c)
			return response{Decision: &d, err: err}
		}
	}
	v := h.request(ctx, a.ID, Event{Type: EventApprovalRequest, Approval: a}, local)
	if v.Decision == nil {
		return 0, v.Actor, v.err
	}
	return *v.Decision, v.Actor, v.err
}

func (h *Host) RequestQuestion(ctx context.Context, req tools.QuestionRequest, localPrompt func(context.Context) (tools.QuestionResponse, error)) (tools.QuestionResponse, string, error) {
	q := &PendingQuestion{ID: rand.Text(), Request: req}
	var local func(context.Context) response
	if localPrompt != nil {
		local = func(c context.Context) response {
			a, err := localPrompt(c)
			return response{Answer: &a, err: err}
		}
	}
	v := h.request(ctx, q.ID, Event{Type: EventQuestionRequest, Question: q}, local)
	if v.Answer == nil {
		return tools.QuestionResponse{}, v.Actor, v.err
	}
	return *v.Answer, v.Actor, v.err
}

func (h *Host) Close() error {
	h.closeOnce.Do(func() {
		var live *model.Usage
		hasLive := false
		if h.cfg.CurrentUsage != nil {
			live = nonZeroUsagePtr(h.cfg.CurrentUsage())
			hasLive = true
		}
		h.mu.Lock()
		h.cancel()
		h.cancelPendingLocked("", ErrHostClosed)
		ev := Event{Type: EventHostClosing}
		h.applyUsageLocked(&ev, live, hasLive)
		h.broadcastLocked(ev)
		for ch := range h.subs {
			close(ch)
			delete(h.subs, ch)
		}
		h.mu.Unlock()
		if h.workDone != nil {
			<-h.workDone
		}
		err := WithSessionLock(h.SessionID(), func(dir string) error { return RemoveDescriptorIfMatchLocked(dir, h.SessionID(), h.desc.Token) })
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		shutdownErr := h.server.Shutdown(ctx)
		if shutdownErr != nil {
			h.server.Close()
		}
		// Release the host lock last so a successor never overlaps this listener.
		h.mu.Lock()
		lock := h.hostLock
		h.hostLock = nil
		h.mu.Unlock()
		h.closeErr = errors.Join(err, shutdownErr, releaseLockFile(lock))
	})
	return h.closeErr
}
