// Package voice implements cross-platform zero-dependency audio capture,
// pure-Go DSP/VAD conditioning, workspace vocabulary priming, 99+ language
// multilingual STT routing, hallucination filtering, and optional two-pass
// code-term semantic polish for Lyon Business.
package voice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/mattn/go-runewidth"
)

const (
	SampleRate    = 16000
	channels      = 1
	bitsPerSample = 16
	maxAudioBytes = 20 << 20
)

var defaultSTTFallbacks = []string{
	"gpt-4o-transcribe",
	"whisper-large-v3-turbo",
	"whisper-1",
}

// LanguagePreset is one entry in the `/voice lang` multilingual selector.
type LanguagePreset struct {
	Code        string
	Description string
}

// Languages lists the curated multilingual presets (any ISO-639-1 code is also accepted).
var Languages = []LanguagePreset{
	{"auto", "自动检测 · 支持中英等多国语言混说 (Auto-detect / Multilingual)"},
	{"zh", "中文 · 普通话 (Chinese Simplified)"},
	{"zh-TW", "中文 · 繁體 (Chinese Traditional)"},
	{"yue", "粤语 (Cantonese)"},
	{"en", "English (英语)"},
	{"ja", "日本語 (Japanese)"},
	{"ko", "한국어 (Korean)"},
	{"fr", "Français (法语)"},
	{"de", "Deutsch (德语)"},
	{"es", "Español (西班牙语)"},
	{"ru", "Русский (俄语)"},
	{"pt", "Português (葡萄牙语)"},
	{"it", "Italiano (意大利语)"},
	{"ar", "العربية (阿拉伯语)"},
	{"hi", "हिन्दी (印地语)"},
	{"th", "ไทย (泰语)"},
	{"vi", "Tiếng Việt (越南语)"},
	{"id", "Bahasa Indonesia (印尼语)"},
}

// Config stores Lyon Business Voice preferences in ~/.config/lyon-business/voice.json.
type Config struct {
	Source             string `json:"source"`           // "" (unset -> prompt) | "local" | "external"
	Backend            string `json:"backend"`          // "auto" | "local" | "external" | "multimodal"
	ExternalProfile    string `json:"external_profile"` // Profile name from /connect (credentials stay in /connect!)
	BaseURL            string `json:"base_url"`         // Optional env override (LYON_VOICE_URL)
	APIKey             string `json:"api_key"`          // Optional env override (LYON_VOICE_KEY)
	Model              string `json:"model"`
	Language           string `json:"language"`
	TranslateTo        string `json:"translate_to"`
	VADAutoStop        bool   `json:"vad_auto_stop"`
	VADSilenceMS       int    `json:"vad_silence_ms"`
	MaxDurationSecs    int    `json:"max_duration_secs"`
	Polish             bool   `json:"polish"`
	AutoSend           bool   `json:"autosend"`
	LocalEngine        string `json:"local_engine"`
	LocalModelPath     string `json:"local_model_path"`
	LocalHTTPURL       string `json:"local_http_url"`
	NativeModel        string `json:"native_model"`
	LiveMode           bool   `json:"live_mode"`
	SpeakReplies       bool   `json:"speak_replies"`
	ReflexEnabled      bool   `json:"reflex_enabled"`
	StreamingSubtitles bool   `json:"streaming_subtitles"`
}

func DefaultConfig() Config {
	return Config{
		Source:             "",
		Backend:            "auto",
		Model:              "gpt-4o-transcribe",
		Language:           "auto",
		VADAutoStop:        true,
		VADSilenceMS:       850,
		MaxDurationSecs:    60,
		Polish:             false,
		AutoSend:           false,
		LocalEngine:        "auto",
		LocalHTTPURL:       "",
		NativeModel:        "sensevoice-small",
		LiveMode:           false,
		SpeakReplies:       false,
		ReflexEnabled:      true,
		StreamingSubtitles: true,
	}
}

func configPath() string {
	dir, err := config.ConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		return ""
	}
	return filepath.Join(dir, "voice.json")
}

func glossaryPath() string {
	dir, err := config.ConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		return ""
	}
	return filepath.Join(dir, "voice-glossary.txt")
}

func LoadConfig() Config {
	cfg := DefaultConfig()
	if p := configPath(); p != "" {
		if data, err := os.ReadFile(p); err == nil {
			_ = json.Unmarshal(data, &cfg)
		}
	}
	if v := strings.TrimSpace(os.Getenv("LYON_VOICE_BACKEND")); v != "" {
		cfg.Backend = strings.ToLower(v)
	}
	if v := strings.TrimSpace(os.Getenv("LYON_VOICE_URL")); v != "" {
		cfg.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("LYON_VOICE_KEY")); v != "" {
		cfg.APIKey = v
	}
	if v := strings.TrimSpace(os.Getenv("LYON_VOICE_MODEL")); v != "" {
		cfg.Model = v
	}
	if v := strings.TrimSpace(os.Getenv("LYON_VOICE_LANG")); v != "" {
		cfg.Language = NormalizeLanguage(v)
	}
	if cfg.Backend == "" {
		cfg.Backend = "auto"
	}
	if cfg.Model == "" {
		cfg.Model = "gpt-4o-transcribe"
	}
	if cfg.Language == "" {
		cfg.Language = "auto"
	}
	if cfg.VADSilenceMS < 600 {
		cfg.VADSilenceMS = 1600
	}
	if cfg.MaxDurationSecs < 5 {
		cfg.MaxDurationSecs = 60
	}
	return cfg
}

