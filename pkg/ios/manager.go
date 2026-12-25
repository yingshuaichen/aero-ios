package ios

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

// ErrStaleSnapshot is returned when a ref-based tap or input expects a specific snapshotId
// that no longer matches the device's current UI hierarchy (e.g. a popup interrupted the screen).
var ErrStaleSnapshot = errors.New("ios: stale snapshot — screen changed before action")

// ManagerConfig configures the high-level aero-ios SDK Manager.
type ManagerConfig struct {
	EnableCMIO     bool
	CMIOHelperPath string
	USBMux         *USBMuxClient
}

// StreamHandle represents one active live video/audio/control stream session.
type StreamHandle interface {
	ID() string
	Serial() string
	UpdateQuality(ctx context.Context, q protocol.QualityConfig) error
	RequestKeyframe(ctx context.Context) error
	Stop() error
}

// Manager is the high-level entry point for discovering, inspecting, streaming, and controlling
// iOS 15–27+ physical devices and Xcode simulators via a single zero-CGO pure-Go SDK.
type Manager struct {
	usbmux       *USBMuxClient
	discoverer   *Discoverer
	rsdRegistry  *RSDTunnelRegistry
	wdaEndpoints *EndpointRegistry
	wdaLauncher  *WDALauncher
	hidRegistry  *HIDBridgeRegistry
	prefs        *IOSControlPreferenceStore
	ctrl         *IOSController
	enableCMIO   bool
	cmioHelper   string

	mu            sync.RWMutex
	devices       map[string]protocol.DeviceSnapshot
	lastSnapshots map[string]protocol.UIHierarchyResult
}

// NewManager creates a ready-to-use pure-Go iOS Manager with default transports enabled.
func NewManager(cfg ManagerConfig) *Manager {
	mux := cfg.USBMux
	if mux == nil {
		mux = NewUSBMuxClient("")
	}
	wdaReg := NewEndpointRegistry()
	rsdReg := NewRSDTunnelRegistry()
	hidReg := NewHIDBridgeRegistry()
	prefs := NewIOSControlPreferenceStore()
	launcher := NewWDALauncher(WDALauncherConfig{
		USBMux:      mux,
		RSDRegistry: rsdReg,
	})
	disc := NewDiscoverer(DiscoverConfig{
		USBMux: mux,
	})

	enableCMIO := cfg.EnableCMIO
	if !enableCMIO && runtime.GOOS == "darwin" {
		if _, err := ResolveCMIOHelperBinary(cfg.CMIOHelperPath); err == nil {
			enableCMIO = true
		}
	}

	ctrl := NewIOSController(IOSControllerConfig{
		USBMux:         mux,
		RSDRegistry:    rsdReg,
		WDAEndpoints:   wdaReg,
		WDALauncher:    launcher,
		HIDRegistry:    hidReg,
		Prefs:          prefs,
		EnableCMIO:     enableCMIO,
		CMIOHelperPath: cfg.CMIOHelperPath,
	})

	return &Manager{
		usbmux:        mux,
		discoverer:    disc,
		rsdRegistry:   rsdReg,
		wdaEndpoints:  wdaReg,
		wdaLauncher:   launcher,
		hidRegistry:   hidReg,
		prefs:         prefs,
		ctrl:          ctrl,
		enableCMIO:    enableCMIO,
		cmioHelper:    cfg.CMIOHelperPath,
		devices:       make(map[string]protocol.DeviceSnapshot),
		lastSnapshots: make(map[string]protocol.UIHierarchyResult),
	}
}

// Controller returns the underlying adaptive multi-engine IOSController.
func (m *Manager) Controller() *IOSController { return m.ctrl }

// USBMux returns the underlying pure-Go usbmuxd client.
func (m *Manager) USBMux() *USBMuxClient { return m.usbmux }

// Close stops managed WDA launcher processes and releases cached resources.
func (m *Manager) Close() error {
	if m.wdaLauncher != nil {
		m.wdaLauncher.Close()
	}
	return nil
}

