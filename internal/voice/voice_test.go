package voice

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func synthSpeechWithSilence() []int16 {
	out := make([]int16, 0, SampleRate*3)
	out = append(out, make([]int16, SampleRate)...) // 1s silence
	for i := 0; i < SampleRate; i++ {
		t := float64(i) / float64(SampleRate)
		v := 0.25*math.Sin(2*math.Pi*440*t) + 0.05*math.Sin(2*math.Pi*30*t)
		out = append(out, int16(v*32767))
	}
	out = append(out, make([]int16, SampleRate)...) // 1s silence
	return out
}

func TestDSPTrimNormalizeAndWAV(t *testing.T) {
	trimmed, stats, err := ConditionAudio(synthSpeechWithSilence(), SampleRate)
	if err != nil {
		t.Fatalf("ConditionAudio: %v", err)
	}
	if stats.SpeechDurationMS < 900 || stats.SpeechDurationMS > 1700 {
		t.Fatalf("unexpected trimmed speech duration: %dms", stats.SpeechDurationMS)
	}
	if stats.PeakLevel < 0.65 || stats.PeakLevel > 0.75 {
		t.Fatalf("unexpected peak level: %f", stats.PeakLevel)
	}
	wav := EncodeWAV(trimmed, SampleRate)
	if string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" || len(wav) != 44+len(trimmed)*2 {
		t.Fatalf("invalid WAV header/len: %d", len(wav))
	}
	if _, _, err := ConditionAudio(make([]int16, SampleRate*2), SampleRate); err == nil {
		t.Fatal("expected silence rejection")
	}
}

func TestHallucinationAndPolishGuard(t *testing.T) {
	for _, bad := range []string{"Thank you for watching.", "谢谢观看！", "ご視聴ありがとうございました", "谢谢 谢谢 谢谢 谢谢 谢谢"} {
		if got, ok := FilterHallucination(bad); ok {
			t.Errorf("should have filtered %q, got %q", bad, got)
		}
	}
	for _, good := range []string{"把 src/terminal/input.rs 的 DECSTBM dock 修一下", "日本語とEnglishの混在テストです"} {
		if got, ok := FilterHallucination(good); !ok || got != good {
			t.Errorf("should keep %q, got %q (%v)", good, got, ok)
		}
	}
	if !PassesPolishGuard("帮我修一下特米诺点RS的bug", "帮我修一下 terminal.rs 的 bug", false) {
		t.Fatal("expected CJK->English identifier polish to pass")
	}
	if PassesPolishGuard("修一下 bug", "修正后的文本：请帮我修复这个项目的全部错误并且发布新版本到远程服务器", false) {
		t.Fatal("expected verbose rewrite to be rejected")
	}
}

func TestMultilingualSTTWithFallbackAndPolish(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), "gpt-4o-transcribe") {
				http.Error(w, `{"error":{"message":"model not found"}}`, http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"text":     "帮我修一下 terminal 点 RS 的 bug",
				"language": "zh",
			})
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{"content": "帮我修一下 terminal.rs 的 bug"},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	if cfg.Polish {
		t.Fatalf("DefaultConfig().Polish must default to false to protect offline privacy")
	}
	cfg.Polish = true
	cfg.BaseURL = srv.URL + "/v1"
	cfg.APIKey = "sk-test"
	ep := &Endpoint{BaseURL: srv.URL + "/v1", APIKey: "sk-test", Model: "mock-chat", API: "chat"}
	res, err := TranscribePCM(context.Background(), synthSpeechWithSilence(), cfg, ep, "")
	if err != nil {
		t.Fatalf("TranscribePCM: %v", err)
	}
	if res.BackendUsed != "cloud:whisper-large-v3-turbo" {
		t.Errorf("backend = %q", res.BackendUsed)
	}
	if res.DetectedLanguage != "zh" {
		t.Errorf("lang = %q", res.DetectedLanguage)
	}
	if res.Text != "帮我修一下 terminal.rs 的 bug" || !res.Polished {
		t.Errorf("text = %q polished=%v", res.Text, res.Polished)
	}
}

func TestUnconfiguredExternalNeverLeaksAudioToChatEndpoint(t *testing.T) {
	leaked := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/audio/transcriptions") {
			leaked = true
		}
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.LocalEngine = "http" // no local HTTP URL set -> fails cleanly without downloading during unit test
	ep := &Endpoint{BaseURL: srv.URL + "/v1", APIKey: "sk-chat", Model: "mock-chat", API: "chat"}
	if cfg.ExternalConfigured() {
		t.Fatal("default config must not mark external configured")
	}
	_, err := TranscribePCM(context.Background(), synthSpeechWithSilence(), cfg, ep, "")
	if err == nil {
		t.Fatal("expected error when neither external nor local engine is configured")
	}
	if leaked {
		t.Fatal("audio MUST NOT leak to unconfigured chat endpoint!")
	}
}

func TestParseSherpaSenseVoiceOutput(t *testing.T) {
	raw := `{"text": "<|zh|><|NEUTRAL|><|Speech|><|withitn|>帮我修一下 terminal.rs 的 bug。", "lang": "<|zh|>"}`
	text, lang, ok := ParseSherpaOutput(raw, "")
	if !ok || text != "帮我修一下 terminal.rs 的 bug。" || lang != "zh" {
		t.Fatalf("ParseSherpaOutput = (%q, %q, %v)", text, lang, ok)
	}
}
