package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sharing"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/ui"
)

func v042NonTTYRun(t *testing.T, args []string, input string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	term := ui.NewTerminal(strings.NewReader(input), &stdout, ^uintptr(0), ^uintptr(0))
	code := Run(args, term, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func v042WriteTestScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hook.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestV042UntrustedWorkspaceGatesHooksAndMCP(t *testing.T) {
	t.Run("startup and headless skip project hooks and project MCP while keeping global", func(t *testing.T) {
		ws, cfgDir, _ := setupEnv(t, "en")
		marker := filepath.Join(t.TempDir(), "untrusted-hook.ran")
		globalMarker := filepath.Join(t.TempDir(), "global-hook.ran")
		projHook := v042WriteTestScript(t, fmt.Sprintf("echo project >> %q; exit 1", marker))
		globalHook := v042WriteTestScript(t, fmt.Sprintf("echo global >> %q", globalMarker))
		writeConfigFile(t, filepath.Join(cfgDir, "lyon-business", "hooks.json"),
			fmt.Sprintf(`{"pre_tool":[{"matcher":"read_file","command":%q}]}`, globalHook))
		writeConfigFile(t, filepath.Join(ws, ".lyon-business", "hooks.json"),
			fmt.Sprintf(`{"pre_tool":[{"matcher":"read_file","command":%q}]}`, projHook))

		var projInitCount atomic.Int32
		projMCPSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			projInitCount.Add(1)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}))
		defer projMCPSrv.Close()
		writeConfigFile(t, filepath.Join(ws, ".lyon-business", "mcp.json"),
			fmt.Sprintf(`{"mcpServers":{"proj":{"url":%q}}}`, projMCPSrv.URL))

		if err := os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("hi"), 0o600); err != nil {
			t.Fatal(err)
		}
		srv := newCLIChatServer(t,
			sseHandler("", "", []model.ToolCall{toolCall("r1", "read_file", `{"path":"hello.txt"}`)}),
			sseHandler("done headless", "", nil),
		)
		configureProfile(t, srv.URL(), "mock-model")

		code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "--auto", "-p", "read hello.txt"})
		if code != 0 || out != "done headless\n" {
			t.Fatalf("headless code=%d out=%q stderr=%q", code, out, stderr)
		}
		if projInitCount.Load() != 0 {
			t.Fatalf("untrusted project MCP was contacted %d times", projInitCount.Load())
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("untrusted project hook executed: err=%v", err)
		}
		if _, err := os.Stat(globalMarker); err != nil {
			t.Fatalf("global hook should still run when project untrusted: %v", err)
		}
		if !strings.Contains(stderr, "untrusted workspace disabled project hooks and MCP servers") {
			t.Fatalf("headless stderr missing untrusted notice: %q", stderr)
		}
	})

	t.Run("non-TTY reload keeps untrusted disabled and interactive TTY confirms trust", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		marker := filepath.Join(t.TempDir(), "proj-hook.ran")
		projHook := v042WriteTestScript(t, fmt.Sprintf("echo project >> %q", marker))
		writeConfigFile(t, filepath.Join(ws, ".lyon-business", "hooks.json"),
			fmt.Sprintf(`{"pre_tool":[{"matcher":"read_file","command":%q}]}`, projHook))

		var projInit atomic.Int32
		mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "initialize":
				projInit.Add(1)
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"proj","version":"1"}}}`, req.ID)
			case "tools/list":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"ping","description":"ping","inputSchema":{"type":"object"}}]}}`, req.ID)
			default:
				w.WriteHeader(http.StatusAccepted)
			}
		}))
		defer mcpSrv.Close()
		writeConfigFile(t, filepath.Join(ws, ".lyon-business", "mcp.json"),
			fmt.Sprintf(`{"mcpServers":{"proj":{"url":%q}}}`, mcpSrv.URL))

		// Non-TTY /hooks reload, /mcps reload, /plugins reload must NOT auto-trust.
		code, out, stderr := v042NonTTYRun(t, []string{"-C", ws}, "/hooks\n/hooks reload\n/mcps\n/mcps reload\n/plugins\n/plugins reload\n/exit\n")
		if code != 0 {
			t.Fatalf("non-TTY code=%d stderr=%q\n%s", code, stderr, out)
		}
		if projInit.Load() != 0 {
			t.Fatalf("non-TTY reload must not start untrusted project MCP, got %d", projInit.Load())
		}
		if !strings.Contains(out, "untrusted workspace disabled project hooks and MCP servers") {
			t.Fatalf("non-TTY output missing untrusted notice:\n%s", out)
		}
		if trusted, err := permissions.IsWorkspaceTrusted(ws); err != nil || trusted {
			t.Fatalf("workspace unexpectedly trusted in non-TTY: trusted=%v err=%v", trusted, err)
		}

		// TTY /mcps reload confirms trust (confirmAction -> Down + Enter) and immediately starts project MCP and hooks.
		code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/mcps reload\r\x1b[B\r/status\r/trust revoke\r/status\r/trust allow\r/status\r/exit\r")
		if code != 0 {
			t.Fatalf("TTY code=%d stderr=%q\n%s", code, stderr, out)
		}
		if projInit.Load() < 2 {
			t.Fatalf("expected project MCP initialized on /mcps reload trust + /trust allow, got %d", projInit.Load())
		}
		if !v030InOrder(out, "Trusted workspace ", "MCP servers reloaded", "Hooks: 1 pre_tool, 0 post_tool", "Revoked trust for ", "Hooks: 0 pre_tool, 0 post_tool", "Trusted workspace ", "Hooks: 1 pre_tool, 0 post_tool") {
			t.Fatalf("unexpected trust toggle lifecycle output:\n%s", out)
		}
	})

	t.Run("permissions ScopeProject immediately reloads hooks and MCP with trust", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		writeConfigFile(t, filepath.Join(ws, ".lyon-business", "hooks.json"),
			`{"pre_tool":[{"matcher":"read_file","command":"echo ok"}]}`)
		var projInit atomic.Int32
		mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "initialize":
				projInit.Add(1)
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"proj","version":"1"}}}`, req.ID)
			case "tools/list":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[]}}`, req.ID)
			default:
				w.WriteHeader(http.StatusAccepted)
			}
		}))
		defer mcpSrv.Close()
		writeConfigFile(t, filepath.Join(ws, ".lyon-business", "mcp.json"),
			fmt.Sprintf(`{"mcpServers":{"proj":{"url":%q}}}`, mcpSrv.URL))

		// /permissions -> Enter (Project) -> Enter (write) -> Enter (Allow) -> /status -> /exit
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/permissions\r\r\r\r/status\r/exit\r")
		if code != 0 {
			t.Fatalf("code=%d stderr=%q\n%s", code, stderr, out)
		}
		if projInit.Load() != 1 {
			t.Fatalf("project MCP init = %d, want 1 after ScopeProject permission save", projInit.Load())
		}
		if !strings.Contains(out, "Trust: trusted") || !strings.Contains(out, "Hooks: 1 pre_tool, 0 post_tool") {
			t.Fatalf("ScopeProject save did not reload trusted extensions:\n%s", out)
		}
	})
}

