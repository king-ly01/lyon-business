//go:build !windows

package cli

import "errors"

func (a *app) sandboxTrial(string) error { return errors.New("AppContainer trial requires Windows") }
