package ios

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

type recordedWDACall struct {
	Method string
	Path   string
	Body   map[string]any
}

type testPipePair struct {
	aToB   chan []byte
	bToA   chan []byte
	closed chan struct{}
	once   sync.Once
}

func newTestPipePair() (*testPipeEnd, *testPipeEnd) {
	shared := &testPipePair{
		aToB:   make(chan []byte, 64),
		bToA:   make(chan []byte, 64),
		closed: make(chan struct{}),
	}
	return &testPipeEnd{tx: shared.aToB, rx: shared.bToA, shared: shared},
		&testPipeEnd{tx: shared.bToA, rx: shared.aToB, shared: shared}
}

type testPipeEnd struct {
	tx     chan []byte
	rx     chan []byte
	shared *testPipePair
}

func (p *testPipeEnd) SessionID() string { return "ses_ios_test" }

func (p *testPipeEnd) SendBinaryFrame(ctx context.Context, frame []byte) error {
	cp := bytes.Clone(frame)
	select {
	case <-p.shared.closed:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	case p.tx <- cp:
		return nil
	}
}

func (p *testPipeEnd) RecvBinaryFrame(ctx context.Context) ([]byte, error) {
	select {
	case f := <-p.rx:
		return f, nil
	default:
	}
	select {
	case f := <-p.rx:
		return f, nil
	case <-p.shared.closed:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *testPipeEnd) Close() error {
	p.shared.once.Do(func() { close(p.shared.closed) })
	return nil
}

func makeSampleJPEG(t *testing.T, w, h int, fill color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, fill)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeSamplePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestWDASession_MJPEGStreamControlGesturesAndUITree(t *testing.T) {
	jpeg1 := makeSampleJPEG(t, 750, 1334, color.RGBA{R: 20, G: 80, B: 200, A: 255})
	jpeg2 := makeSampleJPEG(t, 750, 1334, color.RGBA{R: 40, G: 180, B: 90, A: 255})

	// Mock WDA multipart MJPEG server on ephemeral port (emulating WDA FBWebServer `boundary=--BoundaryString`)
	mjpegSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=--BoundaryString")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		for _, frame := range [][]byte{jpeg1, jpeg2} {
			_, _ = fmt.Fprintf(w, "--BoundaryString\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(frame))
			_, _ = w.Write(frame)
			_, _ = w.Write([]byte("\r\n"))
			if flusher != nil {
				flusher.Flush()
			}
		}
		// Keep stream open until client disconnects
		<-r.Context().Done()
	}))
	defer mjpegSrv.Close()

	var (
		callsMu sync.Mutex
		calls   []recordedWDACall
		locked  bool
	)
	recordCall := func(r *http.Request) map[string]any {
		var body map[string]any
		if r.Body != nil {
			raw, _ := io.ReadAll(r.Body)
			if len(bytes.TrimSpace(raw)) > 0 {
				_ = json.Unmarshal(raw, &body)
			}
		}
		callsMu.Lock()
		calls = append(calls, recordedWDACall{
			Method: r.Method,
			Path:   r.URL.Path,
			Body:   body,
		})
		callsMu.Unlock()
		return body
	}

	wdaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = recordCall(r)
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/status":
			_, _ = w.Write([]byte(`{"sessionId":"wda_sess_01","value":{"ready":true,"os":{"version":"15.8.7"}}}`))

		case r.Method == http.MethodGet && r.URL.Path == "/session/wda_sess_01/window/size":
			// iPhone 6s logical points 375x667 (@2x -> 750x1334 physical)
			_, _ = w.Write([]byte(`{"value":{"width":375,"height":667}}`))

		case r.Method == http.MethodGet && r.URL.Path == "/wda/locked":
			callsMu.Lock()
			isL := locked
			callsMu.Unlock()
			_, _ = fmt.Fprintf(w, `{"value":%v}`, isL)

		case r.Method == http.MethodPost && r.URL.Path == "/wda/lock":
			callsMu.Lock()
			locked = true
			callsMu.Unlock()
			_, _ = w.Write([]byte(`{"value":null}`))

		case r.Method == http.MethodPost && r.URL.Path == "/wda/unlock":
			callsMu.Lock()
			locked = false
			callsMu.Unlock()
			_, _ = w.Write([]byte(`{"value":null}`))

		case r.Method == http.MethodGet && r.URL.Path == "/source":
			_, _ = w.Write([]byte(`{
				"value": {
					"type": "Application",
					"name": "com.aerotest.demo",
					"label": "AeroTest iOS",
					"bundleId": "com.aerotest.demo",
					"isEnabled": "1",
					"isVisible": "1",
					"rect": {"x": 0, "y": 0, "width": 375, "height": 667},
					"children": [
						{
							"type": "Button",
							"name": "btn_login",
							"label": "立即登录",
							"isEnabled": true,
							"isVisible": true,
							"rect": {"x": 20, "y": 400, "width": 335, "height": 48}
						},
						{
							"type": "TextField",
							"name": "input_account",
							"label": "手机号",
							"value": "13800138000",
							"isEnabled": "1",
							"isVisible": "1",
							"rect": {"x": 20, "y": 220, "width": 335, "height": 44}
						}
					]
				}
			}`))

		default:
			_, _ = w.Write([]byte(`{"value":null,"sessionId":"wda_sess_01"}`))
		}
	}))
	defer wdaSrv.Close()

	const udid = "0c1de807f3dfbb41d84756357b0fd96129326790"
	client := NewWDAClient(udid, nil, WDAEndpoint{
		WDAURL:   wdaSrv.URL,
		MJPEGURL: mjpegSrv.URL,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	// 1. Verify iOS WDA UI Hierarchy Dump & Retina @2x physical bounds scaling
	hier, err := client.DumpUIHierarchy(ctx, 750, 1334)
	if err != nil {
		t.Fatalf("DumpUIHierarchy() error: %v", err)
	}
	if hier.DumpSource != protocol.UIDumpSourceWDA || hier.Width != 750 || hier.Height != 1334 {
		t.Fatalf("unexpected hierarchy metadata: %+v", hier)
	}
	if hier.Root.ClassName != "XCUIElementTypeApplication" || len(hier.Root.Children) != 2 {
		t.Fatalf("unexpected root node: %+v", hier.Root)
	}
	loginBtn := hier.Root.Children[0]
	if loginBtn.ClassName != "XCUIElementTypeButton" || !loginBtn.Clickable || loginBtn.Text != "立即登录" {
		t.Fatalf("unexpected login button node: %+v", loginBtn)
	}
	if loginBtn.Bounds.Left != 40 || loginBtn.Bounds.Top != 800 || loginBtn.Bounds.Right != 710 || loginBtn.Bounds.Bottom != 896 {
		t.Fatalf("expected @2x scaled physical bounds [40,800][710,896], got %+v", loginBtn.Bounds)
	}
	if loginBtn.Locators.ByID != "btn_login" || !strings.Contains(loginBtn.Locators.SemanticFingerprint, "立即登录") {
		t.Fatalf("unexpected button locators: %+v", loginBtn.Locators)
	}

	// 2. Start streaming & remote control session
	agentPipe, viewerPipe := newTestPipePair()
	sess, err := StartSession(ctx, SessionConfig{
		SessionID:      "ses_ios_01",
		Serial:         udid,
		PhysicalWidth:  750,
		PhysicalHeight: 1334,
		Quality:        protocol.ResolveQualityPreset(protocol.QualityHD),
		Client:         client,
		Pipe:           agentPipe,
	})
	if err != nil {
		t.Fatalf("StartSession() error: %v", err)
	}
	defer sess.Stop()

	// Expect 0x04 FrameScreenMeta followed by two 0x07 FrameVideoJPEG frames
	rawMeta, err := viewerPipe.RecvBinaryFrame(ctx)
	if err != nil {
		t.Fatalf("recv ScreenMeta: %v", err)
	}
	hdrMeta, plMeta, err := protocol.DecodeFrame(rawMeta)
	if err != nil || hdrMeta.Type != protocol.FrameScreenMeta {
		t.Fatalf("expected 0x04 ScreenMeta, got hdr=%+v err=%v", hdrMeta, err)
	}
	meta, err := protocol.DecodeScreenMeta(hdrMeta, plMeta)
	if err != nil || meta.CodedWidth != 750 || meta.CodedHeight != 1334 {
		t.Fatalf("unexpected ScreenMeta: %+v, err=%v", meta, err)
	}

	for i, wantJPEG := range [][]byte{jpeg1, jpeg2} {
		rawVid, rErr := viewerPipe.RecvBinaryFrame(ctx)
		if rErr != nil {
			t.Fatalf("recv JPEG #%d: %v", i, rErr)
		}
		vhdr, vpl, dErr := protocol.DecodeFrame(rawVid)
		if dErr != nil || vhdr.Type != protocol.FrameVideoJPEG {
			t.Fatalf("expected 0x07 FrameVideoJPEG, got hdr=%+v err=%v", vhdr, dErr)
		}
		if !bytes.Equal(vpl, wantJPEG) {
			t.Fatalf("JPEG #%d payload mismatch (got %d bytes, want %d)", i, len(vpl), len(wantJPEG))
		}
	}

	// 3. Verify 0x16 Ping -> immediate 0x06 Pong
	if err := viewerPipe.SendBinaryFrame(ctx, protocol.EncodePingFrame(777_123)); err != nil {
		t.Fatalf("send Ping: %v", err)
	}
	pongRaw, err := viewerPipe.RecvBinaryFrame(ctx)
	if err != nil {
		t.Fatalf("recv Pong: %v", err)
	}
	pongHdr, _, err := protocol.DecodeFrame(pongRaw)
	if err != nil || pongHdr.Type != protocol.FramePong || pongHdr.TimestampUs != 777_123 {
		t.Fatalf("unexpected Pong frame: hdr=%+v err=%v", pongHdr, err)
	}

	// 4. Verify Tap (<12px, <500ms) scaled from 750x1334 physical (300, 600) -> 375x667 logical (150, 300)
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(1000, protocol.TouchEvent{
		Action: protocol.TouchActionDown, X: 300, Y: 600, ScreenWidth: 750, ScreenHeight: 1334, Pressure: 65535,
	}))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(1020, protocol.TouchEvent{
		Action: protocol.TouchActionUp, X: 304, Y: 602, ScreenWidth: 750, ScreenHeight: 1334, Pressure: 0,
	}))

	// 4b. Verify LongPress (<12px, >=500ms) -> W3C /actions (with pause >= 500ms)
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(1500, protocol.TouchEvent{
		Action: protocol.TouchActionDown, X: 200, Y: 400, ScreenWidth: 750, ScreenHeight: 1334, Pressure: 65535,
	}))
	time.Sleep(530 * time.Millisecond)
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(2050, protocol.TouchEvent{
		Action: protocol.TouchActionUp, X: 202, Y: 401, ScreenWidth: 750, ScreenHeight: 1334, Pressure: 0,
	}))

	// 5. Verify Drag (>=12px)
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(2000, protocol.TouchEvent{
		Action: protocol.TouchActionDown, X: 375, Y: 1000, ScreenWidth: 750, ScreenHeight: 1334, Pressure: 65535,
	}))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(2100, protocol.TouchEvent{
		Action: protocol.TouchActionMove, X: 375, Y: 500, ScreenWidth: 750, ScreenHeight: 1334, Pressure: 65535,
	}))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(2200, protocol.TouchEvent{
		Action: protocol.TouchActionUp, X: 375, Y: 400, ScreenWidth: 750, ScreenHeight: 1334, Pressure: 0,
	}))

	// 6. Verify Home (3), VolumeUp (24), Power (26), TextInject, SetClipboard, Scroll
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeKeyFrame(3000, protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 3}))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeKeyFrame(3100, protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 24}))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeKeyFrame(3200, protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 26}))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTextInjectFrame(3300, "Hi好"))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeSetClipboardFrame(3400, true, "AeroClip"))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeScrollFrame(3500, protocol.ScrollEvent{
		X: 375, Y: 667, ScreenWidth: 750, ScreenHeight: 1334, HScroll: 0, VScroll: -60,
	}))

	// Wait until all downstream WDA requests arrive
	deadline := time.Now().Add(3 * time.Second)
	hasPath := func(target string) (recordedWDACall, bool) {
		callsMu.Lock()
		defer callsMu.Unlock()
		for _, c := range calls {
			if c.Path == target {
				return c, true
			}
		}
		return recordedWDACall{}, false
	}
	hasPressButton := func(name string) bool {
		callsMu.Lock()
		defer callsMu.Unlock()
		for _, c := range calls {
			if c.Path == "/session/wda_sess_01/wda/pressButton" && c.Body["name"] == name {
				return true
			}
		}
		return false
	}
	countPath := func(target string) int {
		callsMu.Lock()
		defer callsMu.Unlock()
		n := 0
		for _, c := range calls {
			if c.Path == target {
				n++
			}
		}
		return n
	}

	hasLongPressAction := func() bool {
		callsMu.Lock()
		defer callsMu.Unlock()
		for _, c := range calls {
			if c.Path != "/session/wda_sess_01/actions" {
				continue
			}
			acts, _ := c.Body["actions"].([]any)
			if len(acts) == 0 {
				continue
			}
			finger, _ := acts[0].(map[string]any)
			steps, _ := finger["actions"].([]any)
			for _, st := range steps {
				m, _ := st.(map[string]any)
				if m["type"] == "pause" {
					if dur, ok := m["duration"].(float64); ok && dur >= 500 {
						return true
					}
				}
			}
		}
		return false
	}

	for time.Now().Before(deadline) {
		okHold := hasLongPressAction()
		okHome := hasPressButton("home")
		okVol := hasPressButton("volumeUp")
		_, okLock := hasPath("/wda/lock")
		_, okKeys := hasPath("/session/wda_sess_01/wda/keys")
		_, okClip := hasPath("/session/wda_sess_01/wda/setPasteboard")
		// Expect at least 4 /actions calls: Tap + LongPress + Drag + Scroll
		okActions := countPath("/session/wda_sess_01/actions") >= 4
		if okHold && okHome && okVol && okLock && okKeys && okClip && okActions {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if countPath("/session/wda_sess_01/actions") < 4 {
		t.Fatalf("expected W3C /actions calls for Tap, LongPress, Drag and Scroll, got %d", countPath("/session/wda_sess_01/actions"))
	}
	if !hasLongPressAction() {
		t.Fatal("expected W3C /actions long-press call with pause >= 500ms")
	}
	if !hasPressButton("home") {
		t.Fatal("expected fast WDA pressButton(home) call")
	}
	if !hasPressButton("volumeUp") {
		t.Fatal("expected volumeUp pressButton call")
	}
	if _, ok := hasPath("/wda/lock"); !ok {
		t.Fatal("expected WDA /wda/lock call on Power key")
	}
	keysCall, ok := hasPath("/session/wda_sess_01/wda/keys")
	if !ok {
		t.Fatal("expected WDA /wda/keys call")
	}
	clipCall, ok := hasPath("/session/wda_sess_01/wda/setPasteboard")
	if !ok || clipCall.Body["content"] != base64.StdEncoding.EncodeToString([]byte("AeroClip")) {
		t.Fatalf("unexpected setPasteboard call: ok=%v body=%+v", ok, clipCall.Body)
	}
	_ = keysCall
}

func TestWDASession_DirectUSBMuxTunnelAndScreenshotFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket mock skipped on windows")
	}

	// WDA server whose port 9100 MJPEG is REFUSED in usbmuxd, forcing automatic GET /screenshot PNG->JPEG fallback!
	pngBytes := makeSamplePNG(t, 375, 667)
	pngB64 := base64.StdEncoding.EncodeToString(pngBytes)

	wdaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status":
			_, _ = w.Write([]byte(`{"sessionId":"usb_sess_1","value":{"ready":true,"os":{"version":"15.8.7"}}}`))
		case "/screenshot":
			_, _ = fmt.Fprintf(w, `{"value":%q}`, pngB64)
		default:
			_, _ = w.Write([]byte(`{"value":null}`))
		}
	}))
	defer wdaSrv.Close()

	const udid = "0c1de807f3dfbb41d84756357b0fd96129326790"
	muxSrv := startMockUSBMuxServer(t, []map[string]any{
		{
			"DeviceID":    7,
			"MessageType": "Attached",
			"Properties": map[string]any{
				"ConnectionType": "USB",
				"DeviceID":       7,
				"SerialNumber":   udid,
			},
		},
	}, map[uint16]func(net.Conn){
		// Forward usbmuxd port 8100 directly to wdaSrv TCP listener (no iproxy!); leave 9100 unmapped so it fails & triggers /screenshot fallback!
		DefaultWDAPort: func(c net.Conn) {
			defer c.Close()
			backend, err := net.Dial("tcp", wdaSrv.Listener.Addr().String())
			if err != nil {
				return
			}
			defer backend.Close()
			go func() { _, _ = io.Copy(backend, c) }()
			_, _ = io.Copy(c, backend)
		},
	})

	muxClient := NewUSBMuxClient(muxSrv.sockPath)
	wdaClient := NewWDAClient(udid, muxClient, WDAEndpoint{})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	agentPipe, viewerPipe := newTestPipePair()
	sess, err := StartSession(ctx, SessionConfig{
		SessionID:      "ses_usb_fallback",
		Serial:         udid,
		PhysicalWidth:  750,
		PhysicalHeight: 1334,
		Client:         wdaClient,
		Pipe:           agentPipe,
	})
	if err != nil {
		t.Fatalf("StartSession over pure usbmuxd port 8100 failed: %v", err)
	}
	defer sess.Stop()

	// Expect ScreenMeta (0x04) + transcoded JPEG frame (0x07) from /screenshot fallback!
	f1, err := viewerPipe.RecvBinaryFrame(ctx)
	if err != nil {
		t.Fatalf("recv frame 1: %v", err)
	}
	h1, _, _ := protocol.DecodeFrame(f1)
	if h1.Type != protocol.FrameScreenMeta {
		t.Fatalf("expected FrameScreenMeta first, got 0x%02x", h1.Type)
	}

	f2, err := viewerPipe.RecvBinaryFrame(ctx)
	if err != nil {
		t.Fatalf("recv frame 2: %v", err)
	}
	h2, pl2, err := protocol.DecodeFrame(f2)
	if err != nil || h2.Type != protocol.FrameVideoJPEG {
		t.Fatalf("expected FrameVideoJPEG (0x07) from /screenshot fallback, got hdr=%+v err=%v", h2, err)
	}
	if len(pl2) < 4 || pl2[0] != 0xff || pl2[1] != 0xd8 {
		t.Fatalf("expected valid JPEG SOI header FF D8 after PNG transcode, got %x", pl2[:4])
	}
}

