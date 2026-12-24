package ios

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

// --- Go Native Fuzz Targets ---

func FuzzDecodePlist(f *testing.F) {
	xmlSeed, _ := EncodeXMLPlist(map[string]any{
		"MessageType": "ListDevices",
		"DeviceList": []any{
			map[string]any{
				"DeviceID": 7,
				"Properties": map[string]any{
					"SerialNumber":   "00008130-0011223344556677",
					"ConnectionType": "USB",
					"ProductID":      4776,
				},
			},
		},
		"Flag":  true,
		"Ratio": 3.14,
		"Data":  []byte{0xde, 0xad, 0xbe, 0xef},
	})
	bpSeed, _ := EncodeBinaryPlist(map[string]any{
		"DeviceName":     "iPhone 16 Pro",
		"ProductVersion": "18.2",
		"Battery":        int64(88),
		"Active":         true,
		"Nested":         []any{"a", int64(-5), 1.25, []byte{1, 2, 3}},
	})
	nsArchived, _ := ArchiveNSKeyedObject(map[string]any{
		"selector": "deviceCaptureScreenshot",
		"list":     []string{"one", "two"},
	})

	f.Add(xmlSeed)
	f.Add(bpSeed)
	f.Add(nsArchived)
	f.Add([]byte("bplist00"))
	f.Add([]byte("<plist><dict><key>a</key><integer>42</integer></dict></plist>"))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 256*1024 {
			return
		}
		_, _ = DecodePlist(data)
		_, _ = decodePlistAny(data)
		_, _, _ = readUSBMuxPlistPacket(bytes.NewReader(data))
	})
}

func FuzzDecodeXPCMessage(f *testing.F) {
	wire1, _ := EncodeXPCMessage(1, 0x00000001, map[string]any{
		"MessageType": "Handshake",
		"Flag":        true,
		"Count":       int64(-42),
		"UVal":        uint64(9001),
		"Ratio":       2.718,
		"Raw":         []byte{1, 2, 3, 4, 5},
		"Items":       []any{"a", int64(2), nil},
		"Services": map[string]any{
			"com.apple.instruments.dtservicehub": map[string]any{"Port": "58783"},
		},
	})
	wire2, _ := EncodeXPCMessage(2, 0x00200001, nil)
	obj1, _ := EncodeXPCObject([]any{"hello", int64(1), map[string]any{"k": "v"}})

	var h2 bytes.Buffer
	_ = writeHTTP2Frame(&h2, http2Frame{Type: http2FrameData, StreamID: 1, Payload: wire1})

	f.Add(wire1)
	f.Add(wire2)
	f.Add(obj1)
	f.Add(h2.Bytes())
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 256*1024 {
			return
		}
		_, _, body, err := DecodeXPCMessage(data)
		if err == nil && body != nil {
			_, _ = parseRSDHandshakeDict(body)
		}
		_, _ = DecodeXPCObject(data)
		_, _ = readHTTP2Frame(bytes.NewReader(data))
	})
}

func FuzzParseDTXPayload(f *testing.F) {
	selBytes, _ := ArchiveNSKeyedObject("_requestChannelWithCode:identifier:")
	auxBytes, _ := encodeDTXAux([]dtxArg{
		dtxInt32Arg(1),
		dtxObjArg("com.apple.instruments.server.services.screenshot"),
		dtxInt64Arg(42),
	})
	totalPayload := uint64(len(auxBytes) + len(selBytes))
	var pHdr [dtxPayloadHeaderSize]byte
	binary.LittleEndian.PutUint32(pHdr[0:4], dtxFlagObjCInvoke)
	binary.LittleEndian.PutUint32(pHdr[4:8], uint32(len(auxBytes)))
	binary.LittleEndian.PutUint64(pHdr[8:16], totalPayload)

	var full bytes.Buffer
	full.Write(pHdr[:])
	full.Write(auxBytes)
	full.Write(selBytes)

	f.Add(full.Bytes())
	f.Add(auxBytes)
	f.Add(selBytes)
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 256*1024 {
			return
		}
		msg := parseDTXPayload(1, 0, 0, false, data)
		if msg.Object != nil {
			_, _ = parseAXAuditFocusObject(msg.Object)
			_, _ = extractImageBytesAndMIME(msg.Object)
		}
		_ = decodeDTXAux(data)
		_, _ = unarchiveNSKeyedObject(data)
	})
}

