package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	sherpaReleaseTag = "v2.0.4"
	VoiceModelsTag   = "voice-models-v1"
	VoiceGitHubRepo  = "king-ly01/lyon"
	VoiceGiteeRepo   = "https://gitee.com/lin_yang1234/lyon.git"
)

// NativeModelSpec describes one built-in compact offline voice model.
type NativeModelSpec struct {
	ID           string
	Label        string
	SizeMB       int
	ArchiveName  string
	ExtractedDir string
	Kind         string // "sensevoice" | "whisper"
}

var NativeModels = []NativeModelSpec{
	{
		ID:           "sensevoice-small",
		Label:        "SenseVoice-Small-INT8（默认原生小模型 · 中/英/日/韩/粤 + 中英混说 + 70ms 极速）",
		SizeMB:       156,
		ArchiveName:  "sherpa-onnx-sense-voice-zh-en-ja-ko-yue-int8-2024-07-17.tar.bz2",
		ExtractedDir: "sherpa-onnx-sense-voice-zh-en-ja-ko-yue-int8-2024-07-17",
		Kind:         "sensevoice",
	},
	{
		ID:           "whisper-base",
		Label:        "Whisper-Base-INT8（99+ 全球多国语言轻量离线模型）",
		SizeMB:       198,
		ArchiveName:  "sherpa-onnx-whisper-base.tar.bz2",
		ExtractedDir: "sherpa-onnx-whisper-base",
		Kind:         "whisper",
	},
	{
		ID:           "whisper-turbo",
		Label:        "Whisper-Large-V3-Turbo-INT8（99+ 全球多国语言旗舰离线模型）",
		SizeMB:       538,
		ArchiveName:  "sherpa-onnx-whisper-turbo.tar.bz2",
		ExtractedDir: "sherpa-onnx-whisper-turbo",
		Kind:         "whisper",
	},
}

func FindNativeSpec(id string) (NativeModelSpec, bool) {
	id = strings.TrimSpace(id)
	for _, m := range NativeModels {
		if strings.EqualFold(m.ID, id) {
			return m, true
		}
	}
	return NativeModelSpec{}, false
}

// DataDir returns the shared native voice storage directory (~/.local/share/lyon/voice on Unix,
// %LOCALAPPDATA%\lyon\voice on Windows) shared between Rust Lyon and Go Lyon Business.
func DataDir() string {
	if runtime.GOOS == "windows" {
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			return filepath.Join(local, "lyon", "voice")
		}
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "lyon", "voice")
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".local", "share", "lyon", "voice")
	}
	return filepath.Join(os.TempDir(), "lyon-voice")
}

func runtimeArchiveForHost() (archive, dir string, ok bool) {
	switch runtime.GOOS {
	case "linux":
		if runtime.GOARCH == "amd64" {
			return "sherpa-onnx-v2.0.4-linux-x64-shared-no-tts.tar.bz2", "sherpa-onnx-v2.0.4-linux-x64-shared-no-tts", true
		}
		if runtime.GOARCH == "arm64" {
			return "sherpa-onnx-v2.0.4-linux-aarch64-shared-no-tts.tar.bz2", "sherpa-onnx-v2.0.4-linux-aarch64-shared-no-tts", true
		}
	case "darwin":
		return "sherpa-onnx-v2.0.4-osx-universal2-shared-no-tts.tar.bz2", "sherpa-onnx-v2.0.4-osx-universal2-shared-no-tts", true
	case "windows":
		if runtime.GOARCH == "amd64" {
			return "sherpa-onnx-v2.0.4-win-x64-shared-MD-MinSizeRel-no-tts.tar.bz2", "sherpa-onnx-v2.0.4-win-x64-shared-MD-MinSizeRel-no-tts", true
		}
	}
	return "", "", false
}

func SherpaBinPath() (binPath, libDir string, ok bool) {
	base := filepath.Join(DataDir(), "runtime")
	exe := "sherpa-onnx-offline"
	if runtime.GOOS == "windows" {
		exe = "sherpa-onnx-offline.exe"
	}
	direct := filepath.Join(base, "bin", exe)
	if fi, err := os.Stat(direct); err == nil && !fi.IsDir() {
		return direct, filepath.Join(base, "lib"), true
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return "", "", false
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		cand := filepath.Join(base, e.Name(), "bin", exe)
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand, filepath.Join(base, e.Name(), "lib"), true
		}
	}
	return "", "", false
}