func TestDDIManager_XcodeResolutionAndVerifiedOnDemandDownload(t *testing.T) {
	homeDir := t.TempDir()
	fakeXcode := t.TempDir()

	// 1. Populate fake Xcode DeviceSupport for 15.8
	ds158 := filepath.Join(fakeXcode, "Contents", "Developer", "Platforms", "iPhoneOS.platform", "DeviceSupport", "15.8 (19H390)")
	if err := os.MkdirAll(ds158, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ds158, "DeveloperDiskImage.dmg"), []byte("xcode-ddi-15.8"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewDDIManager(DDIConfig{
		HomeDir:          homeDir,
		XcodeAppPath:     fakeXcode,
		CoreDeviceProber: func(context.Context) bool { return false },
	})

	st := mgr.CheckStatus(context.Background(), "0c1de807f3dfbb41d84756357b0fd96129326790", "15.8.7")
	if !st.Ready || st.Source != "xcode_device_support" {
		t.Fatalf("expected 15.8.7 to match Xcode 15.8 DeviceSupport, got %+v", st)
	}

	// 2. Missing 16.6 -> on-demand zip download with SHA-256 verification
	stMissing := mgr.CheckStatus(context.Background(), "udid16", "16.6")
	if stMissing.Ready {
		t.Fatalf("expected 16.6 to be missing initially, got %+v", stMissing)
	}

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	fw, err := zw.Create("16.6/DeveloperDiskImage.dmg")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte("verified-ddi-16.6-payload"))
	_ = zw.Close()

	zipBytes := zipBuf.Bytes()
	sum := sha256.Sum256(zipBytes)
	validHash := hex.EncodeToString(sum[:])

	ddiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(zipBytes)
	}))
	defer ddiSrv.Close()

	// Tampered SHA-256 must fail and leave zero installed files
	wrongHash := strings.Repeat("0", 64)
	if _, err := mgr.EnsureDDI(context.Background(), "16.6", ddiSrv.URL+"/16.6.zip", wrongHash); err == nil {
		t.Fatal("expected EnsureDDI to reject mismatched sha256")
	}

	// Valid SHA-256 must install into ~/.aerotest/ddi/16.6/DeveloperDiskImage.dmg
	installedPath, err := mgr.EnsureDDI(context.Background(), "16.6", ddiSrv.URL+"/16.6.zip", validHash)
	if err != nil {
		t.Fatalf("EnsureDDI(valid) error: %v", err)
	}
	stReady := mgr.CheckStatus(context.Background(), "udid16", "16.6")
	if !stReady.Ready || stReady.Source != "aerotest_cache" || stReady.Path != installedPath {
		t.Fatalf("unexpected cached DDI status: %+v", stReady)
	}

	// SSRF guard: link-local / cloud metadata downloadUrl must be rejected immediately
	if _, err := mgr.EnsureDDI(context.Background(), "17.0", "http://169.254.169.254/latest/meta-data/", validHash); err == nil {
		t.Fatal("expected EnsureDDI to block link-local metadata IPv4 downloadUrl")
	}
	if _, err := mgr.EnsureDDI(context.Background(), "17.0", "http://[fe80::1]:8080/ddi.zip", validHash); err == nil {
		t.Fatal("expected EnsureDDI to block IPv6 link-local downloadUrl")
	}
	if err := ValidateWDAURL("http://169.254.169.254:8100"); err == nil {
		t.Fatal("expected ValidateWDAURL to block 169.254.0.0/16")
	}
	if err := ValidateWDAURL("http://[fe80::1]:8100"); err == nil {
		t.Fatal("expected ValidateWDAURL to block fe80::/10")
	}
}

