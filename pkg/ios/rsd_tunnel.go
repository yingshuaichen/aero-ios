package ios

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultRSDPort is the standard Remote Service Discovery port exposed inside iOS 17+ CoreDevice tunnels.
	DefaultRSDPort = 58783

	// Apple XPC wire format magic & type tags (little-endian).
	xpcMagic       uint32 = 0x42133742
	xpcVersion     uint32 = 0x00000005
	xpcWrapperMagic uint32 = 0x29b00b92

	xpcTypeNull       uint32 = 0x00001000
	xpcTypeBool       uint32 = 0x00002000
	xpcTypeInt64      uint32 = 0x00003000
	xpcTypeUint64     uint32 = 0x00004000
	xpcTypeDouble     uint32 = 0x00005000
	xpcTypeDate       uint32 = 0x00007000
	xpcTypeData       uint32 = 0x00008000
	xpcTypeString     uint32 = 0x00009000
	xpcTypeUUID       uint32 = 0x0000a000
	xpcTypeArray      uint32 = 0x0000e000
	xpcTypeDictionary uint32 = 0x0000f000

	// HTTP/2 framing constants used by Apple RemoteXPC transport.
	http2ClientPreface      = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	http2FrameData     byte = 0x00
	http2FrameHeaders  byte = 0x01
	http2FrameSettings byte = 0x04
	http2FramePing     byte = 0x06
	http2FrameGoAway   byte = 0x07
	http2FrameWinUpd   byte = 0x08

	http2FlagAck        byte = 0x01
	http2FlagEndStream  byte = 0x01
	http2FlagEndHeaders byte = 0x04

	remoteXPCStreamRoot  uint32 = 1
	remoteXPCStreamReply uint32 = 3

	// Standard iOS 17–27+ CoreDevice / RSD service names.
	RSDServiceDVTServiceHub   = "com.apple.instruments.dtservicehub"
	RSDServiceTestmanagerd    = "com.apple.testmanagerd.remote.automation"
	RSDServiceAppService      = "com.apple.coredevice.appservice"
	RSDServiceProcessControl  = "com.apple.instruments.server.services.processcontrol"
	RSDServiceAXAudit         = "com.apple.accessibility.axAuditDaemon.remoteserver.shim.remote"
	RSDServiceAXAuditLegacy   = "com.apple.accessibility.axAuditDaemon.remoteserver"
	RSDServiceUniversalHID    = "com.apple.coredevice.hid.universalhidservice"
	RSDServiceUniversalHIDAlt = "com.apple.coredevice.dtuhidd"
	RSDServiceScreenCapture   = "com.apple.coredevice.screencaptureservice"
	RSDServiceDisplay         = "com.apple.coredevice.displayservice"
)

// RSDServiceEntry describes one service advertised by iOS 17+ Remote Service Discovery.
type RSDServiceEntry struct {
	Name        string
	Port        uint16
	ServiceVer  string
	UsesXPC     bool
	Entitlement string
}

// RSDHandshakeInfo holds the parsed device metadata and service table returned by RSD.
type RSDHandshakeInfo struct {
	UDID           string
	ProductType    string
	ProductVersion string
	BuildVersion   string
	Services       map[string]RSDServiceEntry
}

// RSDTunnelEndpoint describes a reachable iOS 17+ CoreDevice / RSD IPv6/IPv4 tunnel endpoint.
type RSDTunnelEndpoint struct {
	Address string // IPv6 (e.g. "fd12::1" or "fe80::...%en5") or IPv4 host
	RSDPort uint16 // defaults to DefaultRSDPort (58783)
}

// RSDTunnelRegistry stores discovered or user-configured iOS 17+ CoreDevice tunnel endpoints per UDID.
type RSDTunnelRegistry struct {
	mu        sync.RWMutex
	endpoints map[string]RSDTunnelEndpoint
}

// NewRSDTunnelRegistry creates an empty thread-safe iOS 17+ CoreDevice tunnel registry.
func NewRSDTunnelRegistry() *RSDTunnelRegistry {
	return &RSDTunnelRegistry{
		endpoints: make(map[string]RSDTunnelEndpoint),
	}
}

// Set registers or updates a CoreDevice tunnel endpoint for udid.
func (r *RSDTunnelRegistry) Set(udid string, ep RSDTunnelEndpoint) {
	if r == nil {
		return
	}
	if ep.RSDPort == 0 {
		ep.RSDPort = DefaultRSDPort
	}
	key := strings.ToLower(strings.TrimSpace(udid))
	r.mu.Lock()
	r.endpoints[key] = ep
	r.mu.Unlock()
}