func SaveConfig(cfg Config) error {
	p := configPath()
	if p == "" {
		return errors.New("无法解析 Lyon Business 配置目录")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, append(data, '\n'), 0o600)
}

// ExternalConfigured reports true ONLY when the user explicitly chose an external
// `/connect` profile for voice (`source == "external"` + `external_profile`) or set `LYON_VOICE_URL`.
// Never silently leaks audio to the active chat LLM endpoint!
func (c Config) ExternalConfigured() bool {
	return strings.TrimSpace(c.BaseURL) != "" || (strings.EqualFold(c.Source, "external") && strings.TrimSpace(c.ExternalProfile) != "")
}

func (c Config) NeedsInitialSetup() bool {
	return strings.TrimSpace(c.Source) == "" && strings.TrimSpace(c.BaseURL) == ""
}

func (c Config) ResolvedAPIKey() string {
	raw := strings.TrimSpace(c.APIKey)
	if after, ok := strings.CutPrefix(raw, "env:"); ok {
		return strings.TrimSpace(os.Getenv(strings.TrimSpace(after)))
	}
	return raw
}

func (c Config) LangBadge() string {
	lang := NormalizeLanguage(c.Language)
	base := strings.ToUpper(lang)
	if lang == "auto" {
		base = "AUTO"
	}
	if target := strings.TrimSpace(c.TranslateTo); target != "" {
		return base + "→" + strings.ToUpper(target)
	}
	return base
}

func NormalizeLanguage(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" || strings.EqualFold(t, "auto") || t == "自动" {
		return "auto"
	}
	lower := strings.ReplaceAll(strings.ToLower(t), "_", "-")
	switch lower {
	case "cn", "zh-cn", "chinese", "中文", "普通话":
		return "zh"
	case "tw", "zh-tw", "zh-hant", "繁体", "繁體":
		return "zh-TW"
	case "hk", "cantonese", "粤语":
		return "yue"
	case "english", "英文", "英语":
		return "en"
	case "japanese", "jp", "日语", "日本語":
		return "ja"
	case "korean", "kr", "韩语", "한국어":
		return "ko"
	case "french", "法语":
		return "fr"
	case "german", "德语":
		return "de"
	case "spanish", "西班牙语":
		return "es"
	case "russian", "俄语":
		return "ru"
	case "portuguese", "葡萄牙语":
		return "pt"
	case "italian", "意大利语":
		return "it"
	case "arabic", "阿拉伯语":
		return "ar"
	case "hindi", "印地语":
		return "hi"
	case "thai", "泰语":
		return "th"
	case "vietnamese", "越南语":
		return "vi"
	case "indonesian", "印尼语":
		return "id"
	default:
		return t
	}
}

func IsValidLanguageCode(code string) bool {
	c := strings.TrimSpace(code)
	if strings.EqualFold(c, "auto") {
		return true
	}
	parts := strings.Split(c, "-")
	if len(parts) == 0 || len(parts) > 2 {
		return false
	}
	if len(parts[0]) < 2 || len(parts[0]) > 3 {
		return false
	}
	for i := 0; i < len(parts[0]); i++ {
		ch := parts[0][i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')) {
			return false
		}
	}
	if len(parts) == 2 {
		if len(parts[1]) < 2 || len(parts[1]) > 4 {
			return false
		}
		for i := 0; i < len(parts[1]); i++ {
			ch := parts[1][i]
			if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')) {
				return false
			}
		}
	}
	return true
}

func ISO639Param(language string) string {
	norm := NormalizeLanguage(language)
	if norm == "auto" {
		return ""
	}
	primary, _, _ := strings.Cut(strings.ToLower(norm), "-")
	if primary == "yue" {
		return "zh"
	}
	return primary
}

// ============================================================================
// Stage 1: Pure-Go DSP, VAD, Normalization & WAV Encoding
// ============================================================================

type AudioStats struct {
	RawDurationMS    int
	SpeechDurationMS int
	PeakLevel        float64
	RMSLevel         float64
}

