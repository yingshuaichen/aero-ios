package ios

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

// TestCMIOHelperProcess acts as a deterministic fake `aerotest-ios-cmio` subprocess when invoked
// with AEROTEST_CMIO_TEST_HELPER=1.
func TestCMIOHelperProcess(t *testing.T) {
	if os.Getenv("AEROTEST_CMIO_TEST_HELPER") != "1" {
		return
	}

	args := os.Args
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+1 >= len(args) {
		os.Exit(2)
	}
	cliArgs := args[sep+1:]

	mode := os.Getenv("AEROTEST_CMIO_TEST_MODE")
	cmdLogPath := os.Getenv("AEROTEST_CMIO_TEST_CMDLOG")

	for _, a := range cliArgs {
		if a == "--list" {
			_, _ = fmt.Fprintln(os.Stdout, `[{"udid":"TEST-IOS-UDID-001","name":"iPhone 6s","modelID":"iOS Device","manufacturer":"Apple Inc."}]`)
			os.Exit(0)
		}
		if a == "--snapshot" {
			if mode == "fail" {
				_, _ = fmt.Fprintln(os.Stderr, "[aerotest-ios-cmio] snapshot failed")
				os.Exit(6)
			}
			img := image.NewRGBA(image.Rect(0, 0, 32, 64))
			_ = jpeg.Encode(os.Stdout, img, &jpeg.Options{Quality: 70})
			os.Exit(0)
		}
	}

	if mode == "fail" {
		_, _ = fmt.Fprintln(os.Stderr, "[aerotest-ios-cmio] device not found in CoreMediaIO")
		os.Exit(3)
	}

	meta := protocol.ScreenMeta{
		Rotation:       0,
		CodedWidth:     752,
		CodedHeight:    1328,
		PhysicalWidth:  750,
		PhysicalHeight: 1334,
	}
	if mode == "landscape" {
		meta = protocol.ScreenMeta{
			Rotation:       90,
			CodedWidth:     1328,
			CodedHeight:    752,
			PhysicalWidth:  1334,
			PhysicalHeight: 750,
		}
	}
	spsPps := []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1f, 0x00, 0x00, 0x00, 0x01, 0x68, 0xce, 0x38, 0x80}
	idr := []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x88, 0x84, 0x21}
	pframe := []byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x9a, 0x01, 0x02}

	writeFrame := func(raw []byte) {
		if err := WriteNativeLengthPrefixedFrame(os.Stdout, raw); err != nil {
			os.Exit(0)
		}
	}

	writeFrame(protocol.EncodeScreenMetaFrame(1000, meta))
	writeFrame(protocol.EncodeVideoFrame(protocol.FrameVideoConfig, 0, 1001, spsPps))
	writeFrame(protocol.EncodeVideoFrame(protocol.FrameVideoKeyframe, 1, 1002, idr))
	writeFrame(protocol.EncodeVideoFrame(protocol.FrameVideoPFrame, 0, 1018, pframe))
	writeFrame(protocol.EncodeAudioConfigFrame(1019, protocol.AudioConfig{
		SampleRate: 48000,
		Channels:   2,
		Codec:      protocol.AudioCodecPCMS16LE,
	}))
	writeFrame(protocol.EncodeAudioPacketFrame(1020, make([]byte, 32)))

	if mode == "exit-after-burst" {
		os.Exit(0)
	}

	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if cmdLogPath != "" {
			f, err := os.OpenFile(cmdLogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err == nil {
				_, _ = f.WriteString(line + "\n")
				_ = f.Close()
			}
		}
		var obj map[string]any
		if json.Unmarshal([]byte(line), &obj) == nil {
			switch obj["cmd"] {
			case "keyframe":
				writeFrame(protocol.EncodeVideoFrame(protocol.FrameVideoKeyframe, 1, 2002, idr))
			case "stop":
				os.Exit(0)
			}
		}
	}
	os.Exit(0)
}

func makeFakeCMIOHelperWrapper(t *testing.T, mode, cmdLogPath string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper helper test runs on POSIX")
	}
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "fake-aerotest-ios-cmio")
	script := fmt.Sprintf("#!/bin/sh\nexport AEROTEST_CMIO_TEST_HELPER=1\nexport AEROTEST_CMIO_TEST_MODE=%q\nexport AEROTEST_CMIO_TEST_CMDLOG=%q\nexec %q -test.run=^TestCMIOHelperProcess$ -- \"$@\"\n",
		mode, cmdLogPath, os.Args[0])
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake helper: %v", err)
	}
	return scriptPath
}

func makeTinyTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 20, G: 120, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 70}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestResolveCMIOHelperBinary(t *testing.T) {
	fake := makeFakeCMIOHelperWrapper(t, "stream", "")

	t.Setenv("AEROTEST_DISABLE_CMIO", "")
	t.Setenv("AEROTEST_IOS_CMIO_BIN", "")

	got, err := ResolveCMIOHelperBinary(fake)
	if err != nil || got != fake {
		t.Fatalf("ResolveCMIOHelperBinary(override) = (%q, %v), want (%q, nil)", got, err, fake)
	}

	t.Setenv("AEROTEST_IOS_CMIO_BIN", fake)
	got, err = ResolveCMIOHelperBinary("")
	if err != nil || got != fake {
		t.Fatalf("ResolveCMIOHelperBinary(env) = (%q, %v), want (%q, nil)", got, err, fake)
	}

	t.Setenv("AEROTEST_DISABLE_CMIO", "1")
	if _, err := ResolveCMIOHelperBinary(fake); !errors.Is(err, ErrCMIOUnavailable) {
		t.Fatalf("expected ErrCMIOUnavailable when disabled, got %v", err)
	}
}

func TestListCMIODevicesAndStreamLifecycle(t *testing.T) {
	t.Setenv("AEROTEST_DISABLE_CMIO", "")
	cmdLog := filepath.Join(t.TempDir(), "cmds.log")
	fake := makeFakeCMIOHelperWrapper(t, "stream", cmdLog)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	devs, err := ListCMIODevices(ctx, fake)
	if err != nil {
		t.Fatalf("ListCMIODevices: %v", err)
	}
	if len(devs) != 1 || devs[0].UDID != "TEST-IOS-UDID-001" {
		t.Fatalf("unexpected devices: %+v", devs)
	}

	var (
		mu         sync.Mutex
		frameTypes []protocol.FrameType
	)
	stream, err := StartCMIOStream(ctx, CMIOStreamConfig{
		Serial:     "TEST-IOS-UDID-001",
		HelperPath: fake,
		Quality:    protocol.QualityConfig{MaxSize: 1088, BitRate: 4_000_000, MaxFPS: 60},
		OnFrame: func(_ []byte, hdr protocol.FrameHeader, _ []byte) error {
			mu.Lock()
			frameTypes = append(frameTypes, hdr.Type)
			mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("StartCMIOStream: %v", err)
	}
	defer stream.Close()

	// Wait for initial burst (meta, config, keyframe, pframe, audio config, audio packet)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(frameTypes)
		mu.Unlock()
		if n >= 6 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	gotTypes := append([]protocol.FrameType(nil), frameTypes...)
	mu.Unlock()
	if len(gotTypes) < 6 ||
		gotTypes[0] != protocol.FrameScreenMeta ||
		gotTypes[1] != protocol.FrameVideoConfig ||
		gotTypes[2] != protocol.FrameVideoKeyframe ||
		gotTypes[3] != protocol.FrameVideoPFrame ||
		gotTypes[4] != protocol.FrameAudioConfig ||
		gotTypes[5] != protocol.FrameAudioPacket {
		t.Fatalf("unexpected initial frame sequence: %v", gotTypes)
	}

	// CaptureCMIOSnapshot must report ErrCMIOBusy while a live stream is active for the same serial.
	if _, _, snapErr := CaptureCMIOSnapshot(ctx, "TEST-IOS-UDID-001", "iPhone 6s", fake, 720); !errors.Is(snapErr, ErrCMIOBusy) {
		t.Fatalf("expected ErrCMIOBusy while stream active, got %v", snapErr)
	}

	// RequestKeyframe must replay cached Meta -> Config -> Keyframe -> AudioConfig AND send JSON keyframe command.
	var replayed []protocol.FrameType
	if err := stream.RequestKeyframe(func(raw []byte) error {
		hdr, _, decErr := protocol.DecodeFrame(raw)
		if decErr != nil {
			return decErr
		}
		replayed = append(replayed, hdr.Type)
		return nil
	}); err != nil {
		t.Fatalf("RequestKeyframe: %v", err)
	}
	if len(replayed) != 4 ||
		replayed[0] != protocol.FrameScreenMeta ||
		replayed[1] != protocol.FrameVideoConfig ||
		replayed[2] != protocol.FrameVideoKeyframe ||
		replayed[3] != protocol.FrameAudioConfig {
		t.Fatalf("unexpected keyframe replay sequence: %v", replayed)
	}

	if err := stream.UpdateQuality(protocol.QualityConfig{MaxSize: 720, BitRate: 2_500_000, MaxFPS: 30}); err != nil {
		t.Fatalf("UpdateQuality: %v", err)
	}

	// Wait for both commands to be persisted by helper
	deadline = time.Now().Add(2 * time.Second)
	var cmdLogText string
	for time.Now().Before(deadline) {
		raw, _ := os.ReadFile(cmdLog)
		cmdLogText = string(raw)
		if strings.Contains(cmdLogText, `"cmd":"keyframe"`) && strings.Contains(cmdLogText, `"cmd":"quality"`) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(cmdLogText, `"cmd":"keyframe"`) || !strings.Contains(cmdLogText, `"maxSize":720`) {
		t.Fatalf("expected keyframe & quality commands in helper stdin log, got:\n%s", cmdLogText)
	}

	if err := stream.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-stream.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("CMIOStream.Done() not closed after Close()")
	}
}

type staticScreenStub struct {
	jpeg []byte
}

func (s *staticScreenStub) Name() string { return "stub-jpeg" }
func (s *staticScreenStub) CaptureScreenshot(context.Context) ([]byte, string, error) {
	return s.jpeg, "image/jpeg", nil
}

type noopTouchStub struct{}

func (noopTouchStub) Name() string                                                         { return "noop-touch" }
func (noopTouchStub) Tap(context.Context, float64, float64) error                          { return nil }
func (noopTouchStub) DoubleTap(context.Context, float64, float64) error                    { return nil }
func (noopTouchStub) LongPress(context.Context, float64, float64, time.Duration) error     { return nil }
func (noopTouchStub) Drag(context.Context, float64, float64, float64, float64, time.Duration) error {
	return nil
}
func (noopTouchStub) InputText(context.Context, string) error                             { return nil }
func (noopTouchStub) ClearText(context.Context) error                                     { return nil }
func (noopTouchStub) PressKey(context.Context, uint32) error                              { return nil }
func (noopTouchStub) HandleLiveBinaryFrame(context.Context, protocol.FrameType, uint16, []byte) error {
	return nil
}

func TestCompositeSessionCMIOPriorityAndFallback(t *testing.T) {
	t.Setenv("AEROTEST_DISABLE_CMIO", "")
	fakeBurst := makeFakeCMIOHelperWrapper(t, "exit-after-burst", "")
	jpegBytes := makeTinyTestJPEG(t, 64, 128)

	agentPipe, viewerPipe := newTestPipePair()
	defer viewerPipe.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := StartCompositeSession(ctx, CompositeSessionConfig{
		SessionID:      "comp-cmio-1",
		Serial:         "TEST-IOS-UDID-001",
		EngineName:     protocol.IOSControlEngineHIDHybrid,
		PhysicalWidth:  750,
		PhysicalHeight: 1334,
		Quality:        protocol.QualityConfig{MaxSize: 1088, BitRate: 4_000_000, MaxFPS: 60},
		Screen:         &staticScreenStub{jpeg: jpegBytes},
		Touch:          noopTouchStub{},
		Pipe:           agentPipe,
		EnableCMIO:     true,
		CMIOHelperPath: fakeBurst,
	})
	if err != nil {
		t.Fatalf("StartCompositeSession: %v", err)
	}
	defer sess.Stop()

	var gotConfig, gotKeyframe, gotFallbackJPEG bool
	for i := 0; i < 12; i++ {
		raw, rErr := viewerPipe.RecvBinaryFrame(ctx)
		if rErr != nil {
			t.Fatalf("RecvBinaryFrame #%d: %v", i, rErr)
		}
		hdr, _, decErr := protocol.DecodeFrame(raw)
		if decErr != nil {
			t.Fatalf("DecodeFrame: %v", decErr)
		}
		switch hdr.Type {
		case protocol.FrameVideoConfig:
			gotConfig = true
		case protocol.FrameVideoKeyframe:
			gotKeyframe = true
		case protocol.FrameVideoJPEG:
			gotFallbackJPEG = true
		}
		if gotConfig && gotKeyframe && gotFallbackJPEG {
			break
		}
	}
	if !gotConfig || !gotKeyframe {
		t.Fatalf("expected CMIO H.264 config+keyframe first, got config=%v keyframe=%v", gotConfig, gotKeyframe)
	}
	if !gotFallbackJPEG {
		t.Fatal("expected automatic fallback to ScreenProvider JPEG after CMIO helper exited")
	}
}

func TestWDASessionCMIOPriorityAndOrientationSync(t *testing.T) {
	t.Setenv("AEROTEST_DISABLE_CMIO", "")
	fakeLandscape := makeFakeCMIOHelperWrapper(t, "landscape", "")

	var mjpegHits int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/session":
			_, _ = w.Write([]byte(`{"sessionId":"wda-cmio-sid","value":{"sessionId":"wda-cmio-sid"}}`))
		case r.URL.Path == "/session/wda-cmio-sid/window/size":
			_, _ = w.Write([]byte(`{"value":{"width":375,"height":667}}`))
		case strings.HasSuffix(r.URL.Path, "/appium/settings"):
			_, _ = w.Write([]byte(`{"value":{}}`))
		case r.URL.Path == "/mjpeg":
			mu.Lock()
			mjpegHits++
			mu.Unlock()
			http.Error(w, "should not hit MJPEG while CMIO active", http.StatusServiceUnavailable)
		default:
			_, _ = w.Write([]byte(`{"value":{}}`))
		}
	}))
	defer srv.Close()

	client := NewWDAClient("TEST-IOS-UDID-001", nil, WDAEndpoint{
		WDAURL:   srv.URL,
		MJPEGURL: srv.URL + "/mjpeg",
	})
	agentPipe, viewerPipe := newTestPipePair()
	defer viewerPipe.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := StartSession(ctx, SessionConfig{
		SessionID:      "wda-cmio-1",
		Serial:         "TEST-IOS-UDID-001",
		PhysicalWidth:  750,
		PhysicalHeight: 1334,
		Quality:        protocol.QualityConfig{MaxSize: 1088, BitRate: 4_000_000, MaxFPS: 60},
		Client:         client,
		Pipe:           agentPipe,
		EnableCMIO:     true,
		CMIOHelperPath: fakeLandscape,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()

	var sawLandscapeMeta, sawH264Key bool
	for i := 0; i < 6; i++ {
		raw, rErr := viewerPipe.RecvBinaryFrame(ctx)
		if rErr != nil {
			t.Fatalf("RecvBinaryFrame #%d: %v", i, rErr)
		}
		hdr, pl, decErr := protocol.DecodeFrame(raw)
		if decErr != nil {
			t.Fatalf("DecodeFrame: %v", decErr)
		}
		if hdr.Type == protocol.FrameScreenMeta {
			meta, mErr := protocol.DecodeScreenMeta(hdr, pl)
			if mErr == nil && meta.Rotation == 90 && meta.CodedWidth > meta.CodedHeight {
				sawLandscapeMeta = true
			}
		}
		if hdr.Type == protocol.FrameVideoKeyframe {
			sawH264Key = true
		}
		if sawLandscapeMeta && sawH264Key {
			break
		}
	}
	if !sawLandscapeMeta || !sawH264Key {
		t.Fatalf("expected landscape ScreenMeta + H.264 keyframe from CMIO, got meta=%v key=%v", sawLandscapeMeta, sawH264Key)
	}

	mu.Lock()
	hits := mjpegHits
	mu.Unlock()
	if hits != 0 {
		t.Fatalf("expected 0 WDA MJPEG hits while CMIO stream active, got %d", hits)
	}

	// Verify WDA window dimensions were flipped to landscape (667x375) automatically.
	client.mu.RLock()
	winW, winH := client.windowWidthPt, client.windowHeightPt
	client.mu.RUnlock()
	if winW < winH {
		t.Fatalf("expected WDA window size synced to landscape after CMIO landscape meta, got %.0fx%.0f", winW, winH)
	}
}

func TestCMIOMirrorSessionLifecycle(t *testing.T) {
	t.Setenv("AEROTEST_DISABLE_CMIO", "")
	cmdLog := filepath.Join(t.TempDir(), "mirror-cmds.log")
	fake := makeFakeCMIOHelperWrapper(t, "stream", cmdLog)

	agentPipe, viewerPipe := newTestPipePair()
	defer viewerPipe.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := StartCMIOMirrorSession(ctx, CMIOMirrorSessionConfig{
		SessionID:      "cmio-mirror-1",
		Serial:         "00008140-000209400EF3001C",
		DeviceName:     "iPhone 16 Pro Max",
		HelperPath:     fake,
		PhysicalWidth:  1320,
		PhysicalHeight: 2868,
		Quality:        protocol.QualityConfig{MaxSize: 1088, BitRate: 4_000_000, MaxFPS: 60},
		Pipe:           agentPipe,
	})
	if err != nil {
		t.Fatalf("StartCMIOMirrorSession: %v", err)
	}
	defer sess.Stop()

	// Drain initial Meta -> Config -> Keyframe -> PFrame
	var sawKey bool
	for i := 0; i < 4; i++ {
		raw, rErr := viewerPipe.RecvBinaryFrame(ctx)
		if rErr != nil {
			t.Fatalf("RecvBinaryFrame #%d: %v", i, rErr)
		}
		hdr, _, decErr := protocol.DecodeFrame(raw)
		if decErr != nil {
			t.Fatalf("DecodeFrame: %v", decErr)
		}
		if hdr.Type == protocol.FrameVideoKeyframe {
			sawKey = true
		}
	}
	if !sawKey {
		t.Fatal("expected H.264 keyframe from CMIOMirrorSession")
	}

	// Verify PING -> PONG works on control loop
	if err := viewerPipe.SendBinaryFrame(ctx, protocol.EncodePingFrame(123456)); err != nil {
		t.Fatalf("send ping: %v", err)
	}
	var gotPong bool
	for i := 0; i < 6; i++ {
		raw, rErr := viewerPipe.RecvBinaryFrame(ctx)
		if rErr != nil {
			t.Fatalf("recv pong: %v", rErr)
		}
		hdr, _, _ := protocol.DecodeFrame(raw)
		if hdr.Type == protocol.FramePong && hdr.TimestampUs == 123456 {
			gotPong = true
			break
		}
	}
	if !gotPong {
		t.Fatal("expected FramePong response from CMIOMirrorSession")
	}
}

func TestCaptureCMIOSnapshotAndFriendlyUIDumpError(t *testing.T) {
	t.Setenv("AEROTEST_DISABLE_CMIO", "")
	fake := makeFakeCMIOHelperWrapper(t, "stream", "")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	raw, mime, err := CaptureCMIOSnapshot(ctx, "SNAP-IOS-UDID-002", "iPhone 16 Pro Max", fake, 720)
	if err != nil {
		t.Fatalf("CaptureCMIOSnapshot: %v", err)
	}
	if mime != "image/jpeg" || len(raw) < 4 || raw[0] != 0xff || raw[1] != 0xd8 {
		t.Fatalf("expected valid JPEG snapshot, got mime=%q len=%d", mime, len(raw))
	}

	friendly := formatFriendlyIOSUIDumpError(errors.New(`Get "http://127.0.0.1:8100/source?format=json": dial tcp 127.0.0.1:8100: connect: connection refused`))
	if strings.Contains(friendly.Error(), "127.0.0.1") || strings.Contains(friendly.Error(), "8100") {
		t.Fatalf("friendly UI dump error must not expose loopback address: %q", friendly.Error())
	}
	if !strings.Contains(friendly.Error(), "开发者模式") {
		t.Fatalf("expected actionable Chinese guidance, got: %q", friendly.Error())
	}
}

func TestWDAClientBypassesW3CActionsOnATIABackend(t *testing.T) {
	var (
		mu    sync.Mutex
		paths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/session":
			_, _ = w.Write([]byte(`{"sessionId":"atia_v2","value":{"sessionId":"atia_v2"}}`))
		case strings.HasSuffix(r.URL.Path, "/window/size"):
			_, _ = w.Write([]byte(`{"value":{"width":375,"height":667}}`))
		default:
			// Simulate AeroTestAgentRunner catch-all 200 OK
			_, _ = w.Write([]byte(`{"value":null}`))
		}
	}))
	defer srv.Close()

	cli := NewWDAClient("TEST-ATIA-6S", nil, WDAEndpoint{WDAURL: srv.URL})
	ctx := context.Background()
	if _, err := cli.EnsureSession(ctx); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	if err := cli.Tap(ctx, 100, 200); err != nil {
		t.Fatalf("Tap: %v", err)
	}
	if err := cli.TouchAndHold(ctx, 100, 200, 0.8); err != nil {
		t.Fatalf("TouchAndHold: %v", err)
	}
	if err := cli.Drag(ctx, 50, 300, 300, 300, 0.25); err != nil {
		t.Fatalf("Drag: %v", err)
	}
	if err := cli.Scroll(ctx, 180, 320, 0, -120); err != nil {
		t.Fatalf("Scroll: %v", err)
	}
	if err := cli.SwipeBack(ctx); err != nil {
		t.Fatalf("SwipeBack: %v", err)
	}

	mu.Lock()
	joined := strings.Join(paths, "\n")
	mu.Unlock()
	if strings.Contains(joined, "/actions") {
		t.Fatalf("ATIA backend must bypass /actions (which older ATIA runners swallow as 200 no-op); got:\n%s", joined)
	}
	for _, want := range []string{"/wda/tap/0", "/wda/touchAndHold", "/wda/dragfromtoforduration"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected ATIA-compatible route %q in:\n%s", want, joined)
		}
	}
}

