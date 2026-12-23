//go:build unix

package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/ui"
)

// Both tests below deliver a real SIGINT to the test process. os.Process.Signal
// cannot raise os.Interrupt on Windows, so they are kept out of cli_test.go.

func TestInteractiveSigintCancelsTurnOnly(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	started := make(chan struct{})
	reqCanceled := make(chan struct{})
	srv := newCLIChatServer(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(reqCanceled)
	})
	configureProfile(t, srv.URL(), "mock-model")

	pr, pw := io.Pipe()
	var out, stderr bytes.Buffer
	term := ui.NewTestTerminal(pr, &out, 100, 30, false)

	done := make(chan int, 1)
	go func() {
		done <- Run([]string{"-C", ws}, term, &out, &stderr)
	}()

	if _, err := io.WriteString(pw, "long turn\r"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("model turn did not start")
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatalf("send SIGINT: %v", err)
	}

	select {
	case <-reqCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("request context was not canceled by SIGINT")
	}
	if _, err := io.WriteString(pw, "/exit\r"); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("REPL did not exit after SIGINT + /exit")
	}

	got := out.String()
	if !strings.Contains(got, i18n.T("en", "cancelled")) {
		t.Errorf("output missing localized cancelled notice:\n%s", got)
	}
	if !strings.Contains(got, i18n.T("en", "goodbye")) {
		t.Errorf("REPL did not return to prompt after SIGINT:\n%s", got)
	}
}

// Ctrl+C during a slow /models fetch aborts the discovery only: the localized
// cancelled notice is printed, no fallback picker opens, and the REPL keeps
// running on the same model.
func TestInteractiveSigintAbortsModelDiscovery(t *testing.T) {
	ws, _, _ := setupEnv(t, "en")
	started := make(chan struct{}, 1)
	reqCanceled := make(chan struct{}, 1)
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		select {
		case reqCanceled <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()
	configureProfile(t, srv.URL, "mock-model")

	pr, pw := io.Pipe()
	var out, stderr bytes.Buffer
	term := ui.NewTestTerminal(pr, &out, 100, 30, false)

	done := make(chan int, 1)
	go func() {
		done <- Run([]string{"-C", ws}, term, &out, &stderr)
	}()

	if _, err := io.WriteString(pw, "/models\r"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("model discovery did not reach the server")
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatalf("send SIGINT: %v", err)
	}
	select {
	case <-reqCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("discovery request was not canceled by SIGINT")
	}
	if _, err := io.WriteString(pw, "/status\r/exit\r"); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("REPL did not exit after SIGINT + /exit")
	}

	got := out.String()
	if !strings.Contains(got, i18n.T("en", "cancelled")) {
		t.Errorf("output missing localized cancelled notice:\n%s", got)
	}
	for _, unwanted := range []string{i18n.T("en", "models_fallback", ""), "Model discovery unavailable", i18n.T("en", "models_title"), "Switched model to:"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("aborted discovery printed %q:\n%s", unwanted, got)
		}
	}
	if !strings.Contains(got, "Model: mock-model") {
		t.Errorf("model changed by the aborted discovery:\n%s", got)
	}
	if !strings.Contains(got, i18n.T("en", "goodbye")) {
		t.Errorf("REPL did not return to the prompt after SIGINT:\n%s", got)
	}
	if strings.Contains(stderr.String(), "warning") {
		t.Errorf("stderr = %q, want no warnings", stderr.String())
	}

	// The canceled fetch is not retried on the alternate endpoint.
	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	mu.Unlock()
	if len(gotPaths) != 1 || gotPaths[0] != "/models" {
		t.Errorf("requested paths = %v, want only [/models]", gotPaths)
	}
	pf, err := config.LoadProfiles()
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	if active, ok := pf.ActiveProfile(); !ok || active.Model != "mock-model" {
		t.Errorf("profile changed by the aborted discovery: %+v", active)
	}
	assertNoForbiddenCLI(t, got)
}