func HighPass80Hz(samples []int16) {
	if len(samples) < 2 {
		return
	}
	const alpha = 0.9695
	prevX := float64(samples[0])
	prevY := 0.0
	samples[0] = 0
	for i := 1; i < len(samples); i++ {
		x := float64(samples[i])
		y := alpha * (prevY + x - prevX)
		prevX = x
		prevY = y
		if y > 32767 {
			y = 32767
		} else if y < -32768 {
			y = -32768
		}
		samples[i] = int16(y)
	}
}

func FrameRMS(samples []int16) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, s := range samples {
		f := float64(s) / 32768.0
		sum += f * f
	}
	return math.Sqrt(sum / float64(len(samples)))
}

func VUMeter(level float64, tick int) string {
	bars := []rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}
	clamped := math.Min(1.0, math.Max(0.0, level*4.5))
	var b strings.Builder
	for i := 0; i < 7; i++ {
		phase := float64((tick+i*2)%6) / 6.0
		shape := 0.55 + 0.45*math.Abs(math.Sin(phase*math.Pi))
		idx := int(math.Round(clamped * shape * 7.0))
		if idx < 0 {
			idx = 0
		} else if idx > 7 {
			idx = 7
		}
		b.WriteRune(bars[idx])
	}
	return b.String()
}

func ConditionAudio(samples []int16, sampleRate int) ([]int16, AudioStats, error) {
	if sampleRate <= 0 {
		sampleRate = SampleRate
	}
	rawMS := len(samples) * 1000 / sampleRate
	if len(samples) < sampleRate/4 {
		return nil, AudioStats{}, errors.New("录音过短，未检测到有效人声，请靠近麦克风重试。")
	}
	work := slices.Clone(samples)
	HighPass80Hz(work)

	frameLen := sampleRate * 20 / 1000
	if frameLen <= 0 {
		frameLen = 320
	}
	nFrames := (len(work) + frameLen - 1) / frameLen
	energies := make([]float64, 0, nFrames)
	for i := 0; i < len(work); i += frameLen {
		end := min(i+frameLen, len(work))
		energies = append(energies, FrameRMS(work[i:end]))
	}
	sorted := slices.Clone(energies)
	sort.Float64s(sorted)
	noiseFloor := math.Min(0.03, sorted[len(sorted)/6])
	thresh := math.Max(0.010, noiseFloor*2.8)

	first, last, count := -1, -1, 0
	for i, e := range energies {
		if e >= thresh {
			if first < 0 {
				first = i
			}
			last = i
			count++
		}
	}
	if count < 4 {
		return nil, AudioStats{}, errors.New("未检测到有效人声（音量过低或纯静音），请检查麦克风后重试。")
	}
	padFrames := 13 // ~260 ms onset/tail margin
	start := max(0, first-padFrames) * frameLen
	end := min(len(work), (last+padFrames+1)*frameLen)
	trimmed := slices.Clone(work[start:end])

	peak := 0.0
	for _, s := range trimmed {
		a := math.Abs(float64(s)) / 32768.0
		if a > peak {
			peak = a
		}
	}
	if peak > 0.002 {
		gain := math.Min(12.0, math.Max(0.5, 0.707/peak))
		for i, s := range trimmed {
			v := float64(s) * gain
			if v > 32767 {
				v = 32767
			} else if v < -32768 {
				v = -32768
			}
			trimmed[i] = int16(v)
		}
	}
	finalPeak := 0.0
	for _, s := range trimmed {
		a := math.Abs(float64(s)) / 32768.0
		if a > finalPeak {
			finalPeak = a
		}
	}
	stats := AudioStats{
		RawDurationMS:    rawMS,
		SpeechDurationMS: len(trimmed) * 1000 / sampleRate,
		PeakLevel:        finalPeak,
		RMSLevel:         FrameRMS(trimmed),
	}
	return trimmed, stats, nil
}

func EncodeWAV(samples []int16, sampleRate int) []byte {
	if sampleRate <= 0 {
		sampleRate = SampleRate
	}
	dataBytes := uint32(len(samples) * 2)
	byteRate := uint32(sampleRate * channels * (bitsPerSample / 8))
	blockAlign := uint16(channels * (bitsPerSample / 8))
	out := make([]byte, 44+int(dataBytes))
	copy(out[0:4], "RIFF")
	binary.LittleEndian.PutUint32(out[4:8], 36+dataBytes)
	copy(out[8:12], "WAVE")
	copy(out[12:16], "fmt ")
	binary.LittleEndian.PutUint32(out[16:20], 16)
	binary.LittleEndian.PutUint16(out[20:22], 1)
	binary.LittleEndian.PutUint16(out[22:24], channels)
	binary.LittleEndian.PutUint32(out[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(out[28:32], byteRate)
	binary.LittleEndian.PutUint16(out[32:34], blockAlign)
	binary.LittleEndian.PutUint16(out[34:36], bitsPerSample)
	copy(out[36:40], "data")
	binary.LittleEndian.PutUint32(out[40:44], dataBytes)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[44+i*2:46+i*2], uint16(s))
	}
	return out
}