// DiscoverDevices lists all currently attached USB/Wi-Fi physical iOS devices and booted Xcode simulators.
func (m *Manager) DiscoverDevices(ctx context.Context) ([]protocol.DeviceSnapshot, error) {
	list, err := m.discoverer.DiscoverDevices(ctx)
	if err != nil {
		return nil, err
	}
	fresh := make(map[string]protocol.DeviceSnapshot, len(list))
	for i := range list {
		list[i].Platform = protocol.PlatformIOS
		if eng := m.ctrl.CachedActiveEngine(list[i].Serial); eng != "" {
			list[i].IOSControlEngine = eng
		}
		fresh[list[i].Serial] = list[i]
	}
	m.mu.Lock()
	m.devices = fresh
	m.mu.Unlock()
	return list, nil
}

// ResolveDevice returns the cached or freshly discovered DeviceSnapshot for `serial`.
// When `serial` is empty and exactly one iOS device is online, it selects that device automatically.
func (m *Manager) ResolveDevice(ctx context.Context, serial string) (protocol.DeviceSnapshot, error) {
	ser := strings.TrimSpace(serial)
	if ser != "" {
		m.mu.RLock()
		snap, ok := m.devices[ser]
		m.mu.RUnlock()
		if ok {
			return snap, nil
		}
	}
	list, err := m.DiscoverDevices(ctx)
	if err != nil {
		return protocol.DeviceSnapshot{}, err
	}
	if ser == "" {
		if len(list) == 1 {
			return list[0], nil
		}
		if len(list) == 0 {
			return protocol.DeviceSnapshot{}, errors.New("no online iOS device or booted simulator found")
		}
		return protocol.DeviceSnapshot{}, fmt.Errorf("multiple iOS devices online (%d); specify --serial / UDID explicitly", len(list))
	}
	for _, d := range list {
		if strings.EqualFold(d.Serial, ser) {
			return d, nil
		}
	}
	return protocol.DeviceSnapshot{}, fmt.Errorf("iOS device %q not found online", ser)
}

// InspectControlStatus probes the active capability routing status for `serial`.
func (m *Manager) InspectControlStatus(ctx context.Context, serial string) (protocol.IOSControlStatus, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return protocol.IOSControlStatus{}, err
	}
	return m.ctrl.InspectStatus(ctx, dev), nil
}

// ConfigureControl updates the preferred engine or hardware HID endpoint for `serial`.
func (m *Manager) ConfigureControl(ctx context.Context, pl protocol.IOSControlConfigPayload) (protocol.IOSControlStatus, error) {
	dev, err := m.ResolveDevice(ctx, pl.Serial)
	if err != nil {
		return protocol.IOSControlStatus{}, err
	}
	return m.ctrl.Configure(ctx, dev, pl)
}

// Screenshot captures a PNG or JPEG screenshot using the highest-priority zero-WDA or WDA provider.
func (m *Manager) Screenshot(ctx context.Context, serial string) ([]byte, string, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return nil, "", err
	}
	if IsSimulatorSnapshot(dev) {
		raw, err := SimulatorScreenshot(ctx, dev.Serial, "png")
		return raw, "image/png", err
	}
	return m.ctrl.CaptureScreenshot(ctx, dev)
}

// DumpUI captures the device UI hierarchy, populates locators, assigns `#E1..#En` refs and `SnapshotID`.
func (m *Manager) DumpUI(ctx context.Context, serial string) (protocol.UIHierarchyResult, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return protocol.UIHierarchyResult{}, err
	}
	res, err := m.ctrl.DumpUIHierarchy(ctx, dev)
	if err != nil {
		return protocol.UIHierarchyResult{}, err
	}
	EnrichCompactSnapshot(&res)
	m.mu.Lock()
	m.lastSnapshots[dev.Serial] = res
	m.mu.Unlock()
	return res, nil
}

// CachedSnapshot returns the most recent UIHierarchyResult dumped for `serial`.
func (m *Manager) CachedSnapshot(serial string) (protocol.UIHierarchyResult, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	snap, ok := m.lastSnapshots[strings.TrimSpace(serial)]
	return snap, ok
}

