package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func acceptanceFrame(t *testing.T, level byte) tools.ImageAttachment {
	t.Helper()
	src := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			src.SetRGBA(x, y, color.RGBA{R: byte(x) * level, A: 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, src); err != nil {
		t.Fatal(err)
	}
	return tools.ImageAttachment{MIMEType: "image/png", Base64Data: base64.StdEncoding.EncodeToString(b.Bytes())}
}

func TestAcceptanceEvidence(t *testing.T) {
	e := &Engine{}
	if e.newAcceptance("rename helper") != nil || e.newAcceptance("解释游戏原理") != nil {
		t.Fatal("unrelated turn activated")
	}
	a := e.newAcceptance("修游戏关卡")
	require := func(status string) {
		t.Helper()
		if a.verdict() != status {
			t.Fatalf("want %s: %s", status, a.checklist())
		}
	}
	observe := func(name, args, text string, out toolCallOutcome) {
		t.Helper()
		tc := makeToolCall("1", name, args)
		a.observe(tc, classify(tc), out, text)
	}
	require("UNVERIFIED")
	observe("write_file", `{"path":"game.js"}`, "ok", toolCallOutcome{})
	require("IMPLEMENTED")
	const test = `{"command":"npm test"}`
	observe("shell", test, "denied", toolCallOutcome{blocked: true, failed: true})
	require("BLOCKED")
	observe("shell", test, "exit code 1", toolCallOutcome{failed: true})
	require("FAILED")
	observe("shell", test, "green", toolCallOutcome{})
	require("PARTIAL")
	shot := func(id string, level byte) {
		observe("browser", `{"action":"navigate","url":"http://app/"}`, "ok", toolCallOutcome{})
		observe("browser", fmt.Sprintf(`{"action":"click","selector":"#%s"}`, id), "found=true", toolCallOutcome{})
		observe("browser", `{"action":"assets"}`, `["/assets/world.glb"]`, toolCallOutcome{})
		img := acceptanceFrame(t, level)
		saved := fmt.Sprintf("saved sha256=%x", sha256.Sum256([]byte(img.Base64Data)))
		observe("browser", fmt.Sprintf(`{"action":"screenshot","path":"%s.png"}`, id), saved, toolCallOutcome{})
		observe("view_image", fmt.Sprintf(`{"path":"%s.png"}`, id), "ok", toolCallOutcome{images: []tools.ImageAttachment{img}})
	}
	shot("test-floor", 3)
	shot("direct-spawn", 2)
	shot("new", 1)
	shot("continue", 1)
	require("PARTIAL")
	shot("continue", 0)
	require("FAILED")
	shot("continue", 2)
	require("PASS")
	if len(a.unverifiedImages) != 2 { // Only the test-floor and direct-spawn images lack captures.
		t.Fatal(a.checklist())
	}
	observe("edit_file", `{"path":"game.js"}`, "changed", toolCallOutcome{})
	require("IMPLEMENTED")
}

func TestAcceptanceBrowserSandbox(t *testing.T) {
	for _, msg := range []string{"tool error: no usable browser sandbox: select a supported browser", "browser: OS sandbox unavailable"} {
		a := (&Engine{Verify: "visual"}).newAcceptance("verify")
		observe := func(name, args, text string, failed bool, want string) {
			t.Helper()
			call := makeToolCall("1", name, args)
			a.observe(call, classify(call), toolCallOutcome{failed: failed}, text)
			if a.verdict() != want {
				t.Fatalf("want %s: %s", want, a.checklist())
			}
		}
		const nav = `{"action":"navigate","url":"http://app/"}`
		const click = `{"action":"click","selector":"#start"}`
		observe("shell", `{"command":"npm test"}`, "exit code 1\n"+msg, true, "FAILED")
		observe("shell", `{"command":"npm test"}`, "ok", false, "PARTIAL")
		observe("browser", nav, msg, true, "BLOCKED")
		observe("write_file", `{"path":"qa.js"}`, "ok", false, "BLOCKED")
		observe("browser", click, "found=false", false, "FAILED")
		observe("browser", click, "found=true", false, "BLOCKED")
		if a.guard() != "" {
			t.Fatal("follow-up requested while blocked")
		}
		observe("browser", nav, "ok", false, "PARTIAL")
		observe("browser", nav, msg, false, "BLOCKED")
	}
}

func TestAcceptanceUnverifiedImages(t *testing.T) {
	e := &Engine{Verify: "visual"}
	a := e.newAcceptance("verify")
	read := func(name, path string, img tools.ImageAttachment) {
		t.Helper()
		call := makeToolCall("1", name, fmt.Sprintf(`{"path":%q}`, path))
		a.observe(call, classify(call), toolCallOutcome{images: []tools.ImageAttachment{img}}, "ok")
	}
	if a.guard() == "" {
		t.Fatal("missing initial follow-up")
	}
	img := acceptanceFrame(t, 1)
	read("view_image", "a.png", img)
	read("read_file", "copy.png", img)
	read("read_file", "a.png", acceptanceFrame(t, 2))
	read("view_image", "blank.png", acceptanceFrame(t, 0))
	read("read_file", "bad.png", tools.ImageAttachment{MIMEType: "image/png", Base64Data: "bad"})
	other := acceptanceFrame(t, 3)
	other.MIMEType = "image/jpeg"
	read("view_image", "other.jpg", other)
	if a.verdict() != "UNVERIFIED" || a.guard() != "" || !strings.Contains(a.checklist(), "unverified images: 2") {
		t.Fatal(a.checklist())
	}
	write := makeToolCall("2", "write_file", `{"path":"qa.js"}`)
	a.observe(write, classify(write), toolCallOutcome{}, "ok")
	read("view_image", "again.png", img)
	if a.verdict() != "IMPLEMENTED" || len(a.unverifiedImages) != 2 || len(a.frames) != 0 || len(a.captures) != 0 {
		t.Fatal(a.checklist())
	}
	if len(e.newAcceptance("verify").unverifiedImages) != 0 {
		t.Fatal("image history leaked across turns")
	}
}

func TestAcceptanceRejectsShellCaptures(t *testing.T) {
	a := (&Engine{Verify: "game"}).newAcceptance("verify")
	call := makeToolCall("1", "shell", `{"command":"node playtest.js"}`)
	const traces = `{"entry":"new","action":"click","asset":"/world.glb","screenshot":"new.png"}
{"entry":"continue","action":"click","asset":"/world.glb","screenshot":"continue.png"}`
	a.observe(call, classify(call), toolCallOutcome{}, traces)
	for i, path := range []string{"new.png", "continue.png"} {
		view := makeToolCall("2", "view_image", fmt.Sprintf(`{"path":%q}`, path))
		img := acceptanceFrame(t, byte(i+1))
		a.observe(view, classify(view), toolCallOutcome{images: []tools.ImageAttachment{img}}, "ok")
	}
	if !a.checked || a.e2e || len(a.captures) != 0 || len(a.frames) != 0 || len(a.unverifiedImages) != 2 || a.verdict() == "PASS" {
		t.Fatal(a.checklist())
	}
}

func TestAcceptanceRequiresMatchingBrowserDigest(t *testing.T) {
	for _, tc := range []struct {
		saved    string
		mismatch bool
	}{
		{"saved", false},
		{"saved sha256=", false},
		{"saved sha256=invalid", false},
		{"saved sha256=" + strings.Repeat("0", 64), true},
	} {
		a := (&Engine{Verify: "game"}).newAcceptance("verify")
		a.route, a.asset = "app #new", "/world.glb"
		shot := makeToolCall("1", "browser", `{"action":"screenshot"}`)
		a.observe(shot, classify(shot), toolCallOutcome{}, tc.saved)
		view := makeToolCall("2", "view_image", `{"path":"screenshot.png"}`)
		img := acceptanceFrame(t, 1)
		a.observe(view, classify(view), toolCallOutcome{images: []tools.ImageAttachment{img}}, "ok")
		if len(a.frames) != 0 {
			t.Fatalf("accepted %q: %s", tc.saved, a.checklist())
		}
		if tc.mismatch {
			if a.verdict() != "FAILED" || len(a.unverifiedImages) != 0 {
				t.Fatalf("digest mismatch not reported: %s", a.checklist())
			}
		} else if len(a.captures) != 0 {
			t.Fatalf("registered without digest: %s", a.checklist())
		}
	}
}

func TestAcceptanceGuardsAndPrefix(t *testing.T) {
	isolateAgentTest(t)
	finish := respondChat("PASS", "", nil, model.Usage{})
	calls := func(id, name, args string) fakeResponseFunc {
		return respondChat("", "", []model.ToolCall{makeToolCall(id, name, args)}, model.Usage{})
	}
	for _, progress := range []bool{false, true} {
		responses := []fakeResponseFunc{finish, finish}
		if progress {
			responses = []fakeResponseFunc{finish, calls("1", "write_file", `{"path":"game.js","content":"ok"}`), finish, calls("2", "shell", `{"command":"npm test"}`), finish}
		}
		fs := newFakeServer(t, responses...)
		e := &Engine{Client: fs.client(), Model: "main", Workspace: t.TempDir(), Registry: tools.NewRegistry()}
		e.Registry.Register(&tools.WriteFileTool{})
		e.Registry.Register(waveProbe{name: "shell", capability: permissions.CapShell, run: func(json.RawMessage) tools.RichOutput { return tools.RichOutput{Text: "ok"} }})
		var stream strings.Builder
		res, err := e.RunTurn(context.Background(), "build a game", Hooks{OnTextDelta: func(s string) { stream.WriteString(s) }})
		if err != nil || fs.callCount() != len(responses) || strings.Contains(res.Response, "PASS") || stream.String() != res.Response || e.Messages[len(e.Messages)-1].Content != res.Response {
			t.Fatalf("%+v %v", res, err)
		}
		system := func(i int) string {
			return decodeRequest(t, fs.requestBody(i))["messages"].([]any)[0].(map[string]any)["content"].(string)
		}
		for i := 1; i < fs.callCount(); i++ {
			if system(i) != system(0) {
				t.Fatal("unstable prefix")
			}
		}
	}
}

func TestAcceptanceModeSelection(t *testing.T) {
	for _, tc := range []struct{ verify, prompt, want string }{
		{"code", "fix game unit tests", "code"},
		{"code", "fix frontend tests", "code"},
		{"e2e", "test game controls", "e2e"},
		{"e2e", "test landing page", "e2e"},
		{"visual", "review game sprites", "visual"},
		{"game", "explain the UI", "game"},
		{"auto", "fix game unit tests", "game"},
		{"auto", "review game sprites", "game"},
		{"auto", "test landing page with Playwright", "visual"},
		{"auto", "test login with Playwright", "e2e"},
		{"auto", "fix unit tests", "code"},
	} {
		a := (&Engine{Verify: tc.verify, ReviewModel: "reviewer"}).newAcceptance(tc.prompt)
		if a == nil || a.mode != tc.want {
			t.Errorf("%+v: got %+v", tc, a)
		}
	}
}

func TestAcceptanceModes(t *testing.T) {
	for _, tc := range []struct{ mode, quality, cmd, output, want string }{
		{"code", "fast", "go test ./...", "ok", "PASS"},
		{"code", "standard", "go test ./... || true", "ok", "UNVERIFIED"},
		{"game", "fast", "go test ./...", "ok", "PARTIAL"},
		{"visual", "standard", "npm run build", "ok", "PARTIAL"},
		{"e2e", "standard", "npm test", "ok", "PARTIAL"},
		{"e2e", "thorough", "npx playwright test", "3 passed", "PASS"},
		{"e2e", "thorough", "npx playwright test", "3 failed", "FAILED"},
	} {
		a := (&Engine{Verify: tc.mode, Quality: tc.quality}).newAcceptance("verify")
		call := makeToolCall("1", "shell", fmt.Sprintf(`{"command":%q}`, tc.cmd))
		a.observe(call, classify(call), toolCallOutcome{}, tc.output)
		if got := a.verdict(); got != tc.want {
			t.Errorf("%+v: %s", tc, a.checklist())
		}
	}
}

func TestAcceptanceReadCeiling(t *testing.T) {
	isolateAgentTest(t)
	zero := 0
	fs := newFakeServer(t, respondChat("", "", []model.ToolCall{makeToolCall("1", "view_image", `{"path":"image.png"}`)}, model.Usage{}), respondChat("PASS", "", nil, model.Usage{}))
	e := &Engine{Client: fs.client(), Model: "main", Workspace: t.TempDir(), Registry: tools.NewDefaultRegistry(), MaxReadCalls: &zero, Verify: "visual"}
	res, err := e.RunTurn(context.Background(), "verify", Hooks{OnToolStart: func(string, json.RawMessage) { t.Fatal("read bypassed") }})
	if err != nil || !strings.HasPrefix(res.Response, "Acceptance: BLOCKED") || fs.callCount() != 2 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestAcceptanceReservation(t *testing.T) {
	e := &Engine{Registry: tools.NewDefaultRegistry()}
	l := e.newLedger(40)
	l.acceptance = e.newAcceptance("实现游戏")
	view := classify(makeToolCall("1", "view_image", `{"path":"shot.png"}`))
	if l.block(activity{read: true}, 30, 0) == "" || l.block(view, 39, 0) != "" {
		t.Fatal("missing reservation")
	}
	zero := 0
	l.readLimit = &zero
	if l.block(view, 39, 0) == "" {
		t.Fatal("read limit bypassed")
	}
}