// Get retrieves the registered CoreDevice tunnel endpoint for udid, falling back to
// AERO_IOS_RSD_ADDR / AEROTEST_IOS_RSD_ADDR (format: "host:port" or "[ipv6]:port") if configured.
func (r *RSDTunnelRegistry) Get(udid string) (RSDTunnelEndpoint, bool) {
	if r != nil {
		r.mu.RLock()
		ep, ok := r.endpoints[strings.ToLower(strings.TrimSpace(udid))]
		r.mu.RUnlock()
		if ok && strings.TrimSpace(ep.Address) != "" {
			if ep.RSDPort == 0 {
				ep.RSDPort = DefaultRSDPort
			}
			return ep, true
		}
	}
	for _, envKey := range []string{"AERO_IOS_RSD_ADDR", "AEROTEST_IOS_RSD_ADDR"} {
		if envAddr := strings.TrimSpace(os.Getenv(envKey)); envAddr != "" {
			host, portStr, err := net.SplitHostPort(envAddr)
			if err == nil && host != "" {
				p, _ := strconv.Atoi(portStr)
				if p <= 0 || p > 65535 {
					p = DefaultRSDPort
				}
				return RSDTunnelEndpoint{Address: host, RSDPort: uint16(p)}, true
			}
			return RSDTunnelEndpoint{Address: envAddr, RSDPort: DefaultRSDPort}, true
		}
	}
	return RSDTunnelEndpoint{}, false
}

// Delete removes a cached tunnel endpoint for udid.
func (r *RSDTunnelRegistry) Delete(udid string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	delete(r.endpoints, strings.ToLower(strings.TrimSpace(udid)))
	r.mu.Unlock()
}

// --- Pure-Go Apple XPC Binary Wire Codec ---

func align4(n int) int {
	return (n + 3) &^ 3
}

// EncodeXPCMessage wraps a Go map[string]any dictionary into an Apple RemoteXPC wrapper packet.
func EncodeXPCMessage(msgID uint64, flags uint32, body map[string]any) ([]byte, error) {
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = EncodeXPCObject(body)
		if err != nil {
			return nil, err
		}
	}
	out := make([]byte, 24+len(bodyBytes))
	binary.LittleEndian.PutUint32(out[0:4], xpcWrapperMagic)
	binary.LittleEndian.PutUint32(out[4:8], flags)
	binary.LittleEndian.PutUint64(out[8:16], uint64(len(bodyBytes)))
	binary.LittleEndian.PutUint64(out[16:24], msgID)
	copy(out[24:], bodyBytes)
	return out, nil
}

// DecodeXPCMessage parses an Apple RemoteXPC wrapper packet into (msgID, flags, bodyMap).
func DecodeXPCMessage(raw []byte) (msgID uint64, flags uint32, body map[string]any, err error) {
	if len(raw) < 24 {
		return 0, 0, nil, fmt.Errorf("xpc: wrapper too short (%d bytes)", len(raw))
	}
	magic := binary.LittleEndian.Uint32(raw[0:4])
	if magic != xpcWrapperMagic {
		return 0, 0, nil, fmt.Errorf("xpc: unexpected wrapper magic 0x%08x", magic)
	}
	flags = binary.LittleEndian.Uint32(raw[4:8])
	bodyLen := binary.LittleEndian.Uint64(raw[8:16])
	msgID = binary.LittleEndian.Uint64(raw[16:24])
	if bodyLen == 0 {
		return msgID, flags, nil, nil
	}
	if uint64(len(raw)-24) < bodyLen {
		return 0, 0, nil, fmt.Errorf("xpc: truncated body (have %d, want %d)", len(raw)-24, bodyLen)
	}
	obj, err := DecodeXPCObject(raw[24 : 24+bodyLen])
	if err != nil {
		return 0, 0, nil, err
	}
	m, _ := obj.(map[string]any)
	return msgID, flags, m, nil
}