func FuzzParseWDAJSONSourceAndJPEG(f *testing.F) {
	wdaSeed := []byte(`{"value":{"type":"Application","name":"com.example.demo","label":"Demo","rect":{"x":0,"y":0,"width":390,"height":844},"children":[{"type":"Button","name":"btn_pay","label":"Pay Now","isEnabled":"1","rect":{"x":20,"y":700,"width":350,"height":48}}]}}`)
	jpegSeed := []byte{0xff, 0xd8, 0xff, 0xc0, 0x00, 0x11, 0x08, 0x04, 0x38, 0x02, 0xd0, 0x03, 0x01, 0x22, 0x00, 0x02, 0x11, 0x01, 0x03, 0x11, 0x01, 0xff, 0xd9}
	xctraceSeed := []byte("== Devices ==\nMy MacBook Pro (AAAA-BBBB)\niPhone 16 Pro (18.2) (00008130-0011223344556677)\n== Simulators ==\niPhone 16 (18.2) (11111111-2222-3333-4444-555555555555)\n")
	simctlSeed := []byte(`{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-18-2":[{"udid":"11111111-2222-3333-4444-555555555555","name":"iPhone 16","state":"Booted","isAvailable":true}]}}`)

	f.Add(wdaSeed)
	f.Add(jpegSeed)
	f.Add(xctraceSeed)
	f.Add(simctlSeed)
	f.Add([]byte("{{12.5, 44}, {375, 812}}"))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 256*1024 {
			return
		}
		if res, err := ParseWDAJSONSource("UDID-FUZZ", data, 1170, 2532); err == nil {
			EnrichCompactSnapshot(&res)
		}
		_, _, _ = parseJPEGDimensions(data)
		_ = ParseXctraceDevices(string(data))
		_, _ = ParseSimctlDevicesJSON(data)
		_, _, _, _, _ = parseAXRect(string(data))
		_, _ = sanitizeAFCRemotePath(string(data))
	})
}

func FuzzReadNativeAndMJPEG(f *testing.F) {
	hello := EncodeNativeAgentHello(NativeAgentHello{Version: 1, Flags: NativeAgentFlagH264, Width: 720, Height: 1280})
	var framed bytes.Buffer
	_ = WriteNativeLengthPrefixedFrame(&framed, protocol.EncodePingFrame(42))

	mjpegSeed := []byte("--BoundaryString\r\nContent-Type: image/jpeg\r\nContent-Length: 4\r\n\r\n\xff\xd8\xff\xd9\r\n--BoundaryString--\r\n")

	f.Add(hello[:])
	f.Add(framed.Bytes())
	f.Add(mjpegSeed)
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 256*1024 {
			return
		}
		_, _ = ReadNativeAgentHello(bytes.NewReader(data))
		_, _ = ReadNativeLengthPrefixedFrame(bytes.NewReader(data))
		_, _ = readDeviceLinkArray(bytes.NewReader(data))

		frames := 0
		_ = ReadMJPEGMultipartStream(context.Background(), "multipart/x-mixed-replace; boundary=BoundaryString", bytes.NewReader(data), func(_ []byte) error {
			frames++
			if frames >= 32 {
				return io.EOF
			}
			return nil
		})
	})
}

// --- Chaos / Concurrency / Disconnect Resilience Tests ---

type chaosPipe struct {
	id      string
	rxCh    chan []byte
	txCh    chan []byte
	closed  atomic.Bool
	closeCh chan struct{}
	once    sync.Once
}

func newChaosPipe(id string) *chaosPipe {
	return &chaosPipe{
		id:      id,
		rxCh:    make(chan []byte, 128),
		txCh:    make(chan []byte, 128),
		closeCh: make(chan struct{}),
	}
}

func (p *chaosPipe) SessionID() string { return p.id }

func (p *chaosPipe) SendBinaryFrame(ctx context.Context, frame []byte) error {
	select {
	case <-p.closeCh:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	case p.rxCh <- bytes.Clone(frame):
		return nil
	default:
		return nil
	}
}

func (p *chaosPipe) RecvBinaryFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-p.closeCh:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	case frame := <-p.txCh:
		return frame, nil
	}
}

func (p *chaosPipe) Close() error {
	p.once.Do(func() {
		p.closed.Store(true)
		close(p.closeCh)
	})
	return nil
}

