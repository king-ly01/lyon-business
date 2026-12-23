package agent

import (
	"context"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/model"
)

func TestAuditQuotaCooldownIsolation(t *testing.T) {
	isolateAgentTest(t)
	pass := respondChat("PASS", "", nil, model.Usage{})
	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		http.Error(w, `{"error":{"code":"insufficient_quota","type":"insufficient_quota","message":"quota exhausted"}}`, http.StatusTooManyRequests)
	}, pass, pass, pass)
	e := &Engine{Client: fs.client(), Model: "review"}
	ctx := context.Background()
	for _, id := range []string{" review ", "review"} {
		text, rejected := e.audit(ctx, id, "", "request", nil, Hooks{})
		if !rejected || !strings.HasPrefix(text, "unavailable") {
			t.Fatalf("audit(%q) = %q, rejected=%v", id, text, rejected)
		}
	}
	if _, rejected := e.audit(ctx, "vision", "", "request", nil, Hooks{}); rejected {
		t.Fatal("quota blocked a different model")
	}
	if got := decodeRequest(t, fs.requestBody(1))["model"]; got != "vision" {
		t.Fatalf("second request used %v, want vision", got)
	}
	other := &Engine{Client: e.Client.CloneWithMaxRetries(0)}
	if _, rejected := other.audit(ctx, "review", "", "request", nil, Hooks{}); rejected {
		t.Fatal("quota leaked to a different client on the same endpoint")
	}
	req := model.ChatRequest{Model: e.Model, Messages: []model.Message{{Role: "user", Content: "request"}}}
	if _, err := e.CurrentClient().StreamChat(ctx, req, nil); err != nil {
		t.Fatalf("main model failed: %v", err)
	}
}

func TestAuditQuotaExpiryAndProtocol(t *testing.T) {
	var cache auditQuotaCache
	client := &model.Client{API: "chat"}
	defer runtime.KeepAlive(client)
	key := newAuditQuotaKey(client, "review")
	now := time.Now()
	cache.record(key, now)
	client.API = "responses"
	if cache.active(newAuditQuotaKey(client, "review"), now) {
		t.Fatal("quota leaked to a different protocol")
	}
	if !cache.active(key, now.Add(60*time.Second-time.Nanosecond)) {
		t.Fatal("cooldown ended early")
	}
	if cache.active(key, now.Add(60*time.Second)) || len(cache.until) != 0 {
		t.Fatal("expired cooldown was not removed")
	}
}

func TestAuditOrdinaryErrorDoesNotCoolDown(t *testing.T) {
	isolateAgentTest(t)
	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		http.Error(w, "upstream error", http.StatusForbidden)
	}, respondChat("PASS", "", nil, model.Usage{}))
	e := &Engine{Client: fs.client()}
	for i, wantRejected := range []bool{true, false} {
		if _, rejected := e.audit(context.Background(), "review", "", "request", nil, Hooks{}); rejected != wantRejected {
			t.Fatalf("attempt %d: rejected=%v, want %v", i+1, rejected, wantRejected)
		}
	}
}