// EncodeXPCObject encodes a Go value into an Apple XPC binary payload prefixed with xpcMagic + xpcVersion.
func EncodeXPCObject(v any) ([]byte, error) {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, xpcMagic)
	_ = binary.Write(&buf, binary.LittleEndian, xpcVersion)
	if err := writeXPCValue(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DecodeXPCObject decodes an Apple XPC binary payload (xpcMagic + xpcVersion + root object).
func DecodeXPCObject(raw []byte) (any, error) {
	if len(raw) < 12 {
		return nil, errors.New("xpc: object buffer too short")
	}
	magic := binary.LittleEndian.Uint32(raw[0:4])
	if magic != xpcMagic {
		return nil, fmt.Errorf("xpc: unexpected object magic 0x%08x", magic)
	}
	val, _, err := readXPCValue(raw[8:])
	return val, err
}

func writeXPCValue(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case nil:
		_ = binary.Write(buf, binary.LittleEndian, xpcTypeNull)
	case bool:
		_ = binary.Write(buf, binary.LittleEndian, xpcTypeBool)
		if val {
			_ = binary.Write(buf, binary.LittleEndian, uint32(1))
		} else {
			_ = binary.Write(buf, binary.LittleEndian, uint32(0))
		}
	case int:
		_ = binary.Write(buf, binary.LittleEndian, xpcTypeInt64)
		_ = binary.Write(buf, binary.LittleEndian, int64(val))
	case int64:
		_ = binary.Write(buf, binary.LittleEndian, xpcTypeInt64)
		_ = binary.Write(buf, binary.LittleEndian, val)
	case uint64:
		_ = binary.Write(buf, binary.LittleEndian, xpcTypeUint64)
		_ = binary.Write(buf, binary.LittleEndian, val)
	case float64:
		_ = binary.Write(buf, binary.LittleEndian, xpcTypeDouble)
		_ = binary.Write(buf, binary.LittleEndian, math.Float64bits(val))
	case string:
		_ = binary.Write(buf, binary.LittleEndian, xpcTypeString)
		strBytes := append([]byte(val), 0)
		_ = binary.Write(buf, binary.LittleEndian, uint32(len(strBytes)))
		buf.Write(strBytes)
		writeZeroPad4(buf, len(strBytes))
	case []byte:
		_ = binary.Write(buf, binary.LittleEndian, xpcTypeData)
		_ = binary.Write(buf, binary.LittleEndian, uint32(len(val)))
		buf.Write(val)
		writeZeroPad4(buf, len(val))
	case []any:
		var inner bytes.Buffer
		_ = binary.Write(&inner, binary.LittleEndian, uint32(len(val)))
		for _, elem := range val {
			if err := writeXPCValue(&inner, elem); err != nil {
				return err
			}
		}
		_ = binary.Write(buf, binary.LittleEndian, xpcTypeArray)
		_ = binary.Write(buf, binary.LittleEndian, uint32(inner.Len()))
		buf.Write(inner.Bytes())
	case map[string]any:
		var inner bytes.Buffer
		_ = binary.Write(&inner, binary.LittleEndian, uint32(len(val)))
		for k, elem := range val {
			keyBytes := append([]byte(k), 0)
			inner.Write(keyBytes)
			writeZeroPad4(&inner, len(keyBytes))
			if err := writeXPCValue(&inner, elem); err != nil {
				return err
			}
		}
		_ = binary.Write(buf, binary.LittleEndian, xpcTypeDictionary)
		_ = binary.Write(buf, binary.LittleEndian, uint32(inner.Len()))
		buf.Write(inner.Bytes())
	default:
		return fmt.Errorf("xpc: unsupported value type %T", v)
	}
	return nil
}

func writeZeroPad4(buf *bytes.Buffer, n int) {
	if rem := n % 4; rem != 0 {
		pad := 4 - rem
		for i := 0; i < pad; i++ {
			buf.WriteByte(0)
		}
	}
}

const maxXPCDecodeDepth = 64

func readXPCValue(data []byte) (any, int, error) {
	return readXPCValueDepth(data, 0)
}

