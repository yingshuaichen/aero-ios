package ios

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

const (
	SimulatorBrandLabel         = "Apple (Simulator)"
	defaultSimctlTimeout        = 6 * time.Second
	defaultSimctlInstallTimeout = 90 * time.Second
	simStaticKeepalivePeriod    = 2 * time.Second
)

// SimctlDevice represents a single booted iOS Simulator parsed from `xcrun simctl list devices booted -j`.
type SimctlDevice struct {
	UDID        string
	Name        string
	State       string
	IsAvailable bool
	OSVersion   string
	RuntimeID   string
}

type simctlListJSON struct {
	Devices map[string][]struct {
		UDID        string `json:"udid"`
		Name        string `json:"name"`
		State       string `json:"state"`
		IsAvailable bool   `json:"isAvailable"`
	} `json:"devices"`
}

// IsSimulatorSnapshot returns true if a DeviceSnapshot represents an Xcode iOS Simulator.
func IsSimulatorSnapshot(snap protocol.DeviceSnapshot) bool {
	return strings.EqualFold(snap.Platform, protocol.PlatformIOS) &&
		strings.Contains(strings.ToLower(snap.Brand), "simulator")
}

// parseSimRuntimeOSVersion converts a runtime identifier like
// "com.apple.CoreSimulator.SimRuntime.iOS-18-2" into "18.2".
func parseSimRuntimeOSVersion(runtimeID string) string {
	idx := strings.LastIndex(runtimeID, "iOS-")
	if idx < 0 {
		return ""
	}
	raw := strings.TrimSpace(runtimeID[idx+len("iOS-"):])
	if raw == "" {
		return ""
	}
	return strings.ReplaceAll(raw, "-", ".")
}

// ParseSimctlDevicesJSON parses the output of `xcrun simctl list devices booted -j`
// and returns all available booted iOS simulators sorted by UDID.
func ParseSimctlDevicesJSON(raw []byte) ([]SimctlDevice, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var parsed simctlListJSON
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("parse simctl devices json: %w", err)
	}
	out := make([]SimctlDevice, 0)
	for runtimeID, devs := range parsed.Devices {
		// Only include iOS / iPadOS runtimes (skip watchOS / tvOS / visionOS)
		if !strings.Contains(runtimeID, ".iOS-") {
			continue
		}
		osVer := parseSimRuntimeOSVersion(runtimeID)
		for _, d := range devs {
			if !strings.EqualFold(strings.TrimSpace(d.State), "Booted") {
				continue
			}
			if !d.IsAvailable {
				continue
			}
			udid := strings.TrimSpace(d.UDID)
			if udid == "" {
				continue
			}
			out = append(out, SimctlDevice{
				UDID:        udid,
				Name:        strings.TrimSpace(d.Name),
				State:       d.State,
				IsAvailable: d.IsAvailable,
				OSVersion:   osVer,
				RuntimeID:   runtimeID,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UDID < out[j].UDID
	})
	return out, nil
}

// DiscoverBootedSimulators queries macOS `xcrun simctl list devices booted -j` and returns
// DeviceSnapshots for every currently booted iOS Simulator. Non-macOS hosts return nil, nil.
func DiscoverBootedSimulators(ctx context.Context) ([]protocol.DeviceSnapshot, error) {
	if runtime.GOOS != "darwin" {
		return nil, nil
	}
	xcrunBin, err := ResolveBinary("xcrun")
	if err != nil {
		return nil, nil
	}
	tCtx, cancel := context.WithTimeout(ctx, defaultSimctlTimeout)
	defer cancel()

	cmd := exec.CommandContext(tCtx, xcrunBin, "simctl", "list", "devices", "booted", "-j")
	raw, runErr := cmd.Output()
	if runErr != nil {
		return nil, fmt.Errorf("xcrun simctl list devices booted: %w", runErr)
	}
	sims, err := ParseSimctlDevicesJSON(raw)
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	snaps := make([]protocol.DeviceSnapshot, 0, len(sims))
	for _, s := range sims {
		spec := LookupIOSModel("", s.Name)
		modelName := s.Name
		if modelName == "" {
			modelName = spec.Name
		}
		snaps = append(snaps, protocol.DeviceSnapshot{
			Serial:         s.UDID,
			WorkspaceID:    protocol.DefaultWorkspaceID,
			Platform:       protocol.PlatformIOS,
			ConnectionType: protocol.ConnectionUSB,
			Brand:          SimulatorBrandLabel,
			Model:          modelName,
			OSVersion:      s.OSVersion,
			AndroidVersion: s.OSVersion,
			SDKInt:         parseMajorVersion(s.OSVersion),
			ABI:            runtime.GOARCH,
			Width:          spec.Width,
			Height:         spec.Height,
			Battery:        100,
			State:          protocol.DeviceStateIdle,
			LastOnlineAt:   now,
		})
	}
	return snaps, nil
}

// SimulatorScreenshot captures a single PNG or JPEG screenshot from a booted iOS Simulator.
func SimulatorScreenshot(ctx context.Context, udid string, format string) ([]byte, error) {
	if runtime.GOOS != "darwin" {
		return nil, errors.New("iOS Simulator is only supported on macOS")
	}
	xcrunBin, err := ResolveBinary("xcrun")
	if err != nil {
		return nil, fmt.Errorf("xcrun not found: %w", err)
	}
	imgType := "jpeg"
	if strings.EqualFold(format, "png") {
		imgType = "png"
	}
	tCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(tCtx, xcrunBin, "simctl", "io", strings.TrimSpace(udid), "screenshot", "--type="+imgType, "-")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if runErr := cmd.Run(); runErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = runErr.Error()
		}
		return nil, fmt.Errorf("simctl screenshot %s: %s", udid, msg)
	}
	if stdout.Len() == 0 {
		return nil, fmt.Errorf("simctl screenshot %s returned empty image", udid)
	}
	return stdout.Bytes(), nil
}

