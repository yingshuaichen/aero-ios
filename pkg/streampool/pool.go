package streampool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

const (
	// MaxGOPFrames caps the cached GOP ring starting from the latest 0x02 VIDEO_KEYFRAME.
	MaxGOPFrames = 60
	// MaxGOPBytes caps the cached GOP byte size at 2 MiB so late-joining tabs render instantly.
	MaxGOPBytes = 2 << 20
	// DefaultViewerQueueDepth is the per-viewer bounded frame queue depth.
	DefaultViewerQueueDepth = 128
	// DefaultIdleGracePeriod absorbs quick browser tab refreshes (F5) without tearing down
	// macOS CoreMediaIO USB Configuration 4 <-> 5 streams unnecessarily.
	DefaultIdleGracePeriod = 1500 * time.Millisecond
)

var (
	ErrPoolClosed     = errors.New("streampool: pool closed")
	ErrPipeClosed     = errors.New("streampool: pipe closed")
	ErrEmptySerial    = errors.New("streampool: device serial must not be empty")
	ErrStarterMissing = errors.New("streampool: upstream starter function must not be nil")
)

// UpstreamHandle represents one active underlying device video/audio/control stream session.
type UpstreamHandle interface {
	Stop() error
}

// UpstreamStarter starts a single hardware stream for `serial` and pumps upstream binary frames
// into `pipe.SendBinaryFrame` while reading downstream control frames from `pipe.RecvBinaryFrame`.
type UpstreamStarter func(ctx context.Context, serial string, quality protocol.QualityConfig, pipe protocol.StreamPipe) (UpstreamHandle, error)

// PoolConfig configures a multi-tab stream Pool.
type PoolConfig struct {
	Starter         UpstreamStarter
	DefaultQuality  protocol.QualityConfig
	ViewerQueueSize int
	IdleGracePeriod time.Duration
}

// StreamStats summarizes live stream health for one iOS device.
type StreamStats struct {
	Serial         string `json:"serial"`
	Viewers        int    `json:"viewers"`
	HasVideoConfig bool   `json:"hasVideoConfig"`
	HasAudioConfig bool   `json:"hasAudioConfig"`
	HasKeyframe    bool   `json:"hasKeyframe"`
	VideoCodec     string `json:"videoCodec"` // "h264" | "mjpeg" | "unknown"
	TotalFrames    uint64 `json:"totalFrames"`
	VideoKeyframes uint64 `json:"videoKeyframes"`
	AudioPackets   uint64 `json:"audioPackets"`
	StartedAtUnix  int64  `json:"startedAtUnix"`
}

// Pool multiplexes one upstream hardware stream per iOS UDID across arbitrarily many concurrent
// browser tabs / viewers, caching ScreenMeta, H.264 SPS/PPS VideoConfig, AudioConfig, and the
// active GOP so every newly opened tab renders cleanly without black screens.
type Pool struct {
	starter        UpstreamStarter
	defaultQuality protocol.QualityConfig
	viewerQueueSz  int
	idleGrace      time.Duration

	mu      sync.Mutex
	closed  bool
	streams map[string]*deviceStream
	nextID  atomic.Uint64
}

// NewPool creates a new multi-tab 60fps H.264 + 48kHz audio stream pool.
func NewPool(cfg PoolConfig) (*Pool, error) {
	if cfg.Starter == nil {
		return nil, ErrStarterMissing
	}
	q := cfg.DefaultQuality
	if q.MaxSize == 0 {
		q = protocol.ResolveQualityPreset(protocol.QualityOriginal)
	}
	queueSz := cfg.ViewerQueueSize
	if queueSz <= 0 {
		queueSz = DefaultViewerQueueDepth
	}
	grace := cfg.IdleGracePeriod
	if grace < 0 {
		grace = 0
	}
	return &Pool{
		starter:        cfg.Starter,
		defaultQuality: q,
		viewerQueueSz:  queueSz,
		idleGrace:      grace,
		streams:        make(map[string]*deviceStream),
	}, nil
}