func readXPCValueDepth(data []byte, depth int) (any, int, error) {
	if depth > maxXPCDecodeDepth {
		return nil, 0, errors.New("xpc: maximum nesting depth exceeded")
	}
	if len(data) < 4 {
		return nil, 0, errors.New("xpc: truncated type tag")
	}
	tag := binary.LittleEndian.Uint32(data[0:4])
	off := 4

	switch tag {
	case xpcTypeNull:
		return nil, off, nil
	case xpcTypeBool:
		if len(data) < off+4 {
			return nil, 0, errors.New("xpc: truncated bool")
		}
		return binary.LittleEndian.Uint32(data[off:off+4]) != 0, off + 4, nil
	case xpcTypeInt64:
		if len(data) < off+8 {
			return nil, 0, errors.New("xpc: truncated int64")
		}
		return int64(binary.LittleEndian.Uint64(data[off : off+8])), off + 8, nil
	case xpcTypeUint64:
		if len(data) < off+8 {
			return nil, 0, errors.New("xpc: truncated uint64")
		}
		return binary.LittleEndian.Uint64(data[off : off+8]), off + 8, nil
	case xpcTypeDouble:
		if len(data) < off+8 {
			return nil, 0, errors.New("xpc: truncated double")
		}
		return math.Float64frombits(binary.LittleEndian.Uint64(data[off : off+8])), off + 8, nil
	case xpcTypeDate:
		if len(data) < off+8 {
			return nil, 0, errors.New("xpc: truncated date")
		}
		ns := int64(binary.LittleEndian.Uint64(data[off : off+8]))
		return time.Unix(0, ns), off + 8, nil
	case xpcTypeUUID:
		if len(data) < off+16 {
			return nil, 0, errors.New("xpc: truncated uuid")
		}
		return append([]byte(nil), data[off:off+16]...), off + 16, nil
	case xpcTypeString:
		if len(data) < off+4 {
			return nil, 0, errors.New("xpc: truncated string len")
		}
		rawLen := binary.LittleEndian.Uint32(data[off : off+4])
		off += 4
		padded := (uint64(rawLen) + 3) &^ 3
		if padded > uint64(len(data)-off) {
			return nil, 0, errors.New("xpc: truncated string body")
		}
		n := int(rawLen)
		s := string(bytes.TrimRight(data[off:off+n], "\x00"))
		return s, off + int(padded), nil
	case xpcTypeData:
		if len(data) < off+4 {
			return nil, 0, errors.New("xpc: truncated data len")
		}
		rawLen := binary.LittleEndian.Uint32(data[off : off+4])
		off += 4
		padded := (uint64(rawLen) + 3) &^ 3
		if padded > uint64(len(data)-off) {
			return nil, 0, errors.New("xpc: truncated data body")
		}
		n := int(rawLen)
		return append([]byte(nil), data[off:off+n]...), off + int(padded), nil
	case xpcTypeArray:
		if len(data) < off+8 {
			return nil, 0, errors.New("xpc: truncated array header")
		}
		byteLen := binary.LittleEndian.Uint32(data[off : off+4])
		count := binary.LittleEndian.Uint32(data[off+4 : off+8])
		if byteLen < 4 || uint64(byteLen) > uint64(len(data)-(off+4)) {
			return nil, 0, errors.New("xpc: invalid array bounds")
		}
		end := off + 4 + int(byteLen)
		if int(count) > (end-(off+8))/4 {
			return nil, 0, errors.New("xpc: invalid array bounds")
		}
		cur := off + 8
		arr := make([]any, 0, min(int(count), 4096))
		for i := 0; i < int(count); i++ {
			v, consumed, err := readXPCValueDepth(data[cur:end], depth+1)
			if err != nil {
				return nil, 0, err
			}
			arr = append(arr, v)
			cur += consumed
		}
		return arr, end, nil
	case xpcTypeDictionary:
		if len(data) < off+8 {
			return nil, 0, errors.New("xpc: truncated dict header")
		}
		byteLen := binary.LittleEndian.Uint32(data[off : off+4])
		count := binary.LittleEndian.Uint32(data[off+4 : off+8])
		if byteLen < 4 || uint64(byteLen) > uint64(len(data)-(off+4)) {
			return nil, 0, errors.New("xpc: invalid dict bounds")
		}
		end := off + 4 + int(byteLen)
		if int(count) > (end-(off+8))/8 {
			return nil, 0, errors.New("xpc: invalid dict bounds")
		}
		cur := off + 8
		dict := make(map[string]any, min(int(count), 4096))
		for i := 0; i < int(count); i++ {
			nulIdx := bytes.IndexByte(data[cur:end], 0)
			if nulIdx < 0 {
				return nil, 0, errors.New("xpc: unterminated dict key")
			}
			key := string(data[cur : cur+nulIdx])
			keyStep := align4(nulIdx + 1)
			if keyStep > end-cur {
				return nil, 0, errors.New("xpc: truncated dict key padding")
			}
			cur += keyStep
			v, consumed, err := readXPCValueDepth(data[cur:end], depth+1)
			if err != nil {
				return nil, 0, err
			}
			dict[key] = v
			cur += consumed
		}
		return dict, end, nil
	default:
		return nil, 0, fmt.Errorf("xpc: unknown type tag 0x%08x", tag)
	}
}

// --- Pure-Go HTTP/2 RemoteXPC Framing Layer ---

type http2Frame struct {
	Type     byte
	Flags    byte
	StreamID uint32
	Payload  []byte
}

func writeHTTP2Frame(w io.Writer, f http2Frame) error {
	n := len(f.Payload)
	var hdr [9]byte
	hdr[0] = byte(n >> 16)
	hdr[1] = byte(n >> 8)
	hdr[2] = byte(n)
	hdr[3] = f.Type
	hdr[4] = f.Flags
	binary.BigEndian.PutUint32(hdr[5:9], f.StreamID&0x7fffffff)
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if n > 0 {
		_, err := w.Write(f.Payload)
		return err
	}
	return nil
}

func readHTTP2Frame(r io.Reader) (http2Frame, error) {
	var hdr [9]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return http2Frame{}, err
	}
	n := (int(hdr[0]) << 16) | (int(hdr[1]) << 8) | int(hdr[2])
	if n > 16<<20 {
		return http2Frame{}, fmt.Errorf("http2: frame too large (%d bytes)", n)
	}
	var payload []byte
	if n > 0 {
		payload = make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return http2Frame{}, err
		}
	}
	return http2Frame{
		Type:     hdr[3],
		Flags:    hdr[4],
		StreamID: binary.BigEndian.Uint32(hdr[5:9]) & 0x7fffffff,
		Payload:  payload,
	}, nil
}

// --- Pure-Go iOS 17+ RSD (Remote Service Discovery) Client ---

// RSDClient performs pure-Go RemoteXPC handshakes over iOS 17+ CoreDevice tunnels and dials
// dynamically discovered services (e.g. testmanagerd, dtservicehub) without xcrun devicectl.
type RSDClient struct {
	endpoint RSDTunnelEndpoint
	dialer   func(ctx context.Context, network, addr string) (net.Conn, error)
}