func hasNativeModelFiles(dir, kind string) bool {
	if kind == "sensevoice" {
		hasModel := fileExists(filepath.Join(dir, "model.int8.onnx")) || fileExists(filepath.Join(dir, "model.onnx"))
		return hasModel && fileExists(filepath.Join(dir, "tokens.txt"))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		n := strings.ToLower(e.Name())
		if strings.Contains(n, "encoder") && strings.HasSuffix(n, ".onnx") {
			return true
		}
	}
	return false
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

func NativeModelDir(id string) (string, bool) {
	spec, ok := FindNativeSpec(id)
	if !ok {
		return "", false
	}
	root := filepath.Join(DataDir(), "models")
	for _, cand := range []string{filepath.Join(root, spec.ID), filepath.Join(root, spec.ExtractedDir)} {
		if hasNativeModelFiles(cand, spec.Kind) {
			return cand, true
		}
	}
	return "", false
}

// PreferredNativeModelID implements strategy 1A: SenseVoice-Small-INT8 for
// auto/zh/zh-TW/yue/en/ja/ko; Whisper-Base/Turbo for other 99+ languages.
func PreferredNativeModelID(cfg Config) string {
	lang := NormalizeLanguage(cfg.Language)
	switch lang {
	case "auto", "zh", "zh-TW", "yue", "en", "ja", "ko":
		if spec, ok := FindNativeSpec(cfg.NativeModel); ok {
			return spec.ID
		}
		return "sensevoice-small"
	default:
		if _, ok := NativeModelDir("whisper-turbo"); ok {
			return "whisper-turbo"
		}
		return "whisper-base"
	}
}

func downloadMirrorURLs(archiveName, upstreamURL string) []string {
	var urls []string
	if m := strings.TrimRight(strings.TrimSpace(os.Getenv("LYON_VOICE_MIRROR")), "/"); m != "" {
		urls = append(urls, m+"/"+archiveName)
	}
	urls = append(urls,
		fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", VoiceGitHubRepo, VoiceModelsTag, archiveName),
		upstreamURL,
	)
	return urls
}

func tryFetchFromGiteeMirror(ctx context.Context, archiveName, destArchive string) bool {
	if os.Getenv("LYON_VOICE_SKIP_GITEE") == "1" {
		return false
	}
	tmpClone := filepath.Join(os.TempDir(), fmt.Sprintf("lyon-voice-gitee-%d-%d", os.Getpid(), time.Now().UnixNano()))
	defer os.RemoveAll(tmpClone)
	cmd := exec.CommandContext(ctx, "git", "clone", "--depth=1", "--branch", VoiceModelsTag, "--single-branch", VoiceGiteeRepo, tmpClone)
	if err := cmd.Run(); err != nil {
		return false
	}
	direct := filepath.Join(tmpClone, archiveName)
	if fileExists(direct) {
		in, err := os.Open(direct)
		if err != nil {
			return false
		}
		defer in.Close()
		out, err := os.Create(destArchive)
		if err != nil {
			return false
		}
		_, err = io.Copy(out, in)
		cerr := out.Close()
		return err == nil && cerr == nil
	}
	entries, err := os.ReadDir(tmpClone)
	if err != nil {
		return false
	}
	prefix := archiveName + ".part"
	var parts []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			parts = append(parts, filepath.Join(tmpClone, e.Name()))
		}
	}
	if len(parts) == 0 {
		return false
	}
	sort.Strings(parts)
	out, err := os.Create(destArchive)
	if err != nil {
		return false
	}
	for _, part := range parts {
		in, err := os.Open(part)
		if err != nil {
			out.Close()
			return false
		}
		_, cerr := io.Copy(out, in)
		in.Close()
		if cerr != nil {
			out.Close()
			return false
		}
	}
	return out.Close() == nil
}

