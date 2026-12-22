package sandbox

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSeatbeltDescendantNetwork(t *testing.T) {
	for _, mode := range []Mode{ModeOff, ModeWorkspaceWrite} {
		for _, policy := range []string{"allow", "deny"} {
			t.Run(string(mode)+"/"+policy, func(t *testing.T) {
				t.Setenv("LYON_SHELL_NETWORK", policy)
				root := t.TempDir()
				listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				text := fmt.Sprintf(`echo ran > marker && /bin/sh -c '/usr/bin/nc -z -w 2 127.0.0.1 %d'`, listener.Addr().(*net.TCPAddr).Port)
				cmd, err := buildShellCommand(mode, root, text)
				if err != nil {
					t.Fatal(err)
				}
				output, runErr := cmd.CombinedOutput()
				if _, err := os.Stat(filepath.Join(root, "marker")); err != nil {
					t.Fatalf("shell did not run: %v %s", err, output)
				}
				if err := listener.SetDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
					t.Fatal(err)
				}
				conn, err := listener.Accept()
				if err == nil {
					conn.Close()
				} else if !os.IsTimeout(err) {
					t.Fatal(err)
				}
				if (err == nil) != (policy == "allow") || (runErr == nil) != (err == nil) {
					t.Fatalf("accept: %v; shell: %v %s", err, runErr, output)
				}
			})
		}
	}
}