func TestChaos_DTXConn_TruncatedStreamAndRapidDisconnect(t *testing.T) {
	for round := 0; round < 6; round++ {
		serverConn, clientConn := net.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		dtx := newDTXConn(ctx, clientConn, func(msg dtxIncomingMsg) {
			if msg.ExpectsReply {
				_ = msg
			}
		})

		// Concurrently fire Invoke calls that expect replies while the server blasts truncated/malformed bytes and closes.
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				callCtx, callCancel := context.WithTimeout(ctx, 250*time.Millisecond)
				defer callCancel()
				_, _ = dtx.Invoke(callCtx, 0, fmt.Sprintf("selector_%d:", idx), true, dtxInt32Arg(int32(idx)))
			}(i)
		}

		// Server drains briefly, writes garbage / truncated DTX header, then slams shut.
		go func(r int) {
			buf := make([]byte, 256)
			_ = serverConn.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
			_, _ = serverConn.Read(buf)
			switch r % 3 {
			case 0:
				// Truncated 10-byte DTX header
				_, _ = serverConn.Write([]byte{0x79, 0x5b, 0x3d, 0x1f, 0x20, 0x00, 0x00, 0x00, 0x00, 0x00})
			case 1:
				// Valid DTX header claiming oversized length (> dtxMaxMessageBytes)
				var hdr [dtxHeaderSize]byte
				binary.LittleEndian.PutUint32(hdr[0:4], dtxMagic)
				binary.LittleEndian.PutUint32(hdr[4:8], dtxHeaderSize)
				binary.LittleEndian.PutUint16(hdr[10:12], 1)
				binary.LittleEndian.PutUint32(hdr[12:16], dtxMaxMessageBytes+1024)
				_, _ = serverConn.Write(hdr[:])
			case 2:
				// Bad magic
				_, _ = serverConn.Write([]byte("CORRUPTED_DTX_STREAM_DATA_0123456789"))
			}
			_ = serverConn.Close()
		}(round)

		select {
		case <-dtx.Done():
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatalf("round %d: dtxConn did not terminate after peer disconnect", round)
		}

		_ = dtx.Close()
		cancel()
		wg.Wait()
	}
}

func TestChaos_RemoteXPC_TruncatedHTTP2AndDisconnect(t *testing.T) {
	for round := 0; round < 5; round++ {
		serverConn, clientConn := net.Pipe()
		// Drain handshake preface on server side concurrently so NewRemoteXPCClient does not block on net.Pipe.
		serverDone := make(chan struct{})
		go func(r int) {
			defer close(serverDone)
			buf := make([]byte, 4096)
			_ = serverConn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			for {
				if _, err := serverConn.Read(buf); err != nil {
					break
				}
			}
			_ = serverConn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
			switch r % 2 {
			case 0:
				// Truncated HTTP/2 DATA frame header
				_, _ = serverConn.Write([]byte{0x00, 0x00, 0x40, http2FrameData, 0x00})
			case 1:
				// HTTP/2 DATA frame with corrupt XPC wrapper then abrupt close
				_ = writeHTTP2Frame(serverConn, http2Frame{
					Type:     http2FrameData,
					StreamID: remoteXPCStreamReply,
					Payload:  []byte{0xde, 0xad, 0xbe, 0xef, 0x00, 0x01},
				})
			}
			_ = serverConn.Close()
		}(round)

		xpc, err := NewRemoteXPCClient(clientConn)
		if err != nil {
			_ = clientConn.Close()
			<-serverDone
			continue
		}

		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				reqCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				defer cancel()
				_, _ = xpc.SendReceive(reqCtx, map[string]any{"req": int64(idx)})
			}(i)
		}

		<-serverDone
		_ = xpc.Close()
		wg.Wait()
	}
}

