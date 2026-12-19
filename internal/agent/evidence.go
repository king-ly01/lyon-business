package agent

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/king-ly01/lyonex/internal/model"
	"github.com/king-ly01/lyonex/internal/tools"
)

var (
	imagePath     = regexp.MustCompile(`(?i)\.(png|jpe?g|gif|webp)$`)
	runtimeRunner = regexp.MustCompile(`(?i)^(?:(?:npx|pnpm exec|yarn|bunx) )?(?:playwright test|cypress run)\b|^(?:npm|yarn|pnpm|bun) (?:run )?(?:test:)?e2e\b|^(?:(?:node|python3?|godot[34]?|unity|love)\s+|\./)[\w./-]*(?:playtest|e2e|smoke|playwright|acceptance)[\w./-]*(?:\s|$)`)
	synthetic     = regexp.MustCompile(`(?i)test[-_ /]?(floor|ground|scene|level|map|platform|room|arena)|fixture|mock|sandbox|placeholder|dummy|synthetic|direct[-_ ]?(spawn|construct|init|load)|new\s+\w*(game|scene|player)\s*\(|测试地面|测试场景|直接构造|占位`)
	e2ePassed     = regexp.MustCompile(`(?i)\b([1-9][0-9]* (?:tests? )?passed|all specs passed|e2e (ok|passed)|pass:)\b`)
	shotDigest    = regexp.MustCompile(`(?:^|\s)sha256=([0-9a-f]{64})$`)
	resource      = regexp.MustCompile(`(?i)\.(png|jpe?g|webp|gif|svg|avif|ktx2?|glb|gltf|obj|fbx|atlas|tmx|tres|pck|data|wasm|woff2?|css)$`)
	blockedResult = regexp.MustCompile(`(?i)permission denied|denied by permission|blocked by|not allowed|command not found|executable file not found|no usable browser|sandboxed shell did not start|read budget exhausted|connection refused`)
	failedResult  = regexp.MustCompile(`(?im)^exit code [1-9]|^FAIL(?:\s|$)|[1-9]\d* (?:tests? )?failed\b|^error:|found=false|no tests (?:found|ran)`)
)

type capture struct{ route, asset, digest string }

func (a *acceptance) log(line string) {
	a.observations = append(a.observations, truncateUTF8Bytes(strings.Join(strings.Fields(line), " "), 240))
	if len(a.observations) > 12 {
		a.observations = a.observations[1:]
	}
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
	command := strings.TrimSpace(in.Command)
	runner := name == "shell" && runtimeRunner.MatchString(command)
	check := name == "shell" && (act.check || runner)
	relevant := check || act.write || name == "browser" || name == "view_image" || (name == "read_file" && act.acceptance)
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
	if out.failed || (check || name == "browser") && failedResult.MatchString(text) {
		if name == "browser" {
			a.page, a.route, a.asset = "", "", ""
		}
		issue := label + ": " + truncateUTF8Bytes(strings.Join(strings.Fields(text), " "), 160)
		if out.blocked || blockedResult.MatchString(text) {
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
		if strings.ContainsAny(strings.ReplaceAll(command, "2>&1", ""), ";|\n&`$") || strings.Contains(command, " -c ") || strings.Contains(command, " -e ") || strings.Contains(command, "--help") || strings.Contains(command, "--list") || strings.Contains(command, "--dry-run") || synthetic.MatchString(command+"\n"+text) {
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
	if (name == "view_image" || name == "read_file" || name == "browser" && action == "screenshot") && len(out.images) > 0 {
		path := filepath.Clean(in.Path)
		c, ok := a.captures[path]
		if !ok {
			a.log("image without runtime provenance: " + path)
			return
		}
		if len(in.Crop) > 0 || strings.Contains(text, " -> ") {
			a.log("inspect original full frame: " + path)
			return
		}
		img := out.images[0]
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(img.Base64Data)))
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
