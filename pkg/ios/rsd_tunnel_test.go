package ios

import (
	"bytes"
	"context"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

func TestXPCBinaryCodecRoundTrip(t *testing.T) {
	orig := map[string]any{
		"MessageType": "Handshake",
		"Flag":        true,
		"Count":       int64(-42),
		"UVal":        uint64(9001),
		"Ratio":       3.14159,
		"Raw":         []byte{0xde, 0xad, 0xbe, 0xef, 0x01},
		"Items":       []any{"a", int64(2), nil},
		"Nested": map[string]any{
			"Port": "58783",
		},
	}

	wire, err := EncodeXPCMessage(7, 0x00000001, orig)
	if err != nil {
		t.Fatalf("EncodeXPCMessage: %v", err)
	}
	msgID, flags, decoded, err := DecodeXPCMessage(wire)
	if err != nil {
		t.Fatalf("DecodeXPCMessage: %v", err)
	}
	if msgID != 7 || flags != 0x00000001 {
		t.Fatalf("unexpected header: msgID=%d flags=0x%x", msgID, flags)
	}
	if decoded["MessageType"] != "Handshake" || decoded["Flag"] != true || decoded["Count"] != int64(-42) || decoded["UVal"] != uint64(9001) {
		t.Fatalf("unexpected decoded scalar fields: %+v", decoded)
	}
	if !bytes.Equal(decoded["Raw"].([]byte), []byte{0xde, 0xad, 0xbe, 0xef, 0x01}) {
		t.Fatalf("unexpected Raw bytes: %x", decoded["Raw"])
	}
	nested := decoded["Nested"].(map[string]any)
	if nested["Port"] != "58783" {
		t.Fatalf("unexpected Nested.Port: %+v", nested)
	}
}

func TestRSDClient_HandshakeAndDialService(t *testing.T) {
	// 1. Start mock target service (simulating com.apple.instruments.dtservicehub on dynamic port)
	svcLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock service: %v", err)
	}
	defer svcLn.Close()
	svcPort := svcLn.Addr().(*net.TCPAddr).Port

	svcAccepted := make(chan struct{}, 1)
	go func() {
		c, aErr := svcLn.Accept()
		if aErr == nil {
			svcAccepted <- struct{}{}
			_ = c.Close()
		}
	}()

	// 2. Start mock iOS 17+ RSD HTTP/2 RemoteXPC server
	rsdLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock rsd: %v", err)
	}
	defer rsdLn.Close()
	rsdPort := rsdLn.Addr().(*net.TCPAddr).Port

	go func() {
		conn, aErr := rsdLn.Accept()
		if aErr != nil {
			return
		}
		defer conn.Close()

		// Read HTTP/2 client preface
		preface := make([]byte, len(http2ClientPreface))
		if _, err := io.ReadFull(conn, preface); err != nil {
			return
		}
		// Send server SETTINGS
		_ = writeHTTP2Frame(conn, http2Frame{Type: http2FrameSettings, StreamID: 0})

		// Send RSDHandshake XPC dictionary on Stream 1 DATA frame
		handshakeDict := map[string]any{
			"MessageType": "Handshake",
			"Properties": map[string]any{
				"UniqueDeviceID": "00008130-0011223344556677",
				"ProductType":    "iPhone16,2",
				"OSVersion":      "18.2",
				"BuildVersion":   "22C150",
			},
			"Services": map[string]any{
				RSDServiceDVTServiceHub: map[string]any{
					"Port":           strconv.Itoa(svcPort),
					"ServiceVersion": "1",
					"Properties": map[string]any{
						"UsesRemoteXPC": true,
					},
				},
				RSDServiceTestmanagerd: map[string]any{
					"Port":           "59001",
					"ServiceVersion": "1",
				},
			},
		}
		xpcBytes, err := EncodeXPCMessage(1, 0x00000001, handshakeDict)
		if err != nil {
			return
		}
		// Split across two DATA frames to also exercise multi-frame reassembly!
		mid := len(xpcBytes) / 2
		_ = writeHTTP2Frame(conn, http2Frame{Type: http2FrameData, StreamID: remoteXPCStreamRoot, Payload: xpcBytes[:mid]})
		_ = writeHTTP2Frame(conn, http2Frame{Type: http2FrameData, StreamID: remoteXPCStreamRoot, Payload: xpcBytes[mid:]})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	client := NewRSDClient(RSDTunnelEndpoint{
		Address: "127.0.0.1",
		RSDPort: uint16(rsdPort),
	})
	info, err := client.Handshake(ctx)
	if err != nil {
		t.Fatalf("RSD Handshake() error: %v", err)
	}
	if info.UDID != "00008130-0011223344556677" || info.ProductVersion != "18.2" {
		t.Fatalf("unexpected RSD info: %+v", info)
	}
	entry, ok := info.Services[RSDServiceDVTServiceHub]
	if !ok || int(entry.Port) != svcPort || !entry.UsesXPC {
		t.Fatalf("unexpected dtservicehub service entry: %+v", entry)
	}

	svcConn, err := client.DialService(ctx, info, RSDServiceDVTServiceHub)
	if err != nil {
		t.Fatalf("DialService() error: %v", err)
	}
	_ = svcConn.Close()

	select {
	case <-svcAccepted:
	case <-time.After(1 * time.Second):
		t.Fatal("mock dtservicehub never received TCP connection")
	}
}

