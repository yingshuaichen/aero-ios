package ios

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

const (
	// DefaultTouchAuthSettle is the warmup pause required by iOS 27+ CoreDevice
	// universalhidservice (dtuhidd) so backboardd authorizes touch surfaces before the first tap.
	DefaultTouchAuthSettle = 500 * time.Millisecond

	serviceLockdownScreenshotr = "com.apple.mobile.screenshotr"
	dtxScreenshotChannel       = "com.apple.instruments.server.services.screenshot"
)

// UniversalHIDClient drives iOS 27+ CoreDevice `com.apple.coredevice.hid.universalhidservice`
// over a pure-Go HTTP/2 RemoteXPC tunnel with zero WDA and zero XCTest signing.
type UniversalHIDClient struct {
	serial      string
	serviceName string
	xpc         *RemoteXPCClient
	screenW     int
	screenH     int
	settleDelay time.Duration

	mu      sync.Mutex
	settled bool
	tracker *liveTouchState
}

// NewUniversalHIDClient creates a UniversalHIDClient bound to an active RemoteXPCClient.
func NewUniversalHIDClient(xpc *RemoteXPCClient, serial, serviceName string, screenW, screenH int, settleDelay time.Duration) *UniversalHIDClient {
	if strings.TrimSpace(serviceName) == "" {
		serviceName = RSDServiceUniversalHID
	}
	if screenW <= 0 {
		screenW = 1170
	}
	if screenH <= 0 {
		screenH = 2532
	}
	if settleDelay < 0 {
		settleDelay = 0
	}
	return &UniversalHIDClient{
		serial:      strings.TrimSpace(serial),
		serviceName: serviceName,
		xpc:         xpc,
		screenW:     screenW,
		screenH:     screenH,
		settleDelay: settleDelay,
		tracker:     newLiveTouchState(),
	}
}

// DialUniversalHID opens an iOS 27+ CoreDevice universal-hid-service session over RSD.
func DialUniversalHID(ctx context.Context, serial string, ep RSDTunnelEndpoint, info RSDHandshakeInfo, screenW, screenH int) (*UniversalHIDClient, error) {
	svcName, ok := info.HasAnyService(RSDServiceUniversalHID, RSDServiceUniversalHIDAlt)
	if !ok {
		return nil, fmt.Errorf("coredevice hid: %s not advertised by device %s", RSDServiceUniversalHID, serial)
	}
	xpc, err := NewRSDClient(ep).DialRemoteXPC(ctx, info, svcName)
	if err != nil {
		return nil, fmt.Errorf("coredevice hid: dial %s: %w", svcName, err)
	}
	return NewUniversalHIDClient(xpc, serial, svcName, screenW, screenH, DefaultTouchAuthSettle), nil
}

// Name returns the TouchProvider name for iOS 27+ CoreDevice Universal HID.
func (c *UniversalHIDClient) Name() string { return "coredevice-uhid" }

// Close closes the underlying RemoteXPC session.
func (c *UniversalHIDClient) Close() error {
	if c == nil || c.xpc == nil {
		return nil
	}
	return c.xpc.Close()
}

func (c *UniversalHIDClient) ensureSettled(ctx context.Context) error {
	c.mu.Lock()
	if c.settled {
		c.mu.Unlock()
		return nil
	}
	delay := c.settleDelay
	c.mu.Unlock()

	_, err := c.xpc.SendReceive(ctx, map[string]any{
		"CoreDevice.featureIdentifier": c.serviceName,
		"CoreDevice.action":            "touchSessionWarmup",
		"CoreDevice.input": map[string]any{
			"surface": "primary",
		},
	})
	if err != nil {
		return fmt.Errorf("coredevice hid: warmup failed: %w", err)
	}

	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}

	c.mu.Lock()
	c.settled = true
	c.mu.Unlock()
	return nil
}

func (c *UniversalHIDClient) sendAction(ctx context.Context, action string, input map[string]any) error {
	if c == nil || c.xpc == nil {
		return errors.New("coredevice hid: client not initialized")
	}
	if err := c.ensureSettled(ctx); err != nil {
		return err
	}
	resp, err := c.xpc.SendReceive(ctx, map[string]any{
		"CoreDevice.featureIdentifier": c.serviceName,
		"CoreDevice.action":            action,
		"CoreDevice.input":             input,
	})
	if err != nil {
		return fmt.Errorf("coredevice hid %s: %w", action, err)
	}
	if errMsg, ok := resp["error"].(string); ok && strings.TrimSpace(errMsg) != "" {
		return fmt.Errorf("coredevice hid %s rejected: %s", action, errMsg)
	}
	return nil
}

