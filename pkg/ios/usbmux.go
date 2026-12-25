package ios

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf16"
)

const (
	DefaultUnixUSBMuxAddr    = "/var/run/usbmuxd"
	DefaultWindowsUSBMuxAddr = "127.0.0.1:27015"
	LockdowndPort            = 62078

	usbmuxHeaderSize      = 16
	usbmuxProtocolVersion = 1
	usbmuxPacketTypePlist = 8
	usbmuxMaxPayloadBytes = 8 << 20 // 8 MiB
	lockdownMaxBytes      = 8 << 20 // 8 MiB
	defaultUSBMuxTimeout  = 3 * time.Second
)

// USBMuxDevice describes an attached USB or Wi-Fi iOS device reported by usbmuxd ListDevices.
type USBMuxDevice struct {
	DeviceID       int
	SerialNumber   string
	ConnectionType string // "USB" or "Network"
	ProductID      int
}

// LockdownValues holds public hardware metadata queried from lockdownd (port 62078).
type LockdownValues struct {
	DeviceName      string
	ProductType     string
	ProductVersion  string
	BuildVersion    string
	CPUArchitecture string
	UniqueDeviceID  string
}

// USBMuxClient speaks the pure-Go usbmuxd v3 XML plist protocol and lockdownd port 62078 framing.
type USBMuxClient struct {
	addr           string
	commandTimeout time.Duration
	nextTag        atomic.Uint32
}

// NewUSBMuxClient constructs a pure-Go usbmuxd client. If addr is empty, AERO_IOS_USBMUXD_ADDR / AEROTEST_USBMUXD_ADDR
// or the OS default (/var/run/usbmuxd on macOS/Linux, 127.0.0.1:27015 on Windows) is used.
func NewUSBMuxClient(addr string) *USBMuxClient {
	return &USBMuxClient{
		addr:           strings.TrimSpace(addr),
		commandTimeout: defaultUSBMuxTimeout,
	}
}

// Endpoint returns the network ("unix" or "tcp") and address used to dial usbmuxd.
func (c *USBMuxClient) Endpoint() (string, string) {
	raw := c.addr
	if raw == "" {
		for _, envKey := range []string{"AERO_IOS_USBMUXD_ADDR", "AEROTEST_USBMUXD_ADDR"} {
			if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
				raw = v
				break
			}
		}
	}
	if raw == "" {
		if runtime.GOOS == "windows" {
			return "tcp", DefaultWindowsUSBMuxAddr
		}
		return "unix", DefaultUnixUSBMuxAddr
	}
	if strings.HasPrefix(raw, "unix://") {
		return "unix", strings.TrimPrefix(raw, "unix://")
	}
	if strings.HasPrefix(raw, "tcp://") {
		return "tcp", strings.TrimPrefix(raw, "tcp://")
	}
	if strings.HasPrefix(raw, "/") || strings.Contains(raw, string(os.PathSeparator)) {
		return "unix", raw
	}
	if _, _, err := net.SplitHostPort(raw); err == nil {
		return "tcp", raw
	}
	return "unix", raw
}

// Htons converts a 16-bit host port number into big-endian-in-uint16 as required by usbmuxd Connect PortNumber.
func Htons(port uint16) uint16 {
	return (port<<8)&0xff00 | (port>>8)&0x00ff
}

func (c *USBMuxClient) dial(ctx context.Context) (net.Conn, error) {
	network, address := c.Endpoint()
	d := net.Dialer{Timeout: c.commandTimeout}
	conn, err := d.DialContext(ctx, network, address)
	if err != nil {
		return nil, fmt.Errorf("usbmuxd dial %s %s: %w", network, address, err)
	}
	return conn, nil
}