func TestDiscoverLocalCoreDeviceTunnelsAndRegistry(t *testing.T) {
	rsdLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock rsd: %v", err)
	}
	defer rsdLn.Close()
	rsdPort := uint16(rsdLn.Addr().(*net.TCPAddr).Port)

	go func() {
		conn, aErr := rsdLn.Accept()
		if aErr != nil {
			return
		}
		defer conn.Close()
		preface := make([]byte, len(http2ClientPreface))
		if _, err := io.ReadFull(conn, preface); err != nil {
			return
		}
		_ = writeHTTP2Frame(conn, http2Frame{Type: http2FrameSettings, StreamID: 0})
		handshakeDict := map[string]any{
			"MessageType": "Handshake",
			"Properties": map[string]any{
				"UniqueDeviceID": "00008140-AUTO-DISC",
				"OSVersion":      "18.3",
			},
			"Services": map[string]any{
				RSDServiceDVTServiceHub: map[string]any{"Port": "58999"},
			},
		}
		xpcBytes, _ := EncodeXPCMessage(1, 0x00000001, handshakeDict)
		_ = writeHTTP2Frame(conn, http2Frame{Type: http2FrameData, StreamID: remoteXPCStreamRoot, Payload: xpcBytes})
	}()

	reg := NewRSDTunnelRegistry()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	discovered := DiscoverLocalCoreDeviceTunnels(ctx, []string{"127.0.0.1"}, rsdPort, reg)
	if len(discovered) != 1 || discovered[0].Info.UDID != "00008140-AUTO-DISC" {
		t.Fatalf("unexpected discovered tunnels: %+v", discovered)
	}
	ep, ok := reg.Get("00008140-AUTO-DISC")
	if !ok || ep.Address != "127.0.0.1" || ep.RSDPort != rsdPort {
		t.Fatalf("registry lookup failed: ep=%+v ok=%v", ep, ok)
	}
}

func TestRemoteXPCClient_SendReceiveAndUnarchiveCustomObject(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	go func() {
		serverConn, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		defer serverConn.Close()
		preface := make([]byte, len(http2ClientPreface))
		if _, err := io.ReadFull(serverConn, preface); err != nil {
			return
		}
		_ = writeHTTP2Frame(serverConn, http2Frame{Type: http2FrameSettings, StreamID: 0})
		for {
			f, err := readHTTP2Frame(serverConn)
			if err != nil {
				return
			}
			if f.Type != http2FrameData || len(f.Payload) < 24 {
				continue
			}
			msgID, _, body, decErr := DecodeXPCMessage(f.Payload)
			if decErr != nil || body == nil || msgID == 0 {
				continue
			}
			action, _ := body["action"].(string)
			resp, _ := EncodeXPCMessage(msgID, 0x00000101, map[string]any{
				"ok":     true,
				"echoed": action,
			})
			_ = writeHTTP2Frame(serverConn, http2Frame{
				Type:     http2FrameData,
				StreamID: remoteXPCStreamReply,
				Payload:  resp,
			})
		}
	}()

	clientConn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	defer clientConn.Close()

	xpc, err := NewRemoteXPCClient(clientConn)
	if err != nil {
		t.Fatalf("NewRemoteXPCClient: %v", err)
	}
	defer xpc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	r1, err := xpc.SendReceive(ctx, map[string]any{"action": "tap"})
	if err != nil || r1["ok"] != true || r1["echoed"] != "tap" {
		t.Fatalf("SendReceive #1 = %+v err=%v", r1, err)
	}
	r2, err := xpc.SendReceive(ctx, map[string]any{"action": "screenshot"})
	if err != nil || r2["ok"] != true || r2["echoed"] != "screenshot" {
		t.Fatalf("SendReceive #2 = %+v err=%v", r2, err)
	}

	// Verify enhanced NSKeyedArchiver custom object + NSData round-trip
	archived, err := ArchiveNSKeyedObject(nsKeyedCustomObject{
		ClassName: "AXAuditInspectorFocus_v1",
		Fields: map[string]any{
			"CaptionText_v1":  "Sign In",
			"ElementFrame_v1": "{{20, 40}, {120, 44}}",
			"RawBytes":        []byte{0x89, 0x50, 0x4e, 0x47},
		},
	})
	if err != nil {
		t.Fatalf("ArchiveNSKeyedObject: %v", err)
	}
	decoded, err := unarchiveNSKeyedObject(archived)
	if err != nil {
		t.Fatalf("unarchiveNSKeyedObject: %v", err)
	}
	dm, ok := decoded.(map[string]any)
	if !ok || dm["$class"] != "AXAuditInspectorFocus_v1" || dm["CaptionText_v1"] != "Sign In" {
		t.Fatalf("unexpected unarchived custom object: %#v", decoded)
	}
	if !bytes.Equal(dm["RawBytes"].([]byte), []byte{0x89, 0x50, 0x4e, 0x47}) {
		t.Fatalf("unexpected RawBytes: %x", dm["RawBytes"])
	}
}