// ExecuteAction performs a direct touch, swipe, key, or text action on `serial`.
func (m *Manager) ExecuteAction(ctx context.Context, pl protocol.AutomationActionPayload) (protocol.AutomationActionResult, error) {
	dev, err := m.ResolveDevice(ctx, pl.Serial)
	if err != nil {
		return protocol.AutomationActionResult{}, err
	}
	pl.Serial = dev.Serial
	return m.ctrl.ExecuteAction(ctx, dev, pl)
}

// TapRef taps an element by its compact handle (`#E1`, `E1`, etc.), optionally verifying `expectedSnapshotID`
// against a fresh hierarchy dump so unexpected popups are intercepted before any mis-click occurs.
func (m *Manager) TapRef(ctx context.Context, serial, ref, expectedSnapshotID string) (protocol.CompactUIElement, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return protocol.CompactUIElement{}, err
	}
	normRef := normalizeCompactRef(ref)
	if normRef == "" {
		return protocol.CompactUIElement{}, fmt.Errorf("invalid element ref %q (expected e.g. #E1)", ref)
	}

	var snap protocol.UIHierarchyResult
	if strings.TrimSpace(expectedSnapshotID) != "" {
		fresh, dumpErr := m.DumpUI(ctx, dev.Serial)
		if dumpErr != nil {
			return protocol.CompactUIElement{}, dumpErr
		}
		if fresh.SnapshotID != strings.TrimSpace(expectedSnapshotID) {
			return protocol.CompactUIElement{}, fmt.Errorf("%w: expected %s, current is %s", ErrStaleSnapshot, expectedSnapshotID, fresh.SnapshotID)
		}
		snap = fresh
	} else {
		cached, ok := m.CachedSnapshot(dev.Serial)
		if !ok {
			cached, err = m.DumpUI(ctx, dev.Serial)
			if err != nil {
				return protocol.CompactUIElement{}, err
			}
		}
		snap = cached
	}

	el, found := findCompactElement(snap, normRef)
	if !found {
		return protocol.CompactUIElement{}, fmt.Errorf("element ref %s not found in snapshot %s (%d elements)", normRef, snap.SnapshotID, len(snap.CompactElements))
	}
	_, err = m.ctrl.ExecuteAction(ctx, dev, protocol.AutomationActionPayload{
		Serial: dev.Serial,
		Action: protocol.AutomationActionTap,
		X:      el.CenterX,
		Y:      el.CenterY,
	})
	return el, err
}

// InputRef types `text` into the currently focused field on `serial`, optionally tapping compact element `ref`
// first to focus it and/or verifying `expectedSnapshotID` against a fresh hierarchy dump before acting.
func (m *Manager) InputRef(ctx context.Context, serial, ref, expectedSnapshotID, text string) error {
	if text == "" {
		return errors.New("ios: input text must not be empty")
	}
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return err
	}
	if strings.TrimSpace(ref) != "" {
		if _, err := m.TapRef(ctx, dev.Serial, ref, expectedSnapshotID); err != nil {
			return err
		}
	} else if expected := strings.TrimSpace(expectedSnapshotID); expected != "" {
		fresh, dumpErr := m.DumpUI(ctx, dev.Serial)
		if dumpErr != nil {
			return dumpErr
		}
		if fresh.SnapshotID != expected {
			return fmt.Errorf("%w: expected %s, current is %s", ErrStaleSnapshot, expected, fresh.SnapshotID)
		}
	}
	_, err = m.ctrl.ExecuteAction(ctx, dev, protocol.AutomationActionPayload{
		Serial: dev.Serial,
		Action: protocol.AutomationActionInputText,
		Text:   text,
	})
	return err
}

