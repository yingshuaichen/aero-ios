package ios

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

const (
	cmioPrimaryHelperBinaryName = "aero-ios-cmio"
	cmioHelperBinaryName        = "aerotest-ios-cmio"
	defaultCMIOFirstFrameTTL    = 5500 * time.Millisecond
	defaultCMIOMaxSize          = 1088
	defaultCMIOBitrate          = 4_000_000
	defaultCMIOFPS              = 60
)

// ErrCMIOUnavailable indicates the macOS CoreMediaIO hardware H.264 helper is disabled or not installed.
var ErrCMIOUnavailable = errors.New("ios cmio stream: helper binary unavailable or disabled")

// ErrCMIOBusy indicates a live CoreMediaIO capture session is already streaming for this device.
var ErrCMIOBusy = errors.New("ios cmio stream: device capture session already active")

var (
	cmioActiveMu         sync.Mutex
	cmioActiveSerials    = make(map[string]int)
	cmioTransitionTimes  = make(map[string]time.Time)
)

const cmioTransitionGraceWindow = 4 * time.Second

func cmioRegisterActive(serial string) {
	key := strings.ToLower(strings.TrimSpace(serial))
	if key == "" {
		return
	}
	cmioActiveMu.Lock()
	cmioActiveSerials[key]++
	cmioTransitionTimes[key] = time.Now()
	cmioActiveMu.Unlock()
}

func cmioUnregisterActive(serial string) {
	key := strings.ToLower(strings.TrimSpace(serial))
	if key == "" {
		return
	}
	cmioActiveMu.Lock()
	if n := cmioActiveSerials[key]; n <= 1 {
		delete(cmioActiveSerials, key)
	} else {
		cmioActiveSerials[key] = n - 1
	}
	cmioTransitionTimes[key] = time.Now()
	cmioActiveMu.Unlock()
}

// IsCMIOTransitioning reports whether `serial` recently started or stopped macOS CoreMediaIO capture
// (during which iOS briefly switches USB Configuration 4 <-> 5 and re-enumerates on usbmuxd for ~0.5s).
func IsCMIOTransitioning(serial string) bool {
	key := strings.ToLower(strings.TrimSpace(serial))
	if key == "" {
		return false
	}
	cmioActiveMu.Lock()
	defer cmioActiveMu.Unlock()
	ts, ok := cmioTransitionTimes[key]
	return ok && time.Since(ts) < cmioTransitionGraceWindow
}

func cmioIsActive(serial string) bool {
	key := strings.ToLower(strings.TrimSpace(serial))
	if key == "" {
		return false
	}
	cmioActiveMu.Lock()
	defer cmioActiveMu.Unlock()
	return cmioActiveSerials[key] > 0
}

// CMIODeviceInfo describes one USB iOS screen-capture device exposed by macOS CoreMediaIO.
type CMIODeviceInfo struct {
	UDID         string `json:"udid"`
	Name         string `json:"name"`
	ModelID      string `json:"modelID"`
	Manufacturer string `json:"manufacturer"`
}

// ResolveCMIOHelperBinary locates the macOS CoreMediaIO helper binary without requiring CGO.
// Set AERO_IOS_DISABLE_CMIO=1 (or AEROTEST_DISABLE_CMIO=1) to disable CoreMediaIO streaming,
// or AERO_IOS_CMIO_BIN (or AEROTEST_IOS_CMIO_BIN) to override the binary path.
func ResolveCMIOHelperBinary(overridePath string) (string, error) {
	for _, disableKey := range []string{"AERO_IOS_DISABLE_CMIO", "AEROTEST_DISABLE_CMIO"} {
		if disable := strings.TrimSpace(os.Getenv(disableKey)); strings.EqualFold(disable, "1") || strings.EqualFold(disable, "true") {
			return "", ErrCMIOUnavailable
		}
	}

	if p := strings.TrimSpace(overridePath); p != "" {
		if isExecutableFile(p) {
			return p, nil
		}
		return "", fmt.Errorf("%w: override %q not executable", ErrCMIOUnavailable, p)
	}

	for _, envKey := range []string{"AERO_IOS_CMIO_BIN", "AEROTEST_IOS_CMIO_BIN"} {
		if envBin := strings.TrimSpace(os.Getenv(envKey)); envBin != "" {
			if isExecutableFile(envBin) {
				return envBin, nil
			}
			return "", fmt.Errorf("%w: %s %q not executable", ErrCMIOUnavailable, envKey, envBin)
		}
	}

	if runtime.GOOS != "darwin" {
		return "", ErrCMIOUnavailable
	}

	var candidates []string
	if exe, err := os.Executable(); err == nil && exe != "" {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, cmioPrimaryHelperBinaryName),
			filepath.Join(exeDir, cmioHelperBinaryName),
		)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".aero-ios", "bin", cmioPrimaryHelperBinaryName),
			filepath.Join(home, ".aerotest", "bin", cmioHelperBinaryName),
		)
	}
	for _, cand := range candidates {
		if isExecutableFile(cand) {
			return cand, nil
		}
	}
	for _, binName := range []string{cmioPrimaryHelperBinaryName, cmioHelperBinaryName} {
		if found, err := exec.LookPath(binName); err == nil && isExecutableFile(found) {
			return found, nil
		}
	}
	return "", ErrCMIOUnavailable
}

