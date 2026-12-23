package osport

import (
	"os"
	"strings"
)

// Getenv reads LYON_BUSINESS_<name>, falling back to the pre-rename LYONEX_<name>
// so existing user configuration keeps working after the rename.
func Getenv(name string) string {
	if v := os.Getenv("LYON_BUSINESS_" + name); v != "" {
		return v
	}
	return os.Getenv("LYONEX_" + name)
}

// LookupEnv reports whether either LYON_BUSINESS_<name> or LYONEX_<name> is set.
func LookupEnv(name string) (string, bool) {
	if v, ok := os.LookupEnv("LYON_BUSINESS_" + name); ok {
		return v, true
	}
	return os.LookupEnv("LYONEX_" + name)
}

// NamedEnv reads a user-named variable. A LYONEX_<name> reference also accepts
// its post-rename LYON_BUSINESS_<name> spelling so saved profiles keep working.
func NamedEnv(name string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	if rest, ok := strings.CutPrefix(name, "LYONEX_"); ok {
		return os.Getenv("LYON_BUSINESS_" + rest)
	}
	return ""
}
