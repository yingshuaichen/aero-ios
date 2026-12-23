package ios

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
	"sync"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

type mockTouchProvider struct {
	name string
	mu   sync.Mutex
	ops  []string
}

func (m *mockTouchProvider) Name() string { return m.name }
func (m *mockTouchProvider) record(op string) {
	m.mu.Lock()
	m.ops = append(m.ops, op)
	m.mu.Unlock()
}
func (m *mockTouchProvider) Tap(context.Context, float64, float64) error                  { m.record("tap"); return nil }
func (m *mockTouchProvider) DoubleTap(context.Context, float64, float64) error            { m.record("double_tap"); return nil }
func (m *mockTouchProvider) LongPress(context.Context, float64, float64, time.Duration) error { m.record("long_press"); return nil }
func (m *mockTouchProvider) Drag(context.Context, float64, float64, float64, float64, time.Duration) error {
	m.record("drag")
	return nil
}
func (m *mockTouchProvider) PressKey(context.Context, uint32) error { m.record("key"); return nil }
func (m *mockTouchProvider) InputText(context.Context, string) error { m.record("text"); return nil }
func (m *mockTouchProvider) ClearText(context.Context) error         { m.record("clear"); return nil }
func (m *mockTouchProvider) HandleLiveBinaryFrame(ctx context.Context, ft protocol.FrameType, flags uint16, payload []byte) error {
	return dispatchBinaryFrameToTouchProvider(ctx, m, newLiveTouchState(), 750, 1334, ft, flags, payload)
}

type mockScreenProvider struct {
	name string
	png  []byte
}

func (m *mockScreenProvider) Name() string { return m.name }
func (m *mockScreenProvider) CaptureScreenshot(context.Context) ([]byte, string, error) {
	return m.png, "image/png", nil
}

type mockUITreeProvider struct {
	name   string
	source string
}

func (m *mockUITreeProvider) Name() string { return m.name }
func (m *mockUITreeProvider) DumpUIHierarchy(_ context.Context, w, h int) (protocol.UIHierarchyResult, error) {
	return protocol.UIHierarchyResult{
		Width:      w,
		Height:     h,
		DumpSource: m.source,
		Root:       protocol.UINode{ID: "0", ClassName: "XCUIElementTypeApplication"},
	}, nil
}

type memStreamPipe struct {
	mu       sync.Mutex
	sent     [][]byte
	sentCh   chan []byte
	recvCh   chan []byte
	closed   bool
	closedCh chan struct{}
}

func newMemStreamPipe() *memStreamPipe {
	return &memStreamPipe{
		sentCh:   make(chan []byte, 32),
		recvCh:   make(chan []byte, 16),
		closedCh: make(chan struct{}),
	}
}

func (p *memStreamPipe) SessionID() string { return "mem_sess" }

func (p *memStreamPipe) SendBinaryFrame(_ context.Context, frame []byte) error {
	cp := append([]byte(nil), frame...)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errors.New("pipe closed")
	}
	p.sent = append(p.sent, cp)
	p.mu.Unlock()
	select {
	case p.sentCh <- cp:
	default:
	}
	return nil
}

