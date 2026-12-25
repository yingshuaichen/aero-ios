package ios

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

type dynamicUITreeProvider struct {
	root protocol.UINode
}

func (d *dynamicUITreeProvider) Name() string { return "mock-ax-audit" }
func (d *dynamicUITreeProvider) DumpUIHierarchy(_ context.Context, w, h int) (protocol.UIHierarchyResult, error) {
	return protocol.UIHierarchyResult{
		Width:      w,
		Height:     h,
		DumpSource: protocol.UIDumpSourceAXAudit,
		Root:       d.root,
	}, nil
}

func TestManager_InputRef_FocusAndStaleSnapshotGuard(t *testing.T) {
	touch := &mockTouchProvider{name: "hid-bridge"}
	hidReg := NewHIDBridgeRegistry()
	_ = hidReg.Set("UDID-INPUT", "tcp://192.168.1.50:9200")

	treeProv := &dynamicUITreeProvider{
		root: protocol.UINode{
			ID:        "0",
			ClassName: "XCUIElementTypeApplication",
			Bounds:    protocol.UIBounds{Left: 0, Top: 0, Right: 1000, Bottom: 2000},
			Children: []protocol.UINode{
				{
					ID:        "1",
					ClassName: "XCUIElementTypeTextField",
					Text:      "Search",
					Clickable: true,
					Focusable: true,
					Enabled:   true,
					Bounds:    protocol.UIBounds{Left: 100, Top: 200, Right: 900, Bottom: 300},
				},
			},
		},
	}

	ctrl := NewIOSController(IOSControllerConfig{
		HIDRegistry: hidReg,
		NewHIDProviderFunc: func(string, string, int, int) (TouchProvider, func(context.Context) (HIDResponse, error), func() error, error) {
			return touch, func(context.Context) (HIDResponse, error) {
				return HIDResponse{OK: true, Protocol: HIDProtocolV1}, nil
			}, nil, nil
		},
		DialAXAuditFunc: func(context.Context, string) (UITreeProvider, ScreenProvider, func() error, error) {
			return treeProv, nil, nil, nil
		},
	})

	dev := protocol.DeviceSnapshot{
		Serial:    "UDID-INPUT",
		Platform:  protocol.PlatformIOS,
		OSVersion: "18.2",
		Width:     1000,
		Height:    2000,
	}
	mgr := &Manager{
		ctrl:          ctrl,
		devices:       map[string]protocol.DeviceSnapshot{dev.Serial: dev},
		lastSnapshots: make(map[string]protocol.UIHierarchyResult),
	}

	// Empty text is rejected immediately
	if err := mgr.InputRef(context.Background(), dev.Serial, "#E1", "", ""); err == nil {
		t.Fatal("expected empty text to fail")
	}

	// Dump initial UI hierarchy to obtain real snapshotId and #E1 ref
	snap, err := mgr.DumpUI(context.Background(), dev.Serial)
	if err != nil || snap.SnapshotID == "" || len(snap.CompactElements) == 0 {
		t.Fatalf("DumpUI failed: snap=%+v err=%v", snap, err)
	}
	ref := snap.CompactElements[0].Ref

	// 1. InputRef with matching ref + snapshotId taps first, then types text
	if err := mgr.InputRef(context.Background(), dev.Serial, ref, snap.SnapshotID, "hello ios"); err != nil {
		t.Fatalf("InputRef(ref + matching snapshot): %v", err)
	}
	if got := strings.Join(touch.ops, ","); got != "tap,text" {
		t.Fatalf("expected [tap,text] sequence, got %q", got)
	}

	// 2. InputRef with stale snapshotId + ref must abort with ErrStaleSnapshot before tapping or typing
	touch.ops = nil
	err = mgr.InputRef(context.Background(), dev.Serial, ref, "snap_stale_999", "blocked")
	if !errors.Is(err, ErrStaleSnapshot) {
		t.Fatalf("expected ErrStaleSnapshot with ref, got: %v", err)
	}
	if len(touch.ops) != 0 {
		t.Fatalf("expected zero actions on stale snapshot, got %v", touch.ops)
	}

	// 3. InputRef with stale snapshotId and no ref must also abort with ErrStaleSnapshot
	err = mgr.InputRef(context.Background(), dev.Serial, "", "snap_stale_999", "blocked")
	if !errors.Is(err, ErrStaleSnapshot) {
		t.Fatalf("expected ErrStaleSnapshot without ref, got: %v", err)
	}
	if len(touch.ops) != 0 {
		t.Fatalf("expected zero actions on stale snapshot without ref, got %v", touch.ops)
	}

	// 4. InputRef without ref or snapshotId types directly without tapping
	if err := mgr.InputRef(context.Background(), dev.Serial, "", "", "direct text"); err != nil {
		t.Fatalf("InputRef(direct): %v", err)
	}
	if got := strings.Join(touch.ops, ","); got != "text" {
		t.Fatalf("expected [text] only, got %q", got)
	}
}

