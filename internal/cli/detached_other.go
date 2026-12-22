//go:build !linux

package cli

import (
	"errors"
	"io"
	"os"
)

var errUnsupportedRun = errors.New("detached runs require Linux")

func runControl(cliOptions, io.Writer) error { return errUnsupportedRun }
func adoptDetachedLock() (*os.File, error)   { return nil, errUnsupportedRun }