func isExecutableFile(p string) bool {
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode()&0o111 != 0
}

// ListCMIODevices invokes `aerotest-ios-cmio --list` and returns all USB iOS devices currently visible to CoreMediaIO.
func ListCMIODevices(ctx context.Context, helperOverride string) ([]CMIODeviceInfo, error) {
	binPath, err := ResolveCMIOHelperBinary(helperOverride)
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	out, err := exec.CommandContext(runCtx, binPath, "--list").Output()
	if err != nil {
		return nil, fmt.Errorf("ios cmio list: %w", err)
	}
	var devices []CMIODeviceInfo
	if err := json.Unmarshal(bytes.TrimSpace(out), &devices); err != nil {
		return nil, fmt.Errorf("ios cmio list decode: %w", err)
	}
	return devices, nil
}

// CaptureCMIOSnapshot grabs a single JPEG frame directly from macOS CoreMediaIO without WDA or signing.
// Returns ErrCMIOBusy if a live CoreMediaIO streaming session is already active for `serial`.
func CaptureCMIOSnapshot(ctx context.Context, serial, deviceName, helperOverride string, maxSize int) ([]byte, string, error) {
	ser := strings.TrimSpace(serial)
	if ser == "" {
		return nil, "", errors.New("ios cmio snapshot: serial must not be empty")
	}
	if cmioIsActive(ser) {
		return nil, "", ErrCMIOBusy
	}
	binPath, err := ResolveCMIOHelperBinary(helperOverride)
	if err != nil {
		return nil, "", err
	}
	if maxSize <= 0 {
		maxSize = 720
	}
	args := []string{
		"--udid", ser,
		"--snapshot",
		"--max-size", strconv.Itoa(maxSize),
	}
	if name := strings.TrimSpace(deviceName); name != "" {
		args = append(args, "--name", name)
	}
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(runCtx, binPath, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, "", fmt.Errorf("ios cmio snapshot: %w (%s)", err, detail)
		}
		return nil, "", fmt.Errorf("ios cmio snapshot: %w", err)
	}
	raw := stdout.Bytes()
	if len(raw) < 4 || raw[0] != 0xff || raw[1] != 0xd8 {
		return nil, "", errors.New("ios cmio snapshot: helper returned invalid JPEG data")
	}
	return bytes.Clone(raw), "image/jpeg", nil
}

// CMIOStreamConfig configures a live macOS CoreMediaIO 60fps VideoToolbox H.264 stream subprocess.
type CMIOStreamConfig struct {
	Serial            string
	DeviceName        string
	HelperPath        string
	Quality           protocol.QualityConfig
	FirstFrameTimeout time.Duration
	OnFrame           func(rawFrame []byte, hdr protocol.FrameHeader, payload []byte) error
}

// CMIOStream manages one running `aerotest-ios-cmio` subprocess, caching the latest ScreenMeta / SPS+PPS / IDR
// for instant keyframe replay and forwarding dynamic quality / keyframe requests over stdin JSON.
type CMIOStream struct {
	serial  string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	onFrame func(rawFrame []byte, hdr protocol.FrameHeader, payload []byte) error

	stdinMu         sync.Mutex
	stdinClosed     bool
	mu              sync.RWMutex
	lastMeta        []byte
	lastConfig      []byte
	lastKeyframe    []byte
	lastAudioConfig []byte
	exitErr         error

	doneCh    chan struct{}
	closeOnce sync.Once
	stderrBuf *boundedTailBuffer
}

type boundedTailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newBoundedTailBuffer(max int) *boundedTailBuffer {
	if max <= 0 {
		max = 1024
	}
	return &boundedTailBuffer{max: max}
}

func (b *boundedTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.max:]...)
	}
	return len(p), nil
}

func (b *boundedTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.buf))
}