// NewRSDClient constructs a pure-Go iOS 17+ RSD client targeting ep.
func NewRSDClient(ep RSDTunnelEndpoint) *RSDClient {
	if ep.RSDPort == 0 {
		ep.RSDPort = DefaultRSDPort
	}
	var d net.Dialer
	return &RSDClient{
		endpoint: ep,
		dialer:   d.DialContext,
	}
}

// Handshake connects to the RSD port over HTTP/2 RemoteXPC, exchanges initial settings & root/reply streams,
// and parses the device's RSD service table.
func (c *RSDClient) Handshake(ctx context.Context) (RSDHandshakeInfo, error) {
	if strings.TrimSpace(c.endpoint.Address) == "" {
		return RSDHandshakeInfo{}, errors.New("rsd: tunnel address is empty")
	}
	addr := net.JoinHostPort(c.endpoint.Address, strconv.Itoa(int(c.endpoint.RSDPort)))
	conn, err := c.dialer(ctx, "tcp", addr)
	if err != nil {
		return RSDHandshakeInfo{}, fmt.Errorf("rsd: dial %s: %w", addr, err)
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	}

	// 1. Send HTTP/2 client preface + initial SETTINGS + open RemoteXPC root (stream 1) and reply (stream 3) channels.
	if _, err := io.WriteString(conn, http2ClientPreface); err != nil {
		return RSDHandshakeInfo{}, fmt.Errorf("rsd: write http2 preface: %w", err)
	}
	if err := writeHTTP2Frame(conn, http2Frame{Type: http2FrameSettings, StreamID: 0}); err != nil {
		return RSDHandshakeInfo{}, err
	}
	// Open stream 1 (Root channel) & send empty XPC handshake frame.
	if err := writeHTTP2Frame(conn, http2Frame{Type: http2FrameHeaders, Flags: http2FlagEndHeaders, StreamID: remoteXPCStreamRoot}); err != nil {
		return RSDHandshakeInfo{}, err
	}
	rootInit, err := EncodeXPCMessage(0, 0x00000001, map[string]any{})
	if err != nil {
		return RSDHandshakeInfo{}, err
	}
	if err := writeHTTP2Frame(conn, http2Frame{Type: http2FrameData, StreamID: remoteXPCStreamRoot, Payload: rootInit}); err != nil {
		return RSDHandshakeInfo{}, err
	}
	// Open stream 3 (Reply channel) with flag 0x00200001 (init reply channel).
	if err := writeHTTP2Frame(conn, http2Frame{Type: http2FrameHeaders, Flags: http2FlagEndHeaders, StreamID: remoteXPCStreamReply}); err != nil {
		return RSDHandshakeInfo{}, err
	}
	replyInit, err := EncodeXPCMessage(0, 0x00200001, nil)
	if err != nil {
		return RSDHandshakeInfo{}, err
	}
	if err := writeHTTP2Frame(conn, http2Frame{Type: http2FrameData, StreamID: remoteXPCStreamReply, Payload: replyInit}); err != nil {
		return RSDHandshakeInfo{}, err
	}

	// 2. Read HTTP/2 frames until we receive the XPC RSDHandshake dictionary payload.
	br := bufio.NewReaderSize(conn, 32*1024)
	var assembled bytes.Buffer
	for {
		frame, err := readHTTP2Frame(br)
		if err != nil {
			return RSDHandshakeInfo{}, fmt.Errorf("rsd: read http2 frame: %w", err)
		}
		switch frame.Type {
		case http2FrameSettings:
			if frame.Flags&http2FlagAck == 0 {
				_ = writeHTTP2Frame(conn, http2Frame{Type: http2FrameSettings, Flags: http2FlagAck, StreamID: 0})
			}
		case http2FramePing:
			if frame.Flags&http2FlagAck == 0 {
				_ = writeHTTP2Frame(conn, http2Frame{Type: http2FramePing, Flags: http2FlagAck, StreamID: 0, Payload: frame.Payload})
			}
		case http2FrameData:
			if len(frame.Payload) == 0 {
				continue
			}
			assembled.Write(frame.Payload)
			_, _, body, decErr := DecodeXPCMessage(assembled.Bytes())
			if decErr != nil {
				// Partial XPC wrapper across multiple DATA frames; keep accumulating.
				continue
			}
			if body == nil {
				assembled.Reset()
				continue
			}
			if info, ok := parseRSDHandshakeDict(body); ok {
				return info, nil
			}
			assembled.Reset()
		case http2FrameGoAway:
			return RSDHandshakeInfo{}, errors.New("rsd: peer sent HTTP/2 GOAWAY before handshake completed")
		}
	}
}