func (c *UniversalHIDClient) normPoint(x, y float64) (float64, float64) {
	nx := x / float64(c.screenW)
	ny := y / float64(c.screenH)
	if nx < 0 {
		nx = 0
	} else if nx > 1 {
		nx = 1
	}
	if ny < 0 {
		ny = 0
	} else if ny > 1 {
		ny = 1
	}
	return nx, ny
}

func (c *UniversalHIDClient) Tap(ctx context.Context, x, y float64) error {
	nx, ny := c.normPoint(x, y)
	return c.sendAction(ctx, "tap", map[string]any{
		"x":    x,
		"y":    y,
		"normX": nx,
		"normY": ny,
	})
}

func (c *UniversalHIDClient) DoubleTap(ctx context.Context, x, y float64) error {
	nx, ny := c.normPoint(x, y)
	return c.sendAction(ctx, "doubleTap", map[string]any{
		"x":     x,
		"y":     y,
		"normX": nx,
		"normY": ny,
		"count": int64(2),
	})
}

func (c *UniversalHIDClient) LongPress(ctx context.Context, x, y float64, duration time.Duration) error {
	if duration <= 0 {
		duration = 800 * time.Millisecond
	}
	nx, ny := c.normPoint(x, y)
	return c.sendAction(ctx, "longPress", map[string]any{
		"x":          x,
		"y":          y,
		"normX":      nx,
		"normY":      ny,
		"durationMs": int64(duration / time.Millisecond),
	})
}

func (c *UniversalHIDClient) Drag(ctx context.Context, fromX, fromY, toX, toY float64, duration time.Duration) error {
	if duration <= 0 {
		duration = 300 * time.Millisecond
	}
	nfx, nfy := c.normPoint(fromX, fromY)
	ntx, nty := c.normPoint(toX, toY)
	return c.sendAction(ctx, "drag", map[string]any{
		"fromX":      fromX,
		"fromY":      fromY,
		"toX":        toX,
		"toY":        toY,
		"normFromX":  nfx,
		"normFromY":  nfy,
		"normToX":    ntx,
		"normToY":    nty,
		"durationMs": int64(duration / time.Millisecond),
	})
}

func (c *UniversalHIDClient) PressKey(ctx context.Context, keyCode uint32) error {
	keyName, usagePage, usageID := mapKeyCodeToHIDUsage(keyCode)
	if keyName == "back_edge_swipe" {
		return c.Drag(ctx, 8, float64(c.screenH)*0.5, float64(c.screenW)*0.65, float64(c.screenH)*0.5, 220*time.Millisecond)
	}
	return c.sendAction(ctx, "keyPress", map[string]any{
		"key":       keyName,
		"usagePage": int64(usagePage),
		"usageId":   int64(usageID),
	})
}

func (c *UniversalHIDClient) InputText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	return c.sendAction(ctx, "typeText", map[string]any{
		"text": text,
	})
}

func (c *UniversalHIDClient) ClearText(ctx context.Context) error {
	return c.sendAction(ctx, "clearText", map[string]any{
		"repeatBackspace": int64(32),
	})
}

func (c *UniversalHIDClient) HandleLiveBinaryFrame(ctx context.Context, frameType protocol.FrameType, flags uint16, payload []byte) error {
	return dispatchBinaryFrameToTouchProvider(ctx, c, c.tracker, c.screenW, c.screenH, frameType, flags, payload)
}

func mapKeyCodeToHIDUsage(keyCode uint32) (name string, usagePage uint32, usageID uint32) {
	switch keyCode {
	case 3:
		return "home", 0x0C, 0x40
	case 4:
		return "back_edge_swipe", 0x0C, 0x224
	case 24:
		return "volume_up", 0x0C, 0xE9
	case 25:
		return "volume_down", 0x0C, 0xEA
	case 26:
		return "power", 0x0C, 0x30
	case 66:
		return "enter", 0x07, 0x28
	case 67:
		return "backspace", 0x07, 0x2A
	default:
		return fmt.Sprintf("key_%d", keyCode), 0x07, keyCode
	}
}

// CoreDeviceScreenClient captures screenshots via iOS 27+ CoreDevice
// `com.apple.coredevice.screencaptureservice` or `com.apple.coredevice.displayservice`.
type CoreDeviceScreenClient struct {
	serial      string
	serviceName string
	xpc         *RemoteXPCClient
}