func TestWDASession_UnexpectedDisconnectNoGoroutineLeakAndLandscapeRetinaScale(t *testing.T) {
	// 1. Verify landscape WDA hierarchy swaps portrait fallbackWidth/fallbackHeight before Retina scaling
	landscapeJSON := []byte(`{
		"value": {
			"type": "Application",
			"name": "com.aerotest.game",
			"label": "AeroGame",
			"rect": {"x": 0, "y": 0, "width": 667, "height": 375},
			"children": [
				{
					"type": "Button",
					"name": "btn_play",
					"label": "开始游戏",
					"isEnabled": true,
					"rect": {"x": 100, "y": 50, "width": 200, "height": 40}
				}
			]
		}
	}`)
	hier, err := ParseWDAJSONSource("udid_landscape", landscapeJSON, 750, 1334)
	if err != nil {
		t.Fatalf("ParseWDAJSONSource(landscape) error: %v", err)
	}
	if hier.Width != 1334 || hier.Height != 750 {
		t.Fatalf("expected landscape dimensions 1334x750, got %dx%d", hier.Width, hier.Height)
	}
	playBtn := hier.Root.Children[0]
	if playBtn.Bounds.Left != 200 || playBtn.Bounds.Top != 100 || playBtn.Bounds.Right != 600 || playBtn.Bounds.Bottom != 180 {
		t.Fatalf("expected @2x Retina-scaled landscape bounds [200,100][600,180], got %+v", playBtn.Bounds)
	}

	// 2. Verify unexpected StreamPipe disconnect shuts down all worker goroutines cleanly and fires OnExit once
	jpegFrame := makeSampleJPEG(t, 750, 1334, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	mjpegSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=--BoundaryString")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = fmt.Fprintf(w, "--BoundaryString\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(jpegFrame))
		_, _ = w.Write(jpegFrame)
		_, _ = w.Write([]byte("\r\n"))
		if fl != nil {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer mjpegSrv.Close()

	wdaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sessionId":"leak_sess","value":{"ready":true}}`))
	}))
	defer wdaSrv.Close()

	client := NewWDAClient("udid_leak", nil, WDAEndpoint{
		WDAURL:   wdaSrv.URL,
		MJPEGURL: mjpegSrv.URL,
	})
	agentPipe, viewerPipe := newTestPipePair()
	exitCh := make(chan error, 2)

	sess, err := StartSession(context.Background(), SessionConfig{
		SessionID:      "ses_leak_check",
		Serial:         "udid_leak",
		PhysicalWidth:  750,
		PhysicalHeight: 1334,
		Client:         client,
		Pipe:           agentPipe,
		OnExit: func(exitErr error) {
			exitCh <- exitErr
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	// Simulate unexpected viewer StreamPipe disconnect
	_ = viewerPipe.Close()

	select {
	case <-exitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnExit after unexpected StreamPipe disconnect")
	}

	// Stop() waits on s.wg.Wait() — if any worker goroutine leaked, this would hang!
	stopDone := make(chan struct{})
	go func() {
		_ = sess.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("sess.Stop() hung: worker goroutine leaked on unexpected disconnect")
	}
}

func TestWDASession_BrokenMJPEGHTTP500AndLegacySessionScreenshotFallback(t *testing.T) {
	// Simulate broken MJPEG endpoint (HTTP 503) + legacy WDA where /screenshot returns 404 and /session/{id}/screenshot succeeds!
	pngBytes := makeSamplePNG(t, 375, 667)
	pngB64 := base64.StdEncoding.EncodeToString(pngBytes)

	brokenMJPEG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer brokenMJPEG.Close()

	wdaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status":
			_, _ = w.Write([]byte(`{"sessionId":"legacy_ios12","value":{"ready":true,"os":{"version":"12.5.7"}}}`))
		case "/screenshot":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"value":{"error":"unknown command"}}`))
		case "/session/legacy_ios12/screenshot":
			_, _ = fmt.Fprintf(w, `{"value":%q}`, pngB64)
		default:
			_, _ = w.Write([]byte(`{"value":null}`))
		}
	}))
	defer wdaSrv.Close()

	client := NewWDAClient("legacy_udid_12", nil, WDAEndpoint{
		WDAURL:   wdaSrv.URL,
		MJPEGURL: brokenMJPEG.URL,
	})
	agentPipe, viewerPipe := newTestPipePair()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	sess, err := StartSession(ctx, SessionConfig{
		SessionID:      "ses_legacy_ios12",
		Serial:         "legacy_udid_12",
		PhysicalWidth:  750,
		PhysicalHeight: 1334,
		Client:         client,
		Pipe:           agentPipe,
	})
	if err != nil {
		t.Fatalf("StartSession() error: %v", err)
	}
	defer sess.Stop()

	f1, err := viewerPipe.RecvBinaryFrame(ctx)
	if err != nil {
		t.Fatalf("recv ScreenMeta: %v", err)
	}
	h1, _, _ := protocol.DecodeFrame(f1)
	if h1.Type != protocol.FrameScreenMeta {
		t.Fatalf("expected FrameScreenMeta, got 0x%02x", h1.Type)
	}

	f2, err := viewerPipe.RecvBinaryFrame(ctx)
	if err != nil {
		t.Fatalf("recv fallback JPEG: %v", err)
	}
	h2, pl2, err := protocol.DecodeFrame(f2)
	if err != nil || h2.Type != protocol.FrameVideoJPEG || len(pl2) < 4 || pl2[0] != 0xff || pl2[1] != 0xd8 {
		t.Fatalf("expected valid JPEG frame from /session/{id}/screenshot fallback, got hdr=%+v err=%v", h2, err)
	}
}

func TestWDASession_LowLatencyIdleZeroAndRetinaScalingPresets(t *testing.T) {
	fullResPNG := makeSamplePNG(t, 1290, 2796)
	fullResB64 := base64.StdEncoding.EncodeToString(fullResPNG)
	jpegFrame := makeSampleJPEG(t, 645, 1398, color.RGBA{R: 30, G: 120, B: 220, A: 255})

	mjpegSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=--BoundaryString")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = fmt.Fprintf(w, "--BoundaryString\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(jpegFrame))
		_, _ = w.Write(jpegFrame)
		_, _ = w.Write([]byte("\r\n"))
		if fl != nil {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer mjpegSrv.Close()

	var (
		mu              sync.Mutex
		settingsHistory []map[string]any
	)

	wdaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/status":
			_, _ = w.Write([]byte(`{"sessionId":"retina_sess","value":{"ready":true,"os":{"version":"17.4"}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/session/retina_sess/window/size":
			_, _ = w.Write([]byte(`{"value":{"width":430,"height":932}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/session/retina_sess/appium/settings":
			var body struct {
				Settings map[string]any `json:"settings"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			settingsHistory = append(settingsHistory, body.Settings)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"value":{}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/screenshot":
			_, _ = fmt.Fprintf(w, `{"value":%q}`, fullResB64)
		default:
			_, _ = w.Write([]byte(`{"value":null}`))
		}
	}))
	defer wdaSrv.Close()

	client := NewWDAClient("00008130-0011223344556677", nil, WDAEndpoint{
		WDAURL:   wdaSrv.URL,
		MJPEGURL: mjpegSrv.URL,
	})
	agentPipe, _ := newTestPipePair()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. StartSession with default QualityHD -> waitForIdleTimeout=0, animationCoolOffTimeout=0, scale=50, jpegQual=68
	sess, err := StartSession(ctx, SessionConfig{
		SessionID:      "ses_retina_hd",
		Serial:         "00008130-0011223344556677",
		PhysicalWidth:  1290,
		PhysicalHeight: 2796,
		Quality:        protocol.ResolveQualityPreset(protocol.QualityHD),
		Client:         client,
		Pipe:           agentPipe,
	})
	if err != nil {
		t.Fatalf("StartSession(HD): %v", err)
	}
	defer sess.Stop()

	// 2. Switch to QualityFluent -> scale=35, jpegQual=55
	if err := sess.UpdateQuality(ctx, protocol.ResolveQualityPreset(protocol.QualityFluent)); err != nil {
		t.Fatalf("UpdateQuality(Fluent): %v", err)
	}

	// 3. Switch to QualityOriginal -> scale=75, jpegQual=80
	if err := sess.UpdateQuality(ctx, protocol.ResolveQualityPreset(protocol.QualityOriginal)); err != nil {
		t.Fatalf("UpdateQuality(Original): %v", err)
	}

	mu.Lock()
	got := append([]map[string]any(nil), settingsHistory...)
	mu.Unlock()

	if len(got) != 3 {
		t.Fatalf("expected 3 appium/settings updates (HD, Fluent, Original), got %d: %+v", len(got), got)
	}

	wantPresets := []struct {
		name  string
		scale float64
		qual  float64
	}{
		{name: "HD", scale: 75, qual: 70},
		{name: "Fluent", scale: 60, qual: 58},
		{name: "Original", scale: 90, qual: 82},
	}

	for i, wp := range wantPresets {
		s := got[i]
		if s["waitForIdleTimeout"] != float64(0) {
			t.Fatalf("%s settings waitForIdleTimeout = %v, want 0", wp.name, s["waitForIdleTimeout"])
		}
		if s["animationCoolOffTimeout"] != float64(0) {
			t.Fatalf("%s settings animationCoolOffTimeout = %v, want 0", wp.name, s["animationCoolOffTimeout"])
		}
		if s["mjpegFixOrientation"] != true {
			t.Fatalf("%s settings mjpegFixOrientation = %v, want true", wp.name, s["mjpegFixOrientation"])
		}
		if s["mjpegScalingFactor"] != wp.scale {
			t.Fatalf("%s settings mjpegScalingFactor = %v, want %v", wp.name, s["mjpegScalingFactor"], wp.scale)
		}
		if s["mjpegServerScreenshotQuality"] != wp.qual {
			t.Fatalf("%s settings mjpegServerScreenshotQuality = %v, want %v", wp.name, s["mjpegServerScreenshotQuality"], wp.qual)
		}
	}

	// 4. Verify one-shot CaptureScreenshotJPEG still captures 100% full 1290x2796 native resolution!
	shotBytes, err := client.CaptureScreenshotJPEG(ctx)
	if err != nil {
		t.Fatalf("CaptureScreenshotJPEG: %v", err)
	}
	imgCfg, err := jpeg.DecodeConfig(bytes.NewReader(shotBytes))
	if err != nil {
		t.Fatalf("jpeg.DecodeConfig(one-shot): %v", err)
	}
	if imgCfg.Width != 1290 || imgCfg.Height != 2796 {
		t.Fatalf("expected one-shot screenshot to keep full 1290x2796 resolution, got %dx%d", imgCfg.Width, imgCfg.Height)
	}
}

func TestWDAClient_ActiveAppInfoLightweightAndSessionFallback(t *testing.T) {
	ctx := context.Background()

	// 1. Direct GET /wda/activeAppInfo endpoint (must never hit /source)
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/source") {
			t.Errorf("ActiveAppInfo must not call heavyweight /source endpoint")
		}
		if r.Method == http.MethodGet && r.URL.Path == "/wda/activeAppInfo" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":{"bundleId":"com.opay.ios.wallet","name":"OPay","pid":4321},"sessionId":"s1"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv1.Close()

	c1 := NewWDAClient("00008110-112233", nil, WDAEndpoint{WDAURL: srv1.URL})
	defer c1.CloseIdleConnections()

	bundleID, latencyMs, err := c1.ActiveAppInfo(ctx)
	if err != nil {
		t.Fatalf("ActiveAppInfo direct error: %v", err)
	}
	if bundleID != "com.opay.ios.wallet" || latencyMs < 0 {
		t.Fatalf("ActiveAppInfo direct = (%q, %v), want ('com.opay.ios.wallet', >=0)", bundleID, latencyMs)
	}

	// 2. Session-scoped fallback GET /session/<id>/wda/activeAppInfo when root /wda/activeAppInfo returns 404
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status":
			_, _ = w.Write([]byte(`{"sessionId":"sess_fallback","value":{"ready":true}}`))
		case "/session/sess_fallback/wda/activeAppInfo":
			_, _ = w.Write([]byte(`{"value":{"bundleId":"com.apple.mobilesafari","pid":102}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv2.Close()

	c2 := NewWDAClient("00008110-445566", nil, WDAEndpoint{WDAURL: srv2.URL})
	defer c2.CloseIdleConnections()

	bundleID2, _, err := c2.ActiveAppInfo(ctx)
	if err != nil || bundleID2 != "com.apple.mobilesafari" {
		t.Fatalf("ActiveAppInfo session fallback = %q, err=%v", bundleID2, err)
	}
}

func TestWDASession_DockCommandsRotateBackNotificationsAndAppSwitcher(t *testing.T) {
	var (
		mu          sync.Mutex
		orientation = "PORTRAIT"
		locked      = false
		unlockCalls = 0
		actionCalls []map[string]any
		orientPosts []string
	)

	mjpegSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=--BoundaryString")
		w.WriteHeader(http.StatusOK)
		frame := makeSampleJPEG(t, 422, 751, color.RGBA{R: 12, G: 34, B: 56, A: 255})
		_, _ = fmt.Fprintf(w, "--BoundaryString\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(frame))
		_, _ = w.Write(frame)
		_, _ = w.Write([]byte("\r\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer mjpegSrv.Close()

	wdaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Body != nil {
			raw, _ := io.ReadAll(r.Body)
			if len(bytes.TrimSpace(raw)) > 0 {
				_ = json.Unmarshal(raw, &body)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/status":
			_, _ = w.Write([]byte(`{"sessionId":"dock_sess","value":{"ready":true}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/wda/screen":
			// Face ID full-screen iPhone (390x844, statusBar=47)
			_, _ = w.Write([]byte(`{"value":{"screenSize":{"width":390,"height":844},"statusBarSize":{"width":390,"height":47}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/wda/locked":
			mu.Lock()
			isL := locked
			mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"value":%v}`, isL)
		case r.Method == http.MethodPost && r.URL.Path == "/wda/unlock":
			mu.Lock()
			unlockCalls++
			locked = false
			mu.Unlock()
			_, _ = w.Write([]byte(`{"value":null}`))
		case r.Method == http.MethodGet && r.URL.Path == "/session/dock_sess/orientation":
			mu.Lock()
			cur := orientation
			mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"value":%q}`, cur)
		case r.Method == http.MethodPost && r.URL.Path == "/session/dock_sess/orientation":
			target, _ := body["orientation"].(string)
			mu.Lock()
			orientPosts = append(orientPosts, target)
			// Simulate WDA iOS 15 quirk: actually updates orientation while eagerly returning HTTP 500!
			orientation = target
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"value":{"error":"unknown error","message":"Unable To Rotate Device"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/session/dock_sess/actions":
			mu.Lock()
			actionCalls = append(actionCalls, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"value":null}`))
		default:
			_, _ = w.Write([]byte(`{"value":null}`))
		}
	}))
	defer wdaSrv.Close()

	client := NewWDAClient("00008140-DOCKTEST", nil, WDAEndpoint{
		WDAURL:   wdaSrv.URL,
		MJPEGURL: mjpegSrv.URL,
	})
	defer client.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	agentPipe, viewerPipe := newTestPipePair()
	sess, err := StartSession(ctx, SessionConfig{
		SessionID:      "ses_ios_dock",
		Serial:         "00008140-DOCKTEST",
		PhysicalWidth:  1170,
		PhysicalHeight: 2532,
		Quality:        protocol.ResolveQualityPreset(protocol.QualityHD),
		Client:         client,
		Pipe:           agentPipe,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()

	// 1. Unlock fast-path when already unlocked must NOT invoke slow POST /wda/unlock
	if err := client.Unlock(ctx); err != nil {
		t.Fatalf("Unlock(already unlocked): %v", err)
	}
	mu.Lock()
	if unlockCalls != 0 {
		mu.Unlock()
		t.Fatalf("expected Unlock fast-path to skip POST /wda/unlock when unlocked, got %d calls", unlockCalls)
	}
	mu.Unlock()

	// 2. Dispatch Rotate, ExpandNotifications, Back (4), and AppSwitch (187) through live binary pipe
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeDeviceCommandFrame(100, protocol.DeviceCmdRotate))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeDeviceCommandFrame(200, protocol.DeviceCmdExpandNotifications))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeKeyFrame(300, protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 4}))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeKeyFrame(400, protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 187}))

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		nOrient := len(orientPosts)
		nAct := len(actionCalls)
		mu.Unlock()
		if nOrient >= 1 && nAct >= 3 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	mu.Lock()
	gotOrient := append([]string(nil), orientPosts...)
	gotActions := append([]map[string]any(nil), actionCalls...)
	mu.Unlock()

	if len(gotOrient) == 0 || gotOrient[0] != "LANDSCAPE" {
		t.Fatalf("expected DeviceCmdRotate to request LANDSCAPE, got %+v", gotOrient)
	}
	if len(gotActions) < 3 {
		t.Fatalf("expected 3 W3C gesture actions (ExpandNotifications, Back, AppSwitch), got %d", len(gotActions))
	}
	// Verify window dimensions synced to landscape after ToggleOrientation succeeded despite WDA's eager HTTP 500
	wPt, hPt, sbPt := client.logicalWindowSize()
	if !(wPt > hPt) || sbPt != 47 {
		t.Fatalf("expected logical window synced to landscape with statusBar=47, got %.0fx%.0f sb=%.0f", wPt, hPt, sbPt)
	}
}