func downloadAndExtractTarBz2(ctx context.Context, client *http.Client, archiveName, upstreamURL, destDir string) error {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	archivePath := filepath.Join(destDir, fmt.Sprintf(".download-%d.tar.bz2", time.Now().UnixNano()))
	defer os.Remove(archivePath)

	var lastErr error
	downloaded := tryFetchFromGiteeMirror(ctx, archiveName, archivePath)
	if !downloaded {
		for _, u := range downloadMirrorURLs(archiveName, upstreamURL) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				lastErr = err
				continue
			}
			req.Header.Set("User-Agent", "Lyon-Voice/0.23.0")
			resp, err := client.Do(req)
			if err != nil {
				lastErr = fmt.Errorf("%s: %w", u, err)
				continue
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				lastErr = fmt.Errorf("%s: HTTP %d", u, resp.StatusCode)
				resp.Body.Close()
				continue
			}
			f, err := os.Create(archivePath)
			if err != nil {
				resp.Body.Close()
				return err
			}
			_, copyErr := io.Copy(f, resp.Body)
			closeErr := f.Close()
			resp.Body.Close()
			if copyErr == nil && closeErr == nil {
				downloaded = true
				break
			}
			if copyErr != nil {
				lastErr = copyErr
			} else {
				lastErr = closeErr
			}
			_ = os.Remove(archivePath)
		}
	}
	if !downloaded {
		return fmt.Errorf("下载原生语音组件失败：%v", lastErr)
	}
	cmd := exec.CommandContext(ctx, "tar", "-xjf", archivePath, "-C", destDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("解压原生语音包失败（需要系统 tar）：%v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func EnsureNativeModelInstalled(ctx context.Context, modelID string) (binPath, libDir, modelDir string, err error) {
	spec, ok := FindNativeSpec(modelID)
	if !ok {
		return "", "", "", fmt.Errorf("未知原生语音模型：%s（可选：sensevoice-small | whisper-base | whisper-turbo）", modelID)
	}
	client := &http.Client{Timeout: 10 * time.Minute}

	binPath, libDir, ok = SherpaBinPath()
	if !ok {
		archive, _, archOK := runtimeArchiveForHost()
		if !archOK {
			return "", "", "", errors.New("当前系统架构暂未提供预编译 sherpa-onnx 运行时，请通过 `/connect` 接入外部模型后再在 `/voice model` 选用。")
		}
		url := fmt.Sprintf("https://github.com/k2-fsa/sherpa-onnx/releases/download/%s/%s", sherpaReleaseTag, archive)
		if err := downloadAndExtractTarBz2(ctx, client, archive, url, filepath.Join(DataDir(), "runtime")); err != nil {
			return "", "", "", err
		}
		binPath, libDir, ok = SherpaBinPath()
		if !ok {
			return "", "", "", errors.New("已解压运行时但未找到 sherpa-onnx-offline 可执行文件")
		}
	}

	modelDir, ok = NativeModelDir(spec.ID)
	if !ok {
		url := fmt.Sprintf("https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/%s", spec.ArchiveName)
		modelsRoot := filepath.Join(DataDir(), "models")
		if err := downloadAndExtractTarBz2(ctx, client, spec.ArchiveName, url, modelsRoot); err != nil {
			return "", "", "", err
		}
		extracted := filepath.Join(modelsRoot, spec.ExtractedDir)
		canonical := filepath.Join(modelsRoot, spec.ID)
		if _, err := os.Stat(extracted); err == nil {
			if _, cerr := os.Stat(canonical); os.IsNotExist(cerr) {
				_ = os.Rename(extracted, canonical)
			}
		}
		modelDir, ok = NativeModelDir(spec.ID)
		if !ok {
			return "", "", "", fmt.Errorf("已解压模型包但未找到 %s 模型文件", spec.ID)
		}
	}
	return binPath, libDir, modelDir, nil
}

func StripSenseVoiceTags(raw string) string {
	var b strings.Builder
	rest := raw
	for {
		idx := strings.Index(rest, "<|")
		if idx < 0 {
			b.WriteString(rest)
			break
		}
		b.WriteString(rest[:idx])
		end := strings.Index(rest[idx:], "|>")
		if end < 0 {
			b.WriteString(rest[idx:])
			break
		}
		rest = rest[idx+end+2:]
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func ParseSherpaOutput(stdout, stderr string) (text, lang string, ok bool) {
	for _, stream := range []string{stdout, stderr} {
		lines := strings.Split(stream, "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			trimmed := strings.TrimSpace(lines[i])
			if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
				var parsed struct {
					Text string `json:"text"`
					Lang string `json:"lang"`
				}
				if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil && parsed.Text != "" {
					cleaned := StripSenseVoiceTags(parsed.Text)
					if cleaned != "" {
						l := strings.Trim(parsed.Lang, "<|>")
						return cleaned, l, true
					}
				}
			}
		}
	}
	return "", "", false
}

func trySherpaNativeSTT(ctx context.Context, cfg Config, audioBytes []byte, langParam string) (string, string, string, error) {
	modelID := PreferredNativeModelID(cfg)
	spec, _ := FindNativeSpec(modelID)
	binPath, libDir, modelDir, err := EnsureNativeModelInstalled(ctx, modelID)
	if err != nil {
		return "", "", "", err
	}

	tmpWAV := filepath.Join(os.TempDir(), fmt.Sprintf("lyon-native-voice-%d-%d.wav", os.Getpid(), time.Now().UnixNano()))
	if err := os.WriteFile(tmpWAV, audioBytes, 0o600); err != nil {
		return "", "", "", err
	}
	defer os.Remove(tmpWAV)

	threads := max(2, min(4, runtime.NumCPU()))
	args := []string{fmt.Sprintf("--num-threads=%d", threads)}

	if spec.Kind == "sensevoice" {
		modelFile := filepath.Join(modelDir, "model.int8.onnx")
		if !fileExists(modelFile) {
			modelFile = filepath.Join(modelDir, "model.onnx")
		}
		svLang := "auto"
		switch NormalizeLanguage(cfg.Language) {
		case "zh", "zh-TW":
			svLang = "zh"
		case "en":
			svLang = "en"
		case "ja":
			svLang = "ja"
		case "ko":
			svLang = "ko"
		case "yue":
			svLang = "yue"
		}
		args = append(args,
			"--sense-voice-model="+modelFile,
			"--tokens="+filepath.Join(modelDir, "tokens.txt"),
			"--sense-voice-language="+svLang,
			"--sense-voice-use-itn=true",
		)
	} else {
		findFile := func(needle string) string {
			entries, _ := os.ReadDir(modelDir)
			var cands []string
			for _, e := range entries {
				if strings.Contains(strings.ToLower(e.Name()), needle) {
					cands = append(cands, filepath.Join(modelDir, e.Name()))
				}
			}
			sort.Slice(cands, func(i, j int) bool {
				return strings.Contains(cands[i], "int8") && !strings.Contains(cands[j], "int8")
			})
			if len(cands) > 0 {
				return cands[0]
			}
			return ""
		}
		enc, dec, tok := findFile("encoder"), findFile("decoder"), findFile("tokens")
		if enc == "" || dec == "" || tok == "" {
			return "", "", "", errors.New("未找到完整的 Whisper ONNX 模型文件")
		}
		args = append(args,
			"--whisper-encoder="+enc,
			"--whisper-decoder="+dec,
			"--tokens="+tok,
		)
		if langParam != "" {
			args = append(args, "--whisper-language="+langParam)
		}
		if strings.EqualFold(strings.TrimSpace(cfg.TranslateTo), "en") {
			args = append(args, "--whisper-task=translate")
		}
	}
	args = append(args, tmpWAV)

	cmd := exec.CommandContext(ctx, binPath, args...)
	env := os.Environ()
	if fi, err := os.Stat(libDir); err == nil && fi.IsDir() {
		switch runtime.GOOS {
		case "linux":
			env = appendEnvPath(env, "LD_LIBRARY_PATH", libDir, ":")
		case "darwin":
			env = appendEnvPath(env, "DYLD_LIBRARY_PATH", libDir, ":")
		case "windows":
			env = appendEnvPath(env, "PATH", libDir, ";")
		}
	}
	cmd.Env = env

	var stdoutBuf, stderrBuf strings.Builder
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	_ = cmd.Run()

	if text, lang, ok := ParseSherpaOutput(stdoutBuf.String(), stderrBuf.String()); ok {
		return text, lang, "native:" + modelID, nil
	}
	lines := strings.Split(strings.TrimSpace(stderrBuf.String()), "\n")
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	return "", "", "", fmt.Errorf("原生离线语音模型识别失败（%s）：%s", modelID, strings.Join(lines, " | "))
}

func appendEnvPath(env []string, key, dir, sep string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			val := strings.TrimPrefix(kv, prefix)
			if val == "" {
				env[i] = prefix + dir
			} else {
				env[i] = prefix + dir + sep + val
			}
			return env
		}
	}
	return append(env, prefix+dir)
}