func TestBrandEnvAliases_AEROIOSPrecedenceAndLegacyFallback(t *testing.T) {
	// 1. Engine preference: AERO_IOS_ENGINE overrides AEROTEST_IOS_ENGINE
	prefs := NewIOSControlPreferenceStore()
	env := map[string]string{
		"AEROTEST_IOS_ENGINE": "wda",
	}
	prefs.getenv = func(k string) string { return env[k] }
	if got := prefs.Get("UDID-1"); got != protocol.IOSControlEngineWDA {
		t.Fatalf("legacy AEROTEST_IOS_ENGINE = %q, want wda", got)
	}
	env["AERO_IOS_ENGINE"] = "coredevice-native"
	if got := prefs.Get("UDID-1"); got != protocol.IOSControlEngineCoreDevice {
		t.Fatalf("AERO_IOS_ENGINE precedence = %q, want coredevice-native", got)
	}

	// 2. HID bridge registry: AERO_IOS_HID_MAP / AERO_IOS_HID_ENDPOINT override legacy AEROTEST_*
	hidReg := NewHIDBridgeRegistry()
	hidEnv := map[string]string{
		"AEROTEST_IOS_HID_MAP":      "UDID-A=tcp://192.168.1.10:9200,UDID-LEGACY=tcp://192.168.1.12:9200",
		"AERO_IOS_HID_MAP":          "UDID-A=tcp://192.168.1.20:9200",
		"AEROTEST_IOS_HID_ENDPOINT": "tcp://127.0.0.1:9200",
		"AERO_IOS_HID_ENDPOINT":     "tcp://127.0.0.1:9201",
	}
	hidReg.getenv = func(k string) string { return hidEnv[k] }
	if ep, ok := hidReg.Get("UDID-A"); !ok || ep != "tcp://192.168.1.20:9200" {
		t.Fatalf("AERO_IOS_HID_MAP precedence = (%q, %v), want tcp://192.168.1.20:9200", ep, ok)
	}
	if ep, ok := hidReg.Get("UDID-LEGACY"); !ok || ep != "tcp://192.168.1.12:9200" {
		t.Fatalf("AEROTEST_IOS_HID_MAP fallback = (%q, %v), want tcp://192.168.1.12:9200", ep, ok)
	}
	if ep, ok := hidReg.Get("UDID-OTHER"); !ok || ep != "tcp://127.0.0.1:9201" {
		t.Fatalf("AERO_IOS_HID_ENDPOINT precedence = (%q, %v), want tcp://127.0.0.1:9201", ep, ok)
	}
	delete(hidEnv, "AERO_IOS_HID_ENDPOINT")
	if ep, ok := hidReg.Get("UDID-OTHER"); !ok || ep != "tcp://127.0.0.1:9200" {
		t.Fatalf("AEROTEST_IOS_HID_ENDPOINT fallback = (%q, %v), want tcp://127.0.0.1:9200", ep, ok)
	}

	// 3. RSD tunnel addr: AERO_IOS_RSD_ADDR overrides AEROTEST_IOS_RSD_ADDR
	rsdReg := NewRSDTunnelRegistry()
	t.Setenv("AEROTEST_IOS_RSD_ADDR", "127.0.0.1:58784")
	t.Setenv("AERO_IOS_RSD_ADDR", "")
	if ep, ok := rsdReg.Get("UDID-X"); !ok || ep.RSDPort != 58784 {
		t.Fatalf("AEROTEST_IOS_RSD_ADDR fallback = (%+v, %v)", ep, ok)
	}
	t.Setenv("AERO_IOS_RSD_ADDR", "127.0.0.1:58785")
	if ep, ok := rsdReg.Get("UDID-X"); !ok || ep.RSDPort != 58785 {
		t.Fatalf("AERO_IOS_RSD_ADDR precedence = (%+v, %v)", ep, ok)
	}

	// 4. USBMuxd addr: AERO_IOS_USBMUXD_ADDR overrides AEROTEST_USBMUXD_ADDR
	mux := NewUSBMuxClient("")
	t.Setenv("AEROTEST_USBMUXD_ADDR", "tcp://127.0.0.1:27015")
	t.Setenv("AERO_IOS_USBMUXD_ADDR", "")
	if netw, addr := mux.Endpoint(); netw != "tcp" || addr != "127.0.0.1:27015" {
		t.Fatalf("AEROTEST_USBMUXD_ADDR fallback = (%q, %q)", netw, addr)
	}
	t.Setenv("AERO_IOS_USBMUXD_ADDR", "tcp://127.0.0.1:27016")
	if netw, addr := mux.Endpoint(); netw != "tcp" || addr != "127.0.0.1:27016" {
		t.Fatalf("AERO_IOS_USBMUXD_ADDR precedence = (%q, %q)", netw, addr)
	}

	// 5. Discover Wi-Fi paired toggle: AERO_IOS_INCLUDE_WIFI_PAIRED overrides AEROTEST_IOS_INCLUDE_WIFI_PAIRED
	t.Setenv("AEROTEST_IOS_INCLUDE_WIFI_PAIRED", "0")
	t.Setenv("AERO_IOS_INCLUDE_WIFI_PAIRED", "1")
	if d := NewDiscoverer(DiscoverConfig{}); !d.includeXctraceOnly {
		t.Fatal("expected AERO_IOS_INCLUDE_WIFI_PAIRED=1 to enable Wi-Fi paired discovery")
	}
	t.Setenv("AERO_IOS_INCLUDE_WIFI_PAIRED", "0")
	t.Setenv("AEROTEST_IOS_INCLUDE_WIFI_PAIRED", "1")
	if d := NewDiscoverer(DiscoverConfig{}); d.includeXctraceOnly {
		t.Fatal("expected explicit AERO_IOS_INCLUDE_WIFI_PAIRED=0 to take precedence over legacy AEROTEST_IOS_INCLUDE_WIFI_PAIRED=1")
	}

	// 6. WDALauncher home & project path overrides
	legacyHome := t.TempDir()
	brandHome := t.TempDir()
	t.Setenv("AEROTEST_HOME", legacyHome)
	t.Setenv("AERO_IOS_HOME", brandHome)
	l := NewWDALauncher(WDALauncherConfig{})
	if l.homeDir != brandHome {
		t.Fatalf("WDALauncher homeDir = %q, want %q", l.homeDir, brandHome)
	}

	makeFakeProj := func(name string) string {
		p := filepath.Join(t.TempDir(), name+".xcodeproj")
		_ = os.MkdirAll(p, 0o755)
		_ = os.WriteFile(filepath.Join(p, "project.pbxproj"), []byte("// fake"), 0o644)
		return p
	}
	legacyProj := makeFakeProj("LegacyWDA")
	brandProj := makeFakeProj("BrandWDA")
	t.Setenv("AEROTEST_IOS_AGENT_PROJECT_PATH", "")
	t.Setenv("AERO_IOS_AGENT_PROJECT_PATH", "")
	t.Setenv("AEROTEST_WDA_PROJECT_PATH", legacyProj)
	t.Setenv("AERO_IOS_WDA_PROJECT_PATH", brandProj)
	if got := l.discoverProjectPath(); got != brandProj {
		t.Fatalf("discoverProjectPath() = %q, want %q", got, brandProj)
	}
}
