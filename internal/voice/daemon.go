package voice

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// ============================================================================
// 1. Persistent Resident `sherpa-onnx-offline-websocket-server` Daemon
// ============================================================================

type residentServer struct {
	cmd            *exec.Cmd
	port           int
	modelID        string
	language       string
	startedAt      time.Time
	lastUsed       time.Time
	requestsServed uint64
	exited         chan struct{}
}

func (s *residentServer) alive() bool {
	select {
	case <-s.exited:
		return false
	default:
		return true
	}
}

func (s *residentServer) stop() {
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	select {
	case <-s.exited:
	case <-time.After(1500 * time.Millisecond):
	}
}

var (
	daemonMu      sync.Mutex
	activeDaemon  *residentServer
	daemonWarming atomic.Bool
)

// SherpaWSServerPath locates `sherpa-onnx-offline-websocket-server` in the shared voice runtime dir.
func SherpaWSServerPath() (binPath, libDir string, ok bool) {
	base := filepath.Join(DataDir(), "runtime")
	exe := "sherpa-onnx-offline-websocket-server"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	direct := filepath.Join(base, "bin", exe)
	if fileExists(direct) {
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
		if fileExists(cand) {
			return cand, filepath.Join(base, e.Name(), "lib"), true
		}
	}
	return "", "", false
}

func allocateLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func normalizedServerLang(cfg Config) string {
	switch NormalizeLanguage(cfg.Language) {
	case "zh", "zh-TW":
		return "zh"
	case "en":
		return "en"
	case "ja":
		return "ja"
	case "ko":
		return "ko"
	case "yue":
		return "yue"
	default:
		return NormalizeLanguage(cfg.Language)
	}
}

func spawnWSServer(cfg Config) (*residentServer, error) {
	modelID := PreferredNativeModelID(cfg)
	spec, ok := FindNativeSpec(modelID)
	if !ok {
		return nil, fmt.Errorf("未知原生语音模型：%s", modelID)
	}
	bin, lib, ok := SherpaWSServerPath()
	if !ok {
		return nil, errors.New("未找到 sherpa-onnx-offline-websocket-server")
	}
	modelDir, ok := NativeModelDir(modelID)
	if !ok {
		return nil, fmt.Errorf("本地原生语音模型 %s 尚未安装", modelID)
	}
	port, err := allocateLoopbackPort()
	if err != nil {
		return nil, err
	}
	lang := normalizedServerLang(cfg)
	logFile := filepath.Join(os.TempDir(), fmt.Sprintf("lyon-biz-voice-daemon-%d.log", os.Getpid()))
	threads := max(2, min(4, runtime.NumCPU()))

	args := []string{
		fmt.Sprintf("--port=%d", port),
		fmt.Sprintf("--num-threads=%d", threads),
		"--num-work-threads=2",
		"--max-batch-size=2",
		"--log-file=" + logFile,
	}
	if spec.Kind == "sensevoice" {
		modelFile := filepath.Join(modelDir, "model.int8.onnx")
		if !fileExists(modelFile) {
			modelFile = filepath.Join(modelDir, "model.onnx")
		}
		svLang := "auto"
		if lang == "zh" || lang == "en" || lang == "ja" || lang == "ko" || lang == "yue" {
			svLang = lang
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
			return nil, errors.New("Whisper 模型文件不完整")
		}
		args = append(args,
			"--whisper-encoder="+enc,
			"--whisper-decoder="+dec,
			"--tokens="+tok,
		)
		if lang != "auto" && lang != "" {
			args = append(args, "--whisper-language="+lang)
		}
		if strings.EqualFold(strings.TrimSpace(cfg.TranslateTo), "en") {
			args = append(args, "--whisper-task=translate")
		}
	}

	cmd := exec.Command(bin, args...)
	env := os.Environ()
	if fi, err := os.Stat(lib); err == nil && fi.IsDir() {
		switch runtime.GOOS {
		case "linux":
			env = append(env, "LD_LIBRARY_PATH="+lib+":"+os.Getenv("LD_LIBRARY_PATH"))
		case "darwin":
			env = append(env, "DYLD_LIBRARY_PATH="+lib+":"+os.Getenv("DYLD_LIBRARY_PATH"))
		case "windows":
			env = append(env, "PATH="+lib+";"+os.Getenv("PATH"))
		}
	}
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动常驻语音服务失败：%w", err)
	}
	srv := &residentServer{
		cmd:       cmd,
		port:      port,
		modelID:   modelID,
		language:  lang,
		startedAt: time.Now(),
		lastUsed:  time.Now(),
		exited:    make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(srv.exited)
	}()
	return srv, nil
}

