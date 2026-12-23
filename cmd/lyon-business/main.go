package main

import (
	"os"

	"github.com/king-ly01/lyon-business/internal/cli"
	"github.com/king-ly01/lyon-business/internal/sandbox"
)

func main() {
	if err := dropBackupPrivileges(); err != nil {
		os.Stderr.WriteString("lyon-business: cannot drop backup privileges: " + err.Error() + "\n")
		os.Exit(126)
	}
	sandbox.DispatchTrialWorker()
	os.Exit(cli.Main(os.Args[1:]))
}