// AttachViewer attaches a browser tab or binary consumer to `serial`, starting the shared
// hardware stream if not already active. Blocks until `ctx` is canceled, `viewerPipe` closes,
// or the underlying stream stops.
func (p *Pool) AttachViewer(ctx context.Context, serial string, viewerPipe protocol.StreamPipe, readOnly bool) error {
	ser := strings.TrimSpace(serial)
	if ser == "" {
		return ErrEmptySerial
	}
	if viewerPipe == nil {
		return errors.New("streampool: viewer pipe must not be nil")
	}

	ds, err := p.getOrStartStream(ser)
	if err != nil {
		return err
	}

	viewerID := p.nextID.Add(1)
	slot := newViewerSlot(viewerID, p.viewerQueueSz, readOnly)
	ds.addViewer(slot)
	defer ds.removeViewer(slot)

	return ds.serveViewer(ctx, slot, viewerPipe)
}

// Stats returns live stream statistics for `serial`, if active.
func (p *Pool) Stats(serial string) (StreamStats, bool) {
	p.mu.Lock()
	ds, ok := p.streams[strings.TrimSpace(serial)]
	p.mu.Unlock()
	if !ok || ds == nil {
		return StreamStats{}, false
	}
	return ds.stats(), true
}

// ActiveStats returns statistics for all currently active device streams.
func (p *Pool) ActiveStats() []StreamStats {
	p.mu.Lock()
	list := make([]*deviceStream, 0, len(p.streams))
	for _, ds := range p.streams {
		list = append(list, ds)
	}
	p.mu.Unlock()

	out := make([]StreamStats, 0, len(list))
	for _, ds := range list {
		out = append(out, ds.stats())
	}
	return out
}

// StopDevice immediately tears down any active shared stream for `serial`.
func (p *Pool) StopDevice(serial string) {
	ser := strings.TrimSpace(serial)
	p.mu.Lock()
	ds, ok := p.streams[ser]
	if ok {
		delete(p.streams, ser)
	}
	p.mu.Unlock()
	if ok && ds != nil {
		ds.close()
	}
}

// Close shuts down all active streams and prevents new attachments.
func (p *Pool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	all := make([]*deviceStream, 0, len(p.streams))
	for k, ds := range p.streams {
		all = append(all, ds)
		delete(p.streams, k)
	}
	p.mu.Unlock()

	for _, ds := range all {
		ds.close()
	}
	return nil
}

func (p *Pool) getOrStartStream(serial string) (*deviceStream, error) {
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, ErrPoolClosed
		}
		if existing, ok := p.streams[serial]; ok && !existing.isClosed() {
			readyCh := existing.readyCh
			existing.cancelIdleTimer()
			p.mu.Unlock()
			<-readyCh
			if existing.isClosed() {
				if existing.startErr != nil {
					return nil, existing.startErr
				}
				continue
			}
			return existing, nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		ds := &deviceStream{
			pool:        p,
			serial:      serial,
			ctx:         ctx,
			cancel:      cancel,
			startedAt:   time.Now().Unix(),
			viewers:     make(map[uint64]*viewerSlot),
			downControl: make(chan []byte, 128),
			readyCh:     make(chan struct{}),
			starting:    true,
		}
		ds.upstreamPipe = &poolUpstreamPipe{
			sessionID: fmt.Sprintf("pool-%s-%d", serial, p.nextID.Add(1)),
			stream:    ds,
		}
		p.streams[serial] = ds
		p.mu.Unlock()

		handle, err := p.starter(ctx, serial, p.defaultQuality, ds.upstreamPipe)
		if err != nil {
			ds.startErr = err
			p.removeStreamIfSame(serial, ds)
			ds.close()
			close(ds.readyCh)
			return nil, err
		}
		ds.setHandle(handle)
		close(ds.readyCh)
		return ds, nil
	}
}

func (p *Pool) removeStreamIfSame(serial string, target *deviceStream) {
	p.mu.Lock()
	if cur, ok := p.streams[serial]; ok && cur == target {
		delete(p.streams, serial)
	}
	p.mu.Unlock()
}

type deviceStream struct {
	pool         *Pool
	serial       string
	ctx          context.Context
	cancel       context.CancelFunc
	startedAt    int64
	upstreamPipe *poolUpstreamPipe
	downControl  chan []byte
	readyCh      chan struct{}
	startErr     error

	closeOnce sync.Once
	closed    atomic.Bool

	totalFrames    atomic.Uint64
	videoKeyframes atomic.Uint64
	audioPackets   atomic.Uint64

	mu             sync.Mutex
	starting       bool
	handle         UpstreamHandle
	idleTimer      *time.Timer
	viewers        map[uint64]*viewerSlot
	lastScreenMeta []byte
	lastVideoCfg   []byte
	lastAudioCfg   []byte
	lastJPEG       []byte
	gopFrames      [][]byte
	gopBytes       int
	videoCodec     string
}