// SimulatorListApps lists installed apps on a booted iOS Simulator using `simctl listapps` + `plutil`.
func SimulatorListApps(ctx context.Context, udid string, includeSystem bool) ([]protocol.AppPackageInfo, error) {
	if runtime.GOOS != "darwin" {
		return nil, errors.New("iOS Simulator is only supported on macOS")
	}
	xcrunBin, err := ResolveBinary("xcrun")
	if err != nil {
		return nil, fmt.Errorf("xcrun not found: %w", err)
	}
	tCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	listCmd := exec.CommandContext(tCtx, xcrunBin, "simctl", "listapps", strings.TrimSpace(udid))
	plistRaw, runErr := listCmd.Output()
	if runErr != nil {
		return nil, fmt.Errorf("simctl listapps %s: %w", udid, runErr)
	}

	plutilCmd := exec.CommandContext(tCtx, "plutil", "-convert", "json", "-o", "-", "-")
	plutilCmd.Stdin = bytes.NewReader(plistRaw)
	jsonRaw, pErr := plutilCmd.Output()
	if pErr != nil {
		return nil, fmt.Errorf("plutil convert simctl listapps: %w", pErr)
	}

	var appMap map[string]struct {
		ApplicationType string `json:"ApplicationType"`
		BundleID        string `json:"CFBundleIdentifier"`
		DisplayName     string `json:"CFBundleDisplayName"`
		BundleName      string `json:"CFBundleName"`
		ShortVersion    string `json:"CFBundleShortVersionString"`
		BundleVersion   string `json:"CFBundleVersion"`
	}
	if uErr := json.Unmarshal(jsonRaw, &appMap); uErr != nil {
		return nil, fmt.Errorf("decode simctl listapps json: %w", uErr)
	}

	apps := make([]protocol.AppPackageInfo, 0, len(appMap))
	for key, entry := range appMap {
		isSystem := strings.EqualFold(entry.ApplicationType, "System")
		if isSystem && !includeSystem {
			continue
		}
		bundleID := strings.TrimSpace(entry.BundleID)
		if bundleID == "" {
			bundleID = strings.TrimSpace(key)
		}
		name := strings.TrimSpace(entry.DisplayName)
		if name == "" {
			name = strings.TrimSpace(entry.BundleName)
		}
		if name == "" {
			name = bundleID
		}
		ver := strings.TrimSpace(entry.ShortVersion)
		if ver == "" {
			ver = strings.TrimSpace(entry.BundleVersion)
		}
		apps = append(apps, protocol.AppPackageInfo{
			PackageName: bundleID,
			AppName:     name,
			VersionName: ver,
			IsSystem:    isSystem,
		})
	}
	sort.Slice(apps, func(i, j int) bool {
		if apps[i].IsSystem != apps[j].IsSystem {
			return !apps[i].IsSystem
		}
		return strings.ToLower(apps[i].AppName) < strings.ToLower(apps[j].AppName)
	})
	return apps, nil
}

