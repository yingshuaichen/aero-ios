package ios

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

func startMockRemoteXPCServer(t *testing.T, handler func(body map[string]any) map[string]any) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				preface := make([]byte, len(http2ClientPreface))
				if _, err := io.ReadFull(c, preface); err != nil {
					return
				}
				_ = writeHTTP2Frame(c, http2Frame{Type: http2FrameSettings, StreamID: 0})
				for {
					f, err := readHTTP2Frame(c)
					if err != nil {
						return
					}
					if f.Type != http2FrameData || len(f.Payload) < 24 {
						continue
					}
					msgID, _, body, decErr := DecodeXPCMessage(f.Payload)
					if decErr != nil || body == nil || msgID == 0 {
						continue
					}
					reply := handler(body)
					if reply == nil {
						reply = map[string]any{"ok": true}
					}
					raw, _ := EncodeXPCMessage(msgID, 0x00000101, reply)
					_ = writeHTTP2Frame(c, http2Frame{
						Type:     http2FrameData,
						StreamID: remoteXPCStreamReply,
						Payload:  raw,
					})
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func TestUniversalHIDClient_WarmupAndActions(t *testing.T) {
	var (
		mu      sync.Mutex
		actions []string
	)
	addr, stop := startMockRemoteXPCServer(t, func(body map[string]any) map[string]any {
		mu.Lock()
		if act, ok := body["CoreDevice.action"].(string); ok {
			actions = append(actions, act)
		}
		mu.Unlock()
		return map[string]any{"ok": true}
	})
	defer stop()

	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	xpc, err := NewRemoteXPCClient(conn)
	if err != nil {
		t.Fatalf("NewRemoteXPCClient: %v", err)
	}
	defer xpc.Close()

	hid := NewUniversalHIDClient(xpc, "00008140-IOS27", RSDServiceUniversalHID, 1170, 2532, 15*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	start := time.Now()
	if err := hid.Tap(ctx, 500, 900); err != nil {
		t.Fatalf("Tap: %v", err)
	}
	if time.Since(start) < 10*time.Millisecond {
		t.Fatal("expected first tap to honor TOUCH_AUTH_SETTLE warmup")
	}
	if err := hid.DoubleTap(ctx, 500, 900); err != nil {
		t.Fatalf("DoubleTap: %v", err)
	}
	if err := hid.LongPress(ctx, 500, 900, 600*time.Millisecond); err != nil {
		t.Fatalf("LongPress: %v", err)
	}
	if err := hid.Drag(ctx, 100, 1800, 100, 400, 250*time.Millisecond); err != nil {
		t.Fatalf("Drag: %v", err)
	}
	if err := hid.PressKey(ctx, 3); err != nil {
		t.Fatalf("PressKey(Home): %v", err)
	}
	if err := hid.InputText(ctx, "hello"); err != nil {
		t.Fatalf("InputText: %v", err)
	}
	// Live binary touch Down + Up -> Tap
	var downPayload [14]byte
	binary.BigEndian.PutUint16(downPayload[4:6], 300)
	binary.BigEndian.PutUint16(downPayload[6:8], 600)
	binary.BigEndian.PutUint16(downPayload[8:10], 1170)
	binary.BigEndian.PutUint16(downPayload[10:12], 2532)
	if err := hid.HandleLiveBinaryFrame(ctx, protocol.FrameTouchEvent, 0, downPayload[:]); err != nil {
		t.Fatalf("HandleLiveBinaryFrame(Down): %v", err)
	}
	if err := hid.HandleLiveBinaryFrame(ctx, protocol.FrameTouchEvent, 1, downPayload[:]); err != nil {
		t.Fatalf("HandleLiveBinaryFrame(Up): %v", err)
	}

	mu.Lock()
	got := append([]string(nil), actions...)
	mu.Unlock()

	want := []string{"touchSessionWarmup", "tap", "doubleTap", "longPress", "drag", "keyPress", "typeText", "tap"}
	if len(got) != len(want) {
		t.Fatalf("actions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("actions[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

func TestCoreDeviceScreenClient_CaptureScreenshot(t *testing.T) {
	fakePNG := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x01, 0x02, 0x03}
	addr, stop := startMockRemoteXPCServer(t, func(body map[string]any) map[string]any {
		return map[string]any{"imageData": fakePNG}
	})
	defer stop()

	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	xpc, err := NewRemoteXPCClient(conn)
	if err != nil {
		t.Fatalf("NewRemoteXPCClient: %v", err)
	}
	defer xpc.Close()

	sc := NewCoreDeviceScreenClient(xpc, "00008140-IOS27", RSDServiceScreenCapture)
	raw, mime, err := sc.CaptureScreenshot(context.Background())
	if err != nil {
		t.Fatalf("CaptureScreenshot: %v", err)
	}
	if mime != "image/png" || !bytes.Equal(raw, fakePNG) {
		t.Fatalf("unexpected screenshot: mime=%q len=%d", mime, len(raw))
	}
}

func TestDVTScreenshot_TakeScreenshot(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	fakePNG := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0xaa, 0xbb, 0xcc}
	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		var srvDTX atomic.Pointer[dtxConn]
		d := newDTXConn(context.Background(), conn, func(msg dtxIncomingMsg) {
			dCur := srvDTX.Load()
			for dCur == nil {
				time.Sleep(time.Millisecond)
				dCur = srvDTX.Load()
			}
			switch msg.Selector {
			case "_requestChannelWithCode:identifier:":
				if msg.ExpectsReply {
					_ = dCur.SendReply(msg, nil)
				}
			case "takeScreenshot":
				if msg.ExpectsReply {
					_ = dCur.SendReply(msg, fakePNG)
				}
			default:
				if msg.ExpectsReply {
					_ = dCur.SendReply(msg, nil)
				}
			}
		})
		srvDTX.Store(d)
	}()

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	dtx := newDTXConn(ctx, conn, nil)
	defer dtx.Close()
	if err := dtx.NotifyCapabilities(ctx); err != nil {
		t.Fatalf("NotifyCapabilities: %v", err)
	}
	raw, mime, err := CaptureScreenshotWithDTX(ctx, dtx)
	if err != nil {
		t.Fatalf("CaptureScreenshotWithDTX: %v", err)
	}
	if mime != "image/png" || !bytes.Equal(raw, fakePNG) {
		t.Fatalf("unexpected DVT screenshot: mime=%q raw=%x", mime, raw)
	}
}

func TestLockdownScreenshotr_DeviceLinkHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	fakeJPEG := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46, 0x49, 0x46}
	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		defer conn.Close()
		_ = writeDeviceLinkArray(conn, []any{"DLMessageVersionExchange", int64(300), int64(0)})
		_, _ = readDeviceLinkArray(conn)
		_ = writeDeviceLinkArray(conn, []any{"DLMessageDeviceReady"})
		req, rErr := readDeviceLinkArray(conn)
		if rErr != nil || len(req) < 2 {
			return
		}
		_ = writeDeviceLinkArray(conn, []any{
			"DLMessageProcessMessage",
			map[string]any{
				"MessageType":    "ScreenShotReply",
				"ScreenShotData": fakeJPEG,
			},
		})
	}()

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	defer conn.Close()

	raw, mime, err := CaptureLockdownScreenshotr(context.Background(), conn)
	if err != nil {
		t.Fatalf("CaptureLockdownScreenshotr: %v", err)
	}
	if mime != "image/jpeg" || !bytes.Equal(raw, fakeJPEG) {
		t.Fatalf("unexpected screenshotr result: mime=%q raw=%x", mime, raw)
	}
}
