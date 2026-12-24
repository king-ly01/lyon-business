//go:build !windows

package voice

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func lookupCaptureExe(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	if runtime.GOOS == "darwin" {
		for _, dir := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
			cand := filepath.Join(dir, name)
			if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
				return cand
			}
		}
	}
	return ""
}

func ProbeCaptureBackend() string {
	cands := []string{"pw-record", "parecord", "arecord", "ffmpeg", "rec"}
	if runtime.GOOS == "darwin" {
		cands = []string{"ffmpeg", "rec", "sox"}
	}
	for _, c := range cands {
		if lookupCaptureExe(c) != "" {
			return c
		}
	}
	return ""
}

type LiveRecorder struct {
	backend        string
	stopFlag       atomic.Bool
	cancelFlag     atomic.Bool
	vadDone        atomic.Bool
	speechDetected atomic.Bool
	levelMilli     atomic.Int32
	elapsedMS      atomic.Int32

	mu      sync.Mutex
	samples []int16
	err     error
	cmd     *exec.Cmd
	doneCh  chan struct{}
}

func detectLinuxPulseServer() string {
	if ps := strings.TrimSpace(os.Getenv("PULSE_SERVER")); ps != "" {
		return ps
	}
	if _, err := os.Stat("/mnt/wslg/PulseServer"); err == nil {
		return "unix:/mnt/wslg/PulseServer"
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
		if _, err := os.Stat(filepath.Join(xdg, "pulse", "native")); err == nil {
			return "unix:" + filepath.Join(xdg, "pulse", "native")
		}
		if _, err := os.Stat(filepath.Join(xdg, "pipewire-0")); err == nil {
			return "unix:" + filepath.Join(xdg, "pipewire-0")
		}
	}
	return ""
}

func hasLinuxALSACapture() bool {
	data, err := os.ReadFile("/proc/asound/pcm")
	return err == nil && strings.Contains(string(data), "capture")
}