// ListApps returns installed apps on a physical device or booted simulator.
func (m *Manager) ListApps(ctx context.Context, serial string, includeSystem bool) ([]protocol.AppPackageInfo, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return nil, err
	}
	if IsSimulatorSnapshot(dev) {
		return SimulatorListApps(ctx, dev.Serial, includeSystem)
	}
	raw, err := m.usbmux.ListApps(ctx, dev.Serial, includeSystem)
	if err != nil {
		return nil, err
	}
	out := make([]protocol.AppPackageInfo, 0, len(raw))
	for _, a := range raw {
		out = append(out, protocol.AppPackageInfo{
			PackageName: a.BundleID,
			AppName:     a.Name,
			VersionName: a.Version,
			IsSystem:    a.IsSystem,
		})
	}
	return out, nil
}

// InstallApp installs an `.ipa` (physical device) or `.app` bundle (simulator).
func (m *Manager) InstallApp(ctx context.Context, serial, localPath string) error {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return err
	}
	if IsSimulatorSnapshot(dev) {
		return SimulatorInstallApp(ctx, dev.Serial, localPath)
	}
	return m.usbmux.InstallIPA(ctx, dev.Serial, localPath)
}

// LaunchApp launches a bundle ID on a physical device or simulator.
func (m *Manager) LaunchApp(ctx context.Context, serial, bundleID string) error {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return err
	}
	if IsSimulatorSnapshot(dev) {
		return SimulatorLaunchApp(ctx, dev.Serial, bundleID)
	}
	wda := m.ctrl.getWDAClient(dev.Serial, dev.WDAURL)
	return wda.LaunchApp(ctx, bundleID)
}

// TerminateApp terminates a running bundle ID on a physical device or simulator.
func (m *Manager) TerminateApp(ctx context.Context, serial, bundleID string) error {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return err
	}
	if IsSimulatorSnapshot(dev) {
		return SimulatorTerminateApp(ctx, dev.Serial, bundleID)
	}
	wda := m.ctrl.getWDAClient(dev.Serial, dev.WDAURL)
	return wda.TerminateApp(ctx, bundleID)
}

// UninstallApp uninstalls a bundle ID on a physical device or simulator.
func (m *Manager) UninstallApp(ctx context.Context, serial, bundleID string) error {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return err
	}
	if IsSimulatorSnapshot(dev) {
		return SimulatorUninstallApp(ctx, dev.Serial, bundleID)
	}
	return m.usbmux.UninstallApp(ctx, dev.Serial, bundleID)
}

// DumpLogs collects recent syslog lines from a physical iOS device.
func (m *Manager) DumpLogs(ctx context.Context, serial string, maxLines int, window time.Duration) ([]string, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return nil, err
	}
	if maxLines <= 0 {
		maxLines = 100
	}
	if window <= 0 {
		window = 2 * time.Second
	}
	return m.usbmux.DumpSyslog(ctx, dev.Serial, maxLines, window)
}

// ListFiles lists directory entries in the public Media AFC container on a physical iOS device.
func (m *Manager) ListFiles(ctx context.Context, serial, remoteDir string) ([]string, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(remoteDir) == "" {
		remoteDir = "/"
	}
	afc, err := m.usbmux.OpenAFC(ctx, dev.Serial)
	if err != nil {
		return nil, err
	}
	defer afc.Close()
	return afc.ReadDir(remoteDir)
}

// PushFile uploads a local file into the device's AFC media directory.
func (m *Manager) PushFile(ctx context.Context, serial, localPath, targetDir string) (protocol.FilePushResult, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return protocol.FilePushResult{}, err
	}
	return m.usbmux.PushFile(ctx, dev.Serial, localPath, targetDir, filepath.Base(localPath))
}

// PullFile downloads a file from the device's public Media AFC container.
func (m *Manager) PullFile(ctx context.Context, serial, remotePath string) ([]byte, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return nil, err
	}
	return m.usbmux.PullFile(ctx, dev.Serial, remotePath, defaultMaxPullBytes)
}

// ListCrashes lists recent `.ips` / `.crash` logs stored on a physical iOS device.
func (m *Manager) ListCrashes(ctx context.Context, serial string, maxItems int) ([]CrashReportSummary, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return nil, err
	}
	return m.usbmux.ListCrashReports(ctx, dev.Serial, maxItems)
}