// DialService connects directly to a dynamically advertised iOS 17+ CoreDevice service port.
func (c *RSDClient) DialService(ctx context.Context, info RSDHandshakeInfo, serviceName string) (net.Conn, error) {
	entry, ok := info.Services[serviceName]
	if !ok || entry.Port == 0 {
		return nil, fmt.Errorf("rsd: service %q not advertised by device %s", serviceName, info.UDID)
	}
	addr := net.JoinHostPort(c.endpoint.Address, strconv.Itoa(int(entry.Port)))
	conn, err := c.dialer(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("rsd: dial service %s (%s): %w", serviceName, addr, err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	return conn, nil
}

// DialDTXService connects to a dynamically advertised iOS 17+ DTX-capable CoreDevice service
// (such as RSDServiceDVTServiceHub or RSDServiceTestmanagerd) and wraps it in our pure-Go DTX RPC client.
func (c *RSDClient) DialDTXService(ctx context.Context, info RSDHandshakeInfo, serviceName string, onRequest func(dtxIncomingMsg)) (*dtxConn, error) {
	conn, err := c.DialService(ctx, info, serviceName)
	if err != nil {
		return nil, err
	}
	dtx := newDTXConn(ctx, conn, onRequest)
	if err := dtx.NotifyCapabilities(ctx); err != nil {
		_ = dtx.Close()
		return nil, fmt.Errorf("rsd: dtx capabilities on %s: %w", serviceName, err)
	}
	return dtx, nil
}

// HasAnyService reports the first matching service name advertised in RSDHandshakeInfo.Services.
func (info RSDHandshakeInfo) HasAnyService(names ...string) (string, bool) {
	for _, n := range names {
		if entry, ok := info.Services[n]; ok && entry.Port > 0 {
			return n, true
		}
	}
	return "", false
}

// RemoteXPCClient maintains a multiplexed HTTP/2 RemoteXPC session to a CoreDevice service
// (e.g., iOS 27+ universalhidservice, screencaptureservice, displayservice).
type RemoteXPCClient struct {
	conn      net.Conn
	writeMu   sync.Mutex
	nextMsgID atomic.Uint64

	pendingMu sync.Mutex
	pending   map[uint64]chan map[string]any
	anyWaiter chan map[string]any
	pushCh    chan map[string]any

	closeOnce sync.Once
	doneCh    chan struct{}
	closeErr  error
}

// NewRemoteXPCClient performs the Apple RemoteXPC HTTP/2 client preface + stream 1/3 handshake
// on an established TCP connection and starts the background frame dispatch loop.
func NewRemoteXPCClient(conn net.Conn) (*RemoteXPCClient, error) {
	if conn == nil {
		return nil, errors.New("remotexpc: conn must not be nil")
	}
	if _, err := io.WriteString(conn, http2ClientPreface); err != nil {
		return nil, fmt.Errorf("remotexpc: write http2 preface: %w", err)
	}
	if err := writeHTTP2Frame(conn, http2Frame{Type: http2FrameSettings, StreamID: 0}); err != nil {
		return nil, fmt.Errorf("remotexpc: write settings: %w", err)
	}
	if err := writeHTTP2Frame(conn, http2Frame{Type: http2FrameHeaders, Flags: http2FlagEndHeaders, StreamID: remoteXPCStreamRoot}); err != nil {
		return nil, fmt.Errorf("remotexpc: open root stream: %w", err)
	}
	rootInit, err := EncodeXPCMessage(0, 0x00000001, map[string]any{})
	if err != nil {
		return nil, err
	}
	if err := writeHTTP2Frame(conn, http2Frame{Type: http2FrameData, StreamID: remoteXPCStreamRoot, Payload: rootInit}); err != nil {
		return nil, fmt.Errorf("remotexpc: init root stream: %w", err)
	}
	if err := writeHTTP2Frame(conn, http2Frame{Type: http2FrameHeaders, Flags: http2FlagEndHeaders, StreamID: remoteXPCStreamReply}); err != nil {
		return nil, fmt.Errorf("remotexpc: open reply stream: %w", err)
	}
	replyInit, err := EncodeXPCMessage(0, 0x00200001, nil)
	if err != nil {
		return nil, err
	}
	if err := writeHTTP2Frame(conn, http2Frame{Type: http2FrameData, StreamID: remoteXPCStreamReply, Payload: replyInit}); err != nil {
		return nil, fmt.Errorf("remotexpc: init reply stream: %w", err)
	}

	c := &RemoteXPCClient{
		conn:    conn,
		pending: make(map[uint64]chan map[string]any),
		pushCh:  make(chan map[string]any, 16),
		doneCh:  make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// DialRemoteXPC connects to an advertised CoreDevice RemoteXPC service and completes the HTTP/2 XPC handshake.
func (c *RSDClient) DialRemoteXPC(ctx context.Context, info RSDHandshakeInfo, serviceName string) (*RemoteXPCClient, error) {
	conn, err := c.DialService(ctx, info, serviceName)
	if err != nil {
		return nil, err
	}
	xpc, err := NewRemoteXPCClient(conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return xpc, nil
}

// SendOneWay sends an XPC dictionary message on the root channel without waiting for a reply.
func (c *RemoteXPCClient) SendOneWay(body map[string]any) error {
	msgID := c.nextMsgID.Add(1)
	raw, err := EncodeXPCMessage(msgID, 0x00000001, body)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return writeHTTP2Frame(c.conn, http2Frame{
		Type:     http2FrameData,
		StreamID: remoteXPCStreamRoot,
		Payload:  raw,
	})
}

// SendReceive sends an XPC dictionary request and waits for the matching reply dictionary.
func (c *RemoteXPCClient) SendReceive(ctx context.Context, body map[string]any) (map[string]any, error) {
	msgID := c.nextMsgID.Add(1)
	raw, err := EncodeXPCMessage(msgID, 0x00000101, body)
	if err != nil {
		return nil, err
	}

	replyCh := make(chan map[string]any, 1)
	c.pendingMu.Lock()
	select {
	case <-c.doneCh:
		c.pendingMu.Unlock()
		return nil, errors.New("remotexpc: client closed")
	default:
	}
	c.pending[msgID] = replyCh
	c.anyWaiter = replyCh
	c.pendingMu.Unlock()

	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, msgID)
		if c.anyWaiter == replyCh {
			c.anyWaiter = nil
		}
		c.pendingMu.Unlock()
	}()

	c.writeMu.Lock()
	wErr := writeHTTP2Frame(c.conn, http2Frame{
		Type:     http2FrameData,
		StreamID: remoteXPCStreamRoot,
		Payload:  raw,
	})
	c.writeMu.Unlock()
	if wErr != nil {
		return nil, fmt.Errorf("remotexpc: write request %d: %w", msgID, wErr)
	}

	select {
	case resp, ok := <-replyCh:
		if !ok {
			return nil, errors.New("remotexpc: connection closed awaiting reply")
		}
		return resp, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("remotexpc: request %d canceled: %w", msgID, ctx.Err())
	case <-c.doneCh:
		return nil, errors.New("remotexpc: stream terminated awaiting reply")
	}
}

// PushChan returns a channel receiving unsolicited XPC push dictionaries sent by the device.
func (c *RemoteXPCClient) PushChan() <-chan map[string]any {
	return c.pushCh
}

// Close closes the underlying RemoteXPC HTTP/2 connection and unblocks all pending calls.
func (c *RemoteXPCClient) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.conn.Close()
	})
	return err
}

