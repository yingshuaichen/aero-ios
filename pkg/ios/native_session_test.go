package ios

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

func TestNativeAgentHelloAndLengthPrefixedFraming(t *testing.T) {
	want := NativeAgentHello{
		Version:   nativeAgentProtoVersion,
		Flags:     NativeAgentFlagH264 | NativeAgentFlagLiveTouch,
		Width:     1170,
		Height:    2532,
		ScaleX100: 300,
		Rotation:  0,
	}
	encoded := EncodeNativeAgentHello(want)
	got, err := ReadNativeAgentHello(bytes.NewReader(encoded[:]))
	if err != nil {
		t.Fatalf("ReadNativeAgentHello() error: %v", err)
	}
	if got != want || !got.SupportsH264() || !got.SupportsLiveTouch() {
		t.Fatalf("hello mismatch: got=%+v want=%+v", got, want)
	}

	raw := protocol.EncodeVideoFrame(protocol.FrameVideoKeyframe, 0, 42_000, []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x88})
	var wire bytes.Buffer
	if err := WriteNativeLengthPrefixedFrame(&wire, raw); err != nil {
		t.Fatalf("WriteNativeLengthPrefixedFrame: %v", err)
	}
	decoded, err := ReadNativeLengthPrefixedFrame(&wire)
	if err != nil {
		t.Fatalf("ReadNativeLengthPrefixedFrame: %v", err)
	}
	if !bytes.Equal(decoded, raw) {
		t.Fatalf("round-trip frame bytes mismatch")
	}
}

func TestNativeSession_H264StreamingKeyframeReplayAndBinaryControl(t *testing.T) {
	devConn, agentConn := net.Pipe()
	defer devConn.Close()

	spsPps := []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1e, 0x00, 0x00, 0x00, 0x01, 0x68, 0xce, 0x3c, 0x80}
	idr := []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x88, 0x84, 0x01}
	pframe := []byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x9a, 0x02}

	receivedDownstream := make(chan protocol.FrameType, 8)
	go func() {
		// 1. Send ATIA v1 Hello
		hello := EncodeNativeAgentHello(NativeAgentHello{
			Version:   1,
			Flags:     NativeAgentFlagH264 | NativeAgentFlagLiveTouch,
			Width:     720,
			Height:    1560,
			ScaleX100: 300,
			Rotation:  0,
		})
		_, _ = devConn.Write(hello[:])

		// 2. Stream SPS/PPS + IDR Keyframe + P-Frame
		_ = WriteNativeLengthPrefixedFrame(devConn, protocol.EncodeVideoFrame(protocol.FrameVideoConfig, 0, 1000, spsPps))
		_ = WriteNativeLengthPrefixedFrame(devConn, protocol.EncodeVideoFrame(protocol.FrameVideoKeyframe, 0, 2000, idr))
		_ = WriteNativeLengthPrefixedFrame(devConn, protocol.EncodeVideoFrame(protocol.FrameVideoPFrame, 0, 3000, pframe))

		// 3. Read downstream binary frames forwarded from viewer
		for {
			raw, err := ReadNativeLengthPrefixedFrame(devConn)
			if err != nil {
				return
			}
			if hdr, _, err := protocol.DecodeFrame(raw); err == nil {
				receivedDownstream <- hdr.Type
			}
		}
	}()

	agentPipe, viewerPipe := newTestPipePair()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := StartNativeSession(ctx, NativeSessionConfig{
		SessionID:      "ses_native_01",
		Serial:         "UDID-NATIVE-01",
		PhysicalWidth:  1170,
		PhysicalHeight: 2532,
		Quality:        protocol.ResolveQualityPreset(protocol.QualityHD),
		Dial: func(context.Context, string, uint16) (net.Conn, error) {
			return agentConn, nil
		},
		Pipe: agentPipe,
	})
	if err != nil {
		t.Fatalf("StartNativeSession() error: %v", err)
	}
	defer sess.Stop()

	// Expect initial ScreenMeta + VideoConfig + Keyframe + P-Frame in exact order.
	wantTypes := []protocol.FrameType{
		protocol.FrameScreenMeta,
		protocol.FrameVideoConfig,
		protocol.FrameVideoKeyframe,
		protocol.FrameVideoPFrame,
	}
	for i, wantType := range wantTypes {
		raw, rErr := viewerPipe.RecvBinaryFrame(ctx)
		if rErr != nil {
			t.Fatalf("recv upstream frame #%d: %v", i, rErr)
		}
		hdr, _, dErr := protocol.DecodeFrame(raw)
		if dErr != nil || hdr.Type != wantType {
			t.Fatalf("upstream frame #%d type = %v (err=%v), want %v", i, hdr.Type, dErr, wantType)
		}
	}

	// Verify RequestKeyframe replays cached ScreenMeta + SPS/PPS + IDR immediately.
	if err := sess.RequestKeyframe(ctx); err != nil {
		t.Fatalf("RequestKeyframe() error: %v", err)
	}
	for _, wantType := range []protocol.FrameType{protocol.FrameScreenMeta, protocol.FrameVideoConfig, protocol.FrameVideoKeyframe} {
		raw, rErr := viewerPipe.RecvBinaryFrame(ctx)
		if rErr != nil {
			t.Fatalf("recv replayed %v: %v", wantType, rErr)
		}
		hdr, _, _ := protocol.DecodeFrame(raw)
		if hdr.Type != wantType {
			t.Fatalf("replayed frame type = %v, want %v", hdr.Type, wantType)
		}
	}

	// Verify Ping is answered locally with Pong without hitting the device socket.
	if err := viewerPipe.SendBinaryFrame(ctx, protocol.EncodePingFrame(999_888)); err != nil {
		t.Fatalf("send ping: %v", err)
	}
	pongRaw, err := viewerPipe.RecvBinaryFrame(ctx)
	if err != nil {
		t.Fatalf("recv pong: %v", err)
	}
	pongHdr, _, _ := protocol.DecodeFrame(pongRaw)
	if pongHdr.Type != protocol.FramePong || pongHdr.TimestampUs != 999_888 {
		t.Fatalf("unexpected pong header: %+v", pongHdr)
	}

	// Verify TouchEvent is forwarded straight to the device socket.
	if err := viewerPipe.SendBinaryFrame(ctx, protocol.EncodeTouchFrame(5000, protocol.TouchEvent{
		Action: protocol.TouchActionDown, PointerID: 1, X: 360, Y: 780, ScreenWidth: 720, ScreenHeight: 1560, Pressure: 65535,
	})); err != nil {
		t.Fatalf("send touch: %v", err)
	}

	// Initial Quality frame + Touch frame must both arrive on device socket.
	gotTouch := false
	deadline := time.After(2 * time.Second)
	for !gotTouch {
		select {
		case ft := <-receivedDownstream:
			if ft == protocol.FrameTouchEvent {
				gotTouch = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for FrameTouchEvent on device socket")
		}
	}
}
