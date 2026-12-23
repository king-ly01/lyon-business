package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestNewLazyManagerZeroSpawnAndOnDemandLoad(t *testing.T) {
	var inits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			inits.Add(1)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"lazy","version":"1"}}}`, req.ID)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"ping","description":"ping tool"}]}}`, req.ID)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer srv.Close()

	mgr, errs := NewLazyManager(map[string]config.MCPServerConfig{"demo": {URL: srv.URL}}, nil, false)
	if len(errs) != 0 {
		t.Fatalf("unexpected errs: %v", errs)
	}
	defer mgr.Close()
	if inits.Load() != 0 {
		t.Fatalf("expected 0 upfront spawns, got %d", inits.Load())
	}

	reg := tools.NewRegistry()
	if n := mgr.RegisterLazyLoader(reg); n != 1 {
		t.Fatalf("RegisterLazyLoader = %d, want 1", n)
	}
	loader, ok := reg.Get("load_mcp_tools")
	if !ok {
		t.Fatalf("load_mcp_tools not registered")
	}
	out, err := loader.Execute(context.Background(), json.RawMessage(`{"server":"demo"}`), nil)
	if err != nil {
		t.Fatalf("load_mcp_tools failed: %v", err)
	}
	if inits.Load() != 1 || !strings.Contains(out, "mcp__demo__ping") {
		t.Fatalf("unexpected load result: inits=%d out=%q", inits.Load(), out)
	}
	if _, ok := reg.Get("mcp__demo__ping"); !ok {
		t.Fatalf("expected mcp__demo__ping registered after load_mcp_tools")
	}
}