// NewCoreDeviceScreenClient binds a CoreDeviceScreenClient to an open RemoteXPCClient.
func NewCoreDeviceScreenClient(xpc *RemoteXPCClient, serial, serviceName string) *CoreDeviceScreenClient {
	if strings.TrimSpace(serviceName) == "" {
		serviceName = RSDServiceScreenCapture
	}
	return &CoreDeviceScreenClient{
		serial:      strings.TrimSpace(serial),
		serviceName: serviceName,
		xpc:         xpc,
	}
}

// DialCoreDeviceScreen connects to iOS 27+ screencaptureservice / displayservice over RSD.
func DialCoreDeviceScreen(ctx context.Context, serial string, ep RSDTunnelEndpoint, info RSDHandshakeInfo) (*CoreDeviceScreenClient, error) {
	svcName, ok := info.HasAnyService(RSDServiceScreenCapture, RSDServiceDisplay)
	if !ok {
		return nil, fmt.Errorf("coredevice screen: neither %s nor %s advertised by %s", RSDServiceScreenCapture, RSDServiceDisplay, serial)
	}
	xpc, err := NewRSDClient(ep).DialRemoteXPC(ctx, info, svcName)
	if err != nil {
		return nil, fmt.Errorf("coredevice screen: dial %s: %w", svcName, err)
	}
	return NewCoreDeviceScreenClient(xpc, serial, svcName), nil
}

func (c *CoreDeviceScreenClient) Name() string { return "coredevice-display" }

func (c *CoreDeviceScreenClient) Close() error {
	if c == nil || c.xpc == nil {
		return nil
	}
	return c.xpc.Close()
}

// CaptureScreenshot requests a fresh full-resolution PNG/JPEG frame from CoreDevice screen capture.
func (c *CoreDeviceScreenClient) CaptureScreenshot(ctx context.Context) ([]byte, string, error) {
	if c == nil || c.xpc == nil {
		return nil, "", errors.New("coredevice screen: client not initialized")
	}
	resp, err := c.xpc.SendReceive(ctx, map[string]any{
		"CoreDevice.featureIdentifier": c.serviceName,
		"CoreDevice.action":            "captureScreenshot",
		"CoreDevice.input": map[string]any{
			"format": "png",
		},
	})
	if err != nil {
		return nil, "", fmt.Errorf("coredevice screen capture: %w", err)
	}
	raw, mime := extractImageBytesAndMIME(resp)
	if len(raw) == 0 {
		return nil, "", errors.New("coredevice screen capture returned empty image payload")
	}
	return raw, mime, nil
}

// CaptureScreenshotWithDTX captures a zero-WDA PNG/JPEG screenshot over an established
// Instruments/DVT DTX connection (`com.apple.instruments.server.services.screenshot`).
func CaptureScreenshotWithDTX(ctx context.Context, dtx *dtxConn) ([]byte, string, error) {
	if dtx == nil {
		return nil, "", errors.New("dvt screenshot: dtx connection is nil")
	}
	chCode, err := dtx.RequestChannel(ctx, dtxScreenshotChannel)
	if err != nil {
		return nil, "", fmt.Errorf("dvt screenshot open channel: %w", err)
	}
	msg, err := dtx.Invoke(ctx, chCode, "takeScreenshot", true)
	if err != nil {
		return nil, "", fmt.Errorf("dvt takeScreenshot: %w", err)
	}
	raw, mime := extractImageBytesAndMIME(msg.Object)
	if len(raw) == 0 && len(msg.AuxArgs) > 0 {
		raw, mime = extractImageBytesAndMIME(msg.AuxArgs[0])
	}
	if len(raw) == 0 {
		return nil, "", errors.New("dvt takeScreenshot returned empty payload")
	}
	return raw, mime, nil
}

// CaptureDVTScreenshot dials DVT over RSD (iOS 17–26) or Lockdown (iOS <= 16) and captures a screenshot without WDA.
func CaptureDVTScreenshot(ctx context.Context, serial string, usbmux *USBMuxClient, rsdRegistry *RSDTunnelRegistry) ([]byte, string, error) {
	if rsdRegistry != nil {
		if ep, ok := rsdRegistry.Get(serial); ok {
			rsdClient := NewRSDClient(ep)
			hsCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
			info, err := rsdClient.Handshake(hsCtx)
			cancel()
			if err == nil {
				if dtx, dErr := rsdClient.DialDTXService(ctx, info, RSDServiceDVTServiceHub, nil); dErr == nil {
					defer dtx.Close()
					if raw, mime, sErr := CaptureScreenshotWithDTX(ctx, dtx); sErr == nil {
						return raw, mime, nil
					}
				}
			}
		}
	}
	if usbmux != nil {
		for _, svc := range []string{serviceInstrumentsSecure, serviceInstrumentsPlain} {
			conn, err := usbmux.DialService(ctx, serial, svc)
			if err != nil {
				continue
			}
			dtx := newDTXConn(ctx, conn, nil)
			if nErr := dtx.NotifyCapabilities(ctx); nErr != nil {
				_ = dtx.Close()
				continue
			}
			raw, mime, sErr := CaptureScreenshotWithDTX(ctx, dtx)
			_ = dtx.Close()
			if sErr == nil {
				return raw, mime, nil
			}
		}
	}
	return nil, "", fmt.Errorf("dvt screenshot: unable to connect to Instruments service on %s", serial)
}

