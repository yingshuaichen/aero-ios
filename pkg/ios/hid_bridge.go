package ios

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
	"github.com/coder/websocket"
)

const (
	// HIDProtocolV1 identifies AeroTest's open NDJSON hardware HID wire protocol.
	HIDProtocolV1 = "aerotest-hid/1"

	hidNormMax        = 10000
	hidDefaultTimeout = 5 * time.Second
)

// HIDRequest is a single NDJSON command sent from AeroTest Agent to an external BLE/USB HID bridge (e.g. ESP32-S3).
type HIDRequest struct {
	ID         uint64 `json:"id"`
	Op         string `json:"op"`
	X          int    `json:"x,omitempty"`
	Y          int    `json:"y,omitempty"`
	X1         int    `json:"x1,omitempty"`
	Y1         int    `json:"y1,omitempty"`
	X2         int    `json:"x2,omitempty"`
	Y2         int    `json:"y2,omitempty"`
	DurationMs int    `json:"durationMs,omitempty"`
	Steps      int    `json:"steps,omitempty"`
	Action     string `json:"action,omitempty"`
	Code       string `json:"code,omitempty"`
	Text       string `json:"text,omitempty"`
}

// HIDResponse is the NDJSON acknowledgment returned by an external HID bridge device.
type HIDResponse struct {
	ID           uint64   `json:"id"`
	OK           bool     `json:"ok"`
	Protocol     string   `json:"protocol,omitempty"`
	Firmware     string   `json:"firmware,omitempty"`
	Transport    string   `json:"transport,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// HIDBridgeRegistry stores per-device external hardware HID bridge endpoints with env fallbacks.
type HIDBridgeRegistry struct {
	mu        sync.RWMutex
	endpoints map[string]string
	getenv    func(string) string
}

// NewHIDBridgeRegistry creates an empty thread-safe HID bridge registry.
func NewHIDBridgeRegistry() *HIDBridgeRegistry {
	return &HIDBridgeRegistry{
		endpoints: make(map[string]string),
		getenv:    os.Getenv,
	}
}

// Set validates and registers an HID bridge endpoint for `udid`. Passing an empty endpoint clears it.
func (r *HIDBridgeRegistry) Set(udid, endpoint string) error {
	if r == nil {
		return nil
	}
	clean, err := protocol.ValidateIOSHIDEndpoint(endpoint)
	if err != nil {
		return err
	}
	key := strings.ToLower(strings.TrimSpace(udid))
	r.mu.Lock()
	defer r.mu.Unlock()
	if clean == "" {
		delete(r.endpoints, key)
	} else {
		r.endpoints[key] = clean
	}
	return nil
}

// Delete removes any explicitly registered HID bridge endpoint for `udid`.
func (r *HIDBridgeRegistry) Delete(udid string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	delete(r.endpoints, strings.ToLower(strings.TrimSpace(udid)))
	r.mu.Unlock()
}

// Get resolves the HID bridge endpoint for `udid`, checking explicit registry entries first,
// then AERO_IOS_HID_MAP / AEROTEST_IOS_HID_MAP (`udid1=ep1,udid2=ep2`), and finally
// AERO_IOS_HID_ENDPOINT / AEROTEST_IOS_HID_ENDPOINT.
func (r *HIDBridgeRegistry) Get(udid string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(udid))
	if r != nil {
		r.mu.RLock()
		ep, ok := r.endpoints[key]
		r.mu.RUnlock()
		if ok && ep != "" {
			return ep, true
		}
	}

	getenv := os.Getenv
	if r != nil && r.getenv != nil {
		getenv = r.getenv
	}

	if key != "" {
		for _, mapKey := range []string{"AERO_IOS_HID_MAP", "AEROTEST_IOS_HID_MAP"} {
			rawMap := strings.TrimSpace(getenv(mapKey))
			if rawMap == "" {
				continue
			}
			for _, pair := range strings.Split(rawMap, ",") {
				pair = strings.TrimSpace(pair)
				if pair == "" {
					continue
				}
				eq := strings.IndexByte(pair, '=')
				if eq <= 0 {
					continue
				}
				k := strings.ToLower(strings.TrimSpace(pair[:eq]))
				v := strings.TrimSpace(pair[eq+1:])
				if k == key {
					if valid, err := protocol.ValidateIOSHIDEndpoint(v); err == nil && valid != "" {
						return valid, true
					}
				}
			}
		}
	}

	for _, epKey := range []string{"AERO_IOS_HID_ENDPOINT", "AEROTEST_IOS_HID_ENDPOINT"} {
		if fallback := strings.TrimSpace(getenv(epKey)); fallback != "" {
			if valid, err := protocol.ValidateIOSHIDEndpoint(fallback); err == nil && valid != "" {
				return valid, true
			}
		}
	}
	return "", false
}

// HIDTouchProvider implements TouchProvider by speaking AeroTest HID Wire Protocol v1
// over TCP, WebSocket, or local USB-Serial to an external BLE/USB HID dongle (e.g., ESP32-S3).
// It provides 100% zero-signing, zero-WDA touch & key injection on iOS 13.4–26 via AssistiveTouch.
type HIDTouchProvider struct {
	serial   string
	endpoint string
	screenW  int
	screenH  int
	timeout  time.Duration

	nextID  atomic.Uint64
	tracker *liveTouchState

	ioMu   sync.Mutex
	tcpCon net.Conn
	tcpRd  *bufio.Reader
	wsCon  *websocket.Conn
	serF   *os.File
	serRd  *bufio.Reader
}

// NewHIDTouchProvider validates endpoint and creates a ready-to-use HIDTouchProvider.
func NewHIDTouchProvider(serial, endpoint string, screenW, screenH int) (*HIDTouchProvider, error) {
	validEP, err := protocol.ValidateIOSHIDEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if validEP == "" {
		return nil, errors.New("ios hid: endpoint must not be empty")
	}
	if screenW <= 0 {
		screenW = 1170
	}
	if screenH <= 0 {
		screenH = 2532
	}
	return &HIDTouchProvider{
		serial:   strings.TrimSpace(serial),
		endpoint: validEP,
		screenW:  screenW,
		screenH:  screenH,
		timeout:  hidDefaultTimeout,
		tracker:  newLiveTouchState(),
	}, nil
}

func (p *HIDTouchProvider) Name() string     { return "hid-bridge" }
func (p *HIDTouchProvider) Endpoint() string { return p.endpoint }

// Close closes any active TCP, WebSocket, or serial transport held by the provider.
func (p *HIDTouchProvider) Close() error {
	p.ioMu.Lock()
	defer p.ioMu.Unlock()
	p.resetConnLocked()
	return nil
}

func (p *HIDTouchProvider) resetConnLocked() {
	if p.tcpCon != nil {
		_ = p.tcpCon.Close()
		p.tcpCon = nil
		p.tcpRd = nil
	}
	if p.wsCon != nil {
		_ = p.wsCon.Close(websocket.StatusNormalClosure, "")
		p.wsCon = nil
	}
	if p.serF != nil {
		_ = p.serF.Close()
		p.serF = nil
		p.serRd = nil
	}
}

// Probe performs an `op: "hello"` handshake to verify bridge reachability and firmware capabilities.
func (p *HIDTouchProvider) Probe(ctx context.Context) (HIDResponse, error) {
	return p.call(ctx, HIDRequest{Op: "hello"})
}

func (p *HIDTouchProvider) normalizeXY(x, y float64) (int, int) {
	nx := int(math.Round(x * float64(hidNormMax) / float64(p.screenW)))
	ny := int(math.Round(y * float64(hidNormMax) / float64(p.screenH)))
	if nx < 0 {
		nx = 0
	} else if nx > hidNormMax {
		nx = hidNormMax
	}
	if ny < 0 {
		ny = 0
	} else if ny > hidNormMax {
		ny = hidNormMax
	}
	return nx, ny
}

func (p *HIDTouchProvider) Tap(ctx context.Context, x, y float64) error {
	nx, ny := p.normalizeXY(x, y)
	_, err := p.call(ctx, HIDRequest{Op: "tap", X: nx, Y: ny})
	return err
}

func (p *HIDTouchProvider) DoubleTap(ctx context.Context, x, y float64) error {
	nx, ny := p.normalizeXY(x, y)
	_, err := p.call(ctx, HIDRequest{Op: "double_tap", X: nx, Y: ny})
	return err
}

func (p *HIDTouchProvider) LongPress(ctx context.Context, x, y float64, duration time.Duration) error {
	if duration <= 0 {
		duration = 800 * time.Millisecond
	}
	nx, ny := p.normalizeXY(x, y)
	_, err := p.call(ctx, HIDRequest{
		Op:         "long_press",
		X:          nx,
		Y:          ny,
		DurationMs: int(duration / time.Millisecond),
	})
	return err
}

func (p *HIDTouchProvider) Drag(ctx context.Context, fromX, fromY, toX, toY float64, duration time.Duration) error {
	if duration <= 0 {
		duration = 300 * time.Millisecond
	}
	nx1, ny1 := p.normalizeXY(fromX, fromY)
	nx2, ny2 := p.normalizeXY(toX, toY)
	steps := int(duration / (16 * time.Millisecond))
	if steps < 6 {
		steps = 6
	}
	if steps > 40 {
		steps = 40
	}
	_, err := p.call(ctx, HIDRequest{
		Op:         "drag",
		X1:         nx1,
		Y1:         ny1,
		X2:         nx2,
		Y2:         ny2,
		DurationMs: int(duration / time.Millisecond),
		Steps:      steps,
	})
	return err
}

func (p *HIDTouchProvider) PressKey(ctx context.Context, keyCode uint32) error {
	code := "home"
	switch keyCode {
	case 3:
		code = "home"
	case 4:
		// Standard iOS edge-swipe back gesture works reliably over absolute HID pointer without app-specific shortcuts.
		return p.Drag(ctx, 8, float64(p.screenH)*0.5, float64(p.screenW)*0.65, float64(p.screenH)*0.5, 220*time.Millisecond)
	case 24:
		code = "volume_up"
	case 25:
		code = "volume_down"
	case 26:
		code = "power"
	case 66:
		code = "enter"
	case 67:
		code = "backspace"
	default:
		code = fmt.Sprintf("key_%d", keyCode)
	}
	_, err := p.call(ctx, HIDRequest{Op: "key", Code: code})
	return err
}

func (p *HIDTouchProvider) InputText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	_, err := p.call(ctx, HIDRequest{Op: "text", Text: text})
	return err
}

func (p *HIDTouchProvider) ClearText(ctx context.Context) error {
	_, err := p.call(ctx, HIDRequest{Op: "key", Code: "clear_text"})
	return err
}

func (p *HIDTouchProvider) HandleLiveBinaryFrame(ctx context.Context, frameType protocol.FrameType, flags uint16, payload []byte) error {
	return dispatchBinaryFrameToTouchProvider(ctx, p, p.tracker, p.screenW, p.screenH, frameType, flags, payload)
}

func (p *HIDTouchProvider) call(ctx context.Context, req HIDRequest) (HIDResponse, error) {
	req.ID = p.nextID.Add(1)
	rawReq, err := json.Marshal(req)
	if err != nil {
		return HIDResponse{}, err
	}
	rawReq = append(rawReq, '\n')

	cCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	p.ioMu.Lock()
	defer p.ioMu.Unlock()

	resp, err := p.roundTripLocked(cCtx, rawReq)
	if err != nil {
		// Reconnect once transparently on stale/dropped link.
		p.resetConnLocked()
		resp, err = p.roundTripLocked(cCtx, rawReq)
		if err != nil {
			p.resetConnLocked()
			return HIDResponse{}, fmt.Errorf("ios hid %s (%s): %w", req.Op, p.endpoint, err)
		}
	}
	if !resp.OK {
		errMsg := strings.TrimSpace(resp.Error)
		if errMsg == "" {
			errMsg = "bridge returned ok=false"
		}
		return resp, fmt.Errorf("ios hid %s rejected: %s", req.Op, errMsg)
	}
	return resp, nil
}

func (p *HIDTouchProvider) roundTripLocked(ctx context.Context, rawReq []byte) (HIDResponse, error) {
	lower := strings.ToLower(p.endpoint)
	switch {
	case strings.HasPrefix(lower, "tcp://"):
		return p.roundTripTCPLocked(ctx, rawReq)
	case strings.HasPrefix(lower, "ws://"), strings.HasPrefix(lower, "wss://"):
		return p.roundTripWSLocked(ctx, rawReq)
	case strings.HasPrefix(lower, "serial://"):
		return p.roundTripSerialLocked(ctx, rawReq)
	default:
		return HIDResponse{}, fmt.Errorf("unsupported HID endpoint %q", p.endpoint)
	}
}

func (p *HIDTouchProvider) roundTripTCPLocked(ctx context.Context, rawReq []byte) (HIDResponse, error) {
	if p.tcpCon == nil {
		parsed, err := url.Parse(p.endpoint)
		if err != nil {
			return HIDResponse{}, err
		}
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", parsed.Host)
		if err != nil {
			return HIDResponse{}, err
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
		}
		p.tcpCon = conn
		p.tcpRd = bufio.NewReaderSize(conn, 8192)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = p.tcpCon.SetDeadline(dl)
		defer func() { _ = p.tcpCon.SetDeadline(time.Time{}) }()
	}
	if err := writeAll(p.tcpCon, rawReq); err != nil {
		return HIDResponse{}, err
	}
	line, err := p.tcpRd.ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return HIDResponse{}, err
	}
	return decodeHIDResponseLine(line)
}

func (p *HIDTouchProvider) roundTripWSLocked(ctx context.Context, rawReq []byte) (HIDResponse, error) {
	if p.wsCon == nil {
		conn, _, err := websocket.Dial(ctx, p.endpoint, nil)
		if err != nil {
			return HIDResponse{}, err
		}
		p.wsCon = conn
	}
	if err := p.wsCon.Write(ctx, websocket.MessageText, bytesTrimNL(rawReq)); err != nil {
		return HIDResponse{}, err
	}
	_, data, err := p.wsCon.Read(ctx)
	if err != nil {
		return HIDResponse{}, err
	}
	return decodeHIDResponseLine(data)
}

func (p *HIDTouchProvider) roundTripSerialLocked(ctx context.Context, rawReq []byte) (HIDResponse, error) {
	if p.serF == nil {
		devPath := strings.TrimSpace(p.endpoint[len("serial://"):])
		f, err := os.OpenFile(devPath, os.O_RDWR, 0)
		if err != nil {
			return HIDResponse{}, err
		}
		p.serF = f
		p.serRd = bufio.NewReaderSize(f, 4096)
	}
	if err := ctx.Err(); err != nil {
		return HIDResponse{}, err
	}
	if err := writeAll(p.serF, rawReq); err != nil {
		return HIDResponse{}, err
	}
	// Unblock serial read cleanly if ctx expires so p.ioMu never deadlocks on unplugged UART devices.
	type readRes struct {
		line []byte
		err  error
	}
	resCh := make(chan readRes, 1)
	f := p.serF
	rd := p.serRd
	go func() {
		line, rErr := rd.ReadBytes('\n')
		resCh <- readRes{line: line, err: rErr}
	}()
	select {
	case <-ctx.Done():
		_ = f.Close()
		p.serF = nil
		p.serRd = nil
		return HIDResponse{}, ctx.Err()
	case r := <-resCh:
		if r.err != nil && !errors.Is(r.err, io.EOF) {
			return HIDResponse{}, r.err
		}
		return decodeHIDResponseLine(r.line)
	}
}

func decodeHIDResponseLine(raw []byte) (HIDResponse, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return HIDResponse{}, errors.New("empty HID bridge response")
	}
	var wire struct {
		HIDResponse
		Proto  string   `json:"proto,omitempty"`
		Device string   `json:"device,omitempty"`
		Caps   []string `json:"caps,omitempty"`
	}
	if err := json.Unmarshal([]byte(trimmed), &wire); err != nil {
		return HIDResponse{}, fmt.Errorf("invalid HID bridge JSON %q: %w", trimmed, err)
	}
	resp := wire.HIDResponse
	if resp.Protocol == "" && wire.Proto != "" {
		resp.Protocol = wire.Proto
	}
	if resp.Firmware == "" && wire.Device != "" {
		resp.Firmware = wire.Device
	}
	if len(resp.Capabilities) == 0 && len(wire.Caps) > 0 {
		resp.Capabilities = wire.Caps
	}
	return resp, nil
}

func bytesTrimNL(b []byte) []byte {
	n := len(b)
	for n > 0 && (b[n-1] == '\n' || b[n-1] == '\r') {
		n--
	}
	return b[:n]
}