// SimulatorLaunchApp launches an installed app by bundle identifier on a booted iOS Simulator.
func SimulatorLaunchApp(ctx context.Context, udid, bundleID string) error {
	return runSimctl(ctx, 15*time.Second, "launch", strings.TrimSpace(udid), strings.TrimSpace(bundleID))
}

// SimulatorTerminateApp force-stops an app by bundle identifier on a booted iOS Simulator.
func SimulatorTerminateApp(ctx context.Context, udid, bundleID string) error {
	return runSimctl(ctx, 10*time.Second, "terminate", strings.TrimSpace(udid), strings.TrimSpace(bundleID))
}

// SimulatorUninstallApp uninstalls an app by bundle identifier on a booted iOS Simulator.
func SimulatorUninstallApp(ctx context.Context, udid, bundleID string) error {
	return runSimctl(ctx, 20*time.Second, "uninstall", strings.TrimSpace(udid), strings.TrimSpace(bundleID))
}

// SimulatorSetClipboard copies UTF-8 text into the booted iOS Simulator's pasteboard.
func SimulatorSetClipboard(ctx context.Context, udid, text string) error {
	if runtime.GOOS != "darwin" {
		return errors.New("iOS Simulator is only supported on macOS")
	}
	xcrunBin, err := ResolveBinary("xcrun")
	if err != nil {
		return fmt.Errorf("xcrun not found: %w", err)
	}
	tCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(tCtx, xcrunBin, "simctl", "pbcopy", strings.TrimSpace(udid))
	cmd.Stdin = strings.NewReader(text)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		return fmt.Errorf("simctl pbcopy: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// SimulatorInstallApp installs a `.app` bundle (or extracts `Payload/*.app` from `.ipa`/`.zip`) onto a booted Simulator.
func SimulatorInstallApp(ctx context.Context, udid, localPath string) error {
	cleanPath := strings.TrimSpace(localPath)
	if cleanPath == "" {
		return errors.New("simulator app install path must not be empty")
	}
	info, err := os.Stat(cleanPath)
	if err != nil {
		return fmt.Errorf("stat simulator app %q: %w", cleanPath, err)
	}
	if info.IsDir() {
		return runSimctl(ctx, defaultSimctlInstallTimeout, "install", strings.TrimSpace(udid), cleanPath)
	}

	// Extract .ipa / .zip archive to locate the inner .app bundle
	tmpDir, err := os.MkdirTemp("", "aerotest-sim-install-*")
	if err != nil {
		return fmt.Errorf("create temp dir for simulator app: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	appBundlePath, err := extractAppBundleFromArchive(cleanPath, tmpDir)
	if err != nil {
		return err
	}
	return runSimctl(ctx, defaultSimctlInstallTimeout, "install", strings.TrimSpace(udid), appBundlePath)
}

func extractAppBundleFromArchive(archivePath, destDir string) (string, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return "", fmt.Errorf("open archive %q: %w", archivePath, err)
	}
	defer zr.Close()

	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return "", err
	}
	var foundAppDir string
	for _, f := range zr.File {
		rel := filepath.Clean(f.Name)
		if strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			continue
		}
		target := filepath.Join(absDest, rel)
		if !strings.HasPrefix(target, absDest+string(os.PathSeparator)) && target != absDest {
			continue
		}
		if f.FileInfo().IsDir() {
			_ = os.MkdirAll(target, 0o755)
		} else {
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			rc, oErr := f.Open()
			if oErr != nil {
				return "", oErr
			}
			outF, cErr := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, f.Mode())
			if cErr != nil {
				_ = rc.Close()
				return "", cErr
			}
			_, copyErr := io.Copy(outF, rc)
			_ = outF.Close()
			_ = rc.Close()
			if copyErr != nil {
				return "", copyErr
			}
		}
		// Detect first *.app directory
		if foundAppDir == "" {
			parts := strings.Split(filepath.ToSlash(rel), "/")
			for idx, p := range parts {
				if strings.HasSuffix(strings.ToLower(p), ".app") {
					foundAppDir = filepath.Join(absDest, filepath.FromSlash(strings.Join(parts[:idx+1], "/")))
					break
				}
			}
		}
	}
	if foundAppDir == "" {
		return "", errors.New("no .app bundle found inside uploaded archive (note: iOS Simulator requires a simulator-built .app/.ipa)")
	}
	return foundAppDir, nil
}

