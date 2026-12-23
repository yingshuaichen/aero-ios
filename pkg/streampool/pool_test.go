package streampool

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

type memViewerPipe struct {
	id      string
	rxCh    chan []byte
	txCh    chan []byte
	closed  atomic.Bool
	closeCh chan struct{}
	once    sync.Once
}

func newMemViewerPipe(id string) *memViewerPipe {
	return &memViewerPipe{
		id:      id,
		rxCh:    make(chan []byte, 256),
		txCh:    make(chan []byte, 64),
		closeCh: make(chan struct{}),
	}
}

func (m *memViewerPipe) SessionID() string { return m.id }

func (m *memViewerPipe) SendBinaryFrame(ctx context.Context, frame []byte) error {
	select {
	case <-m.closeCh:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	case m.rxCh <- frame:
		return nil
	}
}

func (m *memViewerPipe) RecvBinaryFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-m.closeCh:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	case frame := <-m.txCh:
		return frame, nil
	}
}

func (m *memViewerPipe) Close() error {
	m.once.Do(func() {
		m.closed.Store(true)
		close(m.closeCh)
	})
	return nil
}

type fakeUpstreamHandle struct {
	stopped atomic.Int32
	cancel  context.CancelFunc
}

func (f *fakeUpstreamHandle) Stop() error {
	f.stopped.Add(1)
	if f.cancel != nil {
		f.cancel()
	}
	return nil
}

