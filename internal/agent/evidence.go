package agent

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/tools"
)

var (
	imagePath     = regexp.MustCompile(`(?i)\.(png|jpe?g|gif|webp)$`)
	runtimeRunner = regexp.MustCompile(`(?i)^(?:(?:npx|pnpm exec|yarn|bunx) )?(?:playwright test|cypress run)\b|^(?:npm|yarn|pnpm|bun) (?:run )?(?:test:)?e2e\b|^(?:(?:node|python3?|godot[34]?|unity|love)\s+|\./)[\w./-]*(?:playtest|e2e|smoke|playwright|acceptance)[\w./-]*(?:\s|$)`)
	synthetic     = regexp.MustCompile(`(?i)test[-_ /]?(floor|ground|scene|level|map|platform|room|arena)|fixture|mock|sandbox|placeholder|dummy|synthetic|direct[-_ ]?(spawn|construct|init|load)|new\s+\w*(game|scene|player)\s*\(|测试地面|测试场景|直接构造|占位`)
	e2ePassed     = regexp.MustCompile(`(?i)\b([1-9][0-9]* (?:tests? )?passed|all specs passed|e2e (ok|passed)|pass:)\b`)
	shotDigest    = regexp.MustCompile(`(?:^|\s)sha256=([0-9a-f]{64})$`)
	resource      = regexp.MustCompile(`(?i)\.(png|jpe?g|webp|gif|svg|avif|ktx2?|glb|gltf|obj|fbx|atlas|tmx|tres|pck|data|wasm|woff2?|css)$`)
	sandboxError  = regexp.MustCompile(`(?i)\b(?:no usable browser sandbox|browser:\s*OS sandbox unavailable)\b`)
	blockedResult = regexp.MustCompile(`(?i)permission denied|denied by permission|blocked by|not allowed|command not found|executable file not found|sandboxed shell did not start|read budget exhausted|connection refused`)
	failedResult  = regexp.MustCompile(`(?im)^exit code [1-9]|^FAIL(?:\s|$)|[1-9]\d* (?:tests? )?failed\b|^error:|found=false|no tests (?:found|ran)`)
	emptyTestRun  = regexp.MustCompile(`(?i)\b(?:ran\s+0\s+tests?|0 tests? collected|collected 0 items?|no tests collected)\b`)
	emptySuite    = regexp.MustCompile(`(?i)\b(?:running 0 tests?|no tests to run)\b|\[no test files\]`)
	nonemptySuite = regexp.MustCompile(`(?i)\brunning [1-9]\d* tests?\b|^ok\s+\S+`)
)

// Go reports ok even for packages marked [no tests to run]. Other packages
// or Cargo suites in the same invocation may still have run tests.
func hasNonemptySuite(text string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		if nonemptySuite.MatchString(line) && !emptySuite.MatchString(line) {
			return true
		}
	}
	return false
}

type capture struct{ route, asset, digest string }

func (a *acceptance) log(line string) {
	a.observations = append(a.observations, truncateUTF8Bytes(strings.Join(strings.Fields(line), " "), 240))
	if len(a.observations) > 12 {
		a.observations = a.observations[1:]
	}
}

func inconclusiveCommand(command string) bool {
	if strings.ContainsAny(strings.ReplaceAll(command, "2>&1", ""), ";|\n&`$") {
		return true
	}
	isGo := strings.HasPrefix(command, "go ")
	for _, token := range shellToken.FindAllString(command, -1) {
		flag, value, hasValue := strings.Cut(strings.Trim(token, `"'`), "=")
		if isGo && (flag == "--n" || flag == "--c" || flag == "--test.list") {
			flag = flag[1:]
		}
		if isGo && hasValue && (flag == "-n" || flag == "-c") {
			if enabled, err := strconv.ParseBool(value); err == nil && !enabled {
				continue
			}
		}
		if strings.HasPrefix(flag, "--help") || strings.HasPrefix(flag, "--list") || strings.HasPrefix(flag, "--dry-run") {
			return true
		}
		switch flag {
		case "-c", "-e", "-h", "-V", "-help", "-version", "--version", "-list", "-test.list",
			"--dryRun", "--dry", "--no-run", "--collect-only", "--collectonly", "--co",
			"--showConfig", "--show-config", "--print-config":
			return true
		case "-n":
			// In pytest -n selects workers, not a dry run.
			if isGo || strings.HasPrefix(command, "make ") {
				return true
			}
		}
	}
	return false
}