func normalizeCMIOQuality(q protocol.QualityConfig) (maxSize, bitrate, fps int) {
	maxSize = int(q.MaxSize)
	if maxSize <= 0 {
		maxSize = defaultCMIOMaxSize
	}
	if maxSize < 360 {
		maxSize = 360
	} else if maxSize > 2160 {
		maxSize = 2160
	}

	bitrate = int(q.BitRate)
	if bitrate <= 0 {
		switch {
		case maxSize <= 560:
			bitrate = 2_000_000
		case maxSize <= 760:
			bitrate = 3_500_000
		default:
			bitrate = defaultCMIOBitrate
		}
	}
	if bitrate < 500_000 {
		bitrate = 500_000
	} else if bitrate > 16_000_000 {
		bitrate = 16_000_000
	}

	fps = int(q.MaxFPS)
	if fps <= 0 {
		fps = defaultCMIOFPS
	}
	if fps < 10 {
		fps = 10
	} else if fps > 60 {
		fps = 60
	}
	return maxSize, bitrate, fps
}

// StartCMIOStream spawns `aerotest-ios-cmio` for `cfg.Serial` and waits up to FirstFrameTimeout
// for the first valid AeroTest binary frame before returning success. If the helper is unavailable,
// the device is not connected over USB CoreMediaIO, or no frame arrives in time, the process is
// cleaned up and an error is returned so the caller can fall back seamlessly.
func StartCMIOStream(ctx context.Context, cfg CMIOStreamConfig) (*CMIOStream, error) {
	serial := strings.TrimSpace(cfg.Serial)
	if serial == "" {
		return nil, errors.New("ios cmio stream: serial must not be empty")
	}
	if cfg.OnFrame == nil {
		return nil, errors.New("ios cmio stream: OnFrame must not be nil")
	}
	binPath, err := ResolveCMIOHelperBinary(cfg.HelperPath)
	if err != nil {
		return nil, err
	}

	maxSize, bitrate, fps := normalizeCMIOQuality(cfg.Quality)
	args := []string{
		"--udid", serial,
		"--max-size", strconv.Itoa(maxSize),
		"--bitrate", strconv.Itoa(bitrate),
		"--fps", strconv.Itoa(fps),
	}
	if name := strings.TrimSpace(cfg.DeviceName); name != "" {
		args = append(args, "--name", name)
	}

	cmd := exec.Command(binPath, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("ios cmio stream: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("ios cmio stream: stdout pipe: %w", err)
	}
	stderrBuf := newBoundedTailBuffer(1024)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("ios cmio stream: start %s: %w", binPath, err)
	}

	s := &CMIOStream{
		serial:    serial,
		cmd:       cmd,
		stdin:     stdin,
		onFrame:   cfg.OnFrame,
		doneCh:    make(chan struct{}),
		stderrBuf: stderrBuf,
	}
	cmioRegisterActive(serial)

	readyCh := make(chan struct{})
	var readyOnce sync.Once
	signalReady := func() {
		readyOnce.Do(func() { close(readyCh) })
	}

	go s.readLoop(stdout, signalReady)

	firstFrameTTL := cfg.FirstFrameTimeout
	if firstFrameTTL <= 0 {
		firstFrameTTL = defaultCMIOFirstFrameTTL
	}
	timer := time.NewTimer(firstFrameTTL)
	defer timer.Stop()

	select {
	case <-readyCh:
		return s, nil
	case <-s.doneCh:
		err := s.Err()
		if err == nil {
			err = errors.New("ios cmio stream exited before first frame")
		}
		return nil, err
	case <-timer.C:
		_ = s.Close()
		detail := s.stderrBuf.String()
		if detail != "" {
			return nil, fmt.Errorf("ios cmio stream timed out waiting for first frame (%s): %s", firstFrameTTL, detail)
		}
		return nil, fmt.Errorf("ios cmio stream timed out waiting for first frame (%s)", firstFrameTTL)
	case <-ctx.Done():
		_ = s.Close()
		return nil, ctx.Err()
	}
}

