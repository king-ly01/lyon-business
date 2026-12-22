package sandbox

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// NetworkEnv is read from the parent process, never from the shell environment, and
// decides whether a shell command may open network sockets on top of its filesystem
// mode. "deny" is a hard constraint: ModeOff and a single unsandboxed launch keep it,
// because it is applied before the shell starts and inherited by every child. Unset or
// empty changes nothing (each mode keeps its own network rules); "allow" says the same
// explicitly. Any other value refuses the launch.
const NetworkEnv = "LYON_SHELL_NETWORK"

// Network is the socket policy of one shell launch.
type Network int

const (
	// NetworkAllow is the unset default: no constraint beyond the mode's own rules.
	NetworkAllow Network = iota
	// NetworkDeny blocks network access independently of filesystem policy.
	NetworkDeny
)

func (n Network) String() string {
	if n == NetworkDeny {
		return "deny"
	}
	return "allow"
}

// ErrNetworkUnavailable is wrapped by every error returned when NetworkDeny cannot be
// enforced on this host. The launch is refused; the constraint is never dropped.
var ErrNetworkUnavailable = errors.New("shell network isolation unavailable")

// ParseNetwork maps the raw value of NetworkEnv to a policy.
func ParseNetwork(raw string) (Network, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "allow":
		return NetworkAllow, nil
	case "deny":
		return NetworkDeny, nil
	}
	return NetworkAllow, fmt.Errorf("%s: want deny or allow; unset it or set %s=allow for the default", NetworkEnv, NetworkEnv)
}

// NetworkFromEnv reads NetworkEnv from the parent's environment.
func NetworkFromEnv() (Network, error) {
	return ParseNetwork(os.Getenv(NetworkEnv))
}

// ensureNetwork refuses a launch whose network policy this host cannot enforce, before
// anything is spawned. NetworkAllow needs no backend.
func ensureNetwork(network Network) error {
	if network != NetworkDeny {
		return nil
	}
	if err := networkBackend(); err != nil {
		return fmt.Errorf("%w: %w; %s: unset it or set %s=allow to run without it", ErrNetworkUnavailable, err, NetworkEnv, NetworkEnv)
	}
	return nil
}

func launchNetwork() (Network, error) {
	network, err := NetworkFromEnv()
	if err != nil {
		return network, err
	}
	return network, ensureNetwork(network)
}

// CheckNetwork checks the socket policy even when filesystem isolation is off.
func CheckNetwork() error {
	_, err := launchNetwork()
	return err
}
