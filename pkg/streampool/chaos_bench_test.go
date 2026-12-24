package streampool

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

func TestChaos_StreamPool_RapidConcurrentAttachDisconnectAndReconnect(t *testing.T) {
	var startCount atomic.Int32

	pool, err := NewPool(PoolConfig{
		IdleGracePeriod: 10 * time.Millisecond,
		ViewerQueueSize: 16,
		Starter: func(ctx context.Context, serial string, quality protocol.QualityConfig, pipe protocol.StreamPipe) (UpstreamHandle, error) {
			startCount.Add(1)
			uCtx, cancel := context.WithCancel(ctx)
			h := &fakeUpstreamHandle{cancel: cancel}
			go func() {
				_ = pipe.SendBinaryFrame(uCtx, protocol.EncodeScreenMetaFrame(1, protocol.ScreenMeta{CodedWidth: 750, CodedHeight: 1334, PhysicalWidth: 750, PhysicalHeight: 1334}))
				_ = pipe.SendBinaryFrame(uCtx, protocol.EncodeVideoFrame(protocol.FrameVideoConfig, 0, 2, []byte{0, 0, 0, 1, 0x67, 0x42}))
				_ = pipe.SendBinaryFrame(uCtx, protocol.EncodeVideoFrame(protocol.FrameVideoKeyframe, 0, 3, []byte{0, 0, 0, 1, 0x65, 0x88}))
				ticker := time.NewTicker(2 * time.Millisecond)
				defer ticker.Stop()
				seq := uint64(4)
				for {
					select {
					case <-uCtx.Done():
						return
					case <-ticker.C:
						ft := protocol.FrameVideoPFrame
						if seq%10 == 0 {
							ft = protocol.FrameVideoKeyframe
						}
						if err := pipe.SendBinaryFrame(uCtx, protocol.EncodeVideoFrame(ft, 0, seq, make([]byte, 256))); err != nil {
							return
						}
						seq++
					}
				}
			}()
			return h, nil
		},
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	// Wave 1: 16 concurrent viewers attaching, sending pings/touches, and abruptly disconnecting.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			vCtx, cancel := context.WithTimeout(context.Background(), time.Duration(25+idx*3)*time.Millisecond)
			defer cancel()
			vp := newMemViewerPipe(fmt.Sprintf("v-%d", idx))
			go func() {
				for j := 0; j < 4; j++ {
					select {
					case vp.txCh <- protocol.EncodePingFrame(uint64(j)):
					case <-vCtx.Done():
						return
					}
				}
			}()
			_ = pool.AttachViewer(vCtx, "UDID-CHAOS-1", vp, idx%3 == 0)
			_ = vp.Close()
		}(i)
	}
	wg.Wait()

	// Allow idle grace to expire and trigger reconnect on Wave 2.
	time.Sleep(40 * time.Millisecond)
	pool.StopDevice("UDID-CHAOS-1")

	vCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	vp := newMemViewerPipe("reconnect-viewer")
	_ = pool.AttachViewer(vCtx, "UDID-CHAOS-1", vp, false)
	_ = vp.Close()

	if startCount.Load() < 2 {
		t.Fatalf("expected upstream restart on reconnect wave, got startCount=%d", startCount.Load())
	}
}

func BenchmarkStreamPoolBroadcast(b *testing.B) {
	pipeCh := make(chan protocol.StreamPipe, 1)
	pool, err := NewPool(PoolConfig{
		IdleGracePeriod: time.Second,
		ViewerQueueSize: 128,
		Starter: func(ctx context.Context, _ string, _ protocol.QualityConfig, pipe protocol.StreamPipe) (UpstreamHandle, error) {
			_, cancel := context.WithCancel(ctx)
			pipeCh <- pipe
			return &fakeUpstreamHandle{cancel: cancel}, nil
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	defer pool.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Attach 4 draining viewers
	for i := 0; i < 4; i++ {
		vp := newMemViewerPipe(fmt.Sprintf("bench-v-%d", i))
		go func(p *memViewerPipe) {
			for {
				select {
				case <-p.rxCh:
				case <-p.closeCh:
					return
				}
			}
		}(vp)
		go func(p *memViewerPipe) {
			_ = pool.AttachViewer(ctx, "UDID-BENCH", p, true)
		}(vp)
	}

	up := <-pipeCh
	deadline := time.Now().Add(2 * time.Second)
	for {
		if st, ok := pool.Stats("UDID-BENCH"); ok && st.Viewers == 4 {
			break
		}
		if time.Now().After(deadline) {
			b.Fatal("timed out waiting for 4 viewers")
		}
		time.Sleep(2 * time.Millisecond)
	}

	kf := protocol.EncodeVideoFrame(protocol.FrameVideoKeyframe, 0, 1, make([]byte, 2048))
	pf := protocol.EncodeVideoFrame(protocol.FrameVideoPFrame, 0, 2, make([]byte, 1024))
	_ = up.SendBinaryFrame(ctx, kf)

	b.SetBytes(int64(len(pf)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = up.SendBinaryFrame(ctx, pf)
	}
}