func TestWDASpringBoardAccessibleSourceAndBoundarySwipeClamping(t *testing.T) {
	var (
		mu              sync.Mutex
		sourceCalled    int
		accessibleCalls int
		lastActionBody  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/session":
			_, _ = w.Write([]byte(`{"sessionId":"wda_sb_1","value":{"sessionId":"wda_sb_1"}}`))
		case strings.HasSuffix(r.URL.Path, "/window/size") || r.URL.Path == "/wda/screen":
			_, _ = w.Write([]byte(`{"value":{"width":375,"height":667,"screenSize":{"width":375,"height":667}}}`))
		case r.URL.Path == "/wda/activeAppInfo":
			_, _ = w.Write([]byte(`{"value":{"bundleId":"com.apple.springboard"}}`))
		case r.URL.Path == "/wda/accessibleSource":
			mu.Lock()
			accessibleCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"value":{"type":"Application","name":" ","children":[{"type":"Icon","name":"设置","label":"设置"}]}}`))
		case r.URL.Path == "/source":
			mu.Lock()
			sourceCalled++
			mu.Unlock()
			http.Error(w, "oom", http.StatusInternalServerError)
		case strings.HasSuffix(r.URL.Path, "/actions"):
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(r.Body)
			mu.Lock()
			lastActionBody = buf.String()
			mu.Unlock()
			_, _ = w.Write([]byte(`{"value":null}`))
		default:
			_, _ = w.Write([]byte(`{"value":{}}`))
		}
	}))
	defer srv.Close()

	cli := NewWDAClient("TEST-SB-6S", nil, WDAEndpoint{WDAURL: srv.URL})
	ctx := context.Background()
	if _, err := cli.EnsureSession(ctx); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	// 1. On SpringBoard, DumpUIHierarchy must use lightweight /wda/accessibleSource without hitting /source (prevents Jetsam OOM).
	hier, err := cli.DumpUIHierarchy(ctx, 750, 1334)
	if err != nil {
		t.Fatalf("DumpUIHierarchy(SpringBoard): %v", err)
	}
	if len(hier.Root.Children) != 1 || hier.Root.Children[0].Text != "设置" {
		t.Fatalf("unexpected SpringBoard accessibleSource tree: %+v", hier.Root)
	}
	mu.Lock()
	sCalls, aCalls := sourceCalled, accessibleCalls
	mu.Unlock()
	if aCalls != 1 || sCalls != 0 {
		t.Fatalf("expected accessibleSource=1 and /source=0 on SpringBoard, got accessible=%d source=%d", aCalls, sCalls)
	}

	// 2. Drag overshooting past screen edges (x=0 -> x=375) must clamp safely inside [2, 373] and cap fast duration <= 280ms.
	if err := cli.Drag(ctx, 0, 333, 375, 333, 0.9); err != nil {
		t.Fatalf("Drag: %v", err)
	}
	mu.Lock()
	actBody := lastActionBody
	mu.Unlock()
	if strings.Contains(actBody, `"x":375`) || strings.Contains(actBody, `"x":0`) {
		t.Fatalf("expected edge coordinates safely clamped away from 0/375, got: %s", actBody)
	}
	if !strings.Contains(actBody, `"duration":280`) {
		t.Fatalf("expected slow overshoot drag duration capped at 280ms, got: %s", actBody)
	}
}