func (s *CMIOStream) readLoop(stdout io.Reader, signalReady func()) {
	defer cmioUnregisterActive(s.serial)
	defer close(s.doneCh)

	br := bufio.NewReaderSize(stdout, 256*1024)
	var readErr error
	for {
		raw, err := ReadNativeLengthPrefixedFrame(br)
		if err != nil {
			readErr = err
			break
		}
		hdr, payload, decErr := protocol.DecodeFrame(raw)
		if decErr != nil {
			continue
		}

		switch hdr.Type {
		case protocol.FrameScreenMeta:
			s.mu.Lock()
			s.lastMeta = bytes.Clone(raw)
			s.mu.Unlock()
		case protocol.FrameVideoConfig:
			s.mu.Lock()
			s.lastConfig = bytes.Clone(raw)
			s.mu.Unlock()
		case protocol.FrameVideoKeyframe:
			s.mu.Lock()
			s.lastKeyframe = bytes.Clone(raw)
			s.mu.Unlock()
		case protocol.FrameAudioConfig:
			s.mu.Lock()
			s.lastAudioConfig = bytes.Clone(raw)
			s.mu.Unlock()
		}

		if cbErr := s.onFrame(raw, hdr, payload); cbErr != nil {
			readErr = cbErr
			break
		}
		if hdr.Type == protocol.FrameVideoKeyframe || hdr.Type == protocol.FrameVideoConfig || hdr.Type == protocol.FrameScreenMeta {
			signalReady()
		}
	}

	s.closeStdin()
	waitErr := s.cmd.Wait()

	finalErr := readErr
	if finalErr == nil || errors.Is(finalErr, io.EOF) || errors.Is(finalErr, io.ErrUnexpectedEOF) {
		if waitErr != nil {
			finalErr = waitErr
		}
	}
	if detail := s.stderrBuf.String(); detail != "" {
		if finalErr != nil {
			finalErr = fmt.Errorf("ios cmio stream: %w (%s)", finalErr, detail)
		} else {
			finalErr = fmt.Errorf("ios cmio stream exited: %s", detail)
		}
	}
	s.mu.Lock()
	s.exitErr = finalErr
	s.mu.Unlock()
}

// Done is closed once the CMIO helper process exits and all stdout reading completes.
func (s *CMIOStream) Done() <-chan struct{} {
	return s.doneCh
}

// Err returns the terminal error of the CMIO stream after Done() is closed.
func (s *CMIOStream) Err() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.exitErr
}

// RequestKeyframe immediately replays cached ScreenMeta + SPS/PPS + IDR frames (if available)
// and asks the helper process to force a fresh VideoToolbox IDR frame.
func (s *CMIOStream) RequestKeyframe(sendFn func([]byte) error) error {
	if s == nil {
		return nil
	}
	if sendFn != nil {
		s.mu.RLock()
		meta := s.lastMeta
		cfg := s.lastConfig
		kf := s.lastKeyframe
		audioCfg := s.lastAudioConfig
		s.mu.RUnlock()

		for _, frame := range [][]byte{meta, cfg, kf, audioCfg} {
			if len(frame) == 0 {
				continue
			}
			if err := sendFn(frame); err != nil {
				return err
			}
		}
	}
	_ = s.sendCommand(map[string]any{"cmd": "keyframe"})
	return nil
}

// UpdateQuality dynamically updates resolution cap, bitrate, and FPS on the running CMIO helper.
func (s *CMIOStream) UpdateQuality(q protocol.QualityConfig) error {
	if s == nil {
		return nil
	}
	maxSize, bitrate, fps := normalizeCMIOQuality(q)
	return s.sendCommand(map[string]any{
		"cmd":     "quality",
		"maxSize": maxSize,
		"bitrate": bitrate,
		"fps":     fps,
	})
}

func (s *CMIOStream) sendCommand(obj map[string]any) error {
	payload, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	s.stdinMu.Lock()
	defer s.stdinMu.Unlock()
	if s.stdinClosed || s.stdin == nil {
		return io.ErrClosedPipe
	}
	_, err = s.stdin.Write(payload)
	return err
}

func (s *CMIOStream) closeStdin() {
	s.stdinMu.Lock()
	if !s.stdinClosed && s.stdin != nil {
		s.stdinClosed = true
		_ = s.stdin.Close()
	}
	s.stdinMu.Unlock()
}

// Close gracefully asks `aerotest-ios-cmio` to stop and kills it if it does not exit promptly.
func (s *CMIOStream) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		_ = s.sendCommand(map[string]any{"cmd": "stop"})
		s.closeStdin()

		select {
		case <-s.doneCh:
			return
		case <-time.After(350 * time.Millisecond):
		}
		if s.cmd != nil && s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		select {
		case <-s.doneCh:
		case <-time.After(1 * time.Second):
		}
	})
	return nil
}

// CMIOMirrorSessionConfig configures a zero-signing, zero-WDA 60fps macOS CoreMediaIO live mirror session.
type CMIOMirrorSessionConfig struct {
	SessionID      string
	Serial         string
	DeviceName     string
	HelperPath     string
	PhysicalWidth  uint16
	PhysicalHeight uint16
	Quality        protocol.QualityConfig
	Pipe           protocol.StreamPipe
	OnExit         func(err error)
}

