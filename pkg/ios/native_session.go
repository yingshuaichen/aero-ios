package ios

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

const (
	// DefaultNativeAgentPort is the TCP port exposed on-device by AeroTest-iOS-Agent over usbmuxd.
	DefaultNativeAgentPort = 8200

	nativeAgentMagic        = "ATIA"
	nativeAgentProtoVersion = uint8(1)
	nativeAgentHelloSize    = 16
	nativeAgentMaxFrameSize = 16 << 20 // 16 MiB safety cap
	nativeAgentProbeTimeout = 350 * time.Millisecond

	// NativeAgentFlagH264 indicates the on-device agent streams VideoToolbox H.264 Annex-B frames.
	NativeAgentFlagH264 uint8 = 1 << 0
	// NativeAgentFlagLiveTouch indicates the on-device agent supports real-time streaming multi-touch.
	NativeAgentFlagLiveTouch uint8 = 1 << 1
	// NativeAgentFlagAutomationHTTP indicates ATIA v2 port 8100 serves full screenshot/UI-tree/actions HTTP APIs.
	NativeAgentFlagAutomationHTTP uint8 = 1 << 2
)

// NativeAgentHello carries the 16-byte handshake header sent immediately by AeroTest-iOS-Agent on connect.
type NativeAgentHello struct {
	Version   uint8
	Flags     uint8
	Width     uint16
	Height    uint16
	ScaleX100 uint16
	Rotation  uint16
}

// SupportsH264 reports whether the connected AeroTest-iOS-Agent advertises VideoToolbox H.264 streaming.
func (h NativeAgentHello) SupportsH264() bool {
	return h.Flags&NativeAgentFlagH264 != 0
}

// SupportsLiveTouch reports whether the connected AeroTest-iOS-Agent advertises live streaming touch injection.
func (h NativeAgentHello) SupportsLiveTouch() bool {
	return h.Flags&NativeAgentFlagLiveTouch != 0
}

// SupportsAutomationHTTP reports whether the connected AeroTest-iOS-Agent advertises ATIA v2 HTTP automation on port 8100.
func (h NativeAgentHello) SupportsAutomationHTTP() bool {
	return h.Flags&NativeAgentFlagAutomationHTTP != 0
}

// EncodeNativeAgentHello serializes a 16-byte ATIA v1 handshake header.
func EncodeNativeAgentHello(h NativeAgentHello) [nativeAgentHelloSize]byte {
	var buf [nativeAgentHelloSize]byte
	copy(buf[0:4], nativeAgentMagic)
	ver := h.Version
	if ver == 0 {
		ver = nativeAgentProtoVersion
	}
	buf[4] = ver
	buf[5] = h.Flags
	binary.BigEndian.PutUint16(buf[6:8], h.Width)
	binary.BigEndian.PutUint16(buf[8:10], h.Height)
	binary.BigEndian.PutUint16(buf[10:12], h.ScaleX100)
	binary.BigEndian.PutUint16(buf[12:14], h.Rotation)
	return buf
}

// ReadNativeAgentHello reads and validates the 16-byte ATIA handshake header from r.
func ReadNativeAgentHello(r io.Reader) (NativeAgentHello, error) {
	var buf [nativeAgentHelloSize]byte
	if _, err := io.ReadFull(r, buf[:]); err != nil {
		return NativeAgentHello{}, fmt.Errorf("native ios agent: read hello: %w", err)
	}
	if string(buf[0:4]) != nativeAgentMagic {
		return NativeAgentHello{}, fmt.Errorf("native ios agent: unexpected magic %q", string(buf[0:4]))
	}
	if buf[4] != nativeAgentProtoVersion {
		return NativeAgentHello{}, fmt.Errorf("native ios agent: unsupported protocol version %d", buf[4])
	}
	return NativeAgentHello{
		Version:   buf[4],
		Flags:     buf[5],
		Width:     binary.BigEndian.Uint16(buf[6:8]),
		Height:    binary.BigEndian.Uint16(buf[8:10]),
		ScaleX100: binary.BigEndian.Uint16(buf[10:12]),
		Rotation:  binary.BigEndian.Uint16(buf[12:14]),
	}, nil
}

// WriteNativeLengthPrefixedFrame writes a 4-byte BigEndian length prefix followed by raw AeroTest binary frame bytes.
func WriteNativeLengthPrefixedFrame(w io.Writer, rawFrame []byte) error {
	if len(rawFrame) == 0 || len(rawFrame) > nativeAgentMaxFrameSize {
		return fmt.Errorf("native ios agent: invalid frame size %d", len(rawFrame))
	}
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(rawFrame)))
	if _, err := w.Write(lenBuf[:]); err != nil {
		return err
	}
	_, err := w.Write(rawFrame)
	return err
}