// CaptureLockdownScreenshotr performs Apple's pure-Go DeviceLink plist exchange over
// `com.apple.mobile.screenshotr` to capture a zero-WDA screenshot on iOS <= 16.
func CaptureLockdownScreenshotr(ctx context.Context, conn net.Conn) ([]byte, string, error) {
	if conn == nil {
		return nil, "", errors.New("screenshotr: conn must not be nil")
	}
	dl := time.Now().Add(8 * time.Second)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)
	defer func() { _ = conn.SetDeadline(time.Time{}) }()

	// Step 1: Read ["DLMessageVersionExchange", major, minor]
	verMsg, err := readDeviceLinkArray(conn)
	if err != nil {
		return nil, "", fmt.Errorf("screenshotr read version exchange: %w", err)
	}
	if len(verMsg) == 0 || fmt.Sprint(verMsg[0]) != "DLMessageVersionExchange" {
		return nil, "", fmt.Errorf("screenshotr unexpected handshake %v", verMsg)
	}
	verMajor := int64(300)
	if len(verMsg) >= 2 {
		if m := asInt(verMsg[1]); m > 0 {
			verMajor = int64(m)
		}
	}

	// Step 2: Reply ["DLMessageVersionExchange", "DLVersionsOk", verMajor]
	if err := writeDeviceLinkArray(conn, []any{"DLMessageVersionExchange", "DLVersionsOk", verMajor}); err != nil {
		return nil, "", fmt.Errorf("screenshotr write version ok: %w", err)
	}

	// Step 3: Read ["DLMessageDeviceReady"]
	readyMsg, err := readDeviceLinkArray(conn)
	if err != nil {
		return nil, "", fmt.Errorf("screenshotr read device ready: %w", err)
	}
	if len(readyMsg) == 0 || fmt.Sprint(readyMsg[0]) != "DLMessageDeviceReady" {
		return nil, "", fmt.Errorf("screenshotr unexpected ready frame %v", readyMsg)
	}

	// Step 4: Send ["DLMessageProcessMessage", {"MessageType": "ScreenShotRequest"}]
	if err := writeDeviceLinkArray(conn, []any{
		"DLMessageProcessMessage",
		map[string]any{"MessageType": "ScreenShotRequest"},
	}); err != nil {
		return nil, "", fmt.Errorf("screenshotr send ScreenShotRequest: %w", err)
	}

	// Step 5: Read ["DLMessageProcessMessage", {"MessageType": "ScreenShotReply", "ScreenShotData": <bytes>}]
	replyArr, err := readDeviceLinkArray(conn)
	if err != nil {
		return nil, "", fmt.Errorf("screenshotr read ScreenShotReply: %w", err)
	}
	if len(replyArr) < 2 {
		return nil, "", fmt.Errorf("screenshotr malformed reply %v", replyArr)
	}
	raw, mime := extractImageBytesAndMIME(replyArr[1])
	if len(raw) == 0 {
		return nil, "", errors.New("screenshotr reply missing ScreenShotData")
	}
	return raw, mime, nil
}

// CaptureScreenshotrFromUSBMux dials `com.apple.mobile.screenshotr` on `serial` via Lockdown TLS.
func CaptureScreenshotrFromUSBMux(ctx context.Context, serial string, usbmux *USBMuxClient) ([]byte, string, error) {
	if usbmux == nil {
		return nil, "", errors.New("screenshotr: usbmux client not configured")
	}
	conn, err := usbmux.DialService(ctx, serial, serviceLockdownScreenshotr)
	if err != nil {
		return nil, "", fmt.Errorf("screenshotr dial: %w", err)
	}
	defer conn.Close()
	return CaptureLockdownScreenshotr(ctx, conn)
}