func StartRecorder(cfg Config) (*LiveRecorder, error) {
	backend := ProbeCaptureBackend()
	if backend == "" {
		if runtime.GOOS == "darwin" {
			return nil, errors.New("未找到麦克风录音工具（ffmpeg / sox）。请运行 `brew install ffmpeg`，或使用 `/voice <音频路径>` 转写本地文件。")
		}
		return nil, errors.New("未找到麦克风录音工具（pw-record / parecord / arecord / ffmpeg）。若在无麦 SSH 服务器上，可使用 `/voice <音频路径>` 转写本地文件。")
	}
	exe := lookupCaptureExe(backend)
	var args []string
	extraEnv := ""
	switch backend {
	case "pw-record":
		args = []string{"--format", "s16", "--rate", "16000", "--channels", "1", "-"}
	case "parecord":
		args = []string{"--raw", "--format=s16le", "--rate=16000", "--channels=1"}
	case "arecord":
		args = []string{"-q", "-t", "raw", "-f", "S16_LE", "-r", "16000", "-c", "1"}
	case "rec":
		args = []string{"-q", "-t", "raw", "-b", "16", "-e", "signed-integer", "-r", "16000", "-c", "1", "-"}
	case "sox":
		args = []string{"-q", "-d", "-t", "raw", "-b", "16", "-e", "signed-integer", "-r", "16000", "-c", "1", "-"}
	case "ffmpeg":
		if runtime.GOOS == "darwin" {
			args = []string{"-hide_banner", "-loglevel", "error", "-f", "avfoundation", "-i", ":0", "-ac", "1", "-ar", "16000", "-f", "s16le", "-"}
		} else {
			if ps := detectLinuxPulseServer(); ps != "" {
				if os.Getenv("PULSE_SERVER") == "" {
					extraEnv = "PULSE_SERVER=" + ps
				}
				args = []string{"-hide_banner", "-loglevel", "error", "-f", "pulse", "-i", "default", "-ac", "1", "-ar", "16000", "-f", "s16le", "-"}
			} else if hasLinuxALSACapture() {
				args = []string{"-hide_banner", "-loglevel", "error", "-f", "alsa", "-i", "default", "-ac", "1", "-ar", "16000", "-f", "s16le", "-"}
			} else {
				return nil, errors.New("当前环境未检测到可用麦克风服务（无 PulseAudio/PipeWire/WSLg/ALSA 录音设备，常见于无麦 SSH 服务器）；请在本机终端使用，或直接运行 `/voice <音频路径>`。")
			}
		}
	}
	cmd := exec.Command(exe, args...)
	if extraEnv != "" {
		cmd.Env = append(os.Environ(), extraEnv)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	rec := &LiveRecorder{
		backend: backend,
		cmd:     cmd,
		doneCh:  make(chan struct{}),
	}
	vadAuto := cfg.VADAutoStop
	vadSilence := max(400, min(6000, cfg.VADSilenceMS))
	maxMS := max(5, min(180, cfg.MaxDurationSecs)) * 1000

	go func() {
		defer close(rec.doneCh)
		started := time.Now()
		buf := make([]byte, 1280) // 40ms
		var leftover byte
		hasLeftover := false
		heardSpeech := false
		speechMS := 0
		silenceMS := 0

		for !rec.stopFlag.Load() {
			ms := int(time.Since(started).Milliseconds())
			rec.elapsedMS.Store(int32(ms))
			if ms >= maxMS {
				rec.vadDone.Store(true)
				rec.stopFlag.Store(true)
				break
			}
			n, rerr := stdout.Read(buf)
			if n > 0 {
				chunk := make([]int16, 0, (n+1)/2)
				idx := 0
				if hasLeftover {
					chunk = append(chunk, int16(binary.LittleEndian.Uint16([]byte{leftover, buf[0]})))
					hasLeftover = false
					idx = 1
				}
				for idx+1 < n {
					chunk = append(chunk, int16(binary.LittleEndian.Uint16(buf[idx:idx+2])))
					idx += 2
				}
				if idx < n {
					leftover = buf[idx]
					hasLeftover = true
				}
				rms := FrameRMS(chunk)
				rec.levelMilli.Store(int32(min(1000.0, rms*1000.0)))
				chunkMS := len(chunk) * 1000 / SampleRate
				if rms >= 0.015 {
					speechMS += chunkMS
					if speechMS >= 220 {
						heardSpeech = true
						rec.speechDetected.Store(true)
					}
					silenceMS = 0
				} else if heardSpeech {
					silenceMS += chunkMS
					if vadAuto && silenceMS >= vadSilence {
						rec.vadDone.Store(true)
						rec.stopFlag.Store(true)
					}
				}
				if !rec.cancelFlag.Load() {
					rec.mu.Lock()
					rec.samples = append(rec.samples, chunk...)
					rec.mu.Unlock()
				}
			}
			if rerr != nil {
				if rerr != io.EOF && !rec.stopFlag.Load() {
					rec.mu.Lock()
					rec.err = rerr
					rec.mu.Unlock()
				}
				break
			}
		}
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		rec.mu.Lock()
		if len(rec.samples) == 0 && rec.err == nil && !rec.cancelFlag.Load() {
			msg := strings.TrimSpace(stderrBuf.String())
			if msg != "" {
				first, _, _ := strings.Cut(msg, "\n")
				rec.err = fmt.Errorf("麦克风采集失败（%s）：%s", backend, first)
			} else {
				rec.err = errors.New("未采集到麦克风音频（请检查麦克风设备与权限，或使用 `/voice <音频文件>`）。")
			}
		}
		rec.mu.Unlock()
	}()
	return rec, nil
}

func (r *LiveRecorder) Backend() string   { return r.backend }
func (r *LiveRecorder) Level() float64    { return float64(r.levelMilli.Load()) / 1000.0 }
func (r *LiveRecorder) ElapsedMS() int    { return int(r.elapsedMS.Load()) }
func (r *LiveRecorder) AutoStopped() bool { return r.vadDone.Load() }
func (r *LiveRecorder) HasSpeech() bool   { return r.speechDetected.Load() }

func (r *LiveRecorder) SnapshotPCM(maxSamples int) []int16 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.samples) == 0 {
		return nil
	}
	start := 0
	if len(r.samples) > maxSamples {
		start = len(r.samples) - maxSamples
	}
	cp := make([]int16, len(r.samples)-start)
	copy(cp, r.samples[start:])
	return cp
}

func (r *LiveRecorder) Cancel() {
	r.cancelFlag.Store(true)
	r.stopFlag.Store(true)
	if r.cmd != nil && r.cmd.Process != nil {
		_ = r.cmd.Process.Kill()
	}
	<-r.doneCh
}

func (r *LiveRecorder) Finish() ([]int16, error) {
	r.stopFlag.Store(true)
	if r.cmd != nil && r.cmd.Process != nil {
		_ = r.cmd.Process.Kill()
	}
	<-r.doneCh
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return nil, r.err
	}
	return r.samples, nil
}
