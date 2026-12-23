package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yingshuaichen/aero-ios/pkg/protocol"
	"github.com/yingshuaichen/aero-ios/pkg/streampool"
)

type testHandle struct{ stopped atomic.Int32 }

func (h *testHandle) Stop() error { h.stopped.Add(1); return nil }

func TestServer_EmbeddedUI_And_MultiTabWebSocketStreamPool(t *testing.T) {
	var starts atomic.Int32
	pool, err := streampool.NewPool(streampool.PoolConfig{
		IdleGracePeriod: 0,
		Starter: func(ctx context.Context, serial string, q protocol.QualityConfig, pipe protocol.StreamPipe) (streampool.UpstreamHandle, error) {
			starts.Add(1)
			go func() {
				_ = pipe.SendBinaryFrame(ctx, protocol.EncodeScreenMetaFrame(1, protocol.ScreenMeta{CodedWidth: 720, CodedHeight: 1560}))
				_ = pipe.SendBinaryFrame(ctx, protocol.EncodeVideoFrame(protocol.FrameVideoConfig, 0, 2, []byte{0, 0, 0, 1, 0x67, 0x64, 0x00, 0x28}))
				_ = pipe.SendBinaryFrame(ctx, protocol.EncodeAudioConfigFrame(3, protocol.AudioConfig{SampleRate: 48000, Channels: 2, Codec: protocol.AudioCodecPCMS16LE}))
				_ = pipe.SendBinaryFrame(ctx, protocol.EncodeVideoFrame(protocol.FrameVideoKeyframe, 0, 4, []byte{0, 0, 0, 1, 0x65, 0x88}))
			}()
			return &testHandle{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	srv, err := New(Config{Version: "0.1.0-test", Pool: pool})
	if err != nil {
		t.Fatalf("New Server: %v", err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. Embedded Web UI & health endpoint
	res, err := http.Get(ts.URL + "/")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET / failed: err=%v res=%v", err, res)
	}
	_ = res.Body.Close()

	healthRes, err := http.Get(ts.URL + "/api/v1/health")
	if err != nil || healthRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/health failed: err=%v res=%v", err, healthRes)
	}
	_ = healthRes.Body.Close()

	// 2. Open 2 concurrent WebSocket browser tabs to the same UDID -> share 1 upstream stream & both receive H.264 + 48kHz Audio headers!
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/devices/IPHONE-POOL-1/stream"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c1, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial tab 1: %v", err)
	}
	defer c1.Close(websocket.StatusNormalClosure, "done")

	for i := 0; i < 4; i++ {
		if _, _, err := c1.Read(ctx); err != nil {
			t.Fatalf("tab 1 read frame %d: %v", i, err)
		}
	}

	c2, _, err := websocket.Dial(ctx, wsURL+"?readonly=1", nil)
	if err != nil {
		t.Fatalf("dial tab 2: %v", err)
	}
	defer c2.Close(websocket.StatusNormalClosure, "done")

	want := []protocol.FrameType{
		protocol.FrameScreenMeta,
		protocol.FrameVideoConfig,
		protocol.FrameAudioConfig,
		protocol.FrameVideoKeyframe,
	}
	for i, wType := range want {
		_, raw, err := c2.Read(ctx)
		if err != nil {
			t.Fatalf("tab 2 read bootstrap frame %d: %v", i, err)
		}
		hdr, _, decErr := protocol.DecodeFrame(raw)
		if decErr != nil || hdr.Type != wType {
			t.Fatalf("tab 2 frame %d got 0x%02x (err=%v), want 0x%02x", i, hdr.Type, decErr, wType)
		}
	}

	if starts.Load() != 1 {
		t.Fatalf("expected 1 shared upstream hardware stream across 2 WS tabs, got %d", starts.Load())
	}
}
