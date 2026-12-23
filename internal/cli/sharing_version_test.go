package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/sharing"
	"github.com/king-ly01/lyon-business/internal/ui"
)

func TestSharingAttachHostVersionWarning(t *testing.T) {
	cases := []struct {
		name        string
		lang        string
		hostVersion string
		wantWarn    bool
		wantSubstr  string
	}{
		{
			name: "tagged release stays silent", hostVersion: "v" + Version, lang: "en",
		}, {
			name:        "matching version stays silent",
			lang:        "zh-CN",
			hostVersion: Version,
			wantWarn:    false,
		},
		{
			name:        "older version warns in zh-CN",
			lang:        "zh-CN",
			hostVersion: "0.16.0",
			wantWarn:    true,
			wantSubstr:  fmt.Sprintf("宿主 0.16.0 · PID %d，当前客户端 %s", os.Getpid(), Version),
		},
		{
			name:        "legacy host without version warns in en",
			lang:        "en",
			hostVersion: "",
			wantWarn:    true,
			wantSubstr:  fmt.Sprintf("host <0.16.2, PID %d; this client %s", os.Getpid(), Version),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			sid := "ver-warn-session"
			hostLink, err := sharing.AcquireOrAttach(ctx, sid, time.Second, func() (*sharing.Host, error) {
				return sharing.NewHost(sharing.HostConfig{SessionID: sid, Version: tc.hostVersion})
			})
			if err != nil || hostLink.Host == nil {
				t.Fatalf("acquire host: %+v err=%v", hostLink, err)
			}
			defer hostLink.Host.Close()

			peerLink, err := sharing.AcquireOrAttach(ctx, sid, time.Second, func() (*sharing.Host, error) {
				t.Fatal("expected attach to existing host")
				return nil, nil
			})
			if err != nil || peerLink.Mode != sharing.ModeClient {
				t.Fatalf("attach peer: %+v err=%v", peerLink, err)
			}

			var out bytes.Buffer
			a := &app{
				term:    ui.NewTestTerminal(nil, &out, 80, 24, false),
				stdout:  &out,
				stderr:  io.Discard,
				lang:    tc.lang,
				signals: &turnSignalState{},
				engine:  &agent.Engine{SessionID: sid, Model: "mock-model"},
				bgCtx:   ctx,
			}
			t.Cleanup(func() { a.leaveSessionSharing() })

			a.applyShareLink(peerLink, false)
			got := out.String()
			hasWarn := strings.Contains(got, "⚠")
			if hasWarn != tc.wantWarn {
				t.Fatalf("warning presence = %v, want %v\noutput:\n%s", hasWarn, tc.wantWarn, got)
			}
			if tc.wantSubstr != "" && !strings.Contains(got, tc.wantSubstr) {
				t.Fatalf("output missing %q:\n%s", tc.wantSubstr, got)
			}
			status := a.sharingStatusLine()
			wantStatusVer := strings.TrimPrefix(tc.hostVersion, "v")
			if wantStatusVer == "" {
				wantStatusVer = "<0.16.2"
			}
			if !strings.Contains(status, "v"+wantStatusVer) {
				t.Fatalf("sharingStatusLine() = %q, want version %q", status, "v"+wantStatusVer)
			}
		})
	}
}