// ReadCrash reads a specific `.ips` / `.crash` log file from a physical iOS device.
func (m *Manager) ReadCrash(ctx context.Context, serial, name string) (string, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return "", err
	}
	return m.usbmux.ReadCrashReport(ctx, dev.Serial, name, defaultMaxCrashReadBytes)
}

// ListWebViews discovers inspectable Safari / WKWebView pages on `serial` via WebKit Debug Proxy.
func (m *Manager) ListWebViews(ctx context.Context, serial, proxyURL string) ([]protocol.WebViewTarget, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return nil, err
	}
	return ListWebViews(ctx, dev.Serial, proxyURL)
}

// EvalWebViewJS evaluates JavaScript inside an inspectable iOS WKWebView / Safari target.
func (m *Manager) EvalWebViewJS(ctx context.Context, serial, proxyURL, targetID, expression string) (protocol.WebViewEvalResult, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return protocol.WebViewEvalResult{}, err
	}
	return EvalWebViewJS(ctx, dev.Serial, proxyURL, targetID, expression)
}

// ExecuteWebViewCDPCommand executes a structured CDP / WebKit Inspector JSON-RPC command
// against an inspectable iOS WKWebView / Safari target.
func (m *Manager) ExecuteWebViewCDPCommand(
	ctx context.Context,
	serial string,
	proxyURL string,
	targetID string,
	method string,
	params json.RawMessage,
	preEnableDomains []string,
) (protocol.WebViewCDPCommandResult, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	return ExecuteWebViewCDPCommand(ctx, dev.Serial, proxyURL, targetID, method, params, preEnableDomains)
}

// WDAStatus returns WebDriverAgent & control engine status for `serial`.
func (m *Manager) WDAStatus(ctx context.Context, serial string) (protocol.IOSWDAStatus, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return protocol.IOSWDAStatus{}, err
	}
	wda := m.ctrl.getWDAClient(dev.Serial, dev.WDAURL)
	st, _ := wda.ProbeStatus(ctx)
	ctrlSt := m.ctrl.InspectStatus(ctx, dev)
	st.ControlStatus = &ctrlSt
	st.HostOS = runtime.GOOS
	if _, xcErr := ResolveBinary("xcrun"); xcErr == nil {
		st.XcodeAvailable = true
	}
	return st, nil
}

// LaunchWDA launches managed WebDriverAgent via xcodebuild / xcrun devicectl on macOS.
func (m *Manager) LaunchWDA(ctx context.Context, pl protocol.IOSWDALaunchPayload) (protocol.IOSWDALaunchResult, error) {
	dev, err := m.ResolveDevice(ctx, pl.Serial)
	if err != nil {
		return protocol.IOSWDALaunchResult{}, err
	}
	pl.Serial = dev.Serial
	wda := m.ctrl.getWDAClient(dev.Serial, dev.WDAURL)
	probeFn := func(pCtx context.Context) bool {
		st, pErr := wda.ProbeStatus(pCtx)
		return pErr == nil && st.Reachable
	}
	res, err := m.wdaLauncher.Launch(ctx, pl, probeFn)
	if err != nil {
		return res, err
	}
	ctrlSt := m.ctrl.InspectStatus(ctx, dev)
	res.ControlStatus = &ctrlSt
	return res, nil
}

