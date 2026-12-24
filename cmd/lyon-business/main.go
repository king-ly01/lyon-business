package main

import (
	"os"
	"runtime/debug"

	"github.com/king-ly01/lyon-business/internal/cli"
	"github.com/king-ly01/lyon-business/internal/sandbox"
	"github.com/king-ly01/lyon-business/internal/voice"
)

func main() {
	if err := dropBackupPrivileges(); err != nil {
		os.Stderr.WriteString("lyon-business: cannot drop backup privileges: " + err.Error() + "\n")
		os.Exit(126)
	}
	sandbox.DispatchTrialWorker()
	// Explicit operator tuning takes precedence over the interactive default.
	_, limit := os.LookupEnv("GOMEMLIMIT")
	_, gc := os.LookupEnv("GOGC")
	if !limit && !gc {
		debug.SetMemoryLimit(256 << 20)
		debug.SetGCPercent(80)
	}
	code := cli.Main(os.Args[1:])
	voice.StopSpeaking()
	voice.StopDaemon()
	os.Exit(code)
}