func (ds *deviceStream) setHandle(h UpstreamHandle) {
	ds.mu.Lock()
	ds.starting = false
	alreadyClosed := ds.closed.Load()
	if !alreadyClosed {
		ds.handle = h
	}
	ds.mu.Unlock()
	if alreadyClosed && h != nil {
		_ = h.Stop()
	}
}

func (ds *deviceStream) isClosed() bool {
	return ds.closed.Load()
}

func (ds *deviceStream) cancelIdleTimer() {
	ds.mu.Lock()
	if ds.idleTimer != nil {
		ds.idleTimer.Stop()
		ds.idleTimer = nil
	}
	ds.mu.Unlock()
}

func (ds *deviceStream) close() {
	ds.closeOnce.Do(func() {
		ds.closed.Store(true)
		ds.cancel()

		ds.mu.Lock()
		if ds.idleTimer != nil {
			ds.idleTimer.Stop()
			ds.idleTimer = nil
		}
		h := ds.handle
		ds.handle = nil
		viewers := make([]*viewerSlot, 0, len(ds.viewers))
		for id, v := range ds.viewers {
			viewers = append(viewers, v)
			delete(ds.viewers, id)
		}
		ds.mu.Unlock()

		ds.pool.removeStreamIfSame(ds.serial, ds)
		for _, v := range viewers {
			v.close()
		}
		if h != nil {
			_ = h.Stop()
		}
	})
}

func (ds *deviceStream) addViewer(slot *viewerSlot) {
	ds.mu.Lock()
	if ds.closed.Load() {
		ds.mu.Unlock()
		slot.close()
		return
	}
	if ds.idleTimer != nil {
		ds.idleTimer.Stop()
		ds.idleTimer = nil
	}

	// Prime the newly attached tab immediately with cached headers + latest GOP / JPEG.
	bootstrap := make([][]byte, 0, 3+len(ds.gopFrames))
	if len(ds.lastScreenMeta) > 0 {
		bootstrap = append(bootstrap, ds.lastScreenMeta)
	}
	if len(ds.lastVideoCfg) > 0 {
		bootstrap = append(bootstrap, ds.lastVideoCfg)
	}
	if len(ds.lastAudioCfg) > 0 {
		bootstrap = append(bootstrap, ds.lastAudioCfg)
	}
	if len(ds.gopFrames) > 0 {
		bootstrap = append(bootstrap, ds.gopFrames...)
	} else if len(ds.lastJPEG) > 0 {
		bootstrap = append(bootstrap, ds.lastJPEG)
	}
	ds.viewers[slot.id] = slot
	ds.mu.Unlock()

	for _, frame := range bootstrap {
		slot.enqueue(frame)
	}
}

func (ds *deviceStream) removeViewer(slot *viewerSlot) {
	slot.close()

	var stopNow bool
	ds.mu.Lock()
	delete(ds.viewers, slot.id)
	remaining := len(ds.viewers)
	if remaining == 0 && !ds.starting && !ds.closed.Load() {
		if ds.pool.idleGrace <= 0 {
			ds.closed.Store(true)
			stopNow = true
		} else {
			if ds.idleTimer != nil {
				ds.idleTimer.Stop()
			}
			ds.idleTimer = time.AfterFunc(ds.pool.idleGrace, func() {
				ds.mu.Lock()
				shouldClose := len(ds.viewers) == 0 && !ds.starting && !ds.closed.Load()
				if shouldClose {
					ds.closed.Store(true)
				}
				ds.mu.Unlock()
				if shouldClose {
					ds.close()
				}
			})
		}
	}
	ds.mu.Unlock()

	if stopNow {
		ds.close()
	}
}