func TestChaos_NativeSession_TruncatedFramesAndConcurrentStop(t *testing.T) {
	for round := 0; round < 5; round++ {
		devConn, agentConn := net.Pipe()
		pipe := newChaosPipe(fmt.Sprintf("chaos-ios-%d", round))
		var exitCalled atomic.Int32

		go func(r int) {
			hello := EncodeNativeAgentHello(NativeAgentHello{
				Version: 1,
				Flags:   NativeAgentFlagH264 | NativeAgentFlagLiveTouch,
				Width:   750,
				Height:  1334,
			})
			_, _ = devConn.Write(hello[:])

			// Send one valid SPS/PPS + one keyframe, then corrupt/truncated frame and disconnect.
			_ = WriteNativeLengthPrefixedFrame(devConn, protocol.EncodeVideoFrame(protocol.FrameVideoConfig, 0, 1, []byte{0, 0, 0, 1, 0x67, 0x42}))
			_ = WriteNativeLengthPrefixedFrame(devConn, protocol.EncodeVideoFrame(protocol.FrameVideoKeyframe, 0, 2, []byte{0, 0, 0, 1, 0x65, 0x88}))

			// Drain incoming downstream writes briefly to avoid blocking net.Pipe writes.
			go func() {
				_, _ = io.Copy(io.Discard, devConn)
			}()

			time.Sleep(15 * time.Millisecond)
			if r%2 == 0 {
				// Claim 1024-byte frame then send only 10 bytes and close
				_, _ = devConn.Write([]byte{0x00, 0x00, 0x04, 0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06})
			} else {
				// Claim oversized frame length (> nativeAgentMaxFrameSize)
				_, _ = devConn.Write([]byte{0x7f, 0xff, 0xff, 0xff})
			}
			_ = devConn.Close()
		}(round)

		sess, err := StartNativeSession(context.Background(), NativeSessionConfig{
			SessionID: fmt.Sprintf("chaos-ios-%d", round),
			Serial:    "UDID-CHAOS",
			Pipe:      pipe,
			Dial: func(_ context.Context, _ string, _ uint16) (net.Conn, error) {
				return agentConn, nil
			},
			OnExit: func(_ error) {
				exitCalled.Add(1)
			},
		})
		if err != nil {
			_ = devConn.Close()
			t.Fatalf("round %d: StartNativeSession: %v", round, err)
		}

		// Concurrently stress RequestKeyframe, UpdateQuality, downstream Ping, and Stop.
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				_ = sess.RequestKeyframe(context.Background())
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				_ = sess.UpdateQuality(context.Background(), protocol.QualityConfig{MaxSize: 720, BitRate: 2_000_000, MaxFPS: 30})
			}
		}()
		go func() {
			defer wg.Done()
			select {
			case pipe.txCh <- protocol.EncodePingFrame(99):
			default:
			}
			time.Sleep(25 * time.Millisecond)
			_ = sess.Stop()
		}()

		wg.Wait()
		_ = sess.Stop()
		_ = pipe.Close()
	}
}

func TestChaos_USBMuxAndDeviceLink_TruncatedStreams(t *testing.T) {
	// Verify truncated usbmuxd packets and DeviceLink screenshotr streams return errors cleanly without panics/hangs.
	cases := [][]byte{
		{},
		{0x10, 0x00, 0x00, 0x00},                                                             // truncated header
		{0x04, 0x00, 0x00, 0x00, 0, 0, 0, 0, 8, 0, 0, 0, 1, 0, 0, 0},                         // totalLen < headerSize
		{0xff, 0xff, 0xff, 0x7f, 1, 0, 0, 0, 8, 0, 0, 0, 1, 0, 0, 0},                         // oversized totalLen
		{0x18, 0x00, 0x00, 0x00, 1, 0, 0, 0, 8, 0, 0, 0, 1, 0, 0, 0, '<', 'p', 'l'},          // truncated plist body
	}
	for i, raw := range cases {
		if _, _, err := readUSBMuxPlistPacket(bytes.NewReader(raw)); err == nil {
			t.Fatalf("case %d: expected error for malformed usbmux packet", i)
		}
	}

	// Truncated CaptureLockdownScreenshotr on net.Pipe
	sConn, cConn := net.Pipe()
	go func() {
		_, _ = sConn.Write([]byte{0x00, 0x00, 0x00, 0x10, 'b', 'p', 'l', 'i'}) // truncated
		_ = sConn.Close()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, _, err := CaptureLockdownScreenshotr(ctx, cConn); err == nil {
		t.Fatal("expected error for truncated screenshotr stream")
	}
	_ = cConn.Close()
	_ = errors.New // ensure import retained if edited
}

func TestRegression_XPCMalformedDictKeyPaddingDoesNotPanic(t *testing.T) {
	// Crafted XPC dictionary where key NUL terminator sits at offset 8 inside a 9-byte dict body:
	// align4(nulIdx + 1) = align4(9) = 12, which previously advanced cur past end (9) and panicked on data[cur:end].
	var raw bytes.Buffer
	_ = binary.Write(&raw, binary.LittleEndian, xpcMagic)
	_ = binary.Write(&raw, binary.LittleEndian, xpcVersion)
	_ = binary.Write(&raw, binary.LittleEndian, xpcTypeDictionary)
	_ = binary.Write(&raw, binary.LittleEndian, uint32(13)) // 4B count + 9B body
	_ = binary.Write(&raw, binary.LittleEndian, uint32(1))  // count = 1
	raw.Write([]byte{'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 0x00})

	if _, err := DecodeXPCObject(raw.Bytes()); err == nil {
		t.Fatal("expected error for truncated XPC dictionary key padding")
	}
}

func TestRegression_BinaryPlistDAGBombIsBounded(t *testing.T) {
	// Construct a tiny 28-object bplist00 DAG (no cycles!) where array[i] = [i+1, i+1].
	// Without a decoded-node budget this expands to 2^27 (>134M) nodes and hangs/OOMs.
	const levels = 28
	var buf bytes.Buffer
	buf.WriteString("bplist00")
	offsets := make([]uint64, levels)
	for i := 0; i < levels-1; i++ {
		offsets[i] = uint64(buf.Len())
		buf.Write([]byte{0xa2, byte(i + 1), byte(i + 1)}) // array of 2 refs -> i+1
	}
	offsets[levels-1] = uint64(buf.Len())
	buf.WriteByte(0x09) // leaf bool true

	offTableStart := uint64(buf.Len())
	for _, off := range offsets {
		buf.WriteByte(byte(off))
	}
	var trailer [32]byte
	trailer[6] = 1 // offsetIntSize
	trailer[7] = 1 // objectRefSize
	binary.BigEndian.PutUint64(trailer[8:16], uint64(levels))
	binary.BigEndian.PutUint64(trailer[16:24], 0)
	binary.BigEndian.PutUint64(trailer[24:32], offTableStart)
	buf.Write(trailer[:])

	start := time.Now()
	if _, err := decodeBinaryPlist(buf.Bytes()); err == nil {
		t.Fatal("expected error for bplist00 DAG expansion bomb")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("bplist00 DAG bomb took too long: %s", time.Since(start))
	}
}

func TestRegression_DTXAuxHugeLengthDoesNotWrap(t *testing.T) {
	// totalLen = 0x7ffffffffffffff5 -> 16 + int(totalLen) previously wrapped signed int64 to negative!
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, uint64(dtxAuxMagic))
	_ = binary.Write(&buf, binary.LittleEndian, uint64(0x7ffffffffffffff5))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dtxAuxKeyEmpty))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dtxAuxTypeInt32))
	_ = binary.Write(&buf, binary.LittleEndian, int32(77))

	got := decodeDTXAux(buf.Bytes())
	if len(got) != 1 || got[0] != int64(77) {
		t.Fatalf("expected [77] after clamping huge totalLen, got %#v", got)
	}
}