func waitTCPReady(ctx context.Context, port int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false
		}
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 150*time.Millisecond)
		if err == nil {
			conn.Close()
			return true
		}
		time.Sleep(60 * time.Millisecond)
	}
	return false
}

// EnsureDaemonRunning guarantees the resident sherpa-onnx WS daemon is running and listening.
func EnsureDaemonRunning(ctx context.Context, cfg Config) (int, string, error) {
	wantModel := PreferredNativeModelID(cfg)
	wantLang := normalizedServerLang(cfg)

	daemonMu.Lock()
	if activeDaemon != nil {
		if activeDaemon.alive() && activeDaemon.modelID == wantModel && activeDaemon.language == wantLang {
			port, mid := activeDaemon.port, activeDaemon.modelID
			activeDaemon.lastUsed = time.Now()
			daemonMu.Unlock()
			if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond); err == nil {
				conn.Close()
				return port, mid, nil
			}
			daemonMu.Lock()
		}
		if activeDaemon != nil {
			activeDaemon.stop()
			activeDaemon = nil
		}
	}
	srv, err := spawnWSServer(cfg)
	if err != nil {
		daemonMu.Unlock()
		return 0, "", err
	}
	activeDaemon = srv
	port, mid := srv.port, srv.modelID
	daemonMu.Unlock()

	if !waitTCPReady(ctx, port, 12*time.Second) {
		StopDaemon()
		return 0, "", errors.New("常驻语音引擎启动超时")
	}
	return port, mid, nil
}

// WarmDaemonPort returns the daemon port immediately only if already warm & ready.
func WarmDaemonPort(cfg Config) (int, string, bool) {
	wantModel := PreferredNativeModelID(cfg)
	wantLang := normalizedServerLang(cfg)
	daemonMu.Lock()
	defer daemonMu.Unlock()
	if activeDaemon != nil && activeDaemon.alive() && activeDaemon.modelID == wantModel && activeDaemon.language == wantLang {
		return activeDaemon.port, activeDaemon.modelID, true
	}
	return 0, "", false
}

// PrewarmInBackground launches the resident daemon asynchronously so first-turn reload is hidden.
func PrewarmInBackground(cfg Config) {
	if !strings.EqualFold(cfg.Source, "local") && !cfg.NeedsInitialSetup() && cfg.ExternalConfigured() {
		return
	}
	if _, _, ok := WarmDaemonPort(cfg); ok {
		return
	}
	if _, _, ok := SherpaWSServerPath(); !ok {
		return
	}
	if _, ok := NativeModelDir(PreferredNativeModelID(cfg)); !ok {
		return
	}
	if !daemonWarming.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer daemonWarming.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _, _ = EnsureDaemonRunning(ctx, cfg)
	}()
}

// StopDaemon stops the resident voice daemon cleanly.
func StopDaemon() {
	daemonMu.Lock()
	srv := activeDaemon
	activeDaemon = nil
	daemonMu.Unlock()
	if srv != nil {
		srv.stop()
	}
}

// DaemonStatus returns a human-readable status string for `/voice daemon status` and `/doctor`.
func DaemonStatus() string {
	daemonMu.Lock()
	defer daemonMu.Unlock()
	if activeDaemon != nil && activeDaemon.alive() {
		up := int(time.Since(activeDaemon.startedAt).Seconds())
		return fmt.Sprintf("运行中（常驻热内存 · 模型 %s · 语种 %s · 127.0.0.1:%d · 已处理 %d 次 · 运行 %ds）",
			activeDaemon.modelID, activeDaemon.language, activeDaemon.port, activeDaemon.requestsServed, up)
	}
	if daemonWarming.Load() {
		return "正在后台预热加载模型…"
	}
	if _, _, ok := SherpaWSServerPath(); ok {
		return "待机（首次录音自动常驻热启，0ms 二次加载）"
	}
	return "未安装常驻运行时（将使用标准单次模式）"
}

// ============================================================================
// 2. Pure-Go Zero-Dependency RFC-6455 WebSocket Client
// ============================================================================