func TestWDAClient_ProbeStatusReadyCheck(t *testing.T) {
	t.Run("explicit_ready_false_is_unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sessionId":"fake_shell_sess","value":{"ready":false,"message":"WDA host booting","os":{"version":"18.2"}}}`))
		}))
		defer srv.Close()

		client := NewWDAClient("UDID-NOT-READY", nil, WDAEndpoint{WDAURL: srv.URL})
		st, err := client.ProbeStatus(context.Background())
		if err == nil {
			t.Fatal("expected error when WDA /status reports ready=false")
		}
		if st.Reachable {
			t.Fatalf("expected Reachable=false when ready=false, got %+v", st)
		}
		if st.OSVersion != "18.2" || !strings.Contains(st.Message, "WDA host booting") {
			t.Fatalf("unexpected status diagnostics for ready=false: %+v", st)
		}
		if _, sessErr := client.EnsureSession(context.Background()); sessErr == nil {
			t.Fatal("expected EnsureSession to fail when /status reports ready=false")
		}
	})

	t.Run("explicit_ready_true_is_reachable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sessionId":"sess_ok","value":{"ready":true,"message":"WebDriverAgent is ready","os":{"version":"18.3"}}}`))
		}))
		defer srv.Close()

		client := NewWDAClient("UDID-READY", nil, WDAEndpoint{WDAURL: srv.URL})
		st, err := client.ProbeStatus(context.Background())
		if err != nil {
			t.Fatalf("ProbeStatus() unexpected error: %v", err)
		}
		if !st.Reachable || st.SessionID != "sess_ok" || st.OSVersion != "18.3" {
			t.Fatalf("unexpected ProbeStatus() result: %+v", st)
		}
	})

	t.Run("missing_ready_field_legacy_wda_remains_compatible", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sessionId":"legacy_sess","value":{"message":"WebDriverAgent is ready","os":{"version":"15.8"}}}`))
		}))
		defer srv.Close()

		client := NewWDAClient("UDID-LEGACY", nil, WDAEndpoint{WDAURL: srv.URL})
		st, err := client.ProbeStatus(context.Background())
		if err != nil {
			t.Fatalf("ProbeStatus() legacy unexpected error: %v", err)
		}
		if !st.Reachable || st.SessionID != "legacy_sess" {
			t.Fatalf("expected legacy WDA without ready field to be reachable, got %+v", st)
		}
	})
}