// ListDevices sends MessageType="ListDevices" (kLibUSBMuxVersion=3) and parses connected iOS devices.
func (c *USBMuxClient) ListDevices(ctx context.Context) ([]USBMuxDevice, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	dl := time.Now().Add(c.commandTimeout)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)

	tag := c.nextTag.Add(1)
	req := map[string]any{
		"BundleID":            "dev.aerotest.agent",
		"ClientVersionString": "aerotest-agent",
		"MessageType":         "ListDevices",
		"ProgName":            "aerotest-agent",
		"kLibUSBMuxVersion":   3,
	}
	if err := writeUSBMuxPlistPacket(conn, tag, req); err != nil {
		return nil, err
	}

	_, resp, err := readUSBMuxPlistPacket(conn)
	if err != nil {
		return nil, err
	}

	rawList, _ := resp["DeviceList"].([]any)
	bySerial := make(map[string]USBMuxDevice, len(rawList))
	var order []string

	for _, item := range rawList {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		devID := asInt(entry["DeviceID"])
		props, _ := entry["Properties"].(map[string]any)
		if props != nil && devID == 0 {
			devID = asInt(props["DeviceID"])
		}
		var serial, connType string
		var prodID int
		if props != nil {
			serial = strings.TrimSpace(asString(props["SerialNumber"]))
			connType = strings.TrimSpace(asString(props["ConnectionType"]))
			prodID = asInt(props["ProductID"])
		}
		if serial == "" || devID <= 0 {
			continue
		}
		if connType == "" {
			connType = "USB"
		}

		key := strings.ToLower(serial)
		prev, exists := bySerial[key]
		if !exists {
			order = append(order, key)
			bySerial[key] = USBMuxDevice{
				DeviceID:       devID,
				SerialNumber:   serial,
				ConnectionType: connType,
				ProductID:      prodID,
			}
			continue
		}
		// Prefer USB attachment over Network when both appear simultaneously for the same UDID.
		if !strings.EqualFold(prev.ConnectionType, "USB") && strings.EqualFold(connType, "USB") {
			bySerial[key] = USBMuxDevice{
				DeviceID:       devID,
				SerialNumber:   serial,
				ConnectionType: connType,
				ProductID:      prodID,
			}
		}
	}

	out := make([]USBMuxDevice, 0, len(order))
	for _, key := range order {
		out = append(out, bySerial[key])
	}
	return out, nil
}

// DialDevicePort upgrades a usbmuxd connection into a direct TCP stream to `port` on `deviceID`.
func (c *USBMuxClient) DialDevicePort(ctx context.Context, deviceID int, port uint16) (net.Conn, error) {
	if deviceID <= 0 {
		return nil, fmt.Errorf("usbmuxd connect: invalid deviceID %d", deviceID)
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}

	dl := time.Now().Add(c.commandTimeout)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)

	tag := c.nextTag.Add(1)
	req := map[string]any{
		"BundleID":            "dev.aerotest.agent",
		"ClientVersionString": "aerotest-agent",
		"DeviceID":            deviceID,
		"MessageType":         "Connect",
		"PortNumber":          int(Htons(port)),
		"ProgName":            "aerotest-agent",
		"kLibUSBMuxVersion":   3,
	}
	if err := writeUSBMuxPlistPacket(conn, tag, req); err != nil {
		_ = conn.Close()
		return nil, err
	}

	_, resp, err := readUSBMuxPlistPacket(conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	num := asInt(resp["Number"])
	if num != 0 {
		_ = conn.Close()
		return nil, fmt.Errorf("usbmuxd connect device %d port %d rejected with code %d", deviceID, port, num)
	}

	if ctxDL, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(ctxDL)
	} else {
		_ = conn.SetDeadline(time.Time{})
	}
	return conn, nil
}

// DialSerialPort looks up `serial` (UDID) in usbmuxd ListDevices and dials `port` on that device.
func (c *USBMuxClient) DialSerialPort(ctx context.Context, serial string, port uint16) (net.Conn, error) {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return nil, errors.New("usbmuxd: device serial must not be empty")
	}
	devs, err := c.ListDevices(ctx)
	if err != nil {
		return nil, err
	}
	for _, d := range devs {
		if strings.EqualFold(d.SerialNumber, serial) {
			return c.DialDevicePort(ctx, d.DeviceID, port)
		}
	}
	return nil, fmt.Errorf("usbmuxd: device %q not found", serial)
}

