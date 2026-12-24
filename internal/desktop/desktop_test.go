package desktop

import (
	"strings"
	"testing"
)

func TestColloquialReflexMatcherZHAndEN(t *testing.T) {
	cases := []struct {
		in   string
		kind IntentKind
		arg  string
		ok   bool
	}{
		{"停一下！", IntentBargeInStop, "", true},
		{"stop", IntentBargeInStop, "", true},
		{"先别做了。", IntentBargeInStop, "", true},
		{"关闭麦克风", IntentExitLiveMode, "", true},
		{"往下翻一页", IntentPageDown, "", true},
		{"scroll up", IntentPageUp, "", true},
		{"放大", IntentZoomIn, "", true},
		{"下一个标签页", IntentShortcut, "next_tab", true},
		{"打开记事本", IntentOpenApp, "notepad", true},
		{"看看屏幕", IntentInspectScreen, "", true},
		{"列出窗口", IntentListWindows, "", true},
		{"记一下：明天下午三点开会", IntentSaveNote, "明天下午三点开会", true},
		{"切换到 Chrome", IntentFocusWindow, "Chrome", true},
		{"帮我重构 voice.go 并跑测试", "", "", false},
	}
	for _, tc := range cases {
		got, ok := MatchReflex(tc.in)
		if ok != tc.ok {
			t.Fatalf("MatchReflex(%q): got ok=%v want %v", tc.in, ok, tc.ok)
		}
		if ok && (got.Kind != tc.kind || got.Arg != tc.arg) {
			t.Fatalf("MatchReflex(%q): got (%v, %q) want (%v, %q)", tc.in, got.Kind, got.Arg, tc.kind, tc.arg)
		}
	}
}

func TestAutoSafeRiskGate(t *testing.T) {
	if ClassifyActionRisk("page_down", "") != RiskSafe {
		t.Fatal("page_down should be safe")
	}
	if ClassifyActionRisk("observe", "") != RiskSafe {
		t.Fatal("observe should be safe")
	}
	if ClassifyActionRisk("open_app", "notepad") != RiskSafe {
		t.Fatal("open_app notepad should be safe")
	}
	if ClassifyActionRisk("click", "删除全部文件") != RiskConfirm {
		t.Fatal("delete click should require confirmation")
	}
	if ClassifyActionRisk("type", "password123") != RiskConfirm {
		t.Fatal("password typing should require confirmation")
	}
	if ClassifyActionRisk("type", "rm -rf /") != RiskBlocked {
		t.Fatal("rm -rf / must be blocked")
	}
}

func TestFrameChangeGateAndLocalNote(t *testing.T) {
	s1, ch1, h1 := CheckFrameChange([]byte("go-frame-alpha"))
	if !ch1 {
		t.Fatal("first frame must be marked changed")
	}
	s2, ch2, h2 := CheckFrameChange([]byte("go-frame-alpha"))
	if ch2 || s1 != s2 || h1 != h2 {
		t.Fatalf("identical frame should not change: seq %d/%d hash %s/%s", s1, s2, h1, h2)
	}
	s3, ch3, _ := CheckFrameChange([]byte("go-frame-beta"))
	if !ch3 || s3 <= s2 {
		t.Fatal("modified frame must bump seq")
	}
	out, err := ExecuteReflex(ReflexIntent{Kind: IntentSaveNote, Arg: "Go Lyon Voice 2.0 测试"})
	if err != nil || !out.Executed || !strings.Contains(out.Summary, "Go Lyon Voice 2.0 测试") {
		t.Fatalf("ExecuteReflex save note failed: %+v err=%v", out, err)
	}
}
