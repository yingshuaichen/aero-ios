package ios

import (
	"bytes"
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

func TestAXAuditClient_DumpUIHierarchyCycleSafeAndScreenshot(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	fakePNG := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d}

	elements := []nsKeyedCustomObject{
		{
			ClassName: "AXAuditInspectorFocus_v1",
			Fields: map[string]any{
				"CaptionText_v1":       "Login",
				"ElementIdentifier_v1": "btn_login",
				"ElementType_v1":       "Button",
				"ElementFrame_v1":      "{{20, 400}, {350, 50}}",
				"BundleID":             "com.example.shop",
				"Element_v1":           []byte("elem-1"),
			},
		},
		{
			ClassName: "AXAuditInspectorFocus_v1",
			Fields: map[string]any{
				"CaptionText_v1":       "Welcome Back",
				"ElementIdentifier_v1": "lbl_welcome",
				"ElementType_v1":       "StaticText",
				"ElementFrame_v1":      "{{20, 100}, {350, 40}}",
				"BundleID":             "com.example.shop",
				"Element_v1":           []byte("elem-2"),
			},
		},
	}

	var (
		mu              sync.Mutex
		disabledCleanup bool
		stepIdx         int
		srvDTX          atomic.Pointer[dtxConn]
	)

	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		srvCtx := context.Background()
		d := newDTXConn(srvCtx, conn, func(msg dtxIncomingMsg) {
			dCur := srvDTX.Load()
			for dCur == nil {
				time.Sleep(time.Millisecond)
				dCur = srvDTX.Load()
			}
			switch msg.Selector {
			case "deviceInspectorSetMonitoredEventType:":
				if len(msg.AuxArgs) > 0 && asInt(msg.AuxArgs[0]) == 0 {
					mu.Lock()
					disabledCleanup = true
					mu.Unlock()
				}
			case "deviceInspectorMoveWithOptions:":
				mu.Lock()
				cur := elements[stepIdx%len(elements)]
				stepIdx++
				mu.Unlock()
				_, _ = dCur.Invoke(context.Background(), 0, "hostInspectorCurrentElementChanged:", false, dtxObjArg(cur))
			case "deviceCaptureScreenshot":
				if msg.ExpectsReply {
					_ = dCur.SendReply(msg, map[string]any{
						"imageData": fakePNG,
					})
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

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := NewAXAuditClientFromConn(ctx, conn, "00008130-TEST-AX", "direct")
	if err != nil {
		t.Fatalf("NewAXAuditClientFromConn: %v", err)
	}
	defer client.Close()

	res, err := client.DumpUIHierarchy(ctx, 1170, 2532)
	if err != nil {
		t.Fatalf("DumpUIHierarchy: %v", err)
	}
	if res.DumpSource != protocol.UIDumpSourceAXAudit {
		t.Fatalf("DumpSource = %q, want %q", res.DumpSource, protocol.UIDumpSourceAXAudit)
	}
	if res.WindowTitle != "com.example.shop" {
		t.Fatalf("WindowTitle = %q, want com.example.shop", res.WindowTitle)
	}
	if len(res.Root.Children) != 2 {
		t.Fatalf("got %d children, want 2 (cycle detection should stop on repeat)", len(res.Root.Children))
	}
	// Sorted top-to-bottom: Welcome Back (y=100) before Login (y=400).
	if res.Root.Children[0].Text != "Welcome Back" || res.Root.Children[1].Text != "Login" {
		t.Fatalf("unexpected children order: %+v", res.Root.Children)
	}
	if res.Root.Children[1].ClassName != "XCUIElementTypeButton" || res.Root.Children[1].Locators.SemanticFingerprint == "" {
		t.Fatalf("expected locator-enriched button node, got %+v", res.Root.Children[1])
	}
	// Verify scaling (370pt max right vs 1170px width -> ~3x scale).
	if res.Root.Children[1].Bounds.Top < 1000 {
		t.Fatalf("expected physical pixel scaling (~3x), got bounds %+v", res.Root.Children[1].Bounds)
	}

	// Wait briefly for deferred cleanup message to arrive at mock daemon.
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	cleaned := disabledCleanup
	mu.Unlock()
	if !cleaned {
		t.Fatal("expected deferred deviceInspectorSetMonitoredEventType:(0) cleanup to run")
	}

	shot, mime, err := client.CaptureScreenshot(ctx)
	if err != nil {
		t.Fatalf("CaptureScreenshot: %v", err)
	}
	if mime != "image/png" || !bytes.Equal(shot, fakePNG) {
		t.Fatalf("unexpected screenshot: mime=%q bytes=%x", mime, shot)
	}
}