func runSimctl(ctx context.Context, timeout time.Duration, args ...string) error {
	if runtime.GOOS != "darwin" {
		return errors.New("iOS Simulator is only supported on macOS")
	}
	xcrunBin, err := ResolveBinary("xcrun")
	if err != nil {
		return fmt.Errorf("xcrun not found: %w", err)
	}
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := append([]string{"simctl"}, args...)
	cmd := exec.CommandContext(tCtx, xcrunBin, fullArgs...)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = runErr.Error()
		}
		return fmt.Errorf("simctl %s: %s", strings.Join(args, " "), msg)
	}
	return nil
}

// SimulatorSessionConfig configures a live remote session for a booted Xcode iOS Simulator.
type SimulatorSessionConfig struct {
	SessionID      string
	Serial         string
	PhysicalWidth  uint16
	PhysicalHeight uint16
	Quality        protocol.QualityConfig
	Pipe           protocol.StreamPipe
	OnExit         func(err error)
}

// SimulatorSession streams live JPEG frames via `xcrun simctl io screenshot` and dispatches
// touch/swipe/key/text controls (via `idb` if installed, plus `simctl pbcopy` and Simulator shortcuts).
type SimulatorSession struct {
	id      string
	serial  string
	pipe    protocol.StreamPipe
	onExit  func(err error)
	idbPath string

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	physWidth  uint16
	physHeight uint16

	pipeWriteMu       sync.Mutex
	mu                sync.Mutex
	quality           protocol.QualityConfig
	lastMeta          protocol.ScreenMeta
	lastJPEGBytes     []byte
	lastJPEGHash      uint64
	lastJPEGLen       int
	lastJPEGEmittedAt time.Time
	activeTouchDown   bool
	touchDownX        float64
	touchDownY        float64
	touchLastX        float64
	touchLastY        float64
	touchDownAt       time.Time
	stopped           bool
}

// StartSimulatorSession starts a live remote session for a booted Xcode iOS Simulator.
func StartSimulatorSession(parentCtx context.Context, cfg SimulatorSessionConfig) (*SimulatorSession, error) {
	if strings.TrimSpace(cfg.Serial) == "" {
		return nil, errors.New("ios simulator session: empty serial")
	}
	if cfg.Pipe == nil {
		return nil, errors.New("ios simulator session: nil stream pipe")
	}
	physW := cfg.PhysicalWidth
	physH := cfg.PhysicalHeight
	if physW == 0 {
		physW = 1179
	}
	if physH == 0 {
		physH = 2556
	}
	idbPath, _ := ResolveBinary("idb")

	ctx, cancel := context.WithCancel(parentCtx)
	s := &SimulatorSession{
		id:         cfg.SessionID,
		serial:     strings.TrimSpace(cfg.Serial),
		pipe:       cfg.Pipe,
		onExit:     cfg.OnExit,
		idbPath:    idbPath,
		ctx:        ctx,
		cancel:     cancel,
		physWidth:  physW,
		physHeight: physH,
		quality:    cfg.Quality,
	}

	s.wg.Add(2)
	go s.runVideoLoop()
	go s.runControlLoop()
	return s, nil
}

func (s *SimulatorSession) ID() string     { return s.id }
func (s *SimulatorSession) Serial() string { return s.serial }

func (s *SimulatorSession) UpdateQuality(_ context.Context, q protocol.QualityConfig) error {
	s.mu.Lock()
	s.quality = q
	s.mu.Unlock()
	return nil
}

func (s *SimulatorSession) sendPipeFrame(ctx context.Context, frame []byte) error {
	s.pipeWriteMu.Lock()
	defer s.pipeWriteMu.Unlock()
	return s.pipe.SendBinaryFrame(ctx, frame)
}