func (a *acceptance) observe(tc model.ToolCall, act activity, out toolCallOutcome, text string) {
	if a == nil {
		return
	}
	var in struct {
		Path, Action, Selector, URL, Command string
		Crop                                 json.RawMessage
	}
	_ = json.Unmarshal(normalizeToolArgs(tc.Function.Arguments), &in)
	name := tc.Function.Name
	action := strings.ToLower(strings.TrimSpace(in.Action))
	text, _, _ = strings.Cut(text, "\n[post_tool hook]")
	if name == "manage_task" && action == "verify" {
		report, ok := verificationReport(text)
		if ok && !out.failed && !out.blocked && report.BusinessVerified && report.Passed {
			a.checked = true
			a.log("ok: background artifact checks")
		}
		return
	}
	command := strings.TrimSpace(in.Command)
	runner := name == "shell" && runtimeRunner.MatchString(command)
	check := name == "shell" && (act.check || runner)
	imageRead := name == "view_image" || name == "read_file" && (act.acceptance || len(out.images) > 0)
	relevant := check || act.write || name == "browser" || imageRead
	if !relevant {
		return
	}
	key := name
	switch name {
	case "shell":
		key += " " + command
	case "browser":
		key += " " + action
	default:
		key += " " + in.Path
	}
	label := truncateUTF8Bytes(strings.Join(strings.Fields(key), " "), 120)
	a.reviewed = false
	sandboxBlocked := name == "browser" && (out.failed || action != "text" && action != "eval") && sandboxError.MatchString(text)
	emptyRun := check && (emptyTestRun.MatchString(text) || emptySuite.MatchString(text) && !hasNonemptySuite(text))
	if out.failed || out.blocked || sandboxBlocked || emptyRun || (check || name == "browser") && failedResult.MatchString(text) {
		if name == "browser" {
			a.page, a.route, a.asset = "", "", ""
		}
		issue := label + ": " + truncateUTF8Bytes(strings.Join(strings.Fields(text), " "), 160)
		if out.blocked || sandboxBlocked || blockedResult.MatchString(text) {
			a.blocks[key] = "blocked: " + issue
		} else {
			a.failures[key] = "failed: " + issue
		}
		return
	}
	delete(a.failures, key)
	delete(a.blocks, key)
	if act.write {
		a.invalidate()
		a.wrote = true
		a.log("changed: " + label)
	}
	if check {
		if inconclusiveCommand(command) || synthetic.MatchString(command+"\n"+text) {
			a.log("inconclusive: " + label)
			return
		}
		a.checked = true
		if runner && e2ePassed.MatchString(text) {
			a.e2e = true
		}
		a.log("ok: " + label + " — " + truncateUTF8Bytes(text, 120))
	}
	if name == "browser" {
		switch action {
		case "navigate":
			a.page, a.route, a.asset = "", "", ""
			u, err := url.Parse(in.URL)
			if err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https") && !synthetic.MatchString(in.URL+text) {
				a.page = u.Host + u.Path
				a.log("opened: " + a.page)
			}
		case "click", "type":
			a.route, a.asset = "", ""
			if a.page != "" && in.Selector != "" && strings.HasSuffix(strings.TrimSpace(text), "found=true") && !synthetic.MatchString(in.Selector+text) && (action == "click" || a.mode == "e2e") {
				a.route = a.page + " " + strings.TrimSpace(in.Selector)
				a.log("interaction: " + a.route)
			}
		case "text":
			if a.route != "" && strings.TrimSpace(text) != "" {
				a.e2e = true
				a.log("result: " + text)
			}
		case "assets":
			var paths []string
			a.asset = ""
			if a.page != "" && json.Unmarshal([]byte(text), &paths) == nil {
				if synthetic.MatchString(text) {
					a.route = ""
					break
				}
				for _, p := range paths {
					if a.validAsset(p) {
						a.asset = p
						a.log("loaded: " + p)
						break
					}
				}
			}
		case "eval":
			// Arbitrary JS may have replaced the scene; require a fresh entry.
			a.page, a.route, a.asset = "", "", ""
		case "screenshot":
			in.Path = strings.TrimSpace(in.Path)
			if in.Path == "" {
				in.Path = "screenshot.png"
			}
			p := filepath.Clean(in.Path)
			if old, ok := a.captures[p]; ok && a.frames[old.route] == old.digest {
				delete(a.frames, old.route)
			}
			delete(a.captures, p)
			if a.route != "" && a.asset != "" && !synthetic.MatchString(p) {
				match := shotDigest.FindStringSubmatch(strings.TrimSpace(text))
				if match == nil {
					a.log("missing or invalid screenshot digest: " + p)
					break
				}
				a.captures[p] = capture{route: a.route, asset: a.asset, digest: match[1]}
				a.page, a.route, a.asset = "", "", ""
				a.log("captured: " + p)
			}
		}
	}
	if (imageRead || name == "browser" && action == "screenshot") && len(out.images) > 0 {
		path := filepath.Clean(in.Path)
		c, ok := a.captures[path]
		if !ok {
			if imageRead {
				a.recordUnverifiedImages(out.images)
			}
			a.log("image without runtime provenance: " + path)
			return
		}
		if len(in.Crop) > 0 || strings.Contains(text, " -> ") {
			a.log("inspect original full frame: " + path)
			return
		}
		img := out.images[0]
		digest := acceptanceImageDigest(img)
		if digest != c.digest {
			delete(a.frames, c.route)
			a.failures[key] = "screenshot changed after capture: " + path
			return
		}
		if !tools.NonblankImage(img) {
			a.failures[key] = "blank or undecodable screenshot: " + path
			delete(a.frames, c.route)
			return
		}
		for route, frame := range a.frames {
			if frame == digest && route != c.route {
				a.log("duplicate frame: " + path)
				return
			}
		}
		a.frames[c.route] = digest
		a.log("nonblank: " + path + " via " + c.route + "; asset: " + c.asset)
	}
}

func (a *acceptance) recordUnverifiedImages(images []tools.ImageAttachment) {
	for _, img := range images {
		if img.MIMEType != "image/png" {
			continue
		}
		digest := acceptanceImageDigest(img)
		if !a.unverifiedImages[digest] && tools.NonblankImage(img) {
			a.unverifiedImages[digest] = true
		}
	}
}

func acceptanceImageDigest(img tools.ImageAttachment) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(img.Base64Data)))
}

func (a *acceptance) validAsset(p string) bool {
	if !resource.MatchString(p) || synthetic.MatchString(p) {
		return false
	}
	if a.mode == "game" {
		switch strings.ToLower(filepath.Ext(p)) {
		case ".css", ".woff", ".woff2":
			return false
		}
	}
	return true
}