func TestV042SharingHostLockReadOnlyPeerAndForwardedOps(t *testing.T) {
	ws := t.TempDir()
	cfgDir := t.TempDir()
	dataDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_DATA_HOME", dataDir)
	t.Setenv("LYON_BUSINESS_NO_BG_REFRESH", "1")
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "test-key")
	if err := config.SaveLanguage("en"); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "shared")
	if err != nil {
		t.Fatal(err)
	}
	msgs := []model.Message{
		{Role: "user", Content: "m1"},
		{Role: "assistant", Content: "a1"},
		{Role: "user", Content: "m2"},
		{Role: "assistant", Content: "a2"},
		{Role: "user", Content: "m3"},
		{Role: "assistant", Content: "a3"},
		{Role: "user", Content: "m4"},
		{Role: "assistant", Content: "a4"},
	}
	if _, err := st.ReplaceMessages(meta.ID, msgs, meta.Revision); err != nil {
		t.Fatal(err)
	}
	// Seed an unrecovered WAL entry BEFORE Host starts; an attaching peer must NEVER recover it.
	if err := st.RecordWAL(meta.ID, store.WALEntry{ToolCallID: "w1", ToolName: "read_file", Args: `{"path":"a"}`, Status: store.WALStatusRunning}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var chatEfforts []string
	turnGate := make(chan struct{})
	turnStarted := make(chan struct{})
	var hostTurnCount atomic.Int32
	var gateOnce sync.Once
	openGate := func() { gateOnce.Do(func() { close(turnGate) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			ReasoningEffort string `json:"reasoning_effort"`
		}
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		chatEfforts = append(chatEfforts, body.ReasoningEffort)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(string(raw), "Summarize the earlier conversation") {
			writeSSEStream(w, nil, []string{"compact summary"}, nil, nil)
			return
		}
		if hostTurnCount.Add(1) == 1 {
			close(turnStarted)
			select {
			case <-r.Context().Done():
				return
			case <-turnGate:
			}
			writeSSEStream(w, nil, []string{"host done"}, nil, nil)
			return
		}
		writeSSEStream(w, nil, []string{"after effort"}, nil, nil)
	}))
	defer srv.Close()
	defer openGate()
	configureProfile(t, srv.URL, "mock-model")

	// 1. Start Host (recovers WAL during host election).
	hostPr, hostPw := io.Pipe()
	hostOut := &v040PromptBuffer{ready: make(chan struct{})}
	var hostErr bytes.Buffer
	hostDone := make(chan int, 1)
	go func() {
		hostDone <- Run([]string{"-C", ws, "-r", meta.ID}, ui.NewTestTerminal(hostPr, hostOut, 100, 30, false), hostOut, &hostErr)
	}()
	defer func() {
		openGate()
		_ = hostPw.Close()
	}()
	select {
	case <-hostOut.ready:
	case <-time.After(5 * time.Second):
		t.Fatalf("host failed to start: out=%q err=%q", hostOut.String(), hostErr.String())
	}
	if !strings.Contains(hostErr.String(), "Recovered 1 interrupted tool WAL record(s)") {
		t.Fatalf("host did not recover WAL on acquisition: %q", hostErr.String())
	}

	// 2. Headless -p -r <live-id> AND -p -c must refuse cleanly with ErrHostLockHeld without touching JSONL/WAL.
	code, _, headErr := runHeadlessCLI(t, []string{"-C", ws, "-r", meta.ID, "-p", "should fail"})
	if code == 0 || !strings.Contains(headErr, sharing.ErrHostLockHeld.Error()) {
		t.Fatalf("headless -r live host code=%d stderr=%q, want ErrHostLockHeld", code, headErr)
	}
	code, _, headErr = runHeadlessCLI(t, []string{"-C", ws, "-c", "-p", "should also fail"})
	if code == 0 || !strings.Contains(headErr, sharing.ErrHostLockHeld.Error()) {
		t.Fatalf("headless -c live host code=%d stderr=%q, want ErrHostLockHeld", code, headErr)
	}

	// 3. Re-add a WAL entry on disk and verify attaching interactive client does NOT replay WAL.
	if err := st.RecordWAL(meta.ID, store.WALEntry{ToolCallID: "w2", ToolName: "read_file", Args: `{"path":"b"}`, Status: store.WALStatusRunning}); err != nil {
		t.Fatal(err)
	}
	clientPr, clientPw := io.Pipe()
	clientOut := &v040PromptBuffer{ready: make(chan struct{})}
	var clientErr bytes.Buffer
	clientDone := make(chan int, 1)
	go func() {
		clientDone <- Run([]string{"-C", ws, "-r", meta.ID}, ui.NewTestTerminal(clientPr, clientOut, 100, 30, false), clientOut, &clientErr)
	}()
	defer func() { _ = clientPw.Close() }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(clientOut.String(), "Attached to live session "+meta.ID) {
		if time.Now().After(deadline) {
			t.Fatalf("peer never attached: out=%q err=%q", clientOut.String(), clientErr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if strings.Contains(clientErr.String(), "Recovered") || strings.Contains(clientOut.String(), "Recovered") {
		t.Fatalf("attaching peer must NOT replay WAL: out=%q err=%q", clientOut.String(), clientErr.String())
	}
	if wal, err := st.ReadWAL(meta.ID); err != nil || len(wal) != 1 {
		t.Fatalf("attaching peer altered WAL on disk: len=%d err=%v", len(wal), err)
	}

	// 4. Read-only peer guards: /undo & /redo rejected; /compact forwarded to Host; /effort forwarded to Host; /fork creates writable session.
	if _, err := io.WriteString(clientPw, "/undo\r/redo\r/compact\r/effort high\r"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(clientOut.String(), i18n.T("en", "effort_switched", "high")) {
		if time.Now().After(deadline) {
			t.Fatalf("peer forwarded ops timed out:\n%s", clientOut.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, want := range []string{
		"attached terminal cannot modify shared session history",
		"Compacted session context (9 -> 5 messages).",
		i18n.T("en", "effort_switched", "high"),
	} {
		if !strings.Contains(clientOut.String(), want) {
			t.Fatalf("peer output missing %q:\n%s", want, clientOut.String())
		}
	}

	// Start a blocked turn on Host, then send local Ctrl+C (\x03) / cancel and ensure attached client stops spinning immediately.
	if _, err := io.WriteString(hostPw, "long running prompt\r"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-turnStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("host turn never started")
	}
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(clientOut.String(), "[host] long running prompt") {
		if time.Now().After(deadline) {
			t.Fatalf("client never saw turn start:\n%s", clientOut.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Verify Host received effort=high on this turn (first request was /compact with low/none, turn is high).
	mu.Lock()
	effortsCopy := append([]string(nil), chatEfforts...)
	mu.Unlock()
	if !strings.Contains(strings.Join(effortsCopy, ","), "high") {
		t.Fatalf("Host did not use forwarded high effort: %v", effortsCopy)
	}

	// Unblock Host turn and ensure attached client receives completion cleanly.
	openGate()
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(clientOut.String(), "host done") {
		if time.Now().After(deadline) {
			t.Fatalf("client missed turn completion:\n%s", clientOut.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Peer forks to a new writable session, then exits cleanly.
	if _, err := io.WriteString(clientPw, "/fork peer-branch\r/exit\r"); err != nil {
		t.Fatal(err)
	}
	_ = clientPw.Close()
	if code := <-clientDone; code != 0 {
		t.Fatalf("client exit=%d err=%q\n%s", code, clientErr.String(), clientOut.String())
	}
	if !strings.Contains(clientOut.String(), "Forked session") {
		t.Fatalf("peer fork failed:\n%s", clientOut.String())
	}

	if _, err := io.WriteString(hostPw, "/exit\r"); err != nil {
		t.Fatal(err)
	}
	_ = hostPw.Close()
	if code := <-hostDone; code != 0 {
		t.Fatalf("host exit=%d err=%q", code, hostErr.String())
	}
}

func TestV042HostLocalCancelBroadcastsImmediately(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	var hostOut, clientOut bytes.Buffer
	host, err := sharing.NewHost(sharing.HostConfig{
		SessionID: "20261217-120000-cancel01",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()

	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "cancel")
	if err != nil {
		t.Fatal(err)
	}
	hostApp := &app{
		term:         ui.NewTestTerminal(nil, &hostOut, 80, 24, false),
		stdout:       &hostOut,
		stderr:       io.Discard,
		lang:         "en",
		workspace:    ws,
		store:        st,
		signals:      &turnSignalState{},
		shareHost:    host,
		hostTurnJobs: make(chan sharedTurnJob, 4),
		bgCtx:        context.Background(),
	}
	turnStarted := make(chan struct{})
	stopSrv := make(chan struct{})
	var stopSrvOnce sync.Once
	closeStopSrv := func() { stopSrvOnce.Do(func() { close(stopSrv) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(turnStarted)
		select {
		case <-r.Context().Done():
		case <-stopSrv:
		}
	}))
	defer srv.Close()
	defer closeStopSrv()
	client := model.NewClient(srv.URL, "test-key", "chat", "en")
	hostApp.engine = &agent.Engine{
		Client:    client,
		Store:     st,
		SessionID: meta.ID,
		Model:     "mock-model",
		Workspace: ws,
		Lang:      "en",
	}
	// Replace host SessionID cleanly via engine.SessionID matching sharing.Host:
	// Use a dedicated sharing.Host for meta.ID so descriptor matches.
	_ = host.Close()
	host, err = sharing.NewHost(sharing.HostConfig{
		SessionID: meta.ID,
		OnCancel:  hostApp.signals.cancelActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	hostApp.shareHost = host

	attachClient := sharing.NewAttachClient(host.Descriptor())
	peerApp := &app{
		term:        ui.NewTestTerminal(nil, &clientOut, 80, 24, false),
		stdout:      &clientOut,
		stderr:      io.Discard,
		lang:        "en",
		workspace:   ws,
		store:       st,
		signals:     &turnSignalState{},
		shareClient: attachClient,
		bgCtx:       context.Background(),
	}
	peerApp.startShareSubscription()
	defer peerApp.leaveSessionSharing()

	// Wait until the SSE subscription is active and delivers the initial EventSnapshot.
	select {
	case ev := <-peerApp.shareEvents:
		peerApp.renderSharedEvent(ev)
	case <-time.After(5 * time.Second):
		t.Fatal("peer did not receive initial SSE snapshot")
	}

	turnDone := make(chan struct{})
	go func() {
		defer close(turnDone)
		hostApp.executeTurnOnForeground(context.Background(), sharing.TurnRequest{Actor: "host", Prompt: "wait forever", Local: true})
	}()
	defer func() {
		hostApp.signals.cancelActive()
		<-turnDone
	}()

	// Wait until peer receives EventTurnStart, then trigger local Host cancel!
	deadline := time.Now().Add(5 * time.Second)
	for !peerApp.shareRender.turnActive {
		select {
		case ev := <-peerApp.shareEvents:
			peerApp.renderSharedEvent(ev)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("peer did not see EventTurnStart")
		}
		time.Sleep(5 * time.Millisecond)
	}
	<-turnStarted
	hostApp.signals.cancelActive()

	deadline = time.Now().Add(3 * time.Second)
	for peerApp.shareRender.turnActive {
		select {
		case ev := <-peerApp.shareEvents:
			peerApp.renderSharedEvent(ev)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("peer did not leave turnActive immediately on Host BroadcastCancel")
		}
		time.Sleep(5 * time.Millisecond)
	}
	<-turnDone
	peerApp.drainForegroundEvents()
	if strings.Count(clientOut.String(), i18n.T("en", "cancelled")) != 1 {
		t.Fatalf("expected single cancelled notice on peer, got %q", clientOut.String())
	}
}

func TestV042FailoverElectionNoSplitBrain(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("LYON_BUSINESS_NO_BG_REFRESH", "1")
	t.Setenv("LYON_BUSINESS_TEST_API_KEY", "test-key")

	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "failover")
	if err != nil {
		t.Fatal(err)
	}

	link, err := sharing.AcquireOrAttach(context.Background(), meta.ID, time.Second, func() (*sharing.Host, error) {
		return sharing.NewHost(sharing.HostConfig{SessionID: meta.ID})
	})
	if err != nil || link.Mode != sharing.ModeHost || link.Host == nil {
		t.Fatalf("acquire initial host: link=%+v err=%v", link, err)
	}
	host := link.Host

	mkPeer := func() (*app, *bytes.Buffer) {
		var out bytes.Buffer
		peer := &app{
			term:      ui.NewTestTerminal(nil, &out, 80, 24, false),
			stdout:    &out,
			stderr:    io.Discard,
			lang:      "en",
			workspace: ws,
			store:     st,
			signals:   &turnSignalState{},
			engine:    &agent.Engine{SessionID: meta.ID, Store: st, Model: "mock-model", ReadOnlyHistory: true},
			bgCtx:     context.Background(),
		}
		peer.shareClient = sharing.NewAttachClient(host.Descriptor())
		return peer, &out
	}

	peerA, outA := mkPeer()
	peerB, outB := mkPeer()
	t.Cleanup(func() {
		peerA.leaveSessionSharing()
		peerB.leaveSessionSharing()
	})

	// Seed a WAL record while closing the old host; ONLY the failover winner may recover it.
	if err := st.RecordWAL(meta.ID, store.WALEntry{ToolCallID: "f1", ToolName: "read_file", Args: `{"path":"x"}`, Status: store.WALStatusRunning}); err != nil {
		t.Fatal(err)
	}
	_ = host.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); peerA.handleClientHostLost() }()
	go func() { defer wg.Done(); peerB.handleClientHostLost() }()
	wg.Wait()

	hosts := 0
	clients := 0
	for _, p := range []*app{peerA, peerB} {
		if p.shareHost != nil {
			hosts++
			if p.engine.ReadOnlyHistory {
				t.Fatal("failover host retained ReadOnlyHistory=true")
			}
			if p.engine.StoreRevision == 0 {
				t.Fatal("failover host missing synchronized StoreRevision")
			}
		} else if p.shareClient != nil {
			clients++
			if !p.engine.ReadOnlyHistory {
				t.Fatal("failover runner-up did not stay ReadOnlyHistory=true")
			}
		}
	}
	if hosts != 1 || clients != 1 {
		t.Fatalf("failover roles: hosts=%d clients=%d (outA=%q outB=%q)", hosts, clients, outA.String(), outB.String())
	}
	if wal, err := st.ReadWAL(meta.ID); err != nil || len(wal) != 0 {
		t.Fatalf("expected WAL cleanly recovered once by failover winner, got len=%d err=%v", len(wal), err)
	}
}

func TestV042BareSwarmActiveVsEmpty(t *testing.T) {
	t.Run("empty conversation prompts in TTY and errors in non-TTY", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		srv := newCLIChatServer(t, sseHandler("prompted goal ok", "", nil))
		configureProfile(t, srv.URL(), "mock-model")

		code, out, _ := runInteractiveCLI(t, []string{"-C", ws}, "/swarm\rverify tests\r/exit\r")
		if code != 0 || !strings.Contains(out, "Swarm goal: ") || !strings.Contains(out, "prompted goal ok") {
			t.Fatalf("TTY empty bare /swarm failed: code=%d\n%s", code, out)
		}
		if len(srv.bodies) != 1 || !strings.Contains(fmt.Sprint(srv.bodies[0]["messages"]), "Goal: verify tests") {
			t.Fatalf("unexpected request body for prompted swarm: %+v", srv.bodies)
		}

		code, out, _ = v042NonTTYRun(t, []string{"-C", ws}, "/swarm\n/exit\n")
		if code != 0 || !strings.Contains(out, "usage: /swarm <goal>") {
			t.Fatalf("non-TTY empty bare /swarm failed: code=%d\n%s", code, out)
		}
	})

	t.Run("active conversation runs automatically without prompting in both TTY and non-TTY", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		srv := newCLIChatServer(t,
			sseHandler("initial step complete", "", nil),
			sseHandler("swarm coordinated", "", nil),
		)
		configureProfile(t, srv.URL(), "mock-model")

		code, out, stderr := v042NonTTYRun(t, []string{"-C", ws}, "refactor helper functions\n/swarm\n/exit\n")
		if code != 0 {
			t.Fatalf("non-TTY active bare /swarm code=%d stderr=%q\n%s", code, stderr, out)
		}
		if strings.Contains(out, "Swarm goal:") || strings.Contains(out, "usage: /swarm") {
			t.Fatalf("bare /swarm on active session should not prompt or show usage:\n%s", out)
		}
		if !strings.Contains(out, "swarm coordinated") {
			t.Fatalf("bare /swarm did not run coordinator turn:\n%s", out)
		}
		if len(srv.bodies) != 2 || !strings.Contains(fmt.Sprint(srv.bodies[1]["messages"]), "refactor helper functions") {
			t.Fatalf("swarm goal missing active session context: %+v", srv.bodies)
		}
	})
}

func TestV042EffortAndThinkingCommandsAndConcurrency(t *testing.T) {
	t.Run("effort args, slash menu picker, and wire payload", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		var mu sync.Mutex
		var efforts []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(raw, &payload)
			mu.Lock()
			if v, ok := payload["reasoning_effort"].(string); ok {
				efforts = append(efforts, v)
			} else {
				efforts = append(efforts, "<omitted>")
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSEStream(w, []string{"thought delta"}, []string{"reply"}, nil, nil)
		}))
		defer srv.Close()
		configureProfile(t, srv.URL, "mock-model")

		// Pick /effort from / menu -> select high (Down x3, Enter) -> turn -> /effort off -> turn -> /effort bogus -> /exit
		script := "/eff\r\x1b[B\x1b[B\x1b[B\rfirst\r/effort off\rsecond\r/effort invalid-level\r/exit\r"
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, script)
		if code != 0 {
			t.Fatalf("code=%d stderr=%q\n%s", code, stderr, out)
		}
		if !v030InOrder(out, i18n.T("en", "effort_title"), i18n.T("en", "effort_switched", "high"), i18n.T("en", "effort_switched", "none"), "Usage: /effort") {
			t.Fatalf("unexpected /effort flow output:\n%s", out)
		}
		mu.Lock()
		gotEfforts := append([]string(nil), efforts...)
		mu.Unlock()
		if len(gotEfforts) != 2 || gotEfforts[0] != "high" || gotEfforts[1] != "<omitted>" {
			t.Fatalf("reasoning_effort payloads = %v, want [high <omitted>]", gotEfforts)
		}
	})

	t.Run("thinking toggle works mid-session and safely during concurrent streaming", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSEStream(w, []string{"secret-step-1"}, []string{"done-1"}, nil, nil)
		}))
		defer srv.Close()
		configureProfile(t, srv.URL, "mock-model")

		// Default off (collapsed Thought summary) -> /thinking on (shows secret-step-1) -> /think toggle -> /thinking off -> /exit
		code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "q1\r/thinking on\rq2\r/think\rq3\r/exit\r")
		if code != 0 {
			t.Fatalf("code=%d stderr=%q\n%s", code, stderr, out)
		}
		firstQ := strings.Index(out, "done-1")
		secondQ := strings.LastIndex(out, "done-1")
		if firstQ < 0 || secondQ <= firstQ {
			t.Fatalf("missing turn outputs:\n%s", out)
		}
		if strings.Contains(out[:firstQ], "secret-step-1") {
			t.Fatalf("thinking should be collapsed before /thinking on:\n%s", out)
		}
		if !strings.Contains(out[firstQ:], "secret-step-1") {
			t.Fatalf("thinking should render live after /thinking on:\n%s", out)
		}
		if strings.Count(out, "secret-step-1") != 1 {
			t.Fatalf("expected thinking visible only while enabled (count=1), got %d:\n%s", strings.Count(out, "secret-step-1"), out)
		}

		// Direct concurrency race check: toggle thinking across goroutines while liveStreamPrinter renders.
		var buf bytes.Buffer
		term := ui.NewTestTerminal(nil, &buf, 80, 24, false)
		a := &app{term: term, stdout: &buf, lang: "en"}
		sp := newLiveStreamPrinter(term, "en", a.showThinkingEnabled)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				select {
				case <-stop:
					return
				default:
					a.setShowThinking(i%2 == 0)
					time.Sleep(time.Microsecond)
				}
			}
		}()
		for i := 0; i < 20; i++ {
			sp.OnThinkingDelta("step ")
			sp.OnThinkingDone(5, time.Millisecond)
			sp.OnTextDelta("ok\n")
		}
		close(stop)
		wg.Wait()
	})
}