func (s *SimulatorSession) RequestKeyframe(ctx context.Context) error {
	s.mu.Lock()
	meta := s.lastMeta
	jpegBytes := bytes.Clone(s.lastJPEGBytes)
	s.mu.Unlock()

	if len(jpegBytes) == 0 {
		return nil
	}
	nowUs := uint64(time.Now().UnixMicro())
	if meta.CodedWidth > 0 && meta.CodedHeight > 0 {
		if err := s.sendPipeFrame(ctx, protocol.EncodeScreenMetaFrame(nowUs, meta)); err != nil {
			return err
		}
	}
	return s.sendPipeFrame(ctx, protocol.EncodeJPEGFrame(nowUs, jpegBytes))
}

func (s *SimulatorSession) Stop() error {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.stopped = true
	s.mu.Unlock()

	s.cancel()
	s.wg.Wait()
	return nil
}

func (s *SimulatorSession) runVideoLoop() {
	defer s.wg.Done()
	defer func() {
		if s.onExit != nil {
			s.onExit(nil)
		}
	}()

	for {
		if s.ctx.Err() != nil {
			return
		}
		frameStart := time.Now()
		jpegBytes, err := SimulatorScreenshot(s.ctx, s.serial, "jpeg")
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(450 * time.Millisecond):
				continue
			}
		}
		if emitErr := s.emitJPEGFrame(jpegBytes); emitErr != nil {
			return
		}

		// Target ~12 fps for responsive low-CPU Simulator streaming
		elapsed := time.Since(frameStart)
		wait := 80*time.Millisecond - elapsed
		if wait < 25*time.Millisecond {
			wait = 25 * time.Millisecond
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (s *SimulatorSession) emitJPEGFrame(jpegBytes []byte) error {
	codedW := s.physWidth
	codedH := s.physHeight
	if w, h, ok := parseJPEGDimensions(jpegBytes); ok {
		codedW = w
		codedH = h
	} else if cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpegBytes)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		codedW = uint16(cfg.Width)
		codedH = uint16(cfg.Height)
	}

	rot := uint16(0)
	if codedW > codedH && s.physHeight > s.physWidth {
		rot = 90
	}
	meta := protocol.ScreenMeta{
		Rotation:       rot,
		CodedWidth:     codedW,
		CodedHeight:    codedH,
		PhysicalWidth:  codedW,
		PhysicalHeight: codedH,
	}

	frameHash := hashJPEGBytes(jpegBytes)
	now := time.Now()

	s.mu.Lock()
	metaChanged := s.lastMeta != meta
	if !metaChanged &&
		len(s.lastJPEGBytes) > 0 &&
		s.lastJPEGLen == len(jpegBytes) &&
		s.lastJPEGHash == frameHash &&
		now.Sub(s.lastJPEGEmittedAt) < simStaticKeepalivePeriod {
		s.mu.Unlock()
		return nil
	}
	s.lastMeta = meta
	s.lastJPEGBytes = bytes.Clone(jpegBytes)
	s.lastJPEGHash = frameHash
	s.lastJPEGLen = len(jpegBytes)
	s.lastJPEGEmittedAt = now
	s.mu.Unlock()

	nowUs := uint64(now.UnixMicro())
	if metaChanged {
		if err := s.sendPipeFrame(s.ctx, protocol.EncodeScreenMetaFrame(nowUs, meta)); err != nil {
			return err
		}
	}
	return s.sendPipeFrame(s.ctx, protocol.EncodeJPEGFrame(nowUs, jpegBytes))
}

func (s *SimulatorSession) runControlLoop() {
	defer s.wg.Done()
	for {
		raw, err := s.pipe.RecvBinaryFrame(s.ctx)
		if err != nil {
			return
		}
		header, payload, err := protocol.DecodeFrame(raw)
		if err != nil {
			continue
		}
		switch header.Type {
		case protocol.FramePing:
			_ = s.sendPipeFrame(s.ctx, protocol.EncodePongFrame(header.TimestampUs))
		case protocol.FrameTouchEvent:
			ev, err := protocol.DecodeTouchEvent(header, payload)
			if err == nil {
				s.handleTouchEvent(ev)
			}
		case protocol.FrameKeyEvent:
			ev, err := protocol.DecodeKeyEvent(header, payload)
			if err == nil && ev.Action == protocol.KeyActionDown {
				s.handleKeyEvent(ev)
			}
		case protocol.FrameTextInject:
			text, err := protocol.DecodeTextInject(header, payload)
			if err == nil && text != "" {
				s.handleTextInput(text)
			}
		case protocol.FrameSetClipboard:
			_, text, err := protocol.DecodeSetClipboard(header, payload)
			if err == nil && text != "" {
				_ = SimulatorSetClipboard(s.ctx, s.serial, text)
			}
		}
	}
}