// StartStream starts the best available live 60fps H.264 + 48kHz audio / MJPEG session for `serial`,
// following the 5-tier adaptive engine order:
//   0. Xcode Simulator live session
//   1. Zero-WDA adaptive router (iOS 27+ CoreDevice UniversalHID + CMIO, or Hardware HID hybrid)
//   2. ATIA v2 native H.264 agent
//   3. WebDriverAgent (with macOS CoreMediaIO 60fps H.264 + 48kHz audio priority stream)
//   4. macOS CoreMediaIO zero-signing 60fps H.264 + 48kHz audio live mirror fallback
func (m *Manager) StartStream(
	ctx context.Context,
	serial string,
	quality protocol.QualityConfig,
	pipe protocol.StreamPipe,
	onExit func(err error),
) (StreamHandle, string, error) {
	dev, err := m.ResolveDevice(ctx, serial)
	if err != nil {
		return nil, "", err
	}
	if quality.MaxSize == 0 {
		quality = protocol.ResolveQualityPreset(protocol.QualityOriginal)
	}
	sessionID := pipe.SessionID()
	if sessionID == "" {
		sessionID = fmt.Sprintf("ios-%s-%d", dev.Serial, time.Now().UnixNano())
	}
	physW := uint16(dev.Width)
	physH := uint16(dev.Height)

	if IsSimulatorSnapshot(dev) {
		sess, sErr := StartSimulatorSession(ctx, SimulatorSessionConfig{
			SessionID:      sessionID,
			Serial:         dev.Serial,
			PhysicalWidth:  physW,
			PhysicalHeight: physH,
			Quality:        quality,
			Pipe:           pipe,
			OnExit:         onExit,
		})
		return sess, protocol.IOSControlEngineSimulator, sErr
	}

	if compSess, engName, handled, compErr := m.ctrl.StartZeroWDASession(
		ctx, dev, sessionID, physW, physH, quality, pipe, onExit,
	); handled {
		if compErr == nil && compSess != nil {
			return compSess, engName, nil
		}
		if compErr != nil {
			return nil, "", compErr
		}
	}

	enableCMIO := m.enableCMIO && dev.EffectiveConnectionType() != protocol.ConnectionWiFi
	pref := m.prefs.Get(dev.Serial)
	if pref != protocol.IOSControlEngineWDA && strings.TrimSpace(dev.WDAURL) == "" {
		if nativeSess, nativeErr := StartNativeSession(ctx, NativeSessionConfig{
			SessionID:      sessionID,
			Serial:         dev.Serial,
			DeviceName:     dev.Model,
			Port:           DefaultNativeAgentPort,
			PhysicalWidth:  physW,
			PhysicalHeight: physH,
			Quality:        quality,
			USBMux:         m.usbmux,
			Pipe:           pipe,
			EnableCMIO:     enableCMIO,
			CMIOHelperPath: m.cmioHelper,
			OnExit:         onExit,
		}); nativeErr == nil {
			return nativeSess, protocol.IOSControlEngineATIANative, nil
		}
	}

	wdaClient := m.ctrl.getWDAClient(dev.Serial, dev.WDAURL)
	sess, wdaErr := StartSession(ctx, SessionConfig{
		SessionID:      sessionID,
		Serial:         dev.Serial,
		DeviceName:     dev.Model,
		PhysicalWidth:  physW,
		PhysicalHeight: physH,
		Quality:        quality,
		Client:         wdaClient,
		Pipe:           pipe,
		EnableCMIO:     enableCMIO,
		CMIOHelperPath: m.cmioHelper,
		OnExit:         onExit,
	})
	if wdaErr == nil {
		return sess, protocol.IOSControlEngineWDA, nil
	}

	if enableCMIO && strings.TrimSpace(dev.WDAURL) == "" {
		if mirrorSess, mirrorErr := StartCMIOMirrorSession(ctx, CMIOMirrorSessionConfig{
			SessionID:      sessionID,
			Serial:         dev.Serial,
			DeviceName:     dev.Model,
			PhysicalWidth:  physW,
			PhysicalHeight: physH,
			Quality:        quality,
			HelperPath:     m.cmioHelper,
			Pipe:           pipe,
			OnExit:         onExit,
		}); mirrorErr == nil {
			return mirrorSess, protocol.IOSControlEngineCMIOMirror, nil
		}
	}

	return nil, "", wdaErr
}

// DoctorReportItem summarizes one local environment health check.
type DoctorReportItem struct {
	ID      string `json:"id"`
	Status  string `json:"status"` // "ok" | "warn" | "fail"
	Summary string `json:"summary"`
	Hint    string `json:"hint,omitempty"`
}

