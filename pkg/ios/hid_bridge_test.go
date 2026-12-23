package ios

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestHIDTouchProvider_TCPProtocolAndCoordinateNormalization(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	var (
		mu   sync.Mutex
		reqs []HIDRequest
	)
	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					var req HIDRequest
					if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
						return
					}
					mu.Lock()
					reqs = append(reqs, req)
					mu.Unlock()
					resp := HIDResponse{
						ID:           req.ID,
						OK:           true,
						Protocol:     HIDProtocolV1,
						Firmware:     "esp32-s3-hid-1.0.0",
						Transport:    "ble",
						Capabilities: []string{"abs_pointer", "keyboard", "consumer"},
					}
					raw, _ := json.Marshal(resp)
					_, _ = c.Write(append(raw, '\n'))
				}
			}(conn)
		}
	}()

	prov, err := NewHIDTouchProvider("00008130-HID", "tcp://"+ln.Addr().String(), 1000, 2000)
	if err != nil {
		t.Fatalf("NewHIDTouchProvider: %v", err)
	}
	defer prov.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	hello, err := prov.Probe(ctx)
	if err != nil || !hello.OK || hello.Protocol != HIDProtocolV1 {
		t.Fatalf("Probe = %+v err=%v", hello, err)
	}
	if err := prov.Tap(ctx, 500, 1000); err != nil {
		t.Fatalf("Tap: %v", err)
	}
	if err := prov.Drag(ctx, 100, 1600, 100, 400, 240*time.Millisecond); err != nil {
		t.Fatalf("Drag: %v", err)
	}
	if err := prov.PressKey(ctx, 3); err != nil {
		t.Fatalf("PressKey(Home): %v", err)
	}
	if err := prov.InputText(ctx, "aerotest"); err != nil {
		t.Fatalf("InputText: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 5 {
		t.Fatalf("got %d requests, want 5: %+v", len(reqs), reqs)
	}
	// Tap (500/1000, 1000/2000) -> (5000, 5000)
	if reqs[1].Op != "tap" || reqs[1].X != 5000 || reqs[1].Y != 5000 {
		t.Fatalf("unexpected normalized tap request: %+v", reqs[1])
	}
	if reqs[2].Op != "drag" || reqs[2].X1 != 1000 || reqs[2].Y1 != 8000 || reqs[2].Y2 != 2000 {
		t.Fatalf("unexpected normalized drag request: %+v", reqs[2])
	}
	if reqs[3].Op != "key" || reqs[3].Code != "home" {
		t.Fatalf("unexpected key request: %+v", reqs[3])
	}
	if reqs[4].Op != "text" || reqs[4].Text != "aerotest" {
		t.Fatalf("unexpected text request: %+v", reqs[4])
	}
}

func TestHIDTouchProvider_WebSocketTransportAndSSRFGuard(t *testing.T) {
	if _, err := NewHIDTouchProvider("SER1", "tcp://169.254.169.254:80", 1000, 2000); err == nil {
		t.Fatal("expected SSRF link-local endpoint to be rejected")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")
		for {
			_, data, rErr := c.Read(r.Context())
			if rErr != nil {
				return
			}
			var req HIDRequest
			_ = json.Unmarshal(data, &req)
			raw, _ := json.Marshal(HIDResponse{ID: req.ID, OK: true, Protocol: HIDProtocolV1})
			if wErr := c.Write(r.Context(), websocket.MessageText, raw); wErr != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/hid"
	prov, err := NewHIDTouchProvider("SER_WS", wsURL, 1000, 2000)
	if err != nil {
		t.Fatalf("NewHIDTouchProvider(ws): %v", err)
	}
	defer prov.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := prov.DoubleTap(ctx, 250, 500); err != nil {
		t.Fatalf("DoubleTap over ws: %v", err)
	}
}

func TestHIDBridgeRegistry_PerDeviceAndEnvResolution(t *testing.T) {
	reg := NewHIDBridgeRegistry()
	env := map[string]string{
		"AEROTEST_IOS_HID_MAP":      "UDID-A=tcp://192.168.1.10:9200,UDID-B=ws://192.168.1.11:9200/hid",
		"AEROTEST_IOS_HID_ENDPOINT": "tcp://127.0.0.1:9200",
	}
	reg.getenv = func(k string) string { return env[k] }

	if ep, ok := reg.Get("udid-a"); !ok || ep != "tcp://192.168.1.10:9200" {
		t.Fatalf("Get(udid-a) = (%q, %v)", ep, ok)
	}
	if ep, ok := reg.Get("UDID-OTHER"); !ok || ep != "tcp://127.0.0.1:9200" {
		t.Fatalf("Get(UDID-OTHER) = (%q, %v)", ep, ok)
	}
	if err := reg.Set("UDID-A", "tcp://192.168.1.99:9200"); err != nil {
		t.Fatalf("Set explicit: %v", err)
	}
	if ep, ok := reg.Get("UDID-A"); !ok || ep != "tcp://192.168.1.99:9200" {
		t.Fatalf("Get(UDID-A) after explicit Set = (%q, %v)", ep, ok)
	}
}