// ============================================================================
// Stage 2: Workspace Vocabulary Priming & User Glossary
// ============================================================================

func LoadGlossary() []string {
	p := glossaryPath()
	if p == "" {
		return nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

func AddGlossaryTerms(raw string) (int, error) {
	p := glossaryPath()
	if p == "" {
		return 0, errors.New("无法解析 Lyon Business 配置目录")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return 0, err
	}
	existing := LoadGlossary()
	added := 0
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == '\n' || r == ';'
	}) {
		term := strings.TrimSpace(part)
		if term == "" {
			continue
		}
		dup := false
		for _, e := range existing {
			if strings.EqualFold(e, term) {
				dup = true
				break
			}
		}
		if !dup {
			existing = append(existing, term)
			added++
		}
	}
	body := strings.Join(existing, "\n")
	if body != "" {
		body += "\n"
	}
	return added, os.WriteFile(p, []byte(body), 0o600)
}

func ClearGlossary() error {
	p := glossaryPath()
	if p == "" {
		return errors.New("无法解析 Lyon Business 配置目录")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, nil, 0o600)
}

func BuildSTTPrompt(workspace string, cfg Config) string {
	var terms []string
	seen := make(map[string]struct{})
	add := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" || len(t) > 48 {
			return
		}
		k := strings.ToLower(t)
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		terms = append(terms, t)
	}
	for i, t := range LoadGlossary() {
		if i >= 24 {
			break
		}
		add(t)
	}
	if strings.TrimSpace(workspace) != "" {
		if entries, err := os.ReadDir(workspace); err == nil {
			var names []string
			for _, e := range entries {
				n := e.Name()
				if strings.HasPrefix(n, ".") || n == "target" || n == "node_modules" || n == "dist" || n == "build" {
					continue
				}
				names = append(names, n)
			}
			sort.Strings(names)
			for i, n := range names {
				if i >= 20 {
					break
				}
				add(n)
			}
		}
	}
	for _, core := range []string{
		"Lyon", "Lyon Business", "Rust", "Go", "Cargo", "GitHub", "Gitee", "SSH", "MCP", "API",
		"Docker", "PowerShell", "macOS", "Linux", "Windows", "DECSTBM", "PTY",
		"/voice", "/model", "/effort", "/skills", "/resume", "/doctor",
	} {
		add(core)
	}

	var b strings.Builder
	switch NormalizeLanguage(cfg.Language) {
	case "zh":
		b.WriteString("使用简体中文和准确标点，保留英文技术术语与代码标识符。")
	case "zh-TW":
		b.WriteString("使用繁體中文和準確標點，保留英文技術術語與程式碼識別字。")
	case "ja":
		b.WriteString("自然な日本語と句読点で書き起こし、英語の技術用語や識別子はそのまま保持してください。")
	case "ko":
		b.WriteString("자연스러운 한국어와 문장부호로 받아쓰고, 영어 기술 용어와 코드 식별자는 그대로 유지하세요.")
	case "auto":
		b.WriteString("Transcribe accurately in the exact spoken language(s), preserving mixed-language code-switching and code identifiers.")
	default:
		b.WriteString("Transcribe accurately with proper punctuation, preserving code identifiers and technical terms.")
	}
	if len(terms) > 0 {
		b.WriteString(" Vocabulary: ")
		for i, t := range terms {
			if b.Len()+len(t)+2 > 640 {
				break
			}
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(t)
		}
		b.WriteByte('.')
	}
	return b.String()
}

// ============================================================================
// Stage 3/4/5: Multi-Backend Multilingual STT, Hallucination Guard & Polish
// ============================================================================

type Endpoint struct {
	BaseURL string
	APIKey  string
	Model   string
	API     string // "chat" | "responses" | "gemini" | ...
}

type Result struct {
	Text             string
	RawText          string
	DetectedLanguage string
	BackendUsed      string
	AudioMS          int
	STTMS            int
	Polished         bool
}

func FilterHallucination(raw string) (string, bool) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", false
	}
	norm := strings.ToLower(strings.Trim(text, " \t\r\n.,!?;:'\"()[]{}。！？，、…·「」【】"))
	if norm == "" {
		return "", false
	}
	hallucinations := []string{
		"thank you", "thank you for watching", "thanks for watching", "please subscribe",
		"subtitles by", "captions by", "amara.org", "you", "bye",
		"谢谢观看", "感谢观看", "感谢收看", "请不吝点赞", "字幕由", "字幕提供", "中文字幕",
		"ご視聴ありがとうございました", "チャンネル登録", "시청해 주셔서 감사합니다",
		"sous-titres réalisés", "untertitel von", "subtítulos realizados",
	}
	for _, h := range hallucinations {
		if norm == h || (len(norm) <= 48 && strings.HasPrefix(norm, h)) {
			return "", false
		}
	}
	words := strings.Fields(text)
	if len(words) >= 5 {
		allSame := true
		for _, w := range words[1:] {
			if w != words[0] {
				allSame = false
				break
			}
		}
		if allSame {
			return "", false
		}
	}
	return text, true
}