func (c *RemoteXPCClient) readLoop() {
	defer func() {
		close(c.doneCh)
		c.pendingMu.Lock()
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		c.anyWaiter = nil
		c.pendingMu.Unlock()
	}()

	br := bufio.NewReaderSize(c.conn, 32*1024)
	streamBufs := make(map[uint32]*bytes.Buffer)
	for {
		frame, err := readHTTP2Frame(br)
		if err != nil {
			c.closeErr = err
			return
		}
		switch frame.Type {
		case http2FrameSettings:
			if frame.Flags&http2FlagAck == 0 {
				c.writeMu.Lock()
				_ = writeHTTP2Frame(c.conn, http2Frame{Type: http2FrameSettings, Flags: http2FlagAck, StreamID: 0})
				c.writeMu.Unlock()
			}
		case http2FramePing:
			if frame.Flags&http2FlagAck == 0 {
				c.writeMu.Lock()
				_ = writeHTTP2Frame(c.conn, http2Frame{Type: http2FramePing, Flags: http2FlagAck, StreamID: 0, Payload: frame.Payload})
				c.writeMu.Unlock()
			}
		case http2FrameData:
			if len(frame.Payload) == 0 {
				continue
			}
			buf := streamBufs[frame.StreamID]
			if buf == nil {
				buf = &bytes.Buffer{}
				streamBufs[frame.StreamID] = buf
			}
			buf.Write(frame.Payload)
			for buf.Len() >= 24 {
				raw := buf.Bytes()
				if binary.LittleEndian.Uint32(raw[0:4]) != xpcWrapperMagic {
					buf.Reset()
					break
				}
				bodyLen := binary.LittleEndian.Uint64(raw[8:16])
				if bodyLen > 64<<20 {
					buf.Reset()
					c.closeErr = fmt.Errorf("xpc: frame body length %d exceeds 64 MiB safety cap", bodyLen)
					return
				}
				totalNeed := uint64(24) + bodyLen
				if uint64(len(raw)) < totalNeed {
					break
				}
				pkt := append([]byte(nil), raw[:totalNeed]...)
				buf.Next(int(totalNeed))

				msgID, _, body, decErr := DecodeXPCMessage(pkt)
				if decErr != nil || body == nil {
					continue
				}
				c.dispatchReply(msgID, body)
			}
		case http2FrameGoAway:
			return
		}
	}
}

func (c *RemoteXPCClient) dispatchReply(msgID uint64, body map[string]any) {
	c.pendingMu.Lock()
	ch, ok := c.pending[msgID]
	if ok {
		delete(c.pending, msgID)
		if c.anyWaiter == ch {
			c.anyWaiter = nil
		}
	} else if msgID == 0 && c.anyWaiter != nil {
		ch = c.anyWaiter
		ok = true
		c.anyWaiter = nil
	}
	c.pendingMu.Unlock()

	if ok {
		select {
		case ch <- body:
		default:
		}
		return
	}
	select {
	case c.pushCh <- body:
	default:
	}
}

