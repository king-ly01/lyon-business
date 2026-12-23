package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/sandbox"
)

// Only expose statuses produced by probeOne, never arbitrary cache contents.
var visionProbeStatus = regexp.MustCompile(`^(ok|mismatch|timeout|quota|error|http_[1-5][0-9]{2})$`)

// shellNetworkPolicy is the one word --runtime-info reports for LYON_SHELL_NETWORK:
// default when unset or blank, deny, allow, or invalid for anything else. It is the
// requested policy, not a promise that a backend enforces it, and the raw value is
// never reported.
func shellNetworkPolicy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "default"
	case "deny":
		return "deny"
	case "allow":
		return "allow"
	default:
		return "invalid"
	}
}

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

func executionReport(workspace string, mode sandbox.Mode) map[string]any {
	home, _ := os.UserHomeDir()
	h, he := os.Stat(home)
	w, we := os.Stat(workspace)
	var nnp *bool
	if data, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if raw, ok := strings.CutPrefix(line, "NoNewPrivs:"); ok {
				on := strings.TrimSpace(raw) == "1"
				nnp = &on
				break
			}
		}
	}
	preflight := "no known backend blocker"
	if _, err := sandbox.BuildShellCommand(mode, workspace, "true"); err != nil {
		preflight = "shell backend or network policy unavailable"
	}
	return map[string]any{"workspace_is_home": he == nil && we == nil && os.SameFile(h, w), "process": map[string]any{"uid": os.Getuid(), "euid": os.Geteuid(), "root": os.Geteuid() == 0, "parent_no_new_privs": nnp}, "shell_preflight": preflight}
}

// providerTuning is the nonsecret tuning the runtime info reports: the
// Azure version, the Bedrock region and the auth mode, each only when one
// is in effect. The transient flags land with the same precedence the
// client applies; the resolver's own refusals are the run's to report.
func providerTuning(p config.Profile, api string, opts cliOptions) map[string]string {
	o := p.Options()
	if v := strings.ToLower(strings.TrimSpace(opts.AWSRegion)); v != "" && api == string(model.APIBedrock) {
		o.AWSRegion = v
	}
	if v := strings.TrimSpace(opts.APIVersion); v != "" {
		o.APIVersion = v
	}
	tuning := map[string]string{}
	if o.APIVersion != "" {
		tuning["api_version"] = o.APIVersion
	}
	if o.AWSRegion != "" {
		tuning["region"] = strings.ToLower(o.AWSRegion)
	}
	if o.AuthMode != "" {
		tuning["auth"] = o.AuthMode
	}
	return tuning
}

func printRuntimeInfo(opts cliOptions, workspace string, perms *permissions.Manager, out, stderr io.Writer) int {
	profile, _ := config.ResolveRuntimeProfile(opts.Profile, opts.BaseURL, opts.Model, opts.API)
	model, api := profile.Model, effectiveAPI(profile, profile.Model)
	vision := cachedVisionStatus(readProbes(probePath(true)), profile, cmp.Or(opts.VisionModel, model))
	tuning := providerTuning(profile, api, opts)
	caps := profileCapabilities(profile, model)
	mode, policy := "unknown", sandbox.Mode("unknown")
	var rules map[permissions.Capability]permissions.Decision
	if perms != nil {
		mode, policy = opts.displayMode(perms), perms.EffectiveSandbox()
		rules = perms.EffectiveSummary()
	}
	executor := "off"
	if policy != sandbox.ModeOff {
		executor = sandbox.ActiveBackend()
	}
	// The doctor reads the same selection a real run would make and keeps only
	// the boolean; no key, profile or endpoint reaches the output.
	_, configured, configErr := config.ResolveConnectionMetadata(opts.Profile, opts.BaseURL, opts.Model, opts.API, opts.AWSRegion)
	checks := runDoctor(doctorInput{workspace: workspace, perms: perms, configured: configured, configErr: configErr})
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
			"runtime": "lyon-business-go", "version": Version,
			"execution_report": executionReport(workspace, policy),
			"model":            model, "protocol": api, "vision": vision,
			"executor": executor, "sandbox": policy, "mode": mode, "permissions": rules,
			"quality": opts.Quality, "verify": opts.Verify,
			"vision_model": opts.VisionModel, "review_model": opts.ReviewModel,
			"sandbox_backend": executor, "sandbox_assurance": assurance,
			"shell_network_policy": shellNetworkPolicy(os.Getenv("LYON_SHELL_NETWORK")),
			"provider_tuning":      tuning,
			"capabilities":         caps,
			"checks":               checks,
		})
	} else if opts.Doctor {
		err = writeDoctorText(out, checks)
	} else {
		var summary []string
		for _, capability := range permissions.AllCapabilities {
			summary = append(summary, fmt.Sprintf("%s=%s", capability, rules[capability]))
		}
		_, err = fmt.Fprintf(out, "Lyon Business %s\nModel: %q\nProtocol: %s\nVision: %s\nExecutor: %s\nSandbox: %s\nMode: %s\nPermissions: %s\n",
			Version, model, api, vision, executor, policy, mode, strings.Join(summary, " "))
		if err == nil {
			_, err = fmt.Fprintln(out, capabilityLine(caps))
		}
		if err == nil {
			for _, line := range []struct{ key, label string }{{"api_version", "API version"}, {"region", "Region"}, {"auth", "Auth"}} {
				if v := tuning[line.key]; v != "" {
					_, err = fmt.Fprintf(out, "%s: %s\n", line.label, v)
				}
			}
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if opts.Doctor && doctorFailed(checks) {
		return 1
	}
	return 0
}

func capabilityLine(caps model.Capabilities) string {
	return fmt.Sprintf("Capabilities: context_window=%d vision=%t parallel_tools=%t reasoning=%t prompt_cache=%t prefer_responses_api=%t", caps.ContextWindow, caps.SupportsVision, caps.SupportsParallelTools, caps.SupportsReasoning, caps.SupportsPromptCache, caps.PreferResponsesAPI)
}

func profileCapabilities(p config.Profile, id string) model.Capabilities {
	api := effectiveAPI(p, id)
	switch p.Provider {
	case "vllm", "openrouter", "ollama-openai":
		api = p.Provider
	}
	caps := model.DetectCapabilities(api, id)
	if api == "ollama" && p.NumCtx != nil {
		caps.ContextWindow = *p.NumCtx
	}
	return caps
}