// EncodeWSClientFrame builds one masked RFC-6455 client frame.
func EncodeWSClientFrame(opcode byte, payload []byte, mask [4]byte) []byte {
	n := len(payload)
	out := make([]byte, 0, n+14)
	out = append(out, 0x80|(opcode&0x0F))
	switch {
	case n < 126:
		out = append(out, 0x80|byte(n))
	case n <= 65535:
		out = append(out, 0x80|126, byte(n>>8), byte(n))
	default:
		out = append(out, 0x80|127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		out = append(out, ext[:]...)
	}
	out = append(out, mask[:]...)
	for i, b := range payload {
		out = append(out, b^mask[i&3])
	}
	return out
}

func readWSMessage(r *bufio.Reader, conn net.Conn) (string, error) {
	var full []byte
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return "", err
		}
		fin := hdr[0]&0x80 != 0
		opcode := hdr[0] & 0x0F
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7F)
		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(r, ext[:]); err != nil {
				return "", err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(r, ext[:]); err != nil {
				return "", err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}
		if length > 4<<20 {
			return "", errors.New("WebSocket 响应帧过大")
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(r, mask[:]); err != nil {
				return "", err
			}
		}
		payload := make([]byte, length)
		if length > 0 {
			if _, err := io.ReadFull(r, payload); err != nil {
				return "", err
			}
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i&3]
			}
		}
		switch opcode {
		case 0x08:
			return string(full), nil
		case 0x09:
			pong := EncodeWSClientFrame(0x0A, payload, [4]byte{0x4c, 0x59, 0x4f, 0x4e})
			_, _ = conn.Write(pong)
		case 0x0A:
			continue
		case 0x00, 0x01, 0x02:
			full = append(full, payload...)
			if fin {
				return string(full), nil
			}
		}
	}
}

// TranscribePCMWarm sends PCM16 mono audio to the warm resident sherpa-onnx WS daemon (~100-350ms).
func TranscribePCMWarm(ctx context.Context, samples []int16, sampleRate int, cfg Config) (string, string, string, error) {
	port, modelID, err := EnsureDaemonRunning(ctx, cfg)
	if err != nil {
		return "", "", "", err
	}
	dialer := net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return "", "", "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))

	req := fmt.Sprintf("GET / HTTP/1.1\r\nHost: 127.0.0.1:%d\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: bHlvbjAxMjM0NTY3ODkwMQ==\r\nSec-WebSocket-Version: 13\r\n\r\n", port)
	if _, err := conn.Write([]byte(req)); err != nil {
		return "", "", "", err
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101") {
		return "", "", "", fmt.Errorf("常驻语音服务握手失败: %s", strings.TrimSpace(statusLine))
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return "", "", "", err
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}

	payload := make([]byte, 8+len(samples)*4)
	binary.LittleEndian.PutUint32(payload[0:4], uint32(sampleRate))
	binary.LittleEndian.PutUint32(payload[4:8], uint32(len(samples)*4))
	for i, s := range samples {
		f := float32(s) / 32768.0
		binary.LittleEndian.PutUint32(payload[8+i*4:12+i*4], math.Float32bits(f))
	}
	mask := [4]byte{0x37, 0xFA, 0x21, 0x3D}
	if _, err := conn.Write(EncodeWSClientFrame(0x02, payload, mask)); err != nil {
		return "", "", "", err
	}
	rawReply, err := readWSMessage(br, conn)
	if err != nil {
		return "", "", "", err
	}
	_, _ = conn.Write(EncodeWSClientFrame(0x01, []byte("Done"), mask))

	daemonMu.Lock()
	if activeDaemon != nil {
		activeDaemon.lastUsed = time.Now()
		activeDaemon.requestsServed++
	}
	daemonMu.Unlock()

	trimmed := strings.TrimSpace(rawReply)
	if trimmed == "" {
		return "", "", "", errors.New("常驻语音引擎返回空结果")
	}
	var obj struct {
		Text string `json:"text"`
		Lang string `json:"lang"`
	}
	if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && obj.Text != "" {
		cleaned := StripSenseVoiceTags(obj.Text)
		lang := strings.Trim(obj.Lang, "<|>")
		if cleaned != "" {
			return cleaned, lang, "daemon:" + modelID, nil
		}
	}
	cleaned := StripSenseVoiceTags(trimmed)
	if cleaned == "" {
		return "", "", "", errors.New("常驻语音引擎未检测到有效人声")
	}
	return cleaned, "", "daemon:" + modelID, nil
}