func TestWDAClient_EnsureSessionWindowSizeRetryBackoff(t *testing.T) {
	t.Run("recovers_on_third_attempt_for_pro_max", func(t *testing.T) {
		var screenAttempts atomic.Int32
		var winAttempts atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/status":
				_, _ = w.Write([]byte(`{"sessionId":"promax_sess","value":{"ready":true,"os":{"version":"18.1"}}}`))
			case "/wda/screen":
				n := screenAttempts.Add(1)
				if n == 1 {
					http.Error(w, "transient error", http.StatusInternalServerError)
					return
				}
				if n == 2 {
					// Transient 0x0 during springboard boot
					_, _ = w.Write([]byte(`{"value":{"screenSize":{"width":0,"height":0},"statusBarSize":{"width":0,"height":0}}}`))
					return
				}
				// Attempt 3 succeeds with iPhone 16 Pro Max dimensions
				_, _ = w.Write([]byte(`{"value":{"screenSize":{"width":440,"height":956},"statusBarSize":{"width":440,"height":54}}}`))
			case "/session/promax_sess/window/size":
				winAttempts.Add(1)
				_, _ = w.Write([]byte(`{"value":{"width":0,"height":0}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := NewWDAClient("UDID-PROMAX", nil, WDAEndpoint{WDAURL: srv.URL})
		client.windowSizeRetryDelays = []time.Duration{2 * time.Millisecond, 4 * time.Millisecond}

		sid, err := client.EnsureSession(context.Background())
		if err != nil {
			t.Fatalf("EnsureSession() error: %v", err)
		}
		if sid != "promax_sess" {
			t.Fatalf("sid = %q, want promax_sess", sid)
		}
		if screenAttempts.Load() != 3 || winAttempts.Load() != 2 {
			t.Fatalf("expected 3 /wda/screen attempts and 2 /window/size fallbacks, got screen=%d win=%d",
				screenAttempts.Load(), winAttempts.Load())
		}
		wPt, hPt, sbPt := client.logicalWindowSize()
		if wPt != 440 || hPt != 956 || sbPt != 54 {
			t.Fatalf("expected 440x956 sb=54, got %.0fx%.0f sb=%.0f", wPt, hPt, sbPt)
		}
	})

	t.Run("recovers_via_window_size_on_retry_and_caps_at_3_attempts", func(t *testing.T) {
		var screenAttempts atomic.Int32
		var winAttempts atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/status":
				_, _ = w.Write([]byte(`{"sessionId":"ipad_sess","value":{"ready":true}}`))
			case "/wda/screen":
				screenAttempts.Add(1)
				http.Error(w, "unsupported", http.StatusNotFound)
			case "/session/ipad_sess/window/size":
				if winAttempts.Add(1) < 2 {
					_, _ = w.Write([]byte(`{"value":{"width":0,"height":0}}`))
					return
				}
				_, _ = w.Write([]byte(`{"value":{"width":820,"height":1180}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := NewWDAClient("UDID-IPAD", nil, WDAEndpoint{WDAURL: srv.URL})
		client.windowSizeRetryDelays = []time.Duration{2 * time.Millisecond, 4 * time.Millisecond}

		if _, err := client.EnsureSession(context.Background()); err != nil {
			t.Fatalf("EnsureSession() error: %v", err)
		}
		if screenAttempts.Load() != 2 || winAttempts.Load() != 2 {
			t.Fatalf("expected 2 attempts before /window/size succeeded, got screen=%d win=%d",
				screenAttempts.Load(), winAttempts.Load())
		}
		wPt, hPt, _ := client.logicalWindowSize()
		if wPt != 820 || hPt != 1180 {
			t.Fatalf("expected iPad 820x1180, got %.0fx%.0f", wPt, hPt)
		}
	})
}

func TestWDAClient_TouchAndHoldW3CActionsAndLegacyFallback(t *testing.T) {
	t.Run("prefers_w3c_actions_on_wda_7_plus", func(t *testing.T) {
		var (
			mu            sync.Mutex
			actionsCalled int
			legacyCalled  int
			gotPayload    map[string]any
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/status":
				_, _ = w.Write([]byte(`{"sessionId":"s7","value":{"ready":true}}`))
			case "/session/s7/actions":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				actionsCalled++
				gotPayload = body
				mu.Unlock()
				_, _ = w.Write([]byte(`{"value":null}`))
			case "/session/s7/wda/touchAndHold":
				mu.Lock()
				legacyCalled++
				mu.Unlock()
				_, _ = w.Write([]byte(`{"value":null}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := NewWDAClient("UDID-WDA7", nil, WDAEndpoint{WDAURL: srv.URL})
		client.wdaSessionID = "s7"

		if err := client.TouchAndHold(context.Background(), 120.5, 240.0, 1.25); err != nil {
			t.Fatalf("TouchAndHold() error: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if actionsCalled != 1 || legacyCalled != 0 {
			t.Fatalf("expected 1 /actions call and 0 legacy calls, got actions=%d legacy=%d", actionsCalled, legacyCalled)
		}
		acts := gotPayload["actions"].([]any)
		finger := acts[0].(map[string]any)
		steps := finger["actions"].([]any)
		if len(steps) != 4 {
			t.Fatalf("expected 4 W3C steps (pointerMove, pointerDown, pause, pointerUp), got %d: %+v", len(steps), steps)
		}
		if steps[0].(map[string]any)["type"] != "pointerMove" ||
			steps[1].(map[string]any)["type"] != "pointerDown" ||
			steps[2].(map[string]any)["type"] != "pause" ||
			steps[2].(map[string]any)["duration"].(float64) != 1250 ||
			steps[3].(map[string]any)["type"] != "pointerUp" {
			t.Fatalf("unexpected W3C long-press action sequence: %+v", steps)
		}
	})

	t.Run("falls_back_to_legacy_touchAndHold_on_404", func(t *testing.T) {
		var (
			mu            sync.Mutex
			actionsCalled int
			legacyCalled  int
			legacyBody    map[string]any
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/session/s4/actions":
				mu.Lock()
				actionsCalled++
				mu.Unlock()
				http.Error(w, `{"value":{"error":"unknown command"}}`, http.StatusNotFound)
			case "/session/s4/wda/touchAndHold":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				legacyCalled++
				legacyBody = body
				mu.Unlock()
				_, _ = w.Write([]byte(`{"value":null}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := NewWDAClient("UDID-WDA4", nil, WDAEndpoint{WDAURL: srv.URL})
		client.wdaSessionID = "s4"

		if err := client.TouchAndHold(context.Background(), 88, 199, 0.8); err != nil {
			t.Fatalf("TouchAndHold() fallback error: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if actionsCalled != 1 || legacyCalled != 1 {
			t.Fatalf("expected 1 /actions attempt and 1 legacy fallback, got actions=%d legacy=%d", actionsCalled, legacyCalled)
		}
		if legacyBody["x"].(float64) != 88 || legacyBody["y"].(float64) != 199 || legacyBody["duration"].(float64) != 0.8 {
			t.Fatalf("unexpected legacy touchAndHold payload: %+v", legacyBody)
		}
	})
}

func TestParseJPEGDimensionsAndStaticFrameDedup(t *testing.T) {
	img1 := makeSampleJPEG(t, 420, 880, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	w, h, ok := parseJPEGDimensions(img1)
	if !ok || w != 420 || h != 880 {
		t.Fatalf("parseJPEGDimensions() = (%d, %d, %v), want (420, 880, true)", w, h, ok)
	}
	if _, _, ok := parseJPEGDimensions([]byte("not-a-jpeg")); ok {
		t.Fatal("expected parseJPEGDimensions to reject non-JPEG bytes")
	}

	agentPipe, viewerPipe := newTestPipePair()
	defer agentPipe.Close()
	defer viewerPipe.Close()

	client := NewWDAClient("UDID-DEDUP", nil, WDAEndpoint{WDAURL: "http://127.0.0.1:8100"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := &Session{
		ctx:        ctx,
		cancel:     cancel,
		physWidth:  420,
		physHeight: 880,
		client:     client,
		pipe:       agentPipe,
	}

	// Emit identical frame twice within keepalive window: first emits ScreenMeta + JPEG, second is deduplicated.
	if err := s.emitJPEGFrame(img1); err != nil {
		t.Fatalf("first emitJPEGFrame: %v", err)
	}
	if err := s.emitJPEGFrame(img1); err != nil {
		t.Fatalf("second emitJPEGFrame: %v", err)
	}
	// Emit a distinct frame: must be emitted immediately.
	img2 := makeSampleJPEG(t, 420, 880, color.RGBA{R: 200, G: 100, B: 50, A: 255})
	if err := s.emitJPEGFrame(img2); err != nil {
		t.Fatalf("third emitJPEGFrame: %v", err)
	}

	// Expect exactly 3 frames: ScreenMeta, img1, img2 (second identical img1 skipped).
	f1, err := viewerPipe.RecvBinaryFrame(ctx)
	if err != nil {
		t.Fatalf("recv f1: %v", err)
	}
	h1, _, _ := protocol.DecodeFrame(f1)
	if h1.Type != protocol.FrameScreenMeta {
		t.Fatalf("f1 type = %v, want FrameScreenMeta", h1.Type)
	}
	f2, err := viewerPipe.RecvBinaryFrame(ctx)
	if err != nil {
		t.Fatalf("recv f2: %v", err)
	}
	h2, pl2, _ := protocol.DecodeFrame(f2)
	if h2.Type != protocol.FrameVideoJPEG || !bytes.Equal(pl2, img1) {
		t.Fatalf("f2 mismatch: type=%v len=%d", h2.Type, len(pl2))
	}
	f3, err := viewerPipe.RecvBinaryFrame(ctx)
	if err != nil {
		t.Fatalf("recv f3: %v", err)
	}
	h3, pl3, _ := protocol.DecodeFrame(f3)
	if h3.Type != protocol.FrameVideoJPEG || !bytes.Equal(pl3, img2) {
		t.Fatalf("f3 should be img2 (dedup failed): type=%v len=%d", h3.Type, len(pl3))
	}
}

func TestWDAClient_AutoRenewInvalidSessionAndGetClipboard(t *testing.T) {
	var (
		mu             sync.Mutex
		staleCalls     int
		renewedCalls   int
		createSessions int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status":
			_, _ = w.Write([]byte(`{"value":{"ready":true,"os":{"version":"18.2"}}}`))
		case "/session":
			mu.Lock()
			createSessions++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"sessionId":"fresh_sess","value":{"sessionId":"fresh_sess"}}`))
		case "/wda/screen":
			_, _ = w.Write([]byte(`{"value":{"screenSize":{"width":390,"height":844},"statusBarSize":{"width":390,"height":47}}}`))
		case "/session/stale_sess/actions":
			mu.Lock()
			staleCalls++
			mu.Unlock()
			http.Error(w, `{"value":{"error":"invalid session id","message":"Session does not exist"}}`, http.StatusNotFound)
		case "/session/fresh_sess/actions":
			mu.Lock()
			renewedCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"value":null}`))
		case "/session/fresh_sess/wda/getPasteboard":
			_, _ = w.Write([]byte(`{"value":"SGVsbG8gaU9T"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewWDAClient("UDID-RENEW", nil, WDAEndpoint{WDAURL: srv.URL})
	client.wdaSessionID = "stale_sess"

	if err := client.Tap(context.Background(), 100, 200); err != nil {
		t.Fatalf("Tap() with auto-renew failed: %v", err)
	}
	mu.Lock()
	if staleCalls != 1 || createSessions != 1 || renewedCalls != 1 {
		mu.Unlock()
		t.Fatalf("expected stale=1 create=1 renewed=1, got %d/%d/%d", staleCalls, createSessions, renewedCalls)
	}
	mu.Unlock()

	clip, err := client.GetClipboard(context.Background())
	if err != nil || clip != "Hello iOS" {
		t.Fatalf("GetClipboard() = (%q, %v), want (%q, nil)", clip, err, "Hello iOS")
	}
}

func TestWDASession_MultiTouchPinchCurveAndScrollCoalescing(t *testing.T) {
	var (
		mu             sync.Mutex
		actionPayloads []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status":
			_, _ = w.Write([]byte(`{"sessionId":"s_mt","value":{"ready":true,"sessionId":"s_mt"}}`))
		case "/wda/screen":
			_, _ = w.Write([]byte(`{"value":{"screenSize":{"width":375,"height":667}}}`))
		case "/session/s_mt/appium/settings":
			_, _ = w.Write([]byte(`{"value":{}}`))
		case "/session/s_mt/actions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			actionPayloads = append(actionPayloads, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"value":null}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewWDAClient("UDID-MT", nil, WDAEndpoint{WDAURL: srv.URL})
	agentPipe, viewerPipe := newTestPipePair()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := StartSession(ctx, SessionConfig{
		SessionID:      "ses_mt",
		Serial:         "UDID-MT",
		PhysicalWidth:  750,
		PhysicalHeight: 1334,
		Quality:        protocol.ResolveQualityPreset(protocol.QualityHD),
		Client:         client,
		Pipe:           agentPipe,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()

	// 1. Two-finger pinch gesture (pointer 1 & pointer 2 simultaneously)
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(1, protocol.TouchEvent{Action: protocol.TouchActionDown, PointerID: 1, X: 300, Y: 600, ScreenWidth: 750, ScreenHeight: 1334}))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(2, protocol.TouchEvent{Action: protocol.TouchActionDown, PointerID: 2, X: 450, Y: 700, ScreenWidth: 750, ScreenHeight: 1334}))
	time.Sleep(30 * time.Millisecond)
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(3, protocol.TouchEvent{Action: protocol.TouchActionMove, PointerID: 1, X: 200, Y: 500, ScreenWidth: 750, ScreenHeight: 1334}))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(4, protocol.TouchEvent{Action: protocol.TouchActionMove, PointerID: 2, X: 550, Y: 800, ScreenWidth: 750, ScreenHeight: 1334}))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(5, protocol.TouchEvent{Action: protocol.TouchActionUp, PointerID: 1, X: 200, Y: 500, ScreenWidth: 750, ScreenHeight: 1334}))
	_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(6, protocol.TouchEvent{Action: protocol.TouchActionUp, PointerID: 2, X: 550, Y: 800, ScreenWidth: 750, ScreenHeight: 1334}))

	// 2. Rapid burst of 4 scroll frames within 55ms -> coalesced into ONE W3C /actions scroll call
	for i := 0; i < 4; i++ {
		_ = viewerPipe.SendBinaryFrame(ctx, protocol.EncodeScrollFrame(uint64(100+i), protocol.ScrollEvent{
			X: 375, Y: 667, ScreenWidth: 750, ScreenHeight: 1334, HScroll: 0, VScroll: -10,
		}))
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(actionPayloads)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(actionPayloads) != 2 {
		t.Fatalf("expected exactly 2 /actions calls (1 multi-touch pinch + 1 coalesced scroll), got %d", len(actionPayloads))
	}
	pinchActions, _ := actionPayloads[0]["actions"].([]any)
	if len(pinchActions) != 2 {
		t.Fatalf("expected 2 parallel pointer sources for pinch, got %d", len(pinchActions))
	}
}