func writeDeviceLinkArray(w io.Writer, arr []any) error {
	payload, err := EncodeBinaryPlist(arr)
	if err != nil {
		return err
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if err := writeAll(w, hdr[:]); err != nil {
		return err
	}
	return writeAll(w, payload)
}

func readDeviceLinkArray(r io.Reader) ([]any, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > 32<<20 {
		return nil, fmt.Errorf("devicelink invalid frame length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	v, err := decodePlistAny(buf)
	if err != nil {
		return nil, err
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("devicelink expected plist array, got %T", v)
	}
	return arr, nil
}

func decodePlistAny(raw []byte) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.HasPrefix(trimmed, []byte("bplist00")) {
		return decodeBinaryPlist(trimmed)
	}
	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("plist xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local == "plist" {
			continue
		}
		return decodeXMLPlistElement(dec, se)
	}
}

// --- Shared live binary control frame translator for TouchProvider implementations ---

type liveTouchState struct {
	mu       sync.Mutex
	downAt   time.Time
	startX   float64
	startY   float64
	lastX    float64
	lastY    float64
	tracking bool
}

func newLiveTouchState() *liveTouchState {
	return &liveTouchState{}
}

func dispatchBinaryFrameToTouchProvider(
	ctx context.Context,
	tp TouchProvider,
	st *liveTouchState,
	physW, physH int,
	frameType protocol.FrameType,
	flags uint16,
	payload []byte,
) error {
	if tp == nil {
		return errors.New("ios touch: provider is nil")
	}
	if physW <= 0 {
		physW = 750
	}
	if physH <= 0 {
		physH = 1334
	}
	switch frameType {
	case protocol.FrameTouchEvent:
		if len(payload) < 12 {
			return nil
		}
		rawX := float64(binary.BigEndian.Uint16(payload[4:6]))
		rawY := float64(binary.BigEndian.Uint16(payload[6:8]))
		sw := float64(binary.BigEndian.Uint16(payload[8:10]))
		sh := float64(binary.BigEndian.Uint16(payload[10:12]))
		if sw <= 0 {
			sw = float64(physW)
		}
		if sh <= 0 {
			sh = float64(physH)
		}
		x := rawX * float64(physW) / sw
		y := rawY * float64(physH) / sh

		st.mu.Lock()
		switch flags {
		case 0: // Down
			st.tracking = true
			st.downAt = time.Now()
			st.startX, st.startY = x, y
			st.lastX, st.lastY = x, y
			st.mu.Unlock()
			return nil
		case 2: // Move
			if st.tracking {
				st.lastX, st.lastY = x, y
			}
			st.mu.Unlock()
			return nil
		case 3: // Cancel
			st.tracking = false
			st.mu.Unlock()
			return nil
		case 1: // Up
			if !st.tracking {
				st.mu.Unlock()
				return tp.Tap(ctx, x, y)
			}
			sx, sy := st.startX, st.startY
			dur := time.Since(st.downAt)
			st.tracking = false
			st.mu.Unlock()

			dist := math.Hypot(x-sx, y-sy)
			if dist < 12 {
				if dur >= 450*time.Millisecond {
					return tp.LongPress(ctx, sx, sy, dur)
				}
				return tp.Tap(ctx, sx, sy)
			}
			if dur < 80*time.Millisecond {
				dur = 180 * time.Millisecond
			}
			return tp.Drag(ctx, sx, sy, x, y, dur)
		default:
			st.mu.Unlock()
			return nil
		}

	case protocol.FrameScrollEvent:
		if len(payload) < 16 {
			return nil
		}
		rawX := float64(binary.BigEndian.Uint16(payload[0:2]))
		rawY := float64(binary.BigEndian.Uint16(payload[2:4]))
		sw := float64(binary.BigEndian.Uint16(payload[4:6]))
		sh := float64(binary.BigEndian.Uint16(payload[6:8]))
		if sw <= 0 {
			sw = float64(physW)
		}
		if sh <= 0 {
			sh = float64(physH)
		}
		hDelta := float64(int32(binary.BigEndian.Uint32(payload[8:12]))) * 2.5
		vDelta := float64(int32(binary.BigEndian.Uint32(payload[12:16]))) * 2.5
		x1 := rawX * float64(physW) / sw
		y1 := rawY * float64(physH) / sh
		x2 := math.Max(10, math.Min(float64(physW-10), x1+hDelta))
		y2 := math.Max(10, math.Min(float64(physH-10), y1+vDelta))
		return tp.Drag(ctx, x1, y1, x2, y2, 160*time.Millisecond)

	case protocol.FrameKeyEvent:
		if flags == 1 || len(payload) < 4 {
			return nil
		}
		keyCode := binary.BigEndian.Uint32(payload[0:4])
		return tp.PressKey(ctx, keyCode)

	case protocol.FrameTextInject:
		if len(payload) == 0 {
			return nil
		}
		return tp.InputText(ctx, string(payload))
	}
	return nil
}