func (ds *deviceStream) broadcastUpstream(frame []byte) {
	if len(frame) < protocol.FrameHeaderSize || ds.closed.Load() {
		return
	}
	cloned := bytes.Clone(frame)
	ft := protocol.FrameType(cloned[1])
	ds.totalFrames.Add(1)

	ds.mu.Lock()
	switch ft {
	case protocol.FrameScreenMeta:
		ds.lastScreenMeta = cloned
	case protocol.FrameVideoConfig:
		ds.lastVideoCfg = cloned
		ds.videoCodec = "h264"
		ds.lastJPEG = nil
	case protocol.FrameAudioConfig:
		ds.lastAudioCfg = cloned
	case protocol.FrameVideoKeyframe:
		ds.videoKeyframes.Add(1)
		ds.videoCodec = "h264"
		ds.lastJPEG = nil
		ds.gopFrames = [][]byte{cloned}
		ds.gopBytes = len(cloned)
	case protocol.FrameVideoPFrame:
		if len(ds.gopFrames) > 0 && len(ds.gopFrames) < MaxGOPFrames && ds.gopBytes+len(cloned) <= MaxGOPBytes {
			ds.gopFrames = append(ds.gopFrames, cloned)
			ds.gopBytes += len(cloned)
		}
	case protocol.FrameVideoJPEG:
		ds.videoCodec = "mjpeg"
		ds.lastVideoCfg = nil
		ds.lastJPEG = cloned
		ds.gopFrames = nil
		ds.gopBytes = 0
	case protocol.FrameAudioPacket:
		ds.audioPackets.Add(1)
	}

	viewers := make([]*viewerSlot, 0, len(ds.viewers))
	for _, v := range ds.viewers {
		viewers = append(viewers, v)
	}
	ds.mu.Unlock()

	for _, v := range viewers {
		v.enqueue(cloned)
	}
}

func (ds *deviceStream) sendControl(ctx context.Context, frame []byte) {
	if ds.closed.Load() || len(frame) == 0 {
		return
	}
	cloned := bytes.Clone(frame)
	select {
	case ds.downControl <- cloned:
	case <-ctx.Done():
	case <-ds.ctx.Done():
	default:
		// Drop oldest stale control frame if downstream channel is momentarily saturated.
		select {
		case <-ds.downControl:
		default:
		}
		select {
		case ds.downControl <- cloned:
		default:
		}
	}
}

func (ds *deviceStream) serveViewer(ctx context.Context, slot *viewerSlot, viewerPipe protocol.StreamPipe) error {
	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stopOnStreamClose := context.AfterFunc(ds.ctx, func() {
		cancel()
		_ = viewerPipe.Close()
	})
	defer stopOnStreamClose()

	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)

	// Writer: Pool -> Browser Viewer
	go func() {
		defer wg.Done()
		for {
			if frame, ok := slot.pop(); ok {
				if err := viewerPipe.SendBinaryFrame(serveCtx, frame); err != nil {
					errCh <- err
					return
				}
				continue
			}
			select {
			case <-serveCtx.Done():
				errCh <- serveCtx.Err()
				return
			case <-slot.closedCh:
				errCh <- io.EOF
				return
			case <-slot.wakeCh:
			}
		}
	}()

	// Reader: Browser Viewer -> Pool / Upstream Control
	go func() {
		defer wg.Done()
		for {
			frame, err := viewerPipe.RecvBinaryFrame(serveCtx)
			if err != nil {
				errCh <- err
				return
			}
			if len(frame) < protocol.FrameHeaderSize {
				continue
			}
			hdr, _, decErr := protocol.DecodeFrame(frame)
			if decErr != nil {
				continue
			}
			if hdr.Type == protocol.FramePing {
				slot.enqueue(protocol.EncodePongFrame(hdr.TimestampUs))
				continue
			}
			if slot.readOnly {
				continue
			}
			ds.sendControl(serveCtx, frame)
		}
	}()

	firstErr := <-errCh
	cancel()
	_ = viewerPipe.Close()
	wg.Wait()

	if errors.Is(firstErr, context.Canceled) || errors.Is(firstErr, io.EOF) {
		return nil
	}
	return firstErr
}

func (ds *deviceStream) stats() StreamStats {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	codec := ds.videoCodec
	if codec == "" {
		codec = "unknown"
	}
	return StreamStats{
		Serial:         ds.serial,
		Viewers:        len(ds.viewers),
		HasVideoConfig: len(ds.lastVideoCfg) > 0,
		HasAudioConfig: len(ds.lastAudioCfg) > 0,
		HasKeyframe:    len(ds.gopFrames) > 0 || len(ds.lastJPEG) > 0,
		VideoCodec:     codec,
		TotalFrames:    ds.totalFrames.Load(),
		VideoKeyframes: ds.videoKeyframes.Load(),
		AudioPackets:   ds.audioPackets.Load(),
		StartedAtUnix:  ds.startedAt,
	}
}