func PassesPolishGuard(raw, candidate string, translating bool) bool {
	rawW := runewidth.StringWidth(raw)
	candW := runewidth.StringWidth(candidate)
	if rawW == 0 || candW == 0 {
		return false
	}
	if strings.Contains(candidate, "\n") && !strings.Contains(raw, "\n") && candW > rawW+20 {
		return false
	}
	for _, bad := range []string{"修正后", "校正后", "转写结果", "Corrected:", "Here is"} {
		if strings.HasPrefix(candidate, bad) {
			return false
		}
	}
	if !translating {
		ratio := float64(candW) / float64(rawW)
		if ratio < 0.50 || ratio > 1.60 {
			return false
		}
	}
	return true
}

func LoadAudioFile(path string) (data []byte, filename, mime string, estMS int, err error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, "", "", 0, err
	}
	if fi.Size() > maxAudioBytes {
		return nil, "", "", 0, fmt.Errorf("音频文件过大（超过 %d MiB 上限）", maxAudioBytes>>20)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		return nil, "", "", 0, err
	}
	if len(data) == 0 {
		return nil, "", "", 0, errors.New("音频文件为空")
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		filename, mime = "audio.mp3", "audio/mpeg"
	case ".m4a", ".mp4":
		filename, mime = "audio.m4a", "audio/mp4"
	case ".ogg", ".opus":
		filename, mime = "audio.ogg", "audio/ogg"
	case ".flac":
		filename, mime = "audio.flac", "audio/flac"
	case ".webm":
		filename, mime = "audio.webm", "audio/webm"
	default:
		filename, mime = "audio.wav", "audio/wav"
	}
	if len(data) > 44 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WAVE" {
		byteRate := binary.LittleEndian.Uint32(data[28:32])
		if byteRate > 0 {
			estMS = int(uint64(len(data)-44) * 1000 / uint64(byteRate))
		}
	}
	return data, filename, mime, estMS, nil
}

func tryOpenAISTT(
	ctx context.Context,
	client *http.Client,
	endpointURL, apiKey string,
	models []string,
	filename, mime string,
	audioBytes []byte,
	lang, prompt string,
) (string, string, string, error) {
	var lastErr error
	for _, modelID := range models {
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		_ = w.WriteField("model", modelID)
		_ = w.WriteField("temperature", "0")
		fmtMode := "verbose_json"
		if strings.Contains(modelID, "gpt-4o") {
			fmtMode = "json"
		}
		_ = w.WriteField("response_format", fmtMode)
		if lang != "" {
			_ = w.WriteField("language", lang)
		}
		if prompt != "" {
			_ = w.WriteField("prompt", prompt)
		}
		h := textproto.MIMEHeader{
			"Content-Disposition": {fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename)},
			"Content-Type":        {mime},
		}
		part, err := w.CreatePart(h)
		if err != nil {
			return "", "", "", err
		}
		if _, err := part.Write(audioBytes); err != nil {
			return "", "", "", err
		}
		if err := w.Close(); err != nil {
			return "", "", "", err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, &body)
		if err != nil {
			return "", "", "", err
		}
		req.Header.Set("Content-Type", w.FormDataContentType())
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", modelID, err)
			break
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			var parsed struct {
				Text     string `json:"text"`
				Language string `json:"language"`
			}
			if err := json.Unmarshal(raw, &parsed); err == nil && strings.TrimSpace(parsed.Text) != "" {
				return strings.TrimSpace(parsed.Text), strings.TrimSpace(parsed.Language), "cloud:" + modelID, nil
			}
			if txt := strings.TrimSpace(string(raw)); txt != "" {
				return txt, "", "cloud:" + modelID, nil
			}
			lastErr = fmt.Errorf("%s: 响应为空", modelID)
			continue
		}
		snippet := string(raw)
		if len(snippet) > 180 {
			snippet = snippet[:180]
		}
		lastErr = fmt.Errorf("%s HTTP %d: %s", modelID, resp.StatusCode, snippet)
		if resp.StatusCode != 400 && resp.StatusCode != 404 && resp.StatusCode != 422 && resp.StatusCode != 501 {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("无可用 STT 模型")
	}
	return "", "", "", lastErr
}