// PreviewPartialWarm performs a non-blocking live subtitle decode only when the daemon is already warm.
func PreviewPartialWarm(ctx context.Context, samples []int16, sampleRate int, cfg Config) string {
	if len(samples) < sampleRate/3 {
		return ""
	}
	if _, _, ok := WarmDaemonPort(cfg); !ok {
		return ""
	}
	txt, _, _, err := TranscribePCMWarm(ctx, samples, sampleRate, cfg)
	if err != nil {
		return ""
	}
	clean, ok := FilterHallucination(txt)
	if !ok {
		return ""
	}
	return clean
}

// ExtractPCM16WAV parses 16-bit mono PCM samples from a standard RIFF/WAVE payload.
func ExtractPCM16WAV(data []byte) ([]int16, int, bool) {
	if len(data) < 44 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, 0, false
	}
	audioFmt := binary.LittleEndian.Uint16(data[20:22])
	ch := binary.LittleEndian.Uint16(data[22:24])
	sr := int(binary.LittleEndian.Uint32(data[24:28]))
	bps := binary.LittleEndian.Uint16(data[34:36])
	if audioFmt != 1 || ch != 1 || bps != 16 || sr == 0 {
		return nil, 0, false
	}
	pos := 12
	for pos+8 <= len(data) {
		id := string(data[pos : pos+4])
		sz := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		pos += 8
		if id == "data" {
			end := min(len(data), pos+sz)
			slice := data[pos:end]
			out := make([]int16, len(slice)/2)
			for i := 0; i < len(out); i++ {
				out[i] = int16(binary.LittleEndian.Uint16(slice[i*2 : i*2+2]))
			}
			return out, sr, true
		}
		pos += sz + (sz & 1)
	}
	return nil, 0, false
}

// ============================================================================
// 3. Deterministic 0ms Offline Workspace & Developer Term Restorer
// ============================================================================

// RestoreWorkspaceTerms fixes common dev homophones, restores workspace filenames/glossary casing,
// and collapses stray CJK-internal spaces offline in <1ms.
func RestoreWorkspaceTerms(raw, workspace string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	phonetic := [][2]string{
		{"莱昂", "Lyon"},
		{"来昂", "Lyon"},
		{"吉特哈布", "GitHub"},
		{"吉特哈勃", "GitHub"},
		{"吉梯", "Gitee"},
		{"卡狗", "cargo"},
		{"派森", "Python"},
		{"多克尔", "Docker"},
		{"特米诺", "terminal"},
	}
	for _, p := range phonetic {
		if strings.Contains(text, p[0]) {
			text = strings.ReplaceAll(text, p[0], p[1])
		}
	}
	terms := append([]string(nil), LoadGlossary()...)
	if workspace != "" {
		if entries, err := os.ReadDir(workspace); err == nil {
			for i, e := range entries {
				if i >= 48 {
					break
				}
				n := e.Name()
				if !strings.HasPrefix(n, ".") && len(n) >= 3 && len(n) <= 40 &&
					n != "target" && n != "node_modules" && n != "dist" && n != "build" {
					terms = append(terms, n)
				}
			}
		}
	}
	terms = append(terms,
		"Lyon", "GitHub", "Gitee", "Cargo.toml", "README.md", "MCP", "SSH", "API",
		"Rust", "macOS", "Linux", "Windows", "PowerShell", "Docker", "JSON", "YAML",
	)
	for _, term := range terms {
		if len(term) < 3 || !isASCIIString(term) {
			continue
		}
		text = replaceASCIITokenCI(text, term)
	}
	return cleanCJKSpacing(text)
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 128 {
			return false
		}
	}
	return true
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func replaceASCIITokenCI(input, canonical string) string {
	lowIn := strings.ToLower(input)
	lowPat := strings.ToLower(canonical)
	if !strings.Contains(lowIn, lowPat) {
		return input
	}
	var out strings.Builder
	cursor := 0
	for {
		idx := strings.Index(lowIn[cursor:], lowPat)
		if idx < 0 {
			out.WriteString(input[cursor:])
			break
		}
		start := cursor + idx
		end := start + len(lowPat)
		prevWord := start > 0 && isIdentByte(input[start-1])
		nextWord := end < len(input) && isIdentByte(input[end])
		out.WriteString(input[cursor:start])
		if !prevWord && !nextWord {
			out.WriteString(canonical)
		} else {
			out.WriteString(input[start:end])
		}
		cursor = end
	}
	return out.String()
}

