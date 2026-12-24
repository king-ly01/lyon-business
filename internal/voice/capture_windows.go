//go:build windows

package voice

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

var (
	winmm               = syscall.NewLazyDLL("winmm.dll")
	procWaveInGetNumDev = winmm.NewProc("waveInGetNumDevs")
	procWaveInOpen      = winmm.NewProc("waveInOpen")
	procWaveInPrepHdr   = winmm.NewProc("waveInPrepareHeader")
	procWaveInUnprepHdr = winmm.NewProc("waveInUnprepareHeader")
	procWaveInAddBuf    = winmm.NewProc("waveInAddBuffer")
	procWaveInStart     = winmm.NewProc("waveInStart")
	procWaveInReset     = winmm.NewProc("waveInReset")
	procWaveInClose     = winmm.NewProc("waveInClose")
)

const (
	waveFormatPCM = 1
	waveMapper    = 0xFFFFFFFF
	whdrDone      = 0x00000001
)

type waveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	Size           uint16
}

type waveHdr struct {
	Data          *byte
	BufferLength  uint32
	BytesRecorded uint32
	User          uintptr
	Flags         uint32
	Loops         uint32
	Next          *waveHdr
	Reserved      uintptr
}

func ProbeCaptureBackend() string {
	r, _, _ := procWaveInGetNumDev.Call()
	if r > 0 {
		return "winmm"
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
	doneCh  chan struct{}
}

func StartRecorder(cfg Config) (*LiveRecorder, error) {
	if ProbeCaptureBackend() == "" {
		return nil, errors.New("Windows 未检测到可用麦克风输入设备（waveInGetNumDevs = 0）。请检查系统声音输入设置，或使用 `/voice <音频路径>`。")
	}
	rec := &LiveRecorder{
		backend: "winmm",
		doneCh:  make(chan struct{}),
	}
	vadAuto := cfg.VADAutoStop
	vadSilence := max(400, min(6000, cfg.VADSilenceMS))
	maxMS := max(5, min(180, cfg.MaxDurationSecs)) * 1000

	go func() {
		defer close(rec.doneCh)
		wf := waveFormatEx{
			FormatTag:      waveFormatPCM,
			Channels:       channels,
			SamplesPerSec:  SampleRate,
			AvgBytesPerSec: SampleRate * channels * 2,
			BlockAlign:     channels * 2,
			BitsPerSample:  bitsPerSample,
		}
		var hwi uintptr
		rc, _, _ := procWaveInOpen.Call(
			uintptr(unsafe.Pointer(&hwi)),
			uintptr(waveMapper),
			uintptr(unsafe.Pointer(&wf)),
			0, 0, 0,
		)
		if rc != 0 || hwi == 0 {
			rec.mu.Lock()
			rec.err = fmt.Errorf("无法打开 Windows 麦克风（winmm 错误码 %d），请检查麦克风权限。", rc)
			rec.mu.Unlock()
			return
		}

		const bufCount = 4
		const bufBytes = 1600 // 50ms
		backing := make([][]byte, bufCount)
		hdrs := make([]waveHdr, bufCount)
		hdrSize := unsafe.Sizeof(waveHdr{})
		for i := 0; i < bufCount; i++ {
			backing[i] = make([]byte, bufBytes)
			hdrs[i] = waveHdr{
				Data:         &backing[i][0],
				BufferLength: bufBytes,
			}
			_, _, _ = procWaveInPrepHdr.Call(hwi, uintptr(unsafe.Pointer(&hdrs[i])), hdrSize)
			_, _, _ = procWaveInAddBuf.Call(hwi, uintptr(unsafe.Pointer(&hdrs[i])), hdrSize)
		}
		defer func() {
			_, _, _ = procWaveInReset.Call(hwi)
			for i := 0; i < bufCount; i++ {
				_, _, _ = procWaveInUnprepHdr.Call(hwi, uintptr(unsafe.Pointer(&hdrs[i])), hdrSize)
			}
			_, _, _ = procWaveInClose.Call(hwi)
		}()

		if sRc, _, _ := procWaveInStart.Call(hwi); sRc != 0 {
			rec.mu.Lock()
			rec.err = fmt.Errorf("启动 Windows 麦克风失败（错误码 %d）。", sRc)
			rec.mu.Unlock()
			return
		}

		started := time.Now()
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
			gotBuf := false
			for i := 0; i < bufCount; i++ {
				if hdrs[i].Flags&whdrDone != 0 {
					gotBuf = true
					n := min(int(hdrs[i].BytesRecorded), bufBytes)
					chunk := make([]int16, 0, n/2)
					for j := 0; j+1 < n; j += 2 {
						chunk = append(chunk, int16(binary.LittleEndian.Uint16(backing[i][j:j+2])))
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
					hdrs[i].BytesRecorded = 0
					hdrs[i].Flags &^= whdrDone
					_, _, _ = procWaveInAddBuf.Call(hwi, uintptr(unsafe.Pointer(&hdrs[i])), hdrSize)
				}
			}
			if !gotBuf {
				time.Sleep(12 * time.Millisecond)
			}
		}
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
	<-r.doneCh
}

func (r *LiveRecorder) Finish() ([]int16, error) {
	r.stopFlag.Store(true)
	<-r.doneCh
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return nil, r.err
	}
	return r.samples, nil
}