// DiscoveredRSDTunnel binds a discovered iOS 17+ CoreDevice tunnel endpoint with its RSDHandshakeInfo.
type DiscoveredRSDTunnel struct {
	Endpoint RSDTunnelEndpoint
	Info     RSDHandshakeInfo
}

// CandidateCoreDeviceAddresses scans local network interfaces for active USB CDC-NCM / CoreDevice
// IPv6 tunnel interfaces (utun/en/ipheth/usb) and derives candidate peer RSD addresses.
func CandidateCoreDeviceAddresses() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		lowerName := strings.ToLower(iface.Name)
		if !strings.HasPrefix(lowerName, "utun") &&
			!strings.HasPrefix(lowerName, "en") &&
			!strings.HasPrefix(lowerName, "ipheth") &&
			!strings.HasPrefix(lowerName, "usb") {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP == nil || ipNet.IP.To4() != nil {
				continue
			}
			ip16 := ipNet.IP.To16()
			if ip16 == nil || len(ip16) != 16 {
				continue
			}
			// Apple CoreDevice tunnels allocate ULA fd00::/8 point-to-point pairs (host ends in ::1 or ::2, peer is the complement).
			if ip16[0] == 0xfd {
				peer := append(net.IP(nil), ip16...)
				if peer[15] == 1 {
					peer[15] = 2
				} else if peer[15] == 2 {
					peer[15] = 1
				} else {
					continue
				}
				cand := peer.String()
				if _, dup := seen[cand]; !dup {
					seen[cand] = struct{}{}
					out = append(out, cand)
				}
			}
		}
	}
	return out
}

// DiscoverLocalCoreDeviceTunnels probes candidate IPv6 tunnel addresses in parallel over pure-Go RSD
// and automatically registers all responding iOS 17+ devices into registry (if non-nil).
func DiscoverLocalCoreDeviceTunnels(ctx context.Context, candidates []string, port uint16, registry *RSDTunnelRegistry) []DiscoveredRSDTunnel {
	if port == 0 {
		port = DefaultRSDPort
	}
	if len(candidates) == 0 {
		candidates = CandidateCoreDeviceAddresses()
	}
	if len(candidates) == 0 {
		return nil
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		results []DiscoveredRSDTunnel
	)
	for _, addr := range candidates {
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			pCtx, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
			defer cancel()
			ep := RSDTunnelEndpoint{Address: target, RSDPort: port}
			info, err := NewRSDClient(ep).Handshake(pCtx)
			if err != nil || strings.TrimSpace(info.UDID) == "" {
				return
			}
			if registry != nil {
				registry.Set(info.UDID, ep)
			}
			mu.Lock()
			results = append(results, DiscoveredRSDTunnel{Endpoint: ep, Info: info})
			mu.Unlock()
		}(addr)
	}
	wg.Wait()
	return results
}

func parseRSDHandshakeDict(dict map[string]any) (RSDHandshakeInfo, bool) {
	msgType, _ := dict["MessageType"].(string)
	rawServices, hasServices := dict["Services"].(map[string]any)
	if !hasServices && msgType != "Handshake" {
		return RSDHandshakeInfo{}, false
	}

	info := RSDHandshakeInfo{
		Services: make(map[string]RSDServiceEntry, len(rawServices)),
	}
	if props, ok := dict["Properties"].(map[string]any); ok {
		info.UDID, _ = props["UniqueDeviceID"].(string)
		info.ProductType, _ = props["ProductType"].(string)
		info.ProductVersion, _ = props["OSVersion"].(string)
		if info.ProductVersion == "" {
			info.ProductVersion, _ = props["ProductVersion"].(string)
		}
		info.BuildVersion, _ = props["BuildVersion"].(string)
	}
	if info.UDID == "" {
		info.UDID, _ = dict["UUID"].(string)
	}

	for name, rawEntry := range rawServices {
		em, ok := rawEntry.(map[string]any)
		if !ok {
			continue
		}
		var port uint16
		switch p := em["Port"].(type) {
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil && n > 0 && n <= 65535 {
				port = uint16(n)
			}
		case int64:
			if p > 0 && p <= 65535 {
				port = uint16(p)
			}
		case uint64:
			if p > 0 && p <= 65535 {
				port = uint16(p)
			}
		}
		ver, _ := em["ServiceVersion"].(string)
		ent, _ := em["Entitlement"].(string)
		usesXPC := false
		if props, ok := em["Properties"].(map[string]any); ok {
			if b, ok := props["UsesRemoteXPC"].(bool); ok {
				usesXPC = b
			}
		}
		info.Services[name] = RSDServiceEntry{
			Name:        name,
			Port:        port,
			ServiceVer:  ver,
			UsesXPC:     usesXPC,
			Entitlement: ent,
		}
	}
	return info, len(info.Services) > 0 || msgType == "Handshake"
}