func isCJKRune(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

func cleanCJKSpacing(input string) string {
	runes := []rune(input)
	var out strings.Builder
	for i, r := range runes {
		if r == ' ' && i > 0 && i+1 < len(runes) && isCJKRune(runes[i-1]) && isCJKRune(runes[i+1]) {
			continue
		}
		out.WriteRune(r)
	}
	return strings.TrimSpace(out.String())
}

// ============================================================================
// 4. Zero-Dependency Cross-Platform Native TTS Speaker (Instant Barge-In Stop)
// ============================================================================

var (
	speakerMu  sync.Mutex
	speakerCmd *exec.Cmd
)

// SummarizeForSpeech strips markdown, code fences, tables, and URLs to 1-2 crisp spoken sentences.
func SummarizeForSpeech(markdown string) string {
	var cleaned strings.Builder
	inCode := false
	for _, raw := range strings.Split(markdown, "\n") {
		t := strings.TrimSpace(raw)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "───") {
			inCode = !inCode
			continue
		}
		if inCode || t == "" || strings.HasPrefix(t, "|") {
			continue
		}
		line := strings.TrimLeft(t, "#*-•▸✓⚡> ")
		line = strings.ReplaceAll(line, "**", "")
		line = strings.ReplaceAll(line, "`", "")
		// Strip markdown links [label](url) -> label
		for {
			open := strings.IndexByte(line, '[')
			if open < 0 {
				break
			}
			mid := strings.Index(line[open+1:], "](")
			if mid < 0 {
				break
			}
			closeIdx := strings.IndexByte(line[open+1+mid+2:], ')')
			if closeIdx < 0 {
				break
			}
			label := line[open+1 : open+1+mid]
			line = line[:open] + label + line[open+1+mid+2+closeIdx+1:]
		}
		line = strings.TrimSpace(line)
		if line != "" {
			if cleaned.Len() > 0 {
				cleaned.WriteByte(' ')
			}
			cleaned.WriteString(line)
			if len([]rune(cleaned.String())) >= 150 {
				break
			}
		}
	}
	var out strings.Builder
	sentences := 0
	count := 0
	for _, r := range cleaned.String() {
		out.WriteRune(r)
		count++
		if r == '。' || r == '！' || r == '？' || r == '.' || r == '!' || r == '?' {
			sentences++
			if sentences >= 2 || count >= 90 {
				break
			}
		}
		if count >= 160 {
			break
		}
	}
	return strings.TrimSpace(out.String())
}

// StopSpeaking interrupts any active spoken reply in <5ms.
func StopSpeaking() {
	speakerMu.Lock()
	cmd := speakerCmd
	speakerCmd = nil
	speakerMu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// IsSpeaking reports whether a TTS process is currently active.
func IsSpeaking() bool {
	speakerMu.Lock()
	defer speakerMu.Unlock()
	return speakerCmd != nil
}

// SpeakAsync speaks a concise 1-2 sentence summary via OS-native TTS without blocking UI.
func SpeakAsync(text string) {
	summary := SummarizeForSpeech(text)
	if summary == "" {
		return
	}
	StopSpeaking()
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("say", summary)
	case "windows":
		escaped := strings.ReplaceAll(summary, "'", "''")
		ps := fmt.Sprintf("Add-Type -AssemblyName System.Speech; $s = New-Object System.Speech.Synthesis.SpeechSynthesizer; $s.Rate = 1; $s.Speak('%s')", escaped)
		cmd = exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", ps)
	default:
		for _, bin := range []string{"spd-say", "espeak-ng", "espeak"} {
			if p, err := exec.LookPath(bin); err == nil {
				cmd = exec.Command(p, summary)
				break
			}
		}
	}
	if cmd == nil {
		return
	}
	if err := cmd.Start(); err != nil {
		return
	}
	speakerMu.Lock()
	speakerCmd = cmd
	speakerMu.Unlock()
	go func(c *exec.Cmd) {
		_ = c.Wait()
		speakerMu.Lock()
		if speakerCmd == c {
			speakerCmd = nil
		}
		speakerMu.Unlock()
	}(cmd)
}