func tryMultimodalAudioSTT(
	ctx context.Context,
	client *http.Client,
	ep Endpoint,
	audioBytes []byte,
	mime string,
	cfg Config,
	prompt string,
) (string, string, string, error) {
	b64 := base64.StdEncoding.EncodeToString(audioBytes)
	var instruction string
	if target := strings.TrimSpace(cfg.TranslateTo); target != "" {
		instruction = fmt.Sprintf("Transcribe the speech in this audio and translate it accurately into %s. Output ONLY the final text with no commentary. %s", target, prompt)
	} else if NormalizeLanguage(cfg.Language) != "auto" {
		instruction = fmt.Sprintf("Transcribe the speech in this audio verbatim in language '%s'. Output ONLY the transcribed text with accurate punctuation and code identifiers, with no commentary. %s", NormalizeLanguage(cfg.Language), prompt)
	} else {
		instruction = fmt.Sprintf("Transcribe the speech in this audio verbatim in the exact spoken language(s), preserving any mixed-language code-switching and code identifiers. Output ONLY the transcribed text with no commentary. %s", prompt)
	}
	base := strings.TrimRight(ep.BaseURL, "/")
	if ep.API == "gemini" || strings.Contains(base, "generativelanguage.googleapis.com") {
		payload := map[string]any{
			"contents": []map[string]any{{
				"role": "user",
				"parts": []map[string]any{
					{"text": instruction},
					{"inlineData": map[string]any{"mimeType": mime, "data": b64}},
				},
			}},
			"generationConfig": map[string]any{"temperature": 0},
		}
		body, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/models/%s:generateContent", base, ep.Model), bytes.NewReader(body))
		if err != nil {
			return "", "", "", err
		}
		req.Header.Set("Content-Type", "application/json")
		if ep.APIKey != "" {
			req.Header.Set("x-goog-api-key", ep.APIKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", "", "", err
		}
		defer resp.Body.Close()
		var out struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", "", "", fmt.Errorf("Gemini audio HTTP %d", resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Candidates) == 0 || len(out.Candidates[0].Content.Parts) == 0 {
			return "", "", "", errors.New("Gemini 音频返回空内容")
		}
		return strings.TrimSpace(out.Candidates[0].Content.Parts[0].Text), "", "multimodal:" + ep.Model, nil
	}

	audioFmt := "wav"
	if strings.Contains(mime, "mp3") || strings.Contains(mime, "mpeg") {
		audioFmt = "mp3"
	}
	payload := map[string]any{
		"model":       ep.Model,
		"temperature": 0,
		"messages": []map[string]any{{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": instruction},
				{"type": "input_audio", "input_audio": map[string]any{"data": b64, "format": audioFmt}},
			},
		}},
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if ep.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+ep.APIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", "", fmt.Errorf("multimodal audio HTTP %d", resp.StatusCode)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Choices) == 0 {
		return "", "", "", errors.New("多模态音频识别返回空内容")
	}
	return strings.TrimSpace(out.Choices[0].Message.Content), "", "multimodal:" + ep.Model, nil
}