// QueryLockdowndValues connects to lockdownd (port 62078) and queries DeviceName, ProductType,
// ProductVersion, BuildVersion, and CPUArchitecture using [uint32 BE length][XML plist] framing.
func (c *USBMuxClient) QueryLockdowndValues(ctx context.Context, deviceID int) (LockdownValues, error) {
	qCtx, cancel := context.WithTimeout(ctx, c.commandTimeout)
	defer cancel()

	conn, err := c.DialDevicePort(qCtx, deviceID, LockdowndPort)
	if err != nil {
		return LockdownValues{}, err
	}
	defer conn.Close()

	if dl, ok := qCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	resp, err := lockdownRPC(conn, map[string]any{
		"Label":   "aerotest",
		"Request": "GetValue",
	})
	if err != nil {
		return LockdownValues{}, err
	}

	var out LockdownValues
	if valMap, ok := resp["Value"].(map[string]any); ok {
		out.DeviceName = strings.TrimSpace(asString(valMap["DeviceName"]))
		out.ProductType = strings.TrimSpace(asString(valMap["ProductType"]))
		out.ProductVersion = strings.TrimSpace(asString(valMap["ProductVersion"]))
		out.BuildVersion = strings.TrimSpace(asString(valMap["BuildVersion"]))
		out.CPUArchitecture = strings.TrimSpace(asString(valMap["CPUArchitecture"]))
		out.UniqueDeviceID = strings.TrimSpace(asString(valMap["UniqueDeviceID"]))
	}

	queryKey := func(key string) string {
		r, kErr := lockdownRPC(conn, map[string]any{
			"Key":     key,
			"Label":   "aerotest",
			"Request": "GetValue",
		})
		if kErr != nil {
			return ""
		}
		return strings.TrimSpace(asString(r["Value"]))
	}

	if out.DeviceName == "" {
		out.DeviceName = queryKey("DeviceName")
	}
	if out.ProductType == "" {
		out.ProductType = queryKey("ProductType")
	}
	if out.ProductVersion == "" {
		out.ProductVersion = queryKey("ProductVersion")
	}
	if out.CPUArchitecture == "" {
		out.CPUArchitecture = queryKey("CPUArchitecture")
	}
	return out, nil
}

// ReadBattery queries com.apple.mobile.battery over lockdownd port 62078 when accessible.
func (c *USBMuxClient) ReadBattery(ctx context.Context, deviceID int) (int, error) {
	qCtx, cancel := context.WithTimeout(ctx, c.commandTimeout)
	defer cancel()

	conn, err := c.DialDevicePort(qCtx, deviceID, LockdowndPort)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	if dl, ok := qCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	resp, err := lockdownRPC(conn, map[string]any{
		"Domain":  "com.apple.mobile.battery",
		"Label":   "aerotest",
		"Request": "GetValue",
	})
	if err != nil {
		return 0, err
	}
	valMap, ok := resp["Value"].(map[string]any)
	if !ok {
		return 0, errors.New("lockdownd battery domain unavailable")
	}
	rawCap, has := valMap["BatteryCurrentCapacity"]
	if !has {
		return 0, errors.New("lockdownd BatteryCurrentCapacity missing")
	}
	level := asInt(rawCap)
	if level < 0 {
		level = 0
	} else if level > 100 {
		level = 100
	}
	return level, nil
}