func TestRegression_XMLPlistMaxDepthIsBounded(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString(`<plist version="1.0"><dict><key>root</key>`)
	for i := 0; i < maxPlistNestingDepth+10; i++ {
		buf.WriteString("<array>")
	}
	for i := 0; i < maxPlistNestingDepth+10; i++ {
		buf.WriteString("</array>")
	}
	buf.WriteString("</dict></plist>")
	if _, err := DecodePlist(buf.Bytes()); err == nil {
		t.Fatal("expected nesting depth error for deeply nested XML plist")
	}
}

// --- Benchmarks ---

func BenchmarkDecodeBinaryPlist(b *testing.B) {
	raw, err := EncodeBinaryPlist(map[string]any{
		"DeviceName":      "iPhone 16 Pro Max",
		"ProductType":     "iPhone17,2",
		"ProductVersion":  "18.2",
		"BuildVersion":    "22C150",
		"CPUArchitecture": "arm64e",
		"UniqueDeviceID":  "00008140-0011223344556677",
		"Capabilities":    []any{"dtx", "rsd", "cmio", "uhid", int64(27)},
	})
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := DecodePlist(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeXPCMessage(b *testing.B) {
	wire, err := EncodeXPCMessage(42, 0x00000001, map[string]any{
		"MessageType": "Handshake",
		"Properties": map[string]any{
			"UniqueDeviceID": "00008140-0011223344556677",
			"OSVersion":      "26.1",
			"ProductType":    "iPhone17,2",
		},
		"Services": map[string]any{
			"com.apple.instruments.dtservicehub":                  map[string]any{"Port": "58784"},
			"com.apple.coredevice.hid.universalhidservice":        map[string]any{"Port": "58785"},
			"com.apple.accessibility.axAuditDaemon.remoteserver":  map[string]any{"Port": "58786"},
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(wire)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, _, _, err := DecodeXPCMessage(wire); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseWDAJSONSource(b *testing.B) {
	var children bytes.Buffer
	for i := 0; i < 60; i++ {
		if i > 0 {
			children.WriteByte(',')
		}
		fmt.Fprintf(&children, `{"type":"Button","name":"btn_%d","label":"Action %d","isEnabled":"1","rect":{"x":%d,"y":%d,"width":160,"height":44}}`,
			i, i, (i%2)*190+16, (i/2)*56+80)
	}
	raw := []byte(fmt.Sprintf(`{"value":{"type":"Application","name":"com.example.shop","label":"Shop","rect":{"x":0,"y":0,"width":390,"height":844},"children":[%s]}}`, children.String()))
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := ParseWDAJSONSource("UDID-BENCH", raw, 1170, 2532)
		if err != nil {
			b.Fatal(err)
		}
		EnrichCompactSnapshot(&res)
	}
}
