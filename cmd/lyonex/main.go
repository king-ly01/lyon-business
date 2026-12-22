package main

import (
	"os"

	"github.com/king-ly01/lyonex/internal/cli"
	"github.com/king-ly01/lyonex/internal/sandbox"
)

func main() {
	if err := dropBackupPrivileges(); err != nil {
		os.Stderr.WriteString("lyonex: cannot drop backup privileges: " + err.Error() + "\n")
		os.Exit(126)
	}
	sandbox.DispatchTrialWorker()
	os.Exit(cli.Main(os.Args[1:]))
}