func lockdownRPC(conn net.Conn, req map[string]any) (map[string]any, error) {
	payload, err := EncodeXMLPlist(req)
	if err != nil {
		return nil, err
	}
	var lenHdr [4]byte
	binary.BigEndian.PutUint32(lenHdr[:], uint32(len(payload)))
	if err := writeAll(conn, lenHdr[:]); err != nil {
		return nil, fmt.Errorf("lockdownd write header: %w", err)
	}
	if err := writeAll(conn, payload); err != nil {
		return nil, fmt.Errorf("lockdownd write plist: %w", err)
	}

	if _, err := io.ReadFull(conn, lenHdr[:]); err != nil {
		return nil, fmt.Errorf("lockdownd read header: %w", err)
	}
	respLen := binary.BigEndian.Uint32(lenHdr[:])
	if respLen == 0 || respLen > lockdownMaxBytes {
		return nil, fmt.Errorf("lockdownd invalid payload size %d", respLen)
	}
	respBuf := make([]byte, respLen)
	if _, err := io.ReadFull(conn, respBuf); err != nil {
		return nil, fmt.Errorf("lockdownd read plist: %w", err)
	}
	return DecodePlist(respBuf)
}

func writeUSBMuxPlistPacket(w io.Writer, tag uint32, dict map[string]any) error {
	payload, err := EncodeXMLPlist(dict)
	if err != nil {
		return err
	}
	totalLen := uint32(usbmuxHeaderSize + len(payload))
	var hdr [usbmuxHeaderSize]byte
	binary.LittleEndian.PutUint32(hdr[0:4], totalLen)
	binary.LittleEndian.PutUint32(hdr[4:8], usbmuxProtocolVersion)
	binary.LittleEndian.PutUint32(hdr[8:12], usbmuxPacketTypePlist)
	binary.LittleEndian.PutUint32(hdr[12:16], tag)

	if err := writeAll(w, hdr[:]); err != nil {
		return fmt.Errorf("usbmuxd write header: %w", err)
	}
	if err := writeAll(w, payload); err != nil {
		return fmt.Errorf("usbmuxd write payload: %w", err)
	}
	return nil
}

func readUSBMuxPlistPacket(r io.Reader) (uint32, map[string]any, error) {
	var hdr [usbmuxHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, fmt.Errorf("usbmuxd read header: %w", err)
	}
	totalLen := binary.LittleEndian.Uint32(hdr[0:4])
	if totalLen < usbmuxHeaderSize || totalLen > usbmuxHeaderSize+usbmuxMaxPayloadBytes {
		return 0, nil, fmt.Errorf("usbmuxd invalid packet length %d", totalLen)
	}
	msgType := binary.LittleEndian.Uint32(hdr[8:12])
	tag := binary.LittleEndian.Uint32(hdr[12:16])

	payloadLen := totalLen - usbmuxHeaderSize
	payload := make([]byte, payloadLen)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, fmt.Errorf("usbmuxd read payload: %w", err)
	}

	if msgType != usbmuxPacketTypePlist {
		// Legacy binary result fallback (4-byte uint32 result code)
		if msgType == 1 && len(payload) >= 4 {
			code := int(binary.LittleEndian.Uint32(payload[:4]))
			return tag, map[string]any{"MessageType": "Result", "Number": code}, nil
		}
		return 0, nil, fmt.Errorf("usbmuxd unexpected message type %d", msgType)
	}

	dict, err := DecodePlist(payload)
	if err != nil {
		return 0, nil, err
	}
	return tag, dict, nil
}

// --- Minimal Dependency-Free XML Plist Encoder & XML/Binary Plist Decoder ---

const xmlPlistPrologue = `<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
	`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n" +
	`<plist version="1.0">` + "\n"

// EncodeXMLPlist serializes a map[string]any into an Apple XML Property List v1.0 document.
func EncodeXMLPlist(dict map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(xmlPlistPrologue)
	if err := encodePlistValue(&buf, dict); err != nil {
		return nil, err
	}
	buf.WriteString("\n</plist>\n")
	return buf.Bytes(), nil
}

