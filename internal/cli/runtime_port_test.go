package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
)

func TestRuntimePortHeadlessFallbackAfterWrite(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	call := toolCall("write-1", "write_file", `{"path":"out.txt","content":"hello"}`)
	srv := newCLIChatServer(t,
		sseHandler("", "", []model.ToolCall{call}),
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) },
		sseHandler("saved", "", nil),
	)
	configureProfile(t, srv.URL(), "primary")
	code, out, stderr := runHeadlessCLI(t, []string{"-C", ws, "-p", "write hello", "--auto", "--fallback-model", "backup", "--json"})
	if code != 0 || !slices.Equal(srv.requestModels(), []string{"primary", "primary", "backup"}) {
		t.Fatalf("exit=%d models=%v stdout=%s stderr=%s", code, srv.requestModels(), out, stderr)
	}

	var session, output string
	var events []string
	for line := range strings.Lines(out) {
		var ev struct {
			Type, Session, Model, Name, Output, Text string
			OK                                       bool
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("decode event %q: %v", line, err)
		}
		if ev.Type == "session.started" {
			if session != "" || ev.Model != "primary" {
				t.Fatalf("unexpected session start: %s", line)
			}
			session = ev.Session
		}
		if session == "" || ev.Session != session {
			t.Fatalf("want session %q throughout, got %s", session, line)
		}
		switch ev.Type {
		case "tool_call", "tool_result":
			events = append(events, ev.Type+":"+ev.Name)
			if ev.Type == "tool_result" && ev.OK {
				output = ev.Output
			}
		case "result":
			events = append(events, ev.Type)
			if !ev.OK || ev.Model != "backup" || ev.Text != "saved" {
				t.Fatalf("unexpected final result: %s", line)
			}
		}
	}
	if !slices.Equal(events, []string{"tool_call:write_file", "tool_result:write_file", "result"}) || output == "" {
		t.Fatalf("expected a single successful write before completion: %s", out)
	}
	if data, err := os.ReadFile(filepath.Join(ws, "out.txt")); err != nil || string(data) != "hello" {
		t.Fatalf("out.txt = %q, err=%v", data, err)
	}
	limited, backup := v030RequestBody(t, srv, 1), v030RequestBody(t, srv, 2)
	if !reflect.DeepEqual(limited["messages"], backup["messages"]) {
		t.Fatal("fallback changed the history sent before the 429")
	}
	if got, ok := findToolMessage(backup, call.ID); !ok || got != output {
		t.Fatalf("backup tool result for %s = %q, want %q", call.ID, got, output)
	}
}

func TestRuntimePortListModelsProbeCache(t *testing.T) {
	setupEnv(t, "en")
	srv := newCLIChatServer(t, sseHandler("OK", "", nil))
	configureProfile(t, srv.URL(), "probe-model")
	for i, suffix := range []string{"", " (cached)"} {
		code, out, stderr := runHeadlessCLI(t, []string{"--list-models", "--probe"})
		want := "probe-model\t(test)\t" + srv.URL() + "\tok" + suffix + "\n"
		if code != 0 || out != want {
			t.Fatalf("run %d: exit=%d stdout=%q want=%q stderr=%s", i+1, code, out, want, stderr)
		}
		if !slices.Equal(srv.requestPaths(), []string{"/chat/completions"}) || !slices.Equal(srv.requestModels(), []string{"probe-model"}) {
			t.Fatalf("run %d: paths=%v models=%v, want one probe total", i+1, srv.requestPaths(), srv.requestModels())
		}
	}
}