// CMIOMirrorSession implements agentcore.ActiveSession using macOS USB CoreMediaIO hardware H.264 streaming
// without requiring WDA, Xcode signing, Developer Mode, or Apple ID.
type CMIOMirrorSession struct {
	id     string
	serial string
	pipe   protocol.StreamPipe
	cmio   *CMIOStream
	onExit func(err error)

	ctx             context.Context
	cancel          context.CancelFunc
	stoppedByCaller bool
	stopMu          sync.Mutex
	closeOnce       sync.Once
	pipeWriteMu     sync.Mutex
	wg              sync.WaitGroup
}

// StartCMIOMirrorSession starts a zero-WDA 60fps CoreMediaIO live mirror session and waits for the first frame
// before returning, ensuring callers get an immediate error if CoreMediaIO capture is unavailable.
func StartCMIOMirrorSession(ctx context.Context, cfg CMIOMirrorSessionConfig) (*CMIOMirrorSession, error) {
	if cfg.Pipe == nil {
		return nil, errors.New("ios cmio mirror: Pipe must not be nil")
	}
	sCtx, sCancel := context.WithCancel(context.Background())
	s := &CMIOMirrorSession{
		id:     strings.TrimSpace(cfg.SessionID),
		serial: strings.TrimSpace(cfg.Serial),
		pipe:   cfg.Pipe,
		onExit: cfg.OnExit,
		ctx:    sCtx,
		cancel: sCancel,
	}

	cmio, err := StartCMIOStream(ctx, CMIOStreamConfig{
		Serial:     cfg.Serial,
		DeviceName: cfg.DeviceName,
		HelperPath: cfg.HelperPath,
		Quality:    cfg.Quality,
		OnFrame: func(rawFrame []byte, _ protocol.FrameHeader, _ []byte) error {
			return s.sendFrame(s.ctx, rawFrame)
		},
	})
	if err != nil {
		sCancel()
		return nil, err
	}
	s.cmio = cmio

	s.wg.Add(2)
	go s.watchStream()
	go s.runControlLoop()
	return s, nil
}

func (s *CMIOMirrorSession) ID() string     { return s.id }
func (s *CMIOMirrorSession) Serial() string { return s.serial }

func (s *CMIOMirrorSession) UpdateQuality(_ context.Context, q protocol.QualityConfig) error {
	return s.cmio.UpdateQuality(q)
}

func (s *CMIOMirrorSession) RequestKeyframe(ctx context.Context) error {
	return s.cmio.RequestKeyframe(func(frame []byte) error {
		return s.sendFrame(ctx, frame)
	})
}

func (s *CMIOMirrorSession) Stop() error {
	s.stopMu.Lock()
	s.stoppedByCaller = true
	s.stopMu.Unlock()
	s.shutdown(nil)
	s.wg.Wait()
	return nil
}

func (s *CMIOMirrorSession) sendFrame(ctx context.Context, frame []byte) error {
	s.pipeWriteMu.Lock()
	defer s.pipeWriteMu.Unlock()
	return s.pipe.SendBinaryFrame(ctx, frame)
}

func (s *CMIOMirrorSession) shutdown(unexpectedErr error) {
	s.closeOnce.Do(func() {
		s.cancel()
		_ = s.cmio.Close()
		_ = s.pipe.Close()
		s.stopMu.Lock()
		byCaller := s.stoppedByCaller
		s.stopMu.Unlock()
		if !byCaller && s.onExit != nil {
			go s.onExit(unexpectedErr)
		}
	})
}

func (s *CMIOMirrorSession) watchStream() {
	defer s.wg.Done()
	select {
	case <-s.cmio.Done():
		s.shutdown(s.cmio.Err())
	case <-s.ctx.Done():
	}
}

func (s *CMIOMirrorSession) runControlLoop() {
	defer s.wg.Done()
	for {
		raw, err := s.pipe.RecvBinaryFrame(s.ctx)
		if err != nil {
			s.shutdown(err)
			return
		}
		hdr, payload, decErr := protocol.DecodeFrame(raw)
		if decErr != nil {
			continue
		}
		switch hdr.Type {
		case protocol.FramePing:
			_ = s.sendFrame(s.ctx, protocol.EncodePongFrame(hdr.TimestampUs))
		case protocol.FrameSetQuality:
			if q, qErr := protocol.DecodeSetQuality(hdr, payload); qErr == nil {
				_ = s.cmio.UpdateQuality(q)
			}
		}
	}
}