func encodePlistValue(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case map[string]any:
		buf.WriteString("<dict>")
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			buf.WriteString("<key>")
			if err := xml.EscapeText(buf, []byte(k)); err != nil {
				return err
			}
			buf.WriteString("</key>")
			if err := encodePlistValue(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteString("</dict>")
	case []any:
		buf.WriteString("<array>")
		for _, elem := range val {
			if err := encodePlistValue(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteString("</array>")
	case []map[string]any:
		buf.WriteString("<array>")
		for _, elem := range val {
			if err := encodePlistValue(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteString("</array>")
	case []string:
		buf.WriteString("<array>")
		for _, elem := range val {
			if err := encodePlistValue(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteString("</array>")
	case string:
		buf.WriteString("<string>")
		if err := xml.EscapeText(buf, []byte(val)); err != nil {
			return err
		}
		buf.WriteString("</string>")
	case int:
		buf.WriteString("<integer>" + strconv.Itoa(val) + "</integer>")
	case int64:
		buf.WriteString("<integer>" + strconv.FormatInt(val, 10) + "</integer>")
	case uint16:
		buf.WriteString("<integer>" + strconv.FormatUint(uint64(val), 10) + "</integer>")
	case uint32:
		buf.WriteString("<integer>" + strconv.FormatUint(uint64(val), 10) + "</integer>")
	case uint64:
		buf.WriteString("<integer>" + strconv.FormatUint(val, 10) + "</integer>")
	case float64:
		buf.WriteString("<real>" + strconv.FormatFloat(val, 'g', -1, 64) + "</real>")
	case bool:
		if val {
			buf.WriteString("<true/>")
		} else {
			buf.WriteString("<false/>")
		}
	case []byte:
		buf.WriteString("<data>")
		buf.WriteString(base64.StdEncoding.EncodeToString(val))
		buf.WriteString("</data>")
	default:
		return fmt.Errorf("plist: unsupported Go value type %T", v)
	}
	return nil
}

// DecodePlist parses an Apple XML Plist (or bplist00 binary plist) with a top-level <dict>.
func DecodePlist(raw []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.HasPrefix(trimmed, []byte("bplist00")) {
		v, err := decodeBinaryPlist(trimmed)
		if err != nil {
			return nil, err
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("bplist: expected root dict, got %T", v)
		}
		return m, nil
	}

	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("plist xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if se.Name.Local == "plist" {
			continue
		}
		val, err := decodeXMLPlistElement(dec, se)
		if err != nil {
			return nil, err
		}
		dict, ok := val.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("plist xml: expected top-level <dict>, got <%s>", se.Name.Local)
		}
		return dict, nil
	}
}

const (
	maxPlistNestingDepth   = 64
	maxBplistDecodedNodes  = 100_000
)

func decodeXMLPlistElement(dec *xml.Decoder, start xml.StartElement) (any, error) {
	return decodeXMLPlistElementDepth(dec, start, 0)
}

func decodeXMLPlistElementDepth(dec *xml.Decoder, start xml.StartElement, depth int) (any, error) {
	if depth > maxPlistNestingDepth {
		return nil, errors.New("plist xml: maximum nesting depth exceeded")
	}
	switch start.Name.Local {
	case "dict":
		out := make(map[string]any)
		var pendingKey string
		hasKey := false
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				if t.Name.Local == "dict" {
					return out, nil
				}
			case xml.StartElement:
				if t.Name.Local == "key" {
					var k string
					if err := dec.DecodeElement(&k, &t); err != nil {
						return nil, err
					}
					pendingKey = k
					hasKey = true
					continue
				}
				v, err := decodeXMLPlistElementDepth(dec, t, depth+1)
				if err != nil {
					return nil, err
				}
				if hasKey {
					out[pendingKey] = v
					hasKey = false
				}
			}
		}

	case "array":
		var arr []any
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				if t.Name.Local == "array" {
					return arr, nil
				}
			case xml.StartElement:
				elem, err := decodeXMLPlistElementDepth(dec, t, depth+1)
				if err != nil {
					return nil, err
				}
				arr = append(arr, elem)
			}
		}

	case "string", "date":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			return nil, err
		}
		return s, nil

	case "integer":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			return nil, err
		}
		s = strings.TrimSpace(s)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, nil
		}
		if u, err := strconv.ParseUint(s, 10, 64); err == nil {
			return int64(u), nil
		}
		return int64(0), fmt.Errorf("plist xml: invalid integer %q", s)

	case "real":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			return nil, err
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return nil, err
		}
		return f, nil

	case "true":
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return true, nil

	case "false":
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return false, nil

	case "data":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			return nil, err
		}
		compact := strings.Map(func(r rune) rune {
			if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
				return -1
			}
			return r
		}, s)
		b, err := base64.StdEncoding.DecodeString(compact)
		if err != nil {
			return nil, fmt.Errorf("plist xml: decode <data>: %w", err)
		}
		return b, nil

	default:
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return nil, nil
	}
}