func TestPool_MultiTabFanOut_LateJoinReceivesCachedGOPAndAudio(t *testing.T) {
	var starts atomic.Int32
	var handle *fakeUpstreamHandle
	pipeCh := make(chan protocol.StreamPipe, 2)

	pool, err := NewPool(PoolConfig{
		IdleGracePeriod: 0,
		Starter: func(ctx context.Context, serial string, quality protocol.QualityConfig, pipe protocol.StreamPipe) (UpstreamHandle, error) {
			starts.Add(1)
			uCtx, cancel := context.WithCancel(ctx)
			handle = &fakeUpstreamHandle{cancel: cancel}
			pipeCh <- pipe
			go func() {
				<-uCtx.Done()
			}()
			return handle, nil
		},
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	v1 := newMemViewerPipe("tab-1")
	v1Done := make(chan error, 1)
	go func() {
		v1Done <- pool.AttachViewer(context.Background(), "UDID-001", v1, false)
	}()

	var up protocol.StreamPipe
	select {
	case up = <-pipeCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream start")
	}

	// Wait until AttachViewer has registered v1 into ds.viewers before pushing
	// uncached frames (AudioPacket), preventing a race on slower CI runners.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if st, ok := pool.Stats("UDID-001"); ok && st.Viewers == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for v1 viewer registration")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Push ScreenMeta + H.264 VideoConfig + 48kHz AudioConfig + Keyframe + PFrame + AudioPacket
	_ = up.SendBinaryFrame(context.Background(), protocol.EncodeScreenMetaFrame(1, protocol.ScreenMeta{CodedWidth: 720, CodedHeight: 1560, PhysicalWidth: 1179, PhysicalHeight: 2556}))
	_ = up.SendBinaryFrame(context.Background(), protocol.EncodeVideoFrame(protocol.FrameVideoConfig, 0, 2, []byte{0, 0, 0, 1, 0x67, 0x64, 0x00, 0x28}))
	_ = up.SendBinaryFrame(context.Background(), protocol.EncodeAudioConfigFrame(3, protocol.AudioConfig{SampleRate: 48000, Channels: 2, Codec: protocol.AudioCodecPCMS16LE}))
	_ = up.SendBinaryFrame(context.Background(), protocol.EncodeVideoFrame(protocol.FrameVideoKeyframe, 0, 4, []byte{0, 0, 0, 1, 0x65, 0x88}))
	_ = up.SendBinaryFrame(context.Background(), protocol.EncodeVideoFrame(protocol.FrameVideoPFrame, 0, 5, []byte{0, 0, 0, 1, 0x41, 0x9a}))
	_ = up.SendBinaryFrame(context.Background(), protocol.EncodeAudioPacketFrame(6, make([]byte, 32)))

	// Drain v1's 6 initial frames
	for i := 0; i < 6; i++ {
		select {
		case <-v1.rxCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("v1 timed out waiting for frame %d", i)
		}
	}

	// Attach second tab — MUST NOT restart upstream, and MUST immediately receive cached ScreenMeta + VideoConfig + AudioConfig + Keyframe + PFrame!
	v2 := newMemViewerPipe("tab-2")
	v2Done := make(chan error, 1)
	go func() {
		v2Done <- pool.AttachViewer(context.Background(), "UDID-001", v2, true)
	}()

	wantTypes := []protocol.FrameType{
		protocol.FrameScreenMeta,
		protocol.FrameVideoConfig,
		protocol.FrameAudioConfig,
		protocol.FrameVideoKeyframe,
		protocol.FrameVideoPFrame,
	}
	for i, want := range wantTypes {
		select {
		case raw := <-v2.rxCh:
			hdr, _, err := protocol.DecodeFrame(raw)
			if err != nil {
				t.Fatalf("decode v2 frame %d: %v", i, err)
			}
			if hdr.Type != want {
				t.Fatalf("v2 bootstrap frame %d type = 0x%02x, want 0x%02x", i, hdr.Type, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("v2 timed out waiting for bootstrap frame %d (0x%02x)", i, want)
		}
	}

	if starts.Load() != 1 {
		t.Fatalf("expected strictly 1 upstream hardware stream across 2 tabs, got %d", starts.Load())
	}
	stats, ok := pool.Stats("UDID-001")
	if !ok || stats.Viewers != 2 || stats.VideoCodec != "h264" || !stats.HasAudioConfig {
		t.Fatalf("unexpected pool stats: ok=%v stats=%+v", ok, stats)
	}

	// Verify Ping -> Pong and interactive control routing (v1 writes touch, v2 is readOnly so blocked)
	v2.txCh <- protocol.EncodePingFrame(123456)
	select {
	case pong := <-v2.rxCh:
		hdr, _, _ := protocol.DecodeFrame(pong)
		if hdr.Type != protocol.FramePong || hdr.TimestampUs != 123456 {
			t.Fatalf("expected Pong(123456), got %+v", hdr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Pong")
	}

	touch := protocol.EncodeTouchFrame(99, protocol.TouchEvent{Action: protocol.TouchActionDown, PointerID: 1, X: 100, Y: 200, ScreenWidth: 720, ScreenHeight: 1560})
	v1.txCh <- touch
	gotCtrl, err := up.RecvBinaryFrame(context.Background())
	if err != nil || protocol.FrameType(gotCtrl[1]) != protocol.FrameTouchEvent {
		t.Fatalf("expected upstream to receive touch control frame, err=%v got=%v", err, gotCtrl)
	}

	// Closing tab-1 MUST keep tab-2 stream alive!
	_ = v1.Close()
	<-v1Done
	if handle.stopped.Load() != 0 {
		t.Fatalf("upstream must stay alive while tab-2 is still attached")
	}

	// Closing the last tab MUST cleanly tear down upstream!
	_ = v2.Close()
	<-v2Done
	if handle.stopped.Load() != 1 {
		t.Fatalf("expected upstream handle to stop after last viewer disconnected, got %d", handle.stopped.Load())
	}
}

func TestViewerSlot_BackpressureDropsPFramesButPreservesConfigs(t *testing.T) {
	slot := newViewerSlot(1, 4, false)
	slot.enqueue(protocol.EncodeScreenMetaFrame(1, protocol.ScreenMeta{CodedWidth: 720, CodedHeight: 1280}))
	slot.enqueue(protocol.EncodeVideoFrame(protocol.FrameVideoConfig, 0, 2, []byte{0, 0, 0, 1, 0x67}))
	slot.enqueue(protocol.EncodeVideoFrame(protocol.FrameVideoKeyframe, 0, 3, []byte{0, 0, 0, 1, 0x65}))
	slot.enqueue(protocol.EncodeVideoFrame(protocol.FrameVideoPFrame, 0, 4, []byte{0, 0, 0, 1, 0x41}))
	// Overflow with P-frames and AudioConfig — AudioConfig MUST survive, P-frames drop until next Keyframe.
	slot.enqueue(protocol.EncodeVideoFrame(protocol.FrameVideoPFrame, 0, 5, []byte{0, 0, 0, 1, 0x41}))
	slot.enqueue(protocol.EncodeAudioConfigFrame(6, protocol.AudioConfig{SampleRate: 48000, Channels: 2, Codec: protocol.AudioCodecPCMS16LE}))
	slot.enqueue(protocol.EncodeVideoFrame(protocol.FrameVideoKeyframe, 0, 7, []byte{0, 0, 0, 1, 0x65}))

	var types []protocol.FrameType
	for {
		f, ok := slot.pop()
		if !ok {
			break
		}
		types = append(types, protocol.FrameType(f[1]))
	}
	want := []protocol.FrameType{
		protocol.FrameScreenMeta,
		protocol.FrameVideoConfig,
		protocol.FrameAudioConfig,
		protocol.FrameVideoKeyframe,
	}
	if len(types) != len(want) {
		t.Fatalf("expected %v, got %v", want, types)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("frame[%d] = 0x%02x, want 0x%02x", i, types[i], want[i])
		}
	}
}