// Doctor inspects usbmuxd, macOS CoreMediaIO helper, Xcode/xcrun, and currently connected iOS devices.
func (m *Manager) Doctor(ctx context.Context) []DoctorReportItem {
	checks := make([]DoctorReportItem, 0, 5)

	// 1. usbmuxd reachability
	dCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	usbDevs, usbErr := m.usbmux.ListDevices(dCtx)
	cancel()
	if usbErr != nil {
		checks = append(checks, DoctorReportItem{
			ID:      "usbmuxd",
			Status:  "warn",
			Summary: fmt.Sprintf("usbmuxd unreachable: %v", usbErr),
			Hint:    "On macOS usbmuxd is built-in; on Linux install usbmuxd; on Windows install Apple Mobile Device Support.",
		})
	} else {
		checks = append(checks, DoctorReportItem{
			ID:      "usbmuxd",
			Status:  "ok",
			Summary: fmt.Sprintf("usbmuxd reachable (%d USB iOS device(s))", len(usbDevs)),
		})
	}

	// 2. macOS CoreMediaIO 60fps H.264 + 48kHz audio helper
	if runtime.GOOS == "darwin" {
		if bin, err := ResolveCMIOHelperBinary(m.cmioHelper); err == nil {
			checks = append(checks, DoctorReportItem{
				ID:      "cmio-helper",
				Status:  "ok",
				Summary: fmt.Sprintf("CoreMediaIO 60fps H.264 + 48kHz audio helper ready (%s)", bin),
			})
		} else {
			checks = append(checks, DoctorReportItem{
				ID:      "cmio-helper",
				Status:  "warn",
				Summary: "CoreMediaIO helper not built/installed (zero-WDA 60fps H.264 + audio mirror disabled)",
				Hint:    "Run `./scripts/build-cmio-universal.sh --install` on macOS to enable zero-WDA 60fps H.264 + 48kHz audio streaming.",
			})
		}
	}

	// 3. xcrun / Xcode toolchain
	if xc, err := ResolveBinary("xcrun"); err == nil {
		checks = append(checks, DoctorReportItem{
			ID:      "xcrun",
			Status:  "ok",
			Summary: fmt.Sprintf("xcrun available (%s) — iOS 17–26 devicectl & Simulator supported", xc),
		})
	} else {
		checks = append(checks, DoctorReportItem{
			ID:      "xcrun",
			Status:  "warn",
			Summary: "xcrun not found (Xcode Simulator & devicectl unavailable)",
			Hint:    "Install Xcode Command Line Tools on macOS (`xcode-select --install`).",
		})
	}

	// 4. Online devices summary
	list, err := m.DiscoverDevices(ctx)
	if err != nil {
		checks = append(checks, DoctorReportItem{
			ID:      "devices",
			Status:  "warn",
			Summary: fmt.Sprintf("device discovery returned error: %v", err),
		})
	} else if len(list) == 0 {
		checks = append(checks, DoctorReportItem{
			ID:      "devices",
			Status:  "warn",
			Summary: "0 online iOS devices or booted simulators",
			Hint:    "Connect an iPhone via USB and tap 'Trust This Computer', or boot an Xcode Simulator.",
		})
	} else {
		checks = append(checks, DoctorReportItem{
			ID:      "devices",
			Status:  "ok",
			Summary: fmt.Sprintf("%d online iOS device(s)/simulator(s) ready", len(list)),
		})
	}

	return checks
}

// FetchFileHTTP is unused directly; ensure net/http & io/os imports stay clean if needed.
var (
	_ = http.StatusOK
	_ = io.EOF
	_ = os.ErrNotExist
)

func normalizeCompactRef(ref string) string {
	t := strings.ToUpper(strings.TrimSpace(ref))
	if t == "" {
		return ""
	}
	if !strings.HasPrefix(t, "#") {
		if strings.HasPrefix(t, "E") {
			t = "#" + t
		} else {
			t = "#E" + t
		}
	}
	return t
}

func findCompactElement(snap protocol.UIHierarchyResult, ref string) (protocol.CompactUIElement, bool) {
	for _, el := range snap.CompactElements {
		if strings.EqualFold(el.Ref, ref) {
			return el, true
		}
	}
	return protocol.CompactUIElement{}, false
}