// decodeBinaryPlist decodes Apple bplist00 payloads emitted by newer macOS/iOS daemons.
func decodeBinaryPlist(data []byte) (any, error) {
	if len(data) < 40 || string(data[:8]) != "bplist00" {
		return nil, errors.New("bplist: invalid header")
	}
	trailer := data[len(data)-32:]
	offsetIntSize := int(trailer[6])
	objectRefSize := int(trailer[7])
	numObjects := int(binary.BigEndian.Uint64(trailer[8:16]))
	topObject := int(binary.BigEndian.Uint64(trailer[16:24]))
	offsetTableStart := int(binary.BigEndian.Uint64(trailer[24:32]))

	if offsetIntSize < 1 || offsetIntSize > 8 || objectRefSize < 1 || objectRefSize > 8 {
		return nil, errors.New("bplist: unsupported int/ref size")
	}
	if numObjects <= 0 || numObjects > 1<<20 || topObject < 0 || topObject >= numObjects {
		return nil, errors.New("bplist: invalid object counts")
	}
	if offsetTableStart < 8 || uint64(offsetTableStart)+uint64(numObjects)*uint64(offsetIntSize) > uint64(len(data)-32) {
		return nil, errors.New("bplist: invalid offset table bounds")
	}

	readSizedUint := func(off, width int) (int, error) {
		if off < 0 || off+width > len(data) {
			return 0, errors.New("bplist: out-of-bounds integer read")
		}
		var v uint64
		for i := 0; i < width; i++ {
			v = (v << 8) | uint64(data[off+i])
		}
		return int(v), nil
	}

	offsets := make([]int, numObjects)
	for i := 0; i < numObjects; i++ {
		off, err := readSizedUint(offsetTableStart+i*offsetIntSize, offsetIntSize)
		if err != nil {
			return nil, err
		}
		offsets[i] = off
	}

	visited := make(map[int]bool)
	decodedNodes := 0
	var decodeObj func(idx int, depth int) (any, error)
	decodeObj = func(idx int, depth int) (any, error) {
		if depth > maxPlistNestingDepth {
			return nil, errors.New("bplist: maximum nesting depth exceeded")
		}
		decodedNodes++
		if decodedNodes > maxBplistDecodedNodes {
			return nil, errors.New("bplist: decoded object budget exceeded")
		}
		if idx < 0 || idx >= numObjects {
			return nil, fmt.Errorf("bplist: invalid object ref %d", idx)
		}
		if visited[idx] {
			return nil, errors.New("bplist: cyclic reference")
		}
		visited[idx] = true
		defer delete(visited, idx)

		pos := offsets[idx]
		if pos < 8 || pos >= len(data)-32 {
			return nil, errors.New("bplist: object offset out of range")
		}
		marker := data[pos]
		kind := marker >> 4
		info := int(marker & 0x0f)
		pos++

		readCount := func() (int, int, error) {
			if info != 0x0f {
				return info, pos, nil
			}
			if pos >= len(data) || (data[pos]>>4) != 0x01 {
				return 0, 0, errors.New("bplist: invalid extended length marker")
			}
			widthPow := int(data[pos] & 0x0f)
			if widthPow > 3 {
				return 0, 0, errors.New("bplist: extended length width out of range")
			}
			intBytes := 1 << widthPow
			pos++
			cnt, err := readSizedUint(pos, intBytes)
			if err != nil || cnt < 0 || cnt > len(data) {
				return 0, 0, errors.New("bplist: extended length out of range")
			}
			return cnt, pos + intBytes, nil
		}

		switch kind {
		case 0x0:
			switch info {
			case 0x08:
				return false, nil
			case 0x09:
				return true, nil
			default:
				return nil, nil
			}
		case 0x1:
			if info > 3 {
				return nil, errors.New("bplist: int width out of range")
			}
			intBytes := 1 << info
			val, err := readSizedUint(pos, intBytes)
			if err != nil {
				return nil, err
			}
			return int64(val), nil
		case 0x2:
			if info > 3 {
				return nil, errors.New("bplist: float width out of range")
			}
			byteLen := 1 << info
			if pos+byteLen > len(data) {
				return nil, errors.New("bplist: float out of range")
			}
			if byteLen == 4 {
				return float64(math.Float32frombits(binary.BigEndian.Uint32(data[pos : pos+4]))), nil
			}
			if byteLen == 8 {
				return math.Float64frombits(binary.BigEndian.Uint64(data[pos : pos+8])), nil
			}
			return float64(0), nil
		case 0x4:
			cnt, nextPos, err := readCount()
			if err != nil || cnt < 0 || cnt > len(data)-nextPos {
				return nil, errors.New("bplist: data out of range")
			}
			return bytes.Clone(data[nextPos : nextPos+cnt]), nil
		case 0x5:
			cnt, nextPos, err := readCount()
			if err != nil || cnt < 0 || cnt > len(data)-nextPos {
				return nil, errors.New("bplist: ascii string out of range")
			}
			return string(data[nextPos : nextPos+cnt]), nil
		case 0x6:
			cnt, nextPos, err := readCount()
			if err != nil || cnt < 0 || cnt > (len(data)-nextPos)/2 {
				return nil, errors.New("bplist: utf16 string out of range")
			}
			u16 := make([]uint16, cnt)
			for i := 0; i < cnt; i++ {
				u16[i] = binary.BigEndian.Uint16(data[nextPos+i*2 : nextPos+i*2+2])
			}
			return string(utf16.Decode(u16)), nil
		case 0x8:
			uidBytes := info + 1
			val, err := readSizedUint(pos, uidBytes)
			if err != nil {
				return nil, err
			}
			return bplistUID(val), nil
		case 0xa:
			cnt, nextPos, err := readCount()
			if err != nil || cnt < 0 || cnt > (len(data)-nextPos)/objectRefSize {
				return nil, errors.New("bplist: array out of range")
			}
			arr := make([]any, cnt)
			for i := 0; i < cnt; i++ {
				ref, rErr := readSizedUint(nextPos+i*objectRefSize, objectRefSize)
				if rErr != nil {
					return nil, rErr
				}
				elem, dErr := decodeObj(ref, depth+1)
				if dErr != nil {
					return nil, dErr
				}
				arr[i] = elem
			}
			return arr, nil
		case 0xd:
			cnt, nextPos, err := readCount()
			if err != nil || cnt < 0 || cnt > (len(data)-nextPos)/(2*objectRefSize) {
				return nil, errors.New("bplist: dict out of range")
			}
			dict := make(map[string]any, cnt)
			valBase := nextPos + cnt*objectRefSize
			for i := 0; i < cnt; i++ {
				kRef, err1 := readSizedUint(nextPos+i*objectRefSize, objectRefSize)
				vRef, err2 := readSizedUint(valBase+i*objectRefSize, objectRefSize)
				if err1 != nil || err2 != nil {
					return nil, errors.New("bplist: dict ref error")
				}
				kObj, err1 := decodeObj(kRef, depth+1)
				vObj, err2 := decodeObj(vRef, depth+1)
				if err1 != nil || err2 != nil {
					return nil, errors.New("bplist: dict entry decode error")
				}
				if ks, ok := kObj.(string); ok {
					dict[ks] = vObj
				}
			}
			return dict, nil
		default:
			return nil, nil
		}
	}

	return decodeObj(topObject, 0)
}

func asString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	default:
		return ""
	}
}

func asInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case uint64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}