func TestV042ModelsWindowIsolationDefaultAndPickerKeys(t *testing.T) {
	ws, cfgDir := v040SetupEnv(t)
	providerA := newV040Provider(t, v040ModelsJSON("m-alpha", "m-beta"))
	providerB := newV040Provider(t, v040ModelsJSON("m-gamma", "m-delta"))
	v040SaveProfiles(t, "prof-a",
		v040Profile("prof-a", providerA.URL(), "m-alpha", "LYON_BUSINESS_TEST_API_KEY"),
		v040Profile("prof-b", providerB.URL(), "m-gamma", "LYON_BUSINESS_TEST_API_KEY_B"))
	v040WriteCache(t, cfgDir, 0,
		v040Endpoint(providerA.URL(), "prof-a", "m-alpha", "m-beta"),
		v040Endpoint(providerB.URL(), "prof-b", "m-gamma", "m-delta"))

	// 1. Restore the switched profile without changing the configured default.
	code, out, stderr := runInteractiveCLI(t, []string{"-C", ws}, "/models prof-b/m-gamma\r/status\r/exit\r")
	if code != 0 || !strings.Contains(out, "Model: m-gamma") {
		t.Fatalf("window switch failed: code=%d stderr=%q\n%s", code, stderr, out)
	}
	if active := v040ActiveProfile(t); active.Name != "prof-b" || active.Model != "m-gamma" {
		t.Fatalf("last selection not saved: %+v", active)
	}

	// 2. Pressing 'd' in /models picker switches window AND persists default in profiles.json.
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/models prof-a/m-alpha\r/models\r\x1b[Bd/exit\r")
	if code != 0 {
		t.Fatalf("'d' key failed: code=%d stderr=%q\n%s", code, stderr, out)
	}
	if !strings.Contains(out, i18n.T("en", "models_saved_default", "m-beta")) {
		t.Fatalf("missing saved default notice on 'd':\n%s", out)
	}
	if active := v040ActiveProfile(t); active.Name != "prof-a" || active.Model != "m-beta" {
		t.Fatalf("'d' did not persist prof-a/m-beta: %+v", active)
	}

	// 3. Pressing Ctrl+D (\x04) in /models picker switches & persists global default across providers.
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/models\rm-gamma\x04/exit\r")
	if code != 0 {
		t.Fatalf("Ctrl+D failed: code=%d stderr=%q\n%s", code, stderr, out)
	}
	if !strings.Contains(out, i18n.T("en", "models_saved_default", "m-gamma")) {
		t.Fatalf("missing saved default notice on Ctrl+D:\n%s", out)
	}
	if active := v040ActiveProfile(t); active.Name != "prof-b" || active.Model != "m-gamma" {
		t.Fatalf("Ctrl+D did not persist prof-b/m-gamma: %+v", active)
	}

	// 4. Bare `/models default` persists the current window's switched model without arguments.
	code, out, stderr = runInteractiveCLI(t, []string{"-C", ws}, "/models prof-a/m-alpha\r/models default\r/exit\r")
	if code != 0 {
		t.Fatalf("bare /models default failed: code=%d stderr=%q\n%s", code, stderr, out)
	}
	if active := v040ActiveProfile(t); active.Name != "prof-a" || active.Model != "m-alpha" {
		t.Fatalf("bare /models default did not persist prof-a/m-alpha: %+v", active)
	}

	// 5. listModels concurrently exercises CloneWithMaxRetries without copying atomic locks.
	client := model.NewClient(providerA.URL(), "test-key", "chat", "en")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := listModels(context.Background(), client); err != nil {
				t.Errorf("listModels error: %v", err)
			}
		}()
	}
	wg.Wait()
}

