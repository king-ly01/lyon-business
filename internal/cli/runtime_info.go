package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/king-ly01/lyonex/internal/config"
	"github.com/king-ly01/lyonex/internal/permissions"
	"github.com/king-ly01/lyonex/internal/sandbox"
)

// Only expose statuses produced by probeOne, never arbitrary cache contents.
var visionProbeStatus = regexp.MustCompile(`^(ok|mismatch|timeout|quota|error|http_[1-5][0-9]{2})$`)

func cachedVisionStatus(cache map[string]probeResult, p config.Profile, id string) string {
	row := listedModel{
		Profile: p.Name, Model: strings.TrimSpace(id),
		BaseURL: config.CanonicalModelEndpoint(p.BaseURL), profile: p,
	}
	if row.Profile == "" || row.Model == "" || row.BaseURL == "" || p.API == "" {
		return "unknown"
	}
	status := cache[row.key()].Status
	if !visionProbeStatus.MatchString(status) {
		return "unknown"
	}
	return status
}

func printRuntimeInfo(opts cliOptions, perms *permissions.Manager, out, stderr io.Writer) int {
	profile := config.SelectedRuntimeProfile(opts.Profile, opts.BaseURL, opts.Model, opts.API)
	model, api := profile.Model, profile.API
	vision := cachedVisionStatus(readProbes(probePath(true)), profile, cmp.Or(opts.VisionModel, model))
	if strings.EqualFold(strings.TrimSpace(api), "responses") {
		api = "responses"
	} else {
		api = "chat"
	}
	mode, policy := opts.displayMode(perms), perms.EffectiveSandbox()
	executor := "off"
	if policy != sandbox.ModeOff {
		executor = sandbox.ActiveBackend()
	}
	rules := perms.EffectiveSummary()
	var err error
	if opts.JSONOutput || opts.OutputFormat == "json" || opts.OutputFormat == "stream-json" {
		assurance := "PARTIAL"
		switch executor {
		case "off":
			assurance = "DISABLED"
		case "unavailable", "":
			assurance = "UNAVAILABLE"
		}
		// Only expose explicit fields, never a profile, client or environment.
		err = json.NewEncoder(out).Encode(map[string]any{
			"runtime": "lyonex-go", "version": Version,
			"model": model, "protocol": api, "vision": vision,
			"executor": executor, "sandbox": policy, "mode": mode, "permissions": rules,
			"quality": opts.Quality, "verify": opts.Verify,
			"vision_model": opts.VisionModel, "review_model": opts.ReviewModel,
			"sandbox_backend": executor, "sandbox_assurance": assurance,
		})
	} else {
		var summary []string
		for _, capability := range permissions.AllCapabilities {
			summary = append(summary, fmt.Sprintf("%s=%s", capability, rules[capability]))
		}
		_, err = fmt.Fprintf(out, "Lyonex %s\nModel: %q\nProtocol: %s\nVision: %s\nExecutor: %s\nSandbox: %s\nMode: %s\nPermissions: %s\n",
			Version, model, api, vision, executor, policy, mode, strings.Join(summary, " "))
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