func (s *SimulatorSession) logicalPointSize() (float64, float64) {
	s.mu.Lock()
	w := float64(s.lastMeta.CodedWidth)
	h := float64(s.lastMeta.CodedHeight)
	s.mu.Unlock()
	if w <= 0 {
		w = float64(s.physWidth)
	}
	if h <= 0 {
		h = float64(s.physHeight)
	}
	// Retina iOS Simulators report 2x or 3x physical pixels; idb expects logical points.
	scale := 3.0
	if w <= 828 || (w > 1400 && h > 1400) {
		scale = 2.0
	}
	return w / scale, h / scale
}

func (s *SimulatorSession) handleTouchEvent(ev protocol.TouchEvent) {
	ptW, ptH := s.logicalPointSize()
	var x, y float64
	if ev.ScreenWidth > 0 && ev.ScreenHeight > 0 {
		x = float64(ev.X) / float64(ev.ScreenWidth) * ptW
		y = float64(ev.Y) / float64(ev.ScreenHeight) * ptH
	} else {
		x = float64(ev.X) * ptW / 65535.0
		y = float64(ev.Y) * ptH / 65535.0
	}

	switch ev.Action {
	case protocol.TouchActionDown:
		s.mu.Lock()
		s.activeTouchDown = true
		s.touchDownX = x
		s.touchDownY = y
		s.touchLastX = x
		s.touchLastY = y
		s.touchDownAt = time.Now()
		s.mu.Unlock()
	case protocol.TouchActionMove:
		s.mu.Lock()
		if s.activeTouchDown {
			s.touchLastX = x
			s.touchLastY = y
		}
		s.mu.Unlock()
	case protocol.TouchActionUp:
		s.mu.Lock()
		if !s.activeTouchDown {
			s.mu.Unlock()
			return
		}
		startX, startY := s.touchDownX, s.touchDownY
		endX, endY := x, y
		dur := time.Since(s.touchDownAt)
		s.activeTouchDown = false
		s.mu.Unlock()

		dx := endX - startX
		dy := endY - startY
		distSq := dx*dx + dy*dy
		if s.idbPath == "" {
			return
		}
		go func() {
			tCtx, cancel := context.WithTimeout(s.ctx, 4*time.Second)
			defer cancel()
			if distSq >= 144 {
				sec := dur.Seconds()
				if sec < 0.12 {
					sec = 0.2
				}
				_ = exec.CommandContext(
					tCtx,
					s.idbPath, "ui", "swipe",
					"--udid", s.serial,
					"--duration", strconv.FormatFloat(sec, 'f', 2, 64),
					strconv.Itoa(int(startX)), strconv.Itoa(int(startY)),
					strconv.Itoa(int(endX)), strconv.Itoa(int(endY)),
				).Run()
			} else {
				_ = exec.CommandContext(
					tCtx,
					s.idbPath, "ui", "tap",
					"--udid", s.serial,
					strconv.Itoa(int(endX)), strconv.Itoa(int(endY)),
				).Run()
			}
		}()
	}
}

func (s *SimulatorSession) handleKeyEvent(ev protocol.KeyEvent) {
	if s.idbPath != "" {
		var btn string
		switch ev.KeyCode {
		case 3: // AndroidKeyCode.Home
			btn = "HOME"
		case 26: // AndroidKeyCode.Power
			btn = "LOCK"
		}
		if btn != "" {
			go func() {
				tCtx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
				defer cancel()
				_ = exec.CommandContext(tCtx, s.idbPath, "ui", "button", "--udid", s.serial, btn).Run()
			}()
			return
		}
	}
}

func (s *SimulatorSession) handleTextInput(text string) {
	_ = SimulatorSetClipboard(s.ctx, s.serial, text)
	if s.idbPath != "" {
		go func() {
			tCtx, cancel := context.WithTimeout(s.ctx, 4*time.Second)
			defer cancel()
			_ = exec.CommandContext(tCtx, s.idbPath, "ui", "text", "--udid", s.serial, text).Run()
		}()
	}
}