func TestV042HelpTopBarAndSessionsFormat(t *testing.T) {
	t.Run("help top bar alignment across languages with zero format leaks", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "en")
		srv := newCLIChatServer(t)
		configureProfile(t, srv.URL(), "gpt-test")

		for _, lang := range []string{"en", "zh-CN", "zh-TW"} {
			code, out, stderr := runInteractiveCLI(t, []string{"-C", ws},
				"/language "+lang+"\r/effort medium\r/thinking on\r/mode plan\r/help\r/exit\r")
			if code != 0 {
				t.Fatalf("lang=%s code=%d stderr=%q", lang, code, stderr)
			}
			for _, bad := range []string{"%!", "%s", "%d", "(MISSING)"} {
				if strings.Contains(out, bad) {
					t.Fatalf("format leak %q in %s /help:\n%s", bad, lang, out)
				}
			}
			for _, want := range []string{"Model:", "gpt-test", "Effort:", "medium", "Thinking:", "on", "Mode:", "plan"} {
				if !strings.Contains(out, want) {
					t.Fatalf("lang=%s /help top bar missing %q:\n%s", lang, want, out)
				}
			}
		}
	})

	t.Run("sessions empty notice in i18n and separator format", func(t *testing.T) {
		ws, _, _ := setupEnv(t, "zh-CN")
		st, err := store.Open()
		if err != nil {
			t.Fatal(err)
		}
		var emptyZH, emptyEN bytes.Buffer
		(&app{stdout: &emptyZH, store: st, engine: &agent.Engine{}, lang: "zh-CN"}).cmdSessions()
		(&app{stdout: &emptyEN, store: st, engine: &agent.Engine{}, lang: "en"}).cmdSessions()
		if !strings.Contains(emptyZH.String(), "当前目录暂无会话。") || !strings.Contains(emptyEN.String(), "No saved sessions in current directory.") {
			t.Fatalf("empty /sessions missing i18n notices: zh=%q en=%q", emptyZH.String(), emptyEN.String())
		}

		meta, err := st.Create(ws, "mock-model", "alpha task")
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AppendMessage(meta.ID, model.Message{Role: "user", Content: "hi"}); err != nil {
			t.Fatal(err)
		}
		code, out, _ := runInteractiveCLI(t, []string{"-C", ws, "-r", meta.ID}, "/sessions\r/exit\r")
		if code != 0 {
			t.Fatalf("non-empty /sessions failed: code=%d", code)
		}
		wantLine := fmt.Sprintf("  * %s — alpha task  [mock-model]  1 msgs\n", meta.ID)
		if !strings.Contains(out, wantLine) {
			t.Fatalf("missing formatted session line %q:\n%s", wantLine, out)
		}
	})
}