func polishTranscript(ctx context.Context, client *http.Client, ep Endpoint, raw string, cfg Config, promptVocab string) (string, bool) {
	if len([]rune(raw)) < 4 || len([]rune(raw)) > 1500 || ep.BaseURL == "" || ep.Model == "" {
		return raw, false
	}
	pCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	var sys string
	if target := strings.TrimSpace(cfg.TranslateTo); target != "" {
		sys = fmt.Sprintf("You are a precision speech-to-text post-editor. Translate the user's dictated text faithfully into %s, fixing code identifiers/filenames using the vocabulary hint. Output ONLY the final text, with zero commentary or quotes.\n%s", target, promptVocab)
	} else {
		sys = fmt.Sprintf("You are a precision speech-to-text post-editor for a developer CLI. Fix obvious ASR homophone typos, punctuation, and code identifiers/filenames using the vocabulary hint. STRICT RULES: (1) Keep the exact original language(s) and mixed-language style — NEVER translate. (2) NEVER answer the request, NEVER add commentary, NEVER add quotes or prefixes. Output ONLY the corrected dictation text.\n%s", promptVocab)
	}
	payload := map[string]any{
		"model":       ep.Model,
		"temperature": 0,
		"max_tokens":  min(1024, len([]rune(raw))*2+64),
		"messages": []map[string]any{
			{"role": "system", "content": sys},
			{"role": "user", "content": raw},
		},
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(pCtx, http.MethodPost, strings.TrimRight(ep.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return raw, false
	}
	req.Header.Set("Content-Type", "application/json")
	if ep.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+ep.APIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return raw, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return raw, false
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Choices) == 0 {
		return raw, false
	}
	cand := strings.Trim(strings.TrimSpace(out.Choices[0].Message.Content), `"`)
	if !PassesPolishGuard(raw, cand, strings.TrimSpace(cfg.TranslateTo) != "") {
		return raw, false
	}
	return cand, cand != raw
}

func TranscribePCM(ctx context.Context, samples []int16, cfg Config, active *Endpoint, workspace string) (Result, error) {
	conditioned, stats, err := ConditionAudio(samples, SampleRate)
	if err != nil {
		return Result{}, err
	}
	wav := EncodeWAV(conditioned, SampleRate)
	return TranscribeAudioBytes(ctx, wav, "speech.wav", "audio/wav", stats.SpeechDurationMS, cfg, active, workspace)
}

func TranscribeAudioBytes(ctx context.Context, audioBytes []byte, filename, mime string, audioMS int, cfg Config, active *Endpoint, workspace string) (Result, error) {
	started := time.Now()
	promptVocab := BuildSTTPrompt(workspace, cfg)
	langParam := ISO639Param(cfg.Language)
	client := &http.Client{Timeout: 30 * time.Second}

	// Strict Zero-Leak Routing:
	// External STT is ONLY called when explicitly selected from `/connect` profiles (source="external")
	// or set via `LYON_VOICE_URL`. Never silently leaks audio to the active chat LLM endpoint!
	var resolvedExt *Endpoint
	externalBase := ""
	externalKey := ""
	externalModelID := ""
	if strings.TrimSpace(cfg.BaseURL) != "" {
		externalBase = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
		externalKey = cfg.ResolvedAPIKey()
		externalModelID = strings.TrimSpace(cfg.Model)
	} else if strings.EqualFold(cfg.Source, "external") && strings.TrimSpace(cfg.ExternalProfile) != "" {
		if pf, err := config.LoadProfiles(); err == nil && pf != nil {
			profName, overrideModel, _ := strings.Cut(strings.TrimSpace(cfg.ExternalProfile), "/")
			for _, p := range pf.Profiles {
				if p.Name == profName {
					if overrideModel != "" {
						p.Model = overrideModel
					}
					externalBase = strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
					externalKey = strings.TrimSpace(config.ResolveAPIKey(p))
					externalModelID = strings.TrimSpace(p.Model)
					resolvedExt = &Endpoint{BaseURL: externalBase, APIKey: externalKey, Model: externalModelID, API: p.API}
					break
				}
			}
		}
	}

	var sttModels []string
	if externalModelID != "" {
		sttModels = append(sttModels, externalModelID)
	}
	if m := strings.TrimSpace(cfg.Model); m != "" && !slices.Contains(sttModels, m) {
		sttModels = append(sttModels, m)
	}
	for _, fb := range defaultSTTFallbacks {
		if !slices.Contains(sttModels, fb) {
			sttModels = append(sttModels, fb)
		}
	}

	backendMode := strings.ToLower(strings.TrimSpace(cfg.Backend))
	if strings.EqualFold(cfg.Source, "local") && (backendMode == "" || backendMode == "auto") {
		backendMode = "local"
	}
	if backendMode == "" {
		backendMode = "auto"
	}

	var errs []string
	var rawText, detectedLang, backendUsed string
	var got bool

	// Route 1: User-selected `/connect` external model via /v1/audio/transcriptions (or multimodal on that chosen model)
	if (backendMode == "auto" || backendMode == "external" || backendMode == "openai" || backendMode == "custom") && externalBase != "" {
		endpoint := externalBase
		if !strings.HasSuffix(endpoint, "/audio/transcriptions") && !strings.HasSuffix(endpoint, "/audio/translations") {
			if strings.EqualFold(strings.TrimSpace(cfg.TranslateTo), "en") {
				endpoint += "/audio/translations"
			} else {
				endpoint += "/audio/transcriptions"
			}
		}
		if t, l, b, err := tryOpenAISTT(ctx, client, endpoint, externalKey, sttModels, filename, mime, audioBytes, langParam, promptVocab); err == nil {
			rawText, detectedLang, backendUsed, got = t, l, b, true
		} else if resolvedExt != nil {
			if mt, ml, mb, merr := tryMultimodalAudioSTT(ctx, client, *resolvedExt, audioBytes, mime, cfg, promptVocab); merr == nil {
				rawText, detectedLang, backendUsed, got = mt, ml, mb, true
			} else {
				errs = append(errs, "外部语音模型: "+err.Error())
			}
		} else {
			errs = append(errs, "外部语音模型: "+err.Error())
		}
	}

	// Route 2: Multimodal audio LLM (only when user explicitly selects backend=multimodal)
	if !got && backendMode == "multimodal" && active != nil && active.BaseURL != "" {
		if t, l, b, err := tryMultimodalAudioSTT(ctx, client, *active, audioBytes, mime, cfg, promptVocab); err == nil {
			rawText, detectedLang, backendUsed, got = t, l, b, true
		} else {
			errs = append(errs, "多模态音频识别: "+err.Error())
		}
	}

	// Route 3: Native built-in compact offline model (prefer warm resident WS daemon ~100-350ms,
	// fall back transparently to one-shot sherpa-onnx-offline subprocess if unavailable).
	if !got && (backendMode == "auto" || backendMode == "local" || backendMode == "native") {
		if cfg.LocalEngine == "" || cfg.LocalEngine == "auto" || cfg.LocalEngine == "native" || cfg.LocalEngine == "sherpa-onnx" {
			mid := PreferredNativeModelID(cfg)
			if _, _, wsOK := SherpaWSServerPath(); wsOK {
				if _, modOK := NativeModelDir(mid); modOK {
					if pcm, sr, wavOK := ExtractPCM16WAV(audioBytes); wavOK {
						if t, l, b, err := TranscribePCMWarm(ctx, pcm, sr, cfg); err == nil {
							rawText, detectedLang, backendUsed, got = t, l, b, true
						}
					}
				}
			}
			if !got {
				if t, l, b, err := trySherpaNativeSTT(ctx, cfg, audioBytes, langParam); err == nil {
					rawText, detectedLang, backendUsed, got = t, l, b, true
				} else {
					errs = append(errs, "原生本地小模型: "+err.Error())
				}
			}
		}
		if !got && strings.TrimSpace(cfg.LocalHTTPURL) != "" && (cfg.LocalEngine == "" || cfg.LocalEngine == "auto" || cfg.LocalEngine == "http") {
			if t, l, _, err := tryOpenAISTT(ctx, client, strings.TrimSpace(cfg.LocalHTTPURL), "", []string{"whisper-1", "whisper-large-v3-turbo"}, filename, mime, audioBytes, langParam, promptVocab); err == nil {
				rawText, detectedLang, backendUsed, got = t, l, "local-http", true
			} else {
				errs = append(errs, "本地 HTTP STT: "+err.Error())
			}
		}
	}

	if !got {
		return Result{}, fmt.Errorf("语音识别失败（%s）。请运行 `/voice model` 选择本地原生小模型或 `/connect` 已接入的外部语音模型。", strings.Join(errs, "；"))
	}

	cleanRaw, ok := FilterHallucination(rawText)
	if !ok {
		return Result{}, errors.New("未检测到有效语音内容（已拦截静音幻觉），请靠近麦克风重试。")
	}
	clean := RestoreWorkspaceTerms(cleanRaw, workspace)

	finalText := clean
	polished := false
	needsPolish := (cfg.Polish || (strings.TrimSpace(cfg.TranslateTo) != "" && !strings.EqualFold(strings.TrimSpace(cfg.TranslateTo), "en"))) && active != nil
	if needsPolish {
		finalText, polished = polishTranscript(ctx, client, *active, clean, cfg, promptVocab)
	}

	displayLang := detectedLang
	if displayLang == "" {
		if n := NormalizeLanguage(cfg.Language); n != "auto" {
			displayLang = n
		} else {
			displayLang = "auto"
		}
	}
	return Result{
		Text:             finalText,
		RawText:          clean,
		DetectedLanguage: displayLang,
		BackendUsed:      backendUsed,
		AudioMS:          audioMS,
		STTMS:            int(time.Since(started).Milliseconds()),
		Polished:         polished,
	}, nil
}

func Diagnose() string {
	cfg := LoadConfig()
	capBackend := ProbeCaptureBackend()
	if capBackend == "" {
		capBackend = "不可用（无本地录音工具/设备，可用 /voice <音频文件>）"
	}
	nativeID := PreferredNativeModelID(cfg)
	_, _, binOK := SherpaBinPath()
	_, modOK := NativeModelDir(nativeID)
	nativeState := fmt.Sprintf("未安装（/voice model 选本地即可自动下载 %s）", nativeID)
	if binOK && modOK {
		nativeState = fmt.Sprintf("已就绪 (%s · 离线可用)", nativeID)
	}
	sourceState := "尚未选择（首次 /voice 或 /voice model 弹出选择）"
	if strings.EqualFold(cfg.Source, "external") && cfg.ExternalProfile != "" {
		sourceState = fmt.Sprintf("外部模型（来自 /connect: %s）", cfg.ExternalProfile)
	} else if strings.TrimSpace(cfg.BaseURL) != "" {
		sourceState = fmt.Sprintf("外部端点 (%s · %s)", cfg.BaseURL, cfg.Model)
	} else if strings.EqualFold(cfg.Source, "local") {
		sourceState = fmt.Sprintf("本地原生小模型 (%s)", nativeID)
	}
	polish := "关"
	if cfg.Polish {
		polish = "开"
	}
	auto := "关（填框确认）"
	if cfg.AutoSend {
		auto = "开"
	}
	subtitles := "关"
	if cfg.StreamingSubtitles {
		subtitles = "开"
	}
	reflex := "关"
	if cfg.ReflexEnabled {
		reflex = "开"
	}
	speak := "关"
	if cfg.SpeakReplies {
		speak = "开"
	}
	return fmt.Sprintf("采集: %s · 当前语音源: %s · 常驻热引擎: %s · 原生小模型: %s · 语种: %s · 实时字幕: %s · 本地反射: %s · 语音播报: %s · 精校: %s · 自动发送: %s",
		capBackend, sourceState, DaemonStatus(), nativeState, cfg.LangBadge(), subtitles, reflex, speak, polish, auto)
}
