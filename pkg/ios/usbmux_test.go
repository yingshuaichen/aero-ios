package ios

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

type mockUSBMuxServer struct {
	sockPath   string
	listener   net.Listener
	devices    []map[string]any
	portTarget map[uint16]func(conn net.Conn)
}

func startMockUSBMuxServer(t *testing.T, devices []map[string]any, portTarget map[uint16]func(conn net.Conn)) *mockUSBMuxServer {
	t.Helper()
	// Use short /tmp prefix so Unix domain socket sun_path stays well under macOS 104-byte limit.
	tmpDir, err := os.MkdirTemp("/tmp", "usbmux-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	sockPath := filepath.Join(tmpDir, "usbmuxd.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Listen unix %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	srv := &mockUSBMuxServer{
		sockPath:   sockPath,
		listener:   ln,
		devices:    devices,
		portTarget: portTarget,
	}

	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go srv.handleConn(conn)
		}
	}()
	return srv
}

func (m *mockUSBMuxServer) handleConn(conn net.Conn) {
	tag, req, err := readUSBMuxPlistPacket(conn)
	if err != nil {
		_ = conn.Close()
		return
	}
	msgType := asString(req["MessageType"])
	switch msgType {
	case "ListDevices":
		_ = writeUSBMuxPlistPacket(conn, tag, map[string]any{
			"DeviceList": m.devices,
		})
		_ = conn.Close()

	case "Connect":
		rawPort := uint16(asInt(req["PortNumber"]))
		hostPort := Htons(rawPort) // ntohs
		handler, ok := m.portTarget[hostPort]
		if !ok {
			_ = writeUSBMuxPlistPacket(conn, tag, map[string]any{
				"MessageType": "Result",
				"Number":      3, // connection refused
			})
			_ = conn.Close()
			return
		}
		if err := writeUSBMuxPlistPacket(conn, tag, map[string]any{
			"MessageType": "Result",
			"Number":      0,
		}); err != nil {
			_ = conn.Close()
			return
		}
		handler(conn)

	default:
		_ = conn.Close()
	}
}