// ReadNativeLengthPrefixedFrame reads one length-prefixed AeroTest binary frame from r.
func ReadNativeLengthPrefixedFrame(r io.Reader) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n < uint32(protocol.FrameHeaderSize) || n > nativeAgentMaxFrameSize {
		return nil, fmt.Errorf("native ios agent: invalid incoming frame length %d", n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// NativeDialFunc dials a raw TCP/usbmuxd connection to AeroTest-iOS-Agent for the given serial and port.
type NativeDialFunc func(ctx context.Context, serial string, port uint16) (net.Conn, error)

// NativeSessionConfig configures an ultra-low-latency native AeroTest-iOS-Agent session
// (VideoToolbox H.264 Annex-B + direct 12-byte binary control passthrough over usbmuxd).
type NativeSessionConfig struct {
	SessionID      string
	Serial         string
	DeviceName     string
	Port           uint16
	PhysicalWidth  uint16
	PhysicalHeight uint16
	Quality        protocol.QualityConfig
	USBMux         *USBMuxClient
	Dial           NativeDialFunc // optional test/override dialer
	Pipe           protocol.StreamPipe
	EnableCMIO     bool
	CMIOHelperPath string
	OnExit         func(err error)
}

func defaultNativeDial(usbmux *USBMuxClient) NativeDialFunc {
	return func(ctx context.Context, serial string, port uint16) (net.Conn, error) {
		if usbmux != nil && strings.TrimSpace(serial) != "" {
			if conn, err := usbmux.DialSerialPort(ctx, serial, port); err == nil {
				return conn, nil
			}
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	}
}

// ProbeNativeAgent quickly tests whether AeroTest-iOS-Agent (ATIA v1) is listening on the device.
func ProbeNativeAgent(ctx context.Context, usbmux *USBMuxClient, serial string, port uint16) (NativeAgentHello, bool) {
	if port == 0 {
		port = DefaultNativeAgentPort
	}
	pCtx, cancel := context.WithTimeout(ctx, nativeAgentProbeTimeout)
	defer cancel()

	dial := defaultNativeDial(usbmux)
	conn, err := dial(pCtx, serial, port)
	if err != nil {
		return NativeAgentHello{}, false
	}
	defer conn.Close()

	if deadline, ok := pCtx.Deadline(); ok {
		_ = conn.SetReadDeadline(deadline)
	}
	hello, err := ReadNativeAgentHello(conn)
	if err != nil {
		return NativeAgentHello{}, false
	}
	return hello, true
}

// NativeSession implements agentcore.ActiveSession backed directly by AeroTest-iOS-Agent (ATIA v1).
// It forwards H.264 Annex-B NALUs and 12-byte binary control frames with zero HTTP/JSON overhead.
type NativeSession struct {
	id             string
	serial         string
	deviceName     string
	physWidth      uint16
	physHeight     uint16
	hello          NativeAgentHello
	conn           net.Conn
	pipe           protocol.StreamPipe
	enableCMIO     bool
	cmioHelperPath string
	onExit         func(err error)

	ctx             context.Context
	cancel          context.CancelFunc
	stoppedByCaller atomic.Bool
	closeOnce       sync.Once
	wg              sync.WaitGroup

	pipeWriteMu sync.Mutex
	connWriteMu sync.Mutex

	mu            sync.RWMutex
	quality       protocol.QualityConfig
	cmio          *CMIOStream
	cmioActive    atomic.Bool
	lastMeta      []byte
	lastConfig    []byte
	lastKeyframe  []byte
	lastJPEGFrame []byte
}

// StartNativeSession dials AeroTest-iOS-Agent, completes the ATIA v1 handshake, applies initial quality settings,
// and starts full-duplex binary video/control passthrough goroutines.
func StartNativeSession(ctx context.Context, cfg NativeSessionConfig) (*NativeSession, error) {
	if cfg.Pipe == nil {
		return nil, errors.New("native ios agent: Pipe must not be nil")
	}
	port := cfg.Port
	if port == 0 {
		port = DefaultNativeAgentPort
	}
	dial := cfg.Dial
	if dial == nil {
		dial = defaultNativeDial(cfg.USBMux)
	}

	dialCtx, dialCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	conn, err := dial(dialCtx, cfg.Serial, port)
	dialCancel()
	if err != nil {
		return nil, fmt.Errorf("native ios agent: dial %s:%d: %w", cfg.Serial, port, err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	_ = conn.SetReadDeadline(time.Now().Add(800 * time.Millisecond))
	hello, err := ReadNativeAgentHello(conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetReadDeadline(time.Time{})

	physW := cfg.PhysicalWidth
	physH := cfg.PhysicalHeight
	if physW == 0 {
		physW = hello.Width
	}
	if physH == 0 {
		physH = hello.Height
	}
	if physW == 0 {
		physW = 750
	}
	if physH == 0 {
		physH = 1334
	}

	sCtx, sCancel := context.WithCancel(context.Background())
	s := &NativeSession{
		id:             strings.TrimSpace(cfg.SessionID),
		serial:         strings.TrimSpace(cfg.Serial),
		deviceName:     strings.TrimSpace(cfg.DeviceName),
		physWidth:      physW,
		physHeight:     physH,
		hello:          hello,
		conn:           conn,
		pipe:           cfg.Pipe,
		enableCMIO:     cfg.EnableCMIO,
		cmioHelperPath: cfg.CMIOHelperPath,
		onExit:         cfg.OnExit,
		ctx:            sCtx,
		cancel:         sCancel,
		quality:        cfg.Quality,
	}

	// Send initial ScreenMeta immediately so viewers can lay out the stage before the first IDR arrives.
	if hello.Width > 0 && hello.Height > 0 {
		metaFrame := protocol.EncodeScreenMetaFrame(uint64(time.Now().UnixMicro()), protocol.ScreenMeta{
			Rotation:       hello.Rotation,
			CodedWidth:     hello.Width,
			CodedHeight:    hello.Height,
			PhysicalWidth:  physW,
			PhysicalHeight: physH,
		})
		s.mu.Lock()
		s.lastMeta = metaFrame
		s.mu.Unlock()
		_ = s.sendPipeFrame(ctx, metaFrame)
	}

	s.wg.Add(2)
	go s.runUpstreamLoop()
	go s.runDownstreamLoop()

	if s.enableCMIO {
		s.wg.Add(1)
		go s.runCMIOOverlayLoop()
	}

	// Push initial quality configuration to the on-device VideoToolbox encoder asynchronously
	// so startup never blocks even on unbuffered pipes or slow device sockets.
	if cfg.Quality.MaxSize > 0 || cfg.Quality.BitRate > 0 || cfg.Quality.MaxFPS > 0 {
		go func(q protocol.QualityConfig) {
			_ = s.UpdateQuality(s.ctx, q)
		}(cfg.Quality)
	}

	return s, nil
}

func (s *NativeSession) ID() string              { return s.id }
func (s *NativeSession) Serial() string          { return s.serial }
func (s *NativeSession) Hello() NativeAgentHello { return s.hello }

func (s *NativeSession) sendPipeFrame(ctx context.Context, frame []byte) error {
	s.pipeWriteMu.Lock()
	defer s.pipeWriteMu.Unlock()
	return s.pipe.SendBinaryFrame(ctx, frame)
}

func (s *NativeSession) writeDeviceFrame(rawFrame []byte) error {
	s.connWriteMu.Lock()
	defer s.connWriteMu.Unlock()
	return WriteNativeLengthPrefixedFrame(s.conn, rawFrame)
}

// UpdateQuality dynamically adjusts VideoToolbox bitrate, resolution, and FPS (CMIO + on-device agent).
func (s *NativeSession) UpdateQuality(_ context.Context, q protocol.QualityConfig) error {
	s.mu.Lock()
	s.quality = q
	cmio := s.cmio
	s.mu.Unlock()
	if cmio != nil {
		_ = cmio.UpdateQuality(q)
	}
	frame := protocol.EncodeSetQualityFrame(uint64(time.Now().UnixMicro()), q)
	return s.writeDeviceFrame(frame)
}

// RequestKeyframe replays cached ScreenMeta + SPS/PPS + IDR keyframe (or latest JPEG fallback) immediately
// so newly attached viewers or tabs recover video without waiting for the next GOP interval.
func (s *NativeSession) RequestKeyframe(ctx context.Context) error {
	s.mu.RLock()
	cmio := s.cmio
	meta := s.lastMeta
	cfg := s.lastConfig
	kf := s.lastKeyframe
	jpegFrame := s.lastJPEGFrame
	s.mu.RUnlock()

	if cmio != nil {
		return cmio.RequestKeyframe(func(frame []byte) error {
			return s.sendPipeFrame(ctx, frame)
		})
	}

	if len(meta) > 0 {
		if err := s.sendPipeFrame(ctx, meta); err != nil {
			return err
		}
	}
	if len(cfg) > 0 {
		if err := s.sendPipeFrame(ctx, cfg); err != nil {
			return err
		}
	}
	if len(kf) > 0 {
		return s.sendPipeFrame(ctx, kf)
	}
	if len(jpegFrame) > 0 {
		return s.sendPipeFrame(ctx, jpegFrame)
	}
	return nil
}

func (s *NativeSession) shutdown(unexpectedErr error) {
	s.closeOnce.Do(func() {
		s.cancel()
		s.mu.Lock()
		cmio := s.cmio
		s.cmio = nil
		s.mu.Unlock()
		s.cmioActive.Store(false)
		if cmio != nil {
			_ = cmio.Close()
		}
		_ = s.conn.Close()
		_ = s.pipe.Close()
		if !s.stoppedByCaller.Load() && s.onExit != nil {
			go s.onExit(unexpectedErr)
		}
	})
}

func (s *NativeSession) runCMIOOverlayLoop() {
	defer s.wg.Done()
	s.mu.RLock()
	q := s.quality
	s.mu.RUnlock()

	cmio, err := StartCMIOStream(s.ctx, CMIOStreamConfig{
		Serial:     s.serial,
		DeviceName: s.deviceName,
		HelperPath: s.cmioHelperPath,
		Quality:    q,
		OnFrame: func(rawFrame []byte, _ protocol.FrameHeader, _ []byte) error {
			s.cmioActive.Store(true)
			return s.sendPipeFrame(s.ctx, rawFrame)
		},
	})
	if err != nil {
		if !errors.Is(err, ErrCMIOUnavailable) && s.ctx.Err() == nil {
			log.Printf("[ios-cmio] %s ATIA native fallback to on-device stream: %v", s.serial, err)
		}
		return
	}
	log.Printf("[ios-cmio] active 60fps VideoToolbox H.264 + audio stream for %s (ATIA v2 binary touch mode)", s.serial)
	s.mu.Lock()
	s.cmio = cmio
	s.mu.Unlock()
	s.cmioActive.Store(true)

	defer func() {
		s.cmioActive.Store(false)
		s.mu.Lock()
		if s.cmio == cmio {
			s.cmio = nil
		}
		s.mu.Unlock()
		_ = cmio.Close()
	}()

	select {
	case <-cmio.Done():
	case <-s.ctx.Done():
	}
}

// Stop cleanly closes the device connection and waits for streaming loops to exit.
func (s *NativeSession) Stop() error {
	s.stoppedByCaller.Store(true)
	s.shutdown(nil)
	s.wg.Wait()
	return nil
}

func (s *NativeSession) runUpstreamLoop() {
	defer s.wg.Done()
	br := bufio.NewReaderSize(s.conn, 128*1024)

	for {
		if s.ctx.Err() != nil {
			return
		}
		raw, err := ReadNativeLengthPrefixedFrame(br)
		if err != nil {
			if s.ctx.Err() == nil {
				s.shutdown(err)
			}
			return
		}
		hdr, _, decErr := protocol.DecodeFrame(raw)
		if decErr != nil {
			continue
		}

		// When macOS CoreMediaIO is actively streaming 60fps H.264 + audio for this USB iPhone,
		// suppress duplicate on-device video frames from ATIA while keeping clipboard/control frames flowing.
		if s.cmioActive.Load() {
			switch hdr.Type {
			case protocol.FrameScreenMeta,
				protocol.FrameVideoConfig,
				protocol.FrameVideoKeyframe,
				protocol.FrameVideoPFrame,
				protocol.FrameVideoJPEG:
				continue
			}
		}

		// Cache key stream state for instant viewer fan-out & keyframe replay.
		switch hdr.Type {
		case protocol.FrameScreenMeta:
			s.mu.Lock()
			s.lastMeta = raw
			s.mu.Unlock()
		case protocol.FrameVideoConfig:
			s.mu.Lock()
			s.lastConfig = raw
			s.mu.Unlock()
		case protocol.FrameVideoKeyframe:
			s.mu.Lock()
			s.lastKeyframe = raw
			s.mu.Unlock()
		case protocol.FrameVideoJPEG:
			s.mu.Lock()
			s.lastJPEGFrame = raw
			s.mu.Unlock()
		}

		if err := s.sendPipeFrame(s.ctx, raw); err != nil {
			if s.ctx.Err() == nil {
				s.shutdown(err)
			}
			return
		}
	}
}

func (s *NativeSession) runDownstreamLoop() {
	defer s.wg.Done()

	for {
		raw, err := s.pipe.RecvBinaryFrame(s.ctx)
		if err != nil {
			if s.ctx.Err() == nil {
				s.shutdown(err)
			}
			return
		}
		hdr, _, decErr := protocol.DecodeFrame(raw)
		if decErr != nil {
			continue
		}

		if hdr.Type == protocol.FramePing {
			// Echo Pong immediately at the Agent edge without waiting for device roundtrip.
			_ = s.sendPipeFrame(s.ctx, protocol.EncodePongFrame(hdr.TimestampUs))
			continue
		}

		if err := s.writeDeviceFrame(raw); err != nil {
			if s.ctx.Err() == nil {
				s.shutdown(err)
			}
			return
		}
	}
}
