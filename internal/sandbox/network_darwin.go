package sandbox

import (
	"fmt"
	"os"
)

// networkBackend is the macOS answer to ensureNetwork: Seatbelt through sandbox-exec,
// whose profile carries (deny network*) and is inherited by every child of the command.
func networkBackend() error {
	if _, err := os.Stat(seatbelt); err != nil {
		return fmt.Errorf("seatbelt: %w", err)
	}
	return nil
}