func serveMockLockdownd(values map[string]any, battery int) func(conn net.Conn) {
	return func(conn net.Conn) {
		defer conn.Close()
		var lenHdr [4]byte
		for {
			if _, err := io.ReadFull(conn, lenHdr[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint32(lenHdr[:])
			buf := make([]byte, n)
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			req, err := DecodePlist(buf)
			if err != nil {
				return
			}

			domain := asString(req["Domain"])
			key := asString(req["Key"])

			var resp map[string]any
			switch {
			case domain == "com.apple.mobile.battery":
				resp = map[string]any{
					"Request": "GetValue",
					"Value": map[string]any{
						"BatteryCurrentCapacity": battery,
						"BatteryIsCharging":      true,
					},
				}
			case key != "":
				resp = map[string]any{
					"Key":     key,
					"Request": "GetValue",
					"Value":   values[key],
				}
			default:
				resp = map[string]any{
					"Request": "GetValue",
					"Value":   values,
				}
			}

			out, err := EncodeXMLPlist(resp)
			if err != nil {
				return
			}
			binary.BigEndian.PutUint32(lenHdr[:], uint32(len(out)))
			if err := writeAll(conn, lenHdr[:]); err != nil {
				return
			}
			if err := writeAll(conn, out); err != nil {
				return
			}
		}
	}
}

func TestUSBMuxClient_ListDevicesLockdowndAndDualStackDiscover(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix domain socket mock skipped on windows")
	}

	const udid6s = "0c1de807f3dfbb41d84756357b0fd96129326790"
	const udid11ProMax = "00008030-0011223344556677"

	mockDevs := []map[string]any{
		// Same UDID reported over Network first, then USB: USB must win deduplication!
		{
			"DeviceID":    11,
			"MessageType": "Attached",
			"Properties": map[string]any{
				"ConnectionType": "Network",
				"DeviceID":       11,
				"SerialNumber":   udid6s,
			},
		},
		{
			"DeviceID":    12,
			"MessageType": "Attached",
			"Properties": map[string]any{
				"ConnectionType": "USB",
				"DeviceID":       12,
				"ProductID":      0x12a8,
				"SerialNumber":   udid6s,
			},
		},
		{
			"DeviceID":    21,
			"MessageType": "Attached",
			"Properties": map[string]any{
				"ConnectionType": "Network",
				"DeviceID":       21,
				"SerialNumber":   udid11ProMax,
			},
		},
	}

	lockdownMap := map[string]any{
		"DeviceName":      "QA-iPhone6s",
		"ProductType":     "iPhone8,1",
		"ProductVersion":  "15.8.7",
		"BuildVersion":    "19H394",
		"CPUArchitecture": "arm64",
		"UniqueDeviceID":  udid6s,
	}

	srv := startMockUSBMuxServer(t, mockDevs, map[uint16]func(net.Conn){
		LockdowndPort: serveMockLockdownd(lockdownMap, 92),
	})

	client := NewUSBMuxClient(srv.sockPath)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Verify Htons big-endian port encoding per usbmuxd spec
	if got := Htons(62078); got != 0x7ef2 {
		t.Fatalf("Htons(62078) = 0x%04x, want 0x7ef2", got)
	}
	if got := Htons(8100); got != 0xa41f {
		t.Fatalf("Htons(8100) = 0x%04x, want 0xa41f", got)
	}

	// 2. ListDevices + USB over Network deduplication
	devs, err := client.ListDevices(ctx)
	if err != nil {
		t.Fatalf("ListDevices() error: %v", err)
	}
	if len(devs) != 2 {
		t.Fatalf("len(devs) = %d, want 2: %+v", len(devs), devs)
	}
	if devs[0].DeviceID != 12 || devs[0].ConnectionType != "USB" || devs[0].SerialNumber != udid6s {
		t.Fatalf("expected USB deduplicated entry for iPhone 6s, got %+v", devs[0])
	}

	// 3. QueryLockdowndValues & ReadBattery on port 62078
	ld, err := client.QueryLockdowndValues(ctx, 12)
	if err != nil {
		t.Fatalf("QueryLockdowndValues() error: %v", err)
	}
	if ld.ProductType != "iPhone8,1" || ld.ProductVersion != "15.8.7" || ld.CPUArchitecture != "arm64" {
		t.Fatalf("unexpected lockdown values: %+v", ld)
	}
	bat, err := client.ReadBattery(ctx, 12)
	if err != nil || bat != 92 {
		t.Fatalf("ReadBattery() = %d, err=%v; want 92", bat, err)
	}

	// 4. LookupIOSModel table checks
	if spec := LookupIOSModel("iPhone12,5", ""); spec.Name != "iPhone 11 Pro Max" || spec.Width != 1242 || spec.Height != 2688 {
		t.Fatalf("unexpected iPhone12,5 spec: %+v", spec)
	}
}

func TestDiscoverDevices_XctraceParsingAndRealMachineVerification(t *testing.T) {
	const xctraceSample = `
== Devices ==
opay-20260168的MacBook Pro (C9DBCD20-F2C9-5288-AA4F-B7677852592B)
iPhone6s (15.8.7) (0c1de807f3dfbb41d84756357b0fd96129326790)

== Devices Offline ==
iPhone 16 Pro Max (26.5) (00008140-000209400EF3001C)

== Simulators ==
iPhone 17 Pro Simulator (26.5) (F976E29D-0DC0-4247-8296-775DB57B8DD3)
`

	// Verify xctrace-driven DiscoverDevices discovers iPhone 6s (0c1de807f3dfbb41d84756357b0fd96129326790)
	// while ignoring Mac host, Offline devices, and Simulators.
	disc := NewDiscoverer(DiscoverConfig{
		USBMux: NewUSBMuxClient("/tmp/non-existent-usbmuxd-aerotest.sock"),
		XctraceRunner: func(_ context.Context) (string, error) {
			return xctraceSample, nil
		},
	})

	snaps, err := disc.DiscoverDevices(context.Background())
	if err != nil {
		t.Fatalf("DiscoverDevices() error: %v", err)
	}
	if len(snaps) != 1 {
		t.Fatalf("len(snaps) = %d, want 1: %+v", len(snaps), snaps)
	}

	got := snaps[0]
	if got.Serial != "0c1de807f3dfbb41d84756357b0fd96129326790" {
		t.Fatalf("Serial = %q, want 0c1de807f3dfbb41d84756357b0fd96129326790", got.Serial)
	}
	if got.Platform != protocol.PlatformIOS || got.Brand != "Apple" || got.AndroidVersion != "15.8.7" {
		t.Fatalf("unexpected iOS metadata: %+v", got)
	}
	if got.Model != "iPhone 6s" || got.Width != 750 || got.Height != 1334 || got.SDKInt != 15 {
		t.Fatalf("unexpected iPhone 6s model/dimensions: %+v", got)
	}

	// Also run real-machine dual-stack discovery on this Mac (non-destructive probe of /var/run/usbmuxd + xcrun xctrace)
	if runtime.GOOS == "darwin" {
		liveDisc := NewDiscoverer(DiscoverConfig{})
		liveCtx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if muxDevs, muxErr := liveDisc.USBMux().ListDevices(liveCtx); muxErr == nil {
			t.Logf("LIVE /var/run/usbmuxd ListDevices count=%d: %+v", len(muxDevs), muxDevs)
			for _, md := range muxDevs {
				ld, ldErr := liveDisc.USBMux().QueryLockdowndValues(liveCtx, md.DeviceID)
				t.Logf("LIVE lockdownd(deviceID=%d) err=%v values=%+v", md.DeviceID, ldErr, ld)
			}
		} else {
			t.Logf("LIVE /var/run/usbmuxd ListDevices err=%v", muxErr)
		}
		liveSnaps, liveErr := liveDisc.DiscoverDevices(liveCtx)
		if liveErr != nil {
			t.Logf("live macOS DiscoverDevices note: %v", liveErr)
		} else {
			for _, s := range liveSnaps {
				t.Logf("LIVE macOS iOS device discovered: serial=%s model=%q os=%s (%dx%d) conn=%s battery=%d%%",
					s.Serial, s.Model, s.AndroidVersion, s.Width, s.Height, s.ConnectionType, s.Battery)
				if s.Platform != protocol.PlatformIOS || s.Brand != "Apple" || s.Width <= 0 || s.Height <= 0 {
					t.Fatalf("invalid live iOS device snapshot: %+v", s)
				}
			}
		}
	}
}

func TestDiscoverDevices_XctraceThrottling(t *testing.T) {
	const xctraceSample = `
== Devices ==
iPhone6s (15.8.7) (0c1de807f3dfbb41d84756357b0fd96129326790)
`
	calls := 0
	disc := NewDiscoverer(DiscoverConfig{
		USBMux:             NewUSBMuxClient("/tmp/non-existent-usbmuxd-throttle.sock"),
		XctraceMinInterval: 20 * time.Second,
		XctraceRunner: func(_ context.Context) (string, error) {
			calls++
			return xctraceSample, nil
		},
	})

	for i := 0; i < 4; i++ {
		snaps, err := disc.DiscoverDevices(context.Background())
		if err != nil || len(snaps) != 1 {
			t.Fatalf("poll #%d: snaps=%+v err=%v", i, snaps, err)
		}
	}
	if calls != 1 {
		t.Fatalf("expected xctraceRunner to be throttled to 1 invocation within 20s window, got %d", calls)
	}
}

func TestDiscoverDevices_DoesNotSynthesizePhantomWiFiPairedIOS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix domain socket mock skipped on windows")
	}

	const udidUSB = "0c1de807f3dfbb41d84756357b0fd96129326790"
	const udidPhantomWiFi = "00008140-000209400EF3001C"
	const xctraceWithPhantom = `
== Devices ==
iPhone 16 Pro Max (26.5) (00008140-000209400EF3001C)
iPhone6s (15.8.7) (0c1de807f3dfbb41d84756357b0fd96129326790)
`

	// Case 1: usbmuxd is healthy and reports 0 physically connected devices ->
	// must NOT surface nearby Continuity/CoreDevice Wi-Fi paired iPhones and must skip xctrace.
	emptySrv := startMockUSBMuxServer(t, nil, nil)
	xcCalls := 0
	discEmpty := NewDiscoverer(DiscoverConfig{
		USBMux: NewUSBMuxClient(emptySrv.sockPath),
		XctraceRunner: func(_ context.Context) (string, error) {
			xcCalls++
			return xctraceWithPhantom, nil
		},
	})
	snaps, err := discEmpty.DiscoverDevices(context.Background())
	if err != nil {
		t.Fatalf("DiscoverDevices(empty usbmuxd) error: %v", err)
	}
	if len(snaps) != 0 {
		t.Fatalf("expected 0 devices when usbmuxd has no attached devices, got %+v", snaps)
	}
	if xcCalls != 0 {
		t.Fatalf("expected xctraceRunner to be skipped when usbmuxd is empty, got %d calls", xcCalls)
	}

	// Case 2: usbmuxd has 1 USB device; xctrace lists both that USB device and a phantom Wi-Fi iPhone ->
	// only the physically attached USB device is returned, enriched with xctrace OSVersion.
	oneSrv := startMockUSBMuxServer(t, []map[string]any{
		{
			"DeviceID":    12,
			"MessageType": "Attached",
			"Properties": map[string]any{
				"ConnectionType": "USB",
				"DeviceID":       12,
				"SerialNumber":   udidUSB,
			},
		},
	}, nil)
	discOne := NewDiscoverer(DiscoverConfig{
		USBMux: NewUSBMuxClient(oneSrv.sockPath),
		XctraceRunner: func(_ context.Context) (string, error) {
			return xctraceWithPhantom, nil
		},
	})
	snaps, err = discOne.DiscoverDevices(context.Background())
	if err != nil {
		t.Fatalf("DiscoverDevices(1 usb device) error: %v", err)
	}
	if len(snaps) != 1 || snaps[0].Serial != udidUSB || snaps[0].AndroidVersion != "15.8.7" || snaps[0].ConnectionType != protocol.ConnectionUSB {
		t.Fatalf("expected only USB device enriched by xctrace, got %+v", snaps)
	}

	// Case 3: explicit IncludeXctraceOnly opt-in labels non-usbmuxd devices as Wi-Fi (never fake USB).
	discOptIn := NewDiscoverer(DiscoverConfig{
		USBMux:             NewUSBMuxClient(emptySrv.sockPath),
		IncludeXctraceOnly: true,
		XctraceRunner: func(_ context.Context) (string, error) {
			return "== Devices ==\niPhone 16 Pro Max (26.5) (" + udidPhantomWiFi + ")\n", nil
		},
	})
	snaps, err = discOptIn.DiscoverDevices(context.Background())
	if err != nil {
		t.Fatalf("DiscoverDevices(opt-in wifi) error: %v", err)
	}
	if len(snaps) != 1 || snaps[0].Serial != udidPhantomWiFi || snaps[0].ConnectionType != protocol.ConnectionWiFi {
		t.Fatalf("expected opt-in xctrace-only device marked as wifi, got %+v", snaps)
	}
}
