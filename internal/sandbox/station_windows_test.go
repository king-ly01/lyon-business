package sandbox

import (
	"golang.org/x/sys/windows"
	"os"
	"testing"
)

func TestPrivateStationLifetime(t *testing.T) {
	if os.Getenv("LYON_TEST_PRIVATE_STATION") != "1" {
		t.Skip("requires a dedicated Windows test process")
	}
	sid, err := windows.StringToSid("S-1-15-2-123-456-789-123-456-789-123")
	if err != nil {
		t.Fatal(err)
	}
	current := windows.NewLazySystemDLL("user32.dll").NewProc("GetProcessWindowStation")
	before, _, _ := current.Call()
	job, err := newKillOnCloseJob()
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(job)
	path, closeObjects, err := privateDesktop(sid, job)
	if err != nil {
		t.Fatal(err)
	}
	defer closeObjects()
	after, _, _ := current.Call()
	if before == 0 || before != after || path == nil {
		t.Fatal("worker station not restored")
	}
}
