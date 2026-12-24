package voice

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWSFrameEncoderAndWAVExtract(t *testing.T) {
	mask := [4]byte{0x11, 0x22, 0x33, 0x44}
	frame := EncodeWSClientFrame(0x01, []byte("Done"), mask)
	if frame[0] != 0x81 || frame[1] != (0x80|4) {
		t.Fatalf("unexpected header: %x %x", frame[0], frame[1])
	}
	unmasked := make([]byte, 4)
	for i := 0; i < 4; i++ {
		unmasked[i] = frame[6+i] ^ mask[i&3]
	}
	if string(unmasked) != "Done" {
		t.Fatalf("unmasked mismatch: %q", string(unmasked))
	}

	samples := []int16{0, 1000, -1000, 12345, -23456}
	wav := EncodeWAV(samples, SampleRate)
	dec, sr, ok := ExtractPCM16WAV(wav)
	if !ok || sr != SampleRate || len(dec) != len(samples) {
		t.Fatalf("ExtractPCM16WAV failed: ok=%v sr=%d len=%d", ok, sr, len(dec))
	}
	for i := range samples {
		if dec[i] != samples[i] {
			t.Fatalf("sample[%d]=%d want %d", i, dec[i], samples[i])
		}
	}
}

func TestRestoreWorkspaceTermsAndSpeechSummary(t *testing.T) {
	tmp := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmp, "Cargo.toml"), nil, 0o644)
	out := RestoreWorkspaceTerms("帮 我 看 一 下 莱昂 的 cargo.toml 和 github 同步", tmp)
	if !strings.Contains(out, "Lyon") || !strings.Contains(out, "Cargo.toml") || !strings.Contains(out, "GitHub") {
		t.Fatalf("RestoreWorkspaceTerms failed: %q", out)
	}
	if !strings.Contains(out, "帮我看一下") {
		t.Fatalf("CJK spacing should collapse: %q", out)
	}

	md := "## 结论\n\n磁盘剩余 **437 GB**，运行正常。\n```bash\ndf -h\n```\n| a | b |\n|---|---|\n无需清理，[详情](https://example.com)。"
	spoken := SummarizeForSpeech(md)
	if strings.Contains(spoken, "```") || strings.Contains(spoken, "df -h") || strings.Contains(spoken, "https://") {
		t.Fatalf("SummarizeForSpeech leaked markdown: %q", spoken)
	}
	if !strings.Contains(spoken, "437 GB") {
		t.Fatalf("SummarizeForSpeech dropped key info: %q", spoken)
	}
}