func TestV042UpdateConnectVsDownloadTimeouts(t *testing.T) {
	oldDial, oldTLS, oldHdr := updateDialTimeout, updateTLSHandshakeTimeout, updateResponseHeaderTimeout
	t.Cleanup(func() {
		updateDialTimeout, updateTLSHandshakeTimeout, updateResponseHeaderTimeout = oldDial, oldTLS, oldHdr
	})

	t.Run("transport timeouts match expected defaults", func(t *testing.T) {
		c := newUpdateHTTPClient()
		tr, ok := c.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("unexpected transport type %T", c.Transport)
		}
		if c.Timeout != 0 {
			t.Fatalf("Client.Timeout = %v, want 0 (managed per request context)", c.Timeout)
		}
		if tr.TLSHandshakeTimeout != 15*time.Second || tr.ResponseHeaderTimeout != 20*time.Second {
			t.Fatalf("unexpected transport timeouts: tls=%v hdr=%v", tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout)
		}
	})

	t.Run("dial timeout not misclassified as download deadline", func(t *testing.T) {
		opErr := &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
		got := classifyUpdateTimeoutError(context.Background(), context.Background(), 5*time.Minute, opErr)
		if !strings.Contains(got.Error(), "connection timed out after") || strings.Contains(got.Error(), "5m0s") {
			t.Fatalf("dial error misclassified: %v", got)
		}
		if !errors.Is(got, os.ErrDeadlineExceeded) {
			t.Fatalf("wrapped error lost os.ErrDeadlineExceeded: %v", got)
		}
	})

	t.Run("TLS handshake timeout distinct from download timeout", func(t *testing.T) {
		updateDialTimeout = 200 * time.Millisecond
		updateTLSHandshakeTimeout = 50 * time.Millisecond
		updateResponseHeaderTimeout = 500 * time.Millisecond

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		accepted := make(chan net.Conn, 1)
		go func() {
			if c, err := ln.Accept(); err == nil {
				accepted <- c
			}
		}()
		t.Cleanup(func() {
			select {
			case c := <-accepted:
				_ = c.Close()
			default:
			}
		})

		var buf bytes.Buffer
		_, gotErr := releaseGet(context.Background(), "https://"+ln.Addr().String()+"/bin", "application/octet-stream", 5*time.Second, 1024, &buf)
		if gotErr == nil || !strings.Contains(gotErr.Error(), "TLS handshake timed out") || strings.Contains(gotErr.Error(), "download/request timed out") {
			t.Fatalf("expected TLS handshake timeout classification, got: %v", gotErr)
		}
	})

	t.Run("response header timeout distinct from body transfer exceeding header timeout", func(t *testing.T) {
		updateDialTimeout = 200 * time.Millisecond
		updateTLSHandshakeTimeout = 200 * time.Millisecond
		updateResponseHeaderTimeout = 60 * time.Millisecond

		hangHdr := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/hang-header":
				select {
				case <-r.Context().Done():
				case <-hangHdr:
				}
			case "/slow-body":
				w.WriteHeader(http.StatusOK)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				time.Sleep(110 * time.Millisecond) // Longer than ResponseHeaderTimeout (60ms), shorter than overall (400ms)
				_, _ = io.WriteString(w, "body-ok")
			case "/too-slow-body":
				w.WriteHeader(http.StatusOK)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				select {
				case <-r.Context().Done():
				case <-time.After(time.Second):
				}
			}
		}))
		defer func() {
			close(hangHdr)
			srv.Close()
		}()

		var buf bytes.Buffer
		_, hdrErr := releaseGet(context.Background(), srv.URL+"/hang-header", "*/*", 5*time.Second, 1024, &buf)
		if hdrErr == nil || !strings.Contains(hdrErr.Error(), "response headers timed out") {
			t.Fatalf("expected response headers timeout, got: %v", hdrErr)
		}

		buf.Reset()
		if _, slowErr := releaseGet(context.Background(), srv.URL+"/slow-body", "*/*", 400*time.Millisecond, 1024, &buf); slowErr != nil || buf.String() != "body-ok" {
			t.Fatalf("streaming body exceeding header timeout failed: (%q, %v)", buf.String(), slowErr)
		}

		updateResponseHeaderTimeout = 500 * time.Millisecond
		buf.Reset()
		_, dlErr := releaseGet(context.Background(), srv.URL+"/too-slow-body", "*/*", 80*time.Millisecond, 1024, &buf)
		if dlErr == nil || !strings.Contains(dlErr.Error(), "download/request timed out after") {
			t.Fatalf("expected overall download timeout error, got: %v", dlErr)
		}
	})
}