func (p *memStreamPipe) RecvBinaryFrame(ctx context.Context) ([]byte, error) {
	select {
	case f := <-p.recvCh:
		return f, nil
	case <-p.closedCh:
		return nil, errors.New("pipe closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *memStreamPipe) Close() error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.closedCh)
	}
	p.mu.Unlock()
	return nil
}

func makeTinyTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{R: 32, G: 120, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestIOSController_AutoSelectsCoreDeviceOnIOS27(t *testing.T) {
	rsdReg := NewRSDTunnelRegistry()
	rsdReg.Set("IOS27-UDID", RSDTunnelEndpoint{Address: "fd12::1", RSDPort: DefaultRSDPort})

	tinyPNG := makeTinyTestPNG(t)
	uhidMock := &mockTouchProvider{name: "coredevice-uhid"}
	ctrl := NewIOSController(IOSControllerConfig{
		RSDRegistry: rsdReg,
		DialRSDHandshakeFunc: func(context.Context, RSDTunnelEndpoint) (RSDHandshakeInfo, error) {
			return RSDHandshakeInfo{
				UDID:           "IOS27-UDID",
				ProductVersion: "27.0",
				Services: map[string]RSDServiceEntry{
					RSDServiceUniversalHID:  {Name: RSDServiceUniversalHID, Port: 59100},
					RSDServiceScreenCapture: {Name: RSDServiceScreenCapture, Port: 59101},
					RSDServiceAXAudit:       {Name: RSDServiceAXAudit, Port: 59102},
				},
			}, nil
		},
		DialCoreDeviceHIDFunc: func(context.Context, string, RSDTunnelEndpoint, RSDHandshakeInfo, int, int) (TouchProvider, func() error, error) {
			return uhidMock, nil, nil
		},
		DialCoreDeviceScreenFunc: func(context.Context, string, RSDTunnelEndpoint, RSDHandshakeInfo) (ScreenProvider, func() error, error) {
			return &mockScreenProvider{name: "coredevice-display", png: tinyPNG}, nil, nil
		},
		DialAXAuditFunc: func(context.Context, string) (UITreeProvider, ScreenProvider, func() error, error) {
			return &mockUITreeProvider{name: "ax-audit-daemon", source: protocol.UIDumpSourceAXAudit}, nil, nil, nil
		},
	})

	dev := protocol.DeviceSnapshot{Serial: "IOS27-UDID", Platform: protocol.PlatformIOS, OSVersion: "27.0", Width: 1170, Height: 2532}
	st := ctrl.InspectStatus(context.Background(), dev)
	if st.ActiveEngine != protocol.IOSControlEngineCoreDevice || !st.ZeroWDAReady || !st.CoreDeviceHIDReady || !st.AXAuditReady {
		t.Fatalf("expected coredevice-native zero-WDA status, got %+v", st)
	}

	if _, err := ctrl.ExecuteAction(context.Background(), dev, protocol.AutomationActionPayload{
		Action: protocol.AutomationActionTap, X: 200, Y: 400,
	}); err != nil {
		t.Fatalf("ExecuteAction(tap): %v", err)
	}
	if len(uhidMock.ops) != 1 || uhidMock.ops[0] != "tap" {
		t.Fatalf("expected coredevice-uhid tap, got %v", uhidMock.ops)
	}

	shotRes, err := ctrl.ExecuteAction(context.Background(), dev, protocol.AutomationActionPayload{
		Action: protocol.AutomationActionScreenshot,
	})
	if err != nil {
		t.Fatalf("ExecuteAction(screenshot): %v", err)
	}
	decodedShot, _ := base64.StdEncoding.DecodeString(shotRes.ScreenshotBase64)
	if !bytes.Equal(decodedShot, tinyPNG) {
		t.Fatalf("unexpected screenshot bytes len=%d", len(decodedShot))
	}

	tree, err := ctrl.DumpUIHierarchy(context.Background(), dev)
	if err != nil || tree.DumpSource != protocol.UIDumpSourceAXAudit {
		t.Fatalf("DumpUIHierarchy = (%+v, %v)", tree, err)
	}
}

func TestIOSController_HIDHybridAndPartialZeroWDAFallback(t *testing.T) {
	tinyPNG := makeTinyTestPNG(t)
	hidMock := &mockTouchProvider{name: "hid-bridge"}
	hidReg := NewHIDBridgeRegistry()
	_ = hidReg.Set("IOS18-HID", "tcp://192.168.1.50:9200")

	ctrl := NewIOSController(IOSControllerConfig{
		HIDRegistry: hidReg,
		NewHIDProviderFunc: func(string, string, int, int) (TouchProvider, func(context.Context) (HIDResponse, error), func() error, error) {
			return hidMock, func(context.Context) (HIDResponse, error) {
				return HIDResponse{OK: true, Protocol: HIDProtocolV1}, nil
			}, nil, nil
		},
		CaptureDVTScreenshotFunc: func(context.Context, string) ([]byte, string, error) {
			return tinyPNG, "image/png", nil
		},
		DialAXAuditFunc: func(context.Context, string) (UITreeProvider, ScreenProvider, func() error, error) {
			return &mockUITreeProvider{name: "ax-audit-daemon", source: protocol.UIDumpSourceAXAudit}, nil, nil, nil
		},
	})

	dev := protocol.DeviceSnapshot{Serial: "IOS18-HID", Platform: protocol.PlatformIOS, OSVersion: "18.3", Width: 1170, Height: 2532}
	st := ctrl.InspectStatus(context.Background(), dev)
	if st.ActiveEngine != protocol.IOSControlEngineHIDHybrid || !st.ZeroWDAReady || !st.HIDBridgeReady {
		t.Fatalf("expected hid-hybrid ready status, got %+v", st)
	}

	// Start live zero-WDA CompositeSession and verify upstream ScreenMeta + JPEG + downstream tap frame!
	pipe := newMemStreamPipe()
	sess, eng, handled, err := ctrl.StartZeroWDASession(context.Background(), dev, "sess_hid_1", 1170, 2532, protocol.QualityConfig{MaxFPS: 10}, pipe, nil)
	if err != nil || !handled || eng != protocol.IOSControlEngineHIDHybrid {
		t.Fatalf("StartZeroWDASession = (eng=%q, handled=%v, err=%v)", eng, handled, err)
	}
	defer sess.Stop()

	// Wait for ScreenMeta + VideoJPEG frames
	sawMeta, sawJPEG := false, false
	deadline := time.After(2 * time.Second)
	for !(sawMeta && sawJPEG) {
		select {
		case f := <-pipe.sentCh:
			hdr, _, dErr := protocol.DecodeFrame(f)
			if dErr == nil {
				if hdr.Type == protocol.FrameScreenMeta {
					sawMeta = true
				}
				if hdr.Type == protocol.FrameVideoJPEG {
					sawJPEG = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for CompositeSession frames (meta=%v jpeg=%v)", sawMeta, sawJPEG)
		}
	}

	// Send a downstream key frame (Home=3) and verify HIDTouchProvider receives it
	var keyPayload [8]byte
	binary.BigEndian.PutUint32(keyPayload[0:4], 3)
	pipe.recvCh <- protocol.EncodeFrame(protocol.FrameKeyEvent, 0, 123, keyPayload[:])

	waitKey := time.After(1 * time.Second)
	for {
		hidMock.mu.Lock()
		n := len(hidMock.ops)
		hidMock.mu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-waitKey:
			t.Fatal("timed out waiting for HIDTouchProvider to receive key event")
		case <-time.After(10 * time.Millisecond):
		}
	}

	// Verify partial zero-WDA fallback even when NO HID/WDA/ATIA is configured on another device
	devPlain := protocol.DeviceSnapshot{Serial: "IOS16-PLAIN", Platform: protocol.PlatformIOS, OSVersion: "16.5", Width: 750, Height: 1334}
	tree, err := ctrl.DumpUIHierarchy(context.Background(), devPlain)
	if err != nil || tree.DumpSource != protocol.UIDumpSourceAXAudit {
		t.Fatalf("expected partial zero-WDA axAudit fallback, got (%+v, %v)", tree, err)
	}
	shotRes, err := ctrl.ExecuteAction(context.Background(), devPlain, protocol.AutomationActionPayload{
		Action: protocol.AutomationActionScreenshot,
	})
	if err != nil || shotRes.ScreenshotBase64 == "" {
		t.Fatalf("expected partial zero-WDA screenshot fallback, got (%+v, %v)", shotRes, err)
	}
}