type poolUpstreamPipe struct {
	sessionID string
	stream    *deviceStream
}

func (p *poolUpstreamPipe) SessionID() string {
	return p.sessionID
}

func (p *poolUpstreamPipe) SendBinaryFrame(ctx context.Context, frame []byte) error {
	if p.stream.isClosed() {
		return ErrPipeClosed
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	p.stream.broadcastUpstream(frame)
	return nil
}

func (p *poolUpstreamPipe) RecvBinaryFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.stream.ctx.Done():
		return nil, io.EOF
	case frame := <-p.stream.downControl:
		return frame, nil
	}
}

func (p *poolUpstreamPipe) Close() error {
	p.stream.close()
	return nil
}

type viewerSlot struct {
	id       uint64
	maxDepth int
	readOnly bool
	wakeCh   chan struct{}
	closedCh chan struct{}

	mu              sync.Mutex
	queue           [][]byte
	droppingPFrames bool
	closeOnce       sync.Once
}

func newViewerSlot(id uint64, maxDepth int, readOnly bool) *viewerSlot {
	return &viewerSlot{
		id:       id,
		maxDepth: maxDepth,
		readOnly: readOnly,
		wakeCh:   make(chan struct{}, 1),
		closedCh: make(chan struct{}),
		queue:    make([][]byte, 0, maxDepth),
	}
}

func (v *viewerSlot) close() {
	v.closeOnce.Do(func() {
		close(v.closedCh)
	})
}

func (v *viewerSlot) signalWakeLocked() {
	select {
	case v.wakeCh <- struct{}{}:
	default:
	}
}

func (v *viewerSlot) pop() ([]byte, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.queue) == 0 {
		return nil, false
	}
	frame := v.queue[0]
	v.queue[0] = nil
	v.queue = v.queue[1:]
	if len(v.queue) == 0 {
		v.queue = v.queue[:0]
	}
	return frame, true
}

func isCriticalControlOrConfig(ft protocol.FrameType) bool {
	switch ft {
	case protocol.FrameScreenMeta,
		protocol.FrameVideoConfig,
		protocol.FrameAudioConfig,
		protocol.FrameClipboardEvent,
		protocol.FramePong:
		return true
	default:
		return false
	}
}

func (v *viewerSlot) enqueue(frame []byte) {
	if len(frame) < protocol.FrameHeaderSize {
		return
	}
	ft := protocol.FrameType(frame[1])

	v.mu.Lock()
	defer v.mu.Unlock()

	if v.droppingPFrames {
		if ft == protocol.FrameVideoPFrame || ft == protocol.FrameAudioPacket {
			return
		}
		if ft == protocol.FrameVideoKeyframe || ft == protocol.FrameVideoJPEG {
			v.droppingPFrames = false
		}
	}

	if len(v.queue) >= v.maxDepth {
		if ft == protocol.FrameAudioPacket {
			return
		}
		if ft == protocol.FrameVideoPFrame {
			v.droppingPFrames = true
			return
		}
		evictedVideo := false
		keep := 0
		for _, item := range v.queue {
			if len(item) >= protocol.FrameHeaderSize && isCriticalControlOrConfig(protocol.FrameType(item[1])) {
				v.queue[keep] = item
				keep++
			} else if len(item) >= protocol.FrameHeaderSize {
				it := protocol.FrameType(item[1])
				if it == protocol.FrameVideoKeyframe || it == protocol.FrameVideoPFrame {
					evictedVideo = true
				}
			}
		}
		for i := keep; i < len(v.queue); i++ {
			v.queue[i] = nil
		}
		v.queue = v.queue[:keep]
		if evictedVideo && ft != protocol.FrameVideoKeyframe && ft != protocol.FrameVideoJPEG {
			v.droppingPFrames = true
		}
		if len(v.queue) >= v.maxDepth {
			v.queue = v.queue[1:]
		}
	}

	v.queue = append(v.queue, frame)
	v.signalWakeLocked()
}
