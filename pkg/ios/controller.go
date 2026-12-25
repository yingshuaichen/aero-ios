package ios

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/jpeg"
	_ "image/png"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

// IOSControlPreferenceStore holds per-UDID engine preferences with AERO_IOS_ENGINE / AEROTEST_IOS_ENGINE env fallback.
type IOSControlPreferenceStore struct {
	mu     sync.RWMutex
	prefs  map[string]string
	getenv func(string) string
}

// NewIOSControlPreferenceStore creates an empty thread-safe engine preference store.
func NewIOSControlPreferenceStore() *IOSControlPreferenceStore {
	return &IOSControlPreferenceStore{
		prefs:  make(map[string]string),
		getenv: os.Getenv,
	}
}

// Set validates and persists a preferred engine for `udid`.
func (s *IOSControlPreferenceStore) Set(udid, engine string) error {
	if s == nil {
		return nil
	}
	valid, err := protocol.ValidateIOSControlEngine(engine)
	if err != nil {
		return err
	}
	key := strings.ToLower(strings.TrimSpace(udid))
	s.mu.Lock()
	defer s.mu.Unlock()
	if valid == protocol.IOSControlEngineAuto {
		delete(s.prefs, key)
	} else {
		s.prefs[key] = valid
	}
	return nil
}

// Delete clears any explicit preference for `udid`.
func (s *IOSControlPreferenceStore) Delete(udid string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.prefs, strings.ToLower(strings.TrimSpace(udid)))
	s.mu.Unlock()
}

// Get resolves the preferred engine for `udid`, falling back to AERO_IOS_ENGINE / AEROTEST_IOS_ENGINE or "auto".
func (s *IOSControlPreferenceStore) Get(udid string) string {
	key := strings.ToLower(strings.TrimSpace(udid))
	if s != nil {
		s.mu.RLock()
		v, ok := s.prefs[key]
		s.mu.RUnlock()
		if ok && v != "" {
			return v
		}
	}
	getenv := os.Getenv
	if s != nil && s.getenv != nil {
		getenv = s.getenv
	}
	for _, envKey := range []string{"AERO_IOS_ENGINE", "AEROTEST_IOS_ENGINE"} {
		if envVal := strings.TrimSpace(getenv(envKey)); envVal != "" {
			if valid, err := protocol.ValidateIOSControlEngine(envVal); err == nil {
				return valid
			}
		}
	}
	return protocol.IOSControlEngineAuto
}

// IOSControllerConfig configures the unified 3-tier adaptive iOS capability router.
type IOSControllerConfig struct {
	USBMux       *USBMuxClient
	RSDRegistry  *RSDTunnelRegistry
	WDAEndpoints *EndpointRegistry
	WDALauncher  *WDALauncher
	HIDRegistry    *HIDBridgeRegistry
	Prefs          *IOSControlPreferenceStore
	EnableCMIO     bool
	CMIOHelperPath string

	// Optional overrides for deterministic unit tests (nil uses real pure-Go transports).
	EnsureWDAReadyFunc        func(ctx context.Context, serial, snapshotWDAURL string) *WDAClient
	NewWDAClientFunc          func(serial, snapshotWDAURL string) *WDAClient
	NewNativeClientFunc       func(serial string, physW, physH int) *NativeAgentClient
	ProbeNativeStreamFunc     func(ctx context.Context, serial string) (NativeAgentHello, bool)
	DialRSDHandshakeFunc      func(ctx context.Context, ep RSDTunnelEndpoint) (RSDHandshakeInfo, error)
	DialAXAuditFunc           func(ctx context.Context, serial string) (UITreeProvider, ScreenProvider, func() error, error)
	DialCoreDeviceHIDFunc     func(ctx context.Context, serial string, ep RSDTunnelEndpoint, info RSDHandshakeInfo, w, h int) (TouchProvider, func() error, error)
	DialCoreDeviceScreenFunc  func(ctx context.Context, serial string, ep RSDTunnelEndpoint, info RSDHandshakeInfo) (ScreenProvider, func() error, error)
	CaptureDVTScreenshotFunc  func(ctx context.Context, serial string) ([]byte, string, error)
	CaptureScreenshotrFunc    func(ctx context.Context, serial string) ([]byte, string, error)
	NewHIDProviderFunc        func(serial, endpoint string, w, h int) (TouchProvider, func(context.Context) (HIDResponse, error), func() error, error)
}

// IOSController orchestrates ScreenProvider, TouchProvider, and UITreeProvider selection across
// iOS <=16, iOS 17–26, and iOS 27+, transparently combining zero-WDA CoreDevice/axAudit/HID/ATIA/WDA backends.
type IOSController struct {
	cfg IOSControllerConfig

	statusMu    sync.RWMutex
	lastStatus  map[string]protocol.IOSControlStatus
	activeHIDMu sync.Mutex
	activeHID   map[string]cachedHIDProvider
}

type cachedHIDProvider struct {
	endpoint string
	provider TouchProvider
	closeFn  func() error
}

// NewIOSController initializes a thread-safe IOSController with sensible defaults.
func NewIOSController(cfg IOSControllerConfig) *IOSController {
	if cfg.HIDRegistry == nil {
		cfg.HIDRegistry = NewHIDBridgeRegistry()
	}
	if cfg.Prefs == nil {
		cfg.Prefs = NewIOSControlPreferenceStore()
	}
	return &IOSController{
		cfg:        cfg,
		lastStatus: make(map[string]protocol.IOSControlStatus),
		activeHID:  make(map[string]cachedHIDProvider),
	}
}

// Prefs returns the per-device iOS control preference store.
func (c *IOSController) Prefs() *IOSControlPreferenceStore { return c.cfg.Prefs }

// HIDRegistry returns the per-device external HID bridge endpoint registry.
func (c *IOSController) HIDRegistry() *HIDBridgeRegistry { return c.cfg.HIDRegistry }

// CleanupDevice closes cached HID connections and drops transient cached status for a disconnected device.
func (c *IOSController) CleanupDevice(serial string) {
	key := strings.ToLower(strings.TrimSpace(serial))
	c.statusMu.Lock()
	delete(c.lastStatus, key)
	c.statusMu.Unlock()

	c.activeHIDMu.Lock()
	if cached, ok := c.activeHID[key]; ok {
		delete(c.activeHID, key)
		if cached.closeFn != nil {
			_ = cached.closeFn()
		}
	}
	c.activeHIDMu.Unlock()
}

// CachedActiveEngine returns the last observed effective control engine label for `serial` (empty if unknown).
func (c *IOSController) CachedActiveEngine(serial string) string {
	if c == nil {
		return ""
	}
	c.statusMu.RLock()
	st, ok := c.lastStatus[strings.ToLower(strings.TrimSpace(serial))]
	c.statusMu.RUnlock()
	if !ok {
		return ""
	}
	return st.ActiveEngine
}

func (c *IOSController) recordStatus(serial string, st protocol.IOSControlStatus) {
	c.statusMu.Lock()
	c.lastStatus[strings.ToLower(strings.TrimSpace(serial))] = st
	c.statusMu.Unlock()
}

// Configure updates the preferred engine and/or HID bridge endpoint for `pl.Serial` and returns the probed status.
func (c *IOSController) Configure(ctx context.Context, dev protocol.DeviceSnapshot, pl protocol.IOSControlConfigPayload) (protocol.IOSControlStatus, error) {
	serial := strings.TrimSpace(dev.Serial)
	if !pl.ProbeOnly {
		if strings.TrimSpace(pl.PreferredEngine) != "" {
			if err := c.cfg.Prefs.Set(serial, pl.PreferredEngine); err != nil {
				return protocol.IOSControlStatus{}, err
			}
		}
		if pl.ClearHID {
			c.cfg.HIDRegistry.Delete(serial)
			c.evictCachedHID(serial)
		} else if strings.TrimSpace(pl.HIDEndpoint) != "" {
			if err := c.cfg.HIDRegistry.Set(serial, pl.HIDEndpoint); err != nil {
				return protocol.IOSControlStatus{}, err
			}
			c.evictCachedHID(serial)
		}
	}
	return c.InspectStatus(ctx, dev), nil
}

func (c *IOSController) evictCachedHID(serial string) {
	key := strings.ToLower(strings.TrimSpace(serial))
	c.activeHIDMu.Lock()
	if cached, ok := c.activeHID[key]; ok {
		delete(c.activeHID, key)
		if cached.closeFn != nil {
			_ = cached.closeFn()
		}
	}
	c.activeHIDMu.Unlock()
}

func (c *IOSController) resolveRSDHandshake(ctx context.Context, serial string) (RSDTunnelEndpoint, RSDHandshakeInfo, bool) {
	if c.cfg.RSDRegistry == nil {
		return RSDTunnelEndpoint{}, RSDHandshakeInfo{}, false
	}
	ep, ok := c.cfg.RSDRegistry.Get(serial)
	if !ok {
		return RSDTunnelEndpoint{}, RSDHandshakeInfo{}, false
	}
	hsCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	var (
		info RSDHandshakeInfo
		err  error
	)
	if c.cfg.DialRSDHandshakeFunc != nil {
		info, err = c.cfg.DialRSDHandshakeFunc(hsCtx, ep)
	} else {
		info, err = NewRSDClient(ep).Handshake(hsCtx)
	}
	if err != nil {
		return ep, RSDHandshakeInfo{}, false
	}
	return ep, info, true
}

func (c *IOSController) getWDAClient(serial, snapshotWDAURL string) *WDAClient {
	if c.cfg.NewWDAClientFunc != nil {
		return c.cfg.NewWDAClientFunc(serial, snapshotWDAURL)
	}
	var ep WDAEndpoint
	if c.cfg.WDAEndpoints != nil {
		if existing, ok := c.cfg.WDAEndpoints.Get(serial); ok {
			ep = existing
		}
	}
	if ep.WDAURL == "" && strings.TrimSpace(snapshotWDAURL) != "" {
		ep = WDAEndpoint{WDAURL: strings.TrimSpace(snapshotWDAURL), MJPEGPort: DefaultWDAMJPEGPort}
	}
	return NewWDAClient(serial, c.cfg.USBMux, ep)
}

func (c *IOSController) getNativeClient(serial string, w, h int) *NativeAgentClient {
	if c.cfg.NewNativeClientFunc != nil {
		return c.cfg.NewNativeClientFunc(serial, w, h)
	}
	return NewNativeAgentClient(serial, c.cfg.USBMux, "", w, h)
}

func (c *IOSController) getOrCreateHID(serial, endpoint string, w, h int) (TouchProvider, func(context.Context) (HIDResponse, error), error) {
	key := strings.ToLower(strings.TrimSpace(serial))
	c.activeHIDMu.Lock()
	if cached, ok := c.activeHID[key]; ok && cached.endpoint == endpoint && cached.provider != nil {
		c.activeHIDMu.Unlock()
		if hp, isConcrete := cached.provider.(*HIDTouchProvider); isConcrete {
			return hp, hp.Probe, nil
		}
		return cached.provider, func(ctx context.Context) (HIDResponse, error) {
			return HIDResponse{OK: true, Protocol: HIDProtocolV1}, nil
		}, nil
	}
	c.activeHIDMu.Unlock()

	var (
		prov    TouchProvider
		probeFn func(context.Context) (HIDResponse, error)
		closeFn func() error
		err     error
	)
	if c.cfg.NewHIDProviderFunc != nil {
		prov, probeFn, closeFn, err = c.cfg.NewHIDProviderFunc(serial, endpoint, w, h)
	} else {
		var concrete *HIDTouchProvider
		concrete, err = NewHIDTouchProvider(serial, endpoint, w, h)
		if err == nil {
			prov = concrete
			probeFn = concrete.Probe
			closeFn = concrete.Close
		}
	}
	if err != nil {
		return nil, nil, err
	}

	c.activeHIDMu.Lock()
	if prev, ok := c.activeHID[key]; ok && prev.closeFn != nil {
		_ = prev.closeFn()
	}
	c.activeHID[key] = cachedHIDProvider{endpoint: endpoint, provider: prov, closeFn: closeFn}
	c.activeHIDMu.Unlock()
	return prov, probeFn, nil
}

// InspectStatus probes all available iOS transports for `dev` and returns the effective engine
// and per-capability driver bindings without disrupting running streams.
func (c *IOSController) InspectStatus(ctx context.Context, dev protocol.DeviceSnapshot) protocol.IOSControlStatus {
	osVer := strings.TrimSpace(dev.OSVersion)
	if osVer == "" {
		osVer = strings.TrimSpace(dev.AndroidVersion)
	}
	pref := c.cfg.Prefs.Get(dev.Serial)

	if IsSimulatorSnapshot(dev) {
		st := protocol.IOSControlStatus{
			Serial:          dev.Serial,
			OSVersion:       osVer,
			ActiveEngine:    protocol.IOSControlEngineSimulator,
			PreferredEngine: pref,
			ScreenEngine:    "simctl-stream",
			TouchEngine:     "simctl",
			UITreeEngine:    "simulator",
			ZeroWDAReady:    true,
			Message:         "Xcode iOS 模拟器已就绪（免 WDA 原生投屏与控制）。",
		}
		c.recordStatus(dev.Serial, st)
		return st
	}

	st := protocol.IOSControlStatus{
		Serial:          dev.Serial,
		OSVersion:       osVer,
		PreferredEngine: pref,
	}

	// 1. RSD / CoreDevice capabilities (iOS 17–27+)
	_, rsdInfo, rsdOK := c.resolveRSDHandshake(ctx, dev.Serial)
	st.RSDTunnelActive = rsdOK
	coreDeviceScreenReady := false
	if rsdOK {
		if _, ok := rsdInfo.HasAnyService(RSDServiceUniversalHID, RSDServiceUniversalHIDAlt); ok {
			st.CoreDeviceHIDReady = true
		}
		if _, ok := rsdInfo.HasAnyService(RSDServiceScreenCapture, RSDServiceDisplay); ok {
			coreDeviceScreenReady = true
		}
		if _, ok := rsdInfo.HasAnyService(RSDServiceAXAudit, RSDServiceAXAuditLegacy); ok {
			st.AXAuditReady = true
		}
	}
	iosMajor := parseMajorVersion(osVer)
	if !st.AXAuditReady && c.cfg.USBMux != nil && (iosMajor == 0 || iosMajor <= 16) {
		st.AXAuditReady = true
	}

	// 2. External zero-signing Hardware HID bridge
	if hidEP, hasHID := c.cfg.HIDRegistry.Get(dev.Serial); hasHID {
		st.HIDBridgeEndpoint = hidEP
		if _, probeFn, err := c.getOrCreateHID(dev.Serial, hidEP, dev.Width, dev.Height); err == nil && probeFn != nil {
			pCtx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
			if resp, pErr := probeFn(pCtx); pErr == nil && resp.OK {
				st.HIDBridgeReady = true
			}
			cancel()
		}
	}

	// 3. Self-authored ATIA v2 (port 8100/8200) vs legacy WDA
	hasExplicitWDAURL := strings.TrimSpace(dev.WDAURL) != ""
	if !hasExplicitWDAURL && c.cfg.WDAEndpoints != nil {
		if ep, ok := c.cfg.WDAEndpoints.Get(dev.Serial); ok && strings.TrimSpace(ep.WDAURL) != "" {
			hasExplicitWDAURL = true
		}
	}

	if !hasExplicitWDAURL {
		nativeClient := c.getNativeClient(dev.Serial, dev.Width, dev.Height)
		if _, ok := nativeClient.ProbeStatus(ctx); ok {
			st.ATIAReady = true
		} else if c.cfg.ProbeNativeStreamFunc != nil {
			if _, ok := c.cfg.ProbeNativeStreamFunc(ctx, dev.Serial); ok {
				st.ATIAReady = true
			}
		} else if c.cfg.USBMux != nil {
			if _, ok := ProbeNativeAgent(ctx, c.cfg.USBMux, dev.Serial, DefaultNativeAgentPort); ok {
				st.ATIAReady = true
			}
		}
	}

	if !st.ATIAReady {
		wdaClient := c.getWDAClient(dev.Serial, dev.WDAURL)
		if wdaClient != nil {
			pCtx, cancel := context.WithTimeout(ctx, 1000*time.Millisecond)
			if wSt, wErr := wdaClient.ProbeStatus(pCtx); wErr == nil && wSt.Reachable {
				st.WDAReachable = true
			}
			cancel()
		}
	}

	// 4. Resolve active engine & per-capability bindings respecting preference
	chosen := pref
	if chosen == "" || chosen == protocol.IOSControlEngineAuto {
		switch {
		case hasExplicitWDAURL:
			chosen = protocol.IOSControlEngineWDA
		case st.CoreDeviceHIDReady:
			chosen = protocol.IOSControlEngineCoreDevice
		case st.HIDBridgeReady:
			chosen = protocol.IOSControlEngineHIDHybrid
		case st.ATIAReady:
			chosen = protocol.IOSControlEngineATIANative
		case st.WDAReachable:
			chosen = protocol.IOSControlEngineWDA
		case st.HIDBridgeEndpoint != "":
			chosen = protocol.IOSControlEngineHIDHybrid
		default:
			chosen = protocol.IOSControlEngineWDA
		}
	}

	st.ActiveEngine = chosen
	switch chosen {
	case protocol.IOSControlEngineCoreDevice:
		if coreDeviceScreenReady {
			st.ScreenEngine = "coredevice-display"
		} else {
			st.ScreenEngine = "dvt-screenshot"
		}
		st.TouchEngine = "coredevice-uhid"
		st.UITreeEngine = "ax-audit-daemon"
		st.ZeroWDAReady = st.CoreDeviceHIDReady
		if st.CoreDeviceHIDReady {
			st.Message = "已启用 iOS 27+ CoreDevice 原生引擎（100% 零 WDA、免签名）。"
		} else {
			st.Message = "当前设备尚未发现 iOS 27+ CoreDevice Universal HID 服务。"
			st.Remediation = "请确认已开启开发者模式、挂载匹配版本 DDI 且本地 RSD 隧道已连通。"
		}

	case protocol.IOSControlEngineHIDHybrid:
		switch {
		case st.ATIAReady:
			st.ScreenEngine = "atia-h264"
		case st.RSDTunnelActive:
			st.ScreenEngine = "dvt-screenshot"
		default:
			st.ScreenEngine = "lockdown-screenshotr"
		}
		st.TouchEngine = "hid-bridge"
		st.UITreeEngine = "ax-audit-daemon"
		st.ZeroWDAReady = st.HIDBridgeReady
		if st.HIDBridgeReady {
			st.Message = "已启用硬件 HID 零签名混合引擎（ESP32-S3 HID 触控 + axAuditDaemon 控件树 + 零 WDA 抓屏）。"
		} else {
			st.Message = "硬件 HID 桥接地址未配置或未连通。"
			st.Remediation = "请在弹窗中填写 ESP32-S3 HID 桥接地址（tcp://、ws:// 或 serial://）并在 iPhone 开启辅助触控（AssistiveTouch）。"
		}

	case protocol.IOSControlEngineATIANative:
		st.ScreenEngine = "atia-h264"
		st.TouchEngine = "atia-live-touch"
		st.UITreeEngine = "atia-xcuitest"
		st.ZeroWDAReady = st.ATIAReady
		if st.ATIAReady {
			st.Message = "已启用自研 AeroTest-iOS-Agent (ATIA v2) 引擎（VideoToolbox H.264 投屏 + 亚毫秒多点触控 + 零 WDA）。"
		} else {
			st.Message = "未检测到运行中的 AeroTest-iOS-Agent (ATIA v2)。"
			st.Remediation = "请点击「自动启动」拉起已安装的 AeroTestAgentRunner，或切回自动自适应模式。"
		}

	default: // wda
		st.ScreenEngine = "wda-mjpeg"
		st.TouchEngine = "wda-w3c"
		if st.WDAReachable {
			st.UITreeEngine = "wda-source"
			st.Message = "WDA 兼容引擎已就绪。"
		} else if st.AXAuditReady {
			st.UITreeEngine = "ax-audit-daemon"
			st.Message = "WDA 尚未连接，但零 WDA 控件树（axAuditDaemon）与系统抓屏可用。"
			st.Remediation = "如需完整触控：可启动 AeroTest-iOS-Agent / WDA，或配置 ESP32-S3 硬件 HID 实现零签名控制。"
		} else {
			st.UITreeEngine = "wda-source"
			st.Message = "等待连接 iOS 控制引擎。"
			st.Remediation = "请点击「自动启动」拉起控制服务，或配置零签名 HID 硬件桥接。"
		}
	}

	c.recordStatus(dev.Serial, st)
	return st
}

// DumpUIHierarchy dumps the iOS UI tree through the optimal available UITreeProvider,
// automatically falling back to pure-Go zero-WDA axAuditDaemon whenever ATIA/WDA is absent.
func (c *IOSController) DumpUIHierarchy(ctx context.Context, dev protocol.DeviceSnapshot) (protocol.UIHierarchyResult, error) {
	pref := c.cfg.Prefs.Get(dev.Serial)
	hasExplicitWDAURL := strings.TrimSpace(dev.WDAURL) != ""

	tryAXAudit := func() (protocol.UIHierarchyResult, error) {
		if c.cfg.DialAXAuditFunc != nil {
			treeProv, _, closeFn, err := c.cfg.DialAXAuditFunc(ctx, dev.Serial)
			if err != nil {
				return protocol.UIHierarchyResult{}, err
			}
			if closeFn != nil {
				defer closeFn()
			}
			return treeProv.DumpUIHierarchy(ctx, dev.Width, dev.Height)
		}
		axClient, err := DialAXAudit(ctx, dev.Serial, c.cfg.USBMux, c.cfg.RSDRegistry)
		if err != nil {
			return protocol.UIHierarchyResult{}, err
		}
		defer axClient.Close()
		return axClient.DumpUIHierarchy(ctx, dev.Width, dev.Height)
	}

	tryATIA := func() (protocol.UIHierarchyResult, error) {
		nc := c.getNativeClient(dev.Serial, dev.Width, dev.Height)
		if _, ok := nc.ProbeStatus(ctx); !ok {
			return protocol.UIHierarchyResult{}, errors.New("atia native agent not reachable")
		}
		return nc.DumpUIHierarchy(ctx, dev.Width, dev.Height)
	}

	tryWDA := func() (protocol.UIHierarchyResult, error) {
		wda := c.getWDAClient(dev.Serial, dev.WDAURL)
		if wda == nil {
			return protocol.UIHierarchyResult{}, errors.New("wda client not configured")
		}
		res, err := wda.DumpUIHierarchy(ctx, dev.Width, dev.Height)
		if err != nil && !hasExplicitWDAURL && c.cfg.EnsureWDAReadyFunc != nil {
			if ensured := c.cfg.EnsureWDAReadyFunc(ctx, dev.Serial, dev.WDAURL); ensured != nil {
				res, err = ensured.DumpUIHierarchy(ctx, dev.Width, dev.Height)
			}
		}
		return res, err
	}

	switch pref {
	case protocol.IOSControlEngineCoreDevice, protocol.IOSControlEngineHIDHybrid:
		if res, err := tryAXAudit(); err == nil {
			return res, nil
		}
		if res, err := tryATIA(); err == nil {
			return res, nil
		}
		return tryWDA()

	case protocol.IOSControlEngineATIANative:
		if res, err := tryATIA(); err == nil {
			return res, nil
		}
		return tryAXAudit()

	case protocol.IOSControlEngineWDA:
		res, wErr := tryWDA()
		if wErr == nil {
			return res, nil
		}
		if axRes, axErr := tryAXAudit(); axErr == nil {
			return axRes, nil
		}
		return protocol.UIHierarchyResult{}, formatFriendlyIOSUIDumpError(wErr)

	default: // auto
		if hasExplicitWDAURL {
			res, wErr := tryWDA()
			if wErr == nil {
				return res, nil
			}
			if axRes, axErr := tryAXAudit(); axErr == nil {
				return axRes, nil
			}
			return protocol.UIHierarchyResult{}, formatFriendlyIOSUIDumpError(wErr)
		}
		if _, info, ok := c.resolveRSDHandshake(ctx, dev.Serial); ok {
			if _, hasUHID := info.HasAnyService(RSDServiceUniversalHID, RSDServiceUniversalHIDAlt); hasUHID {
				if res, err := tryAXAudit(); err == nil {
					return res, nil
				}
			}
		}
		if _, hasHID := c.cfg.HIDRegistry.Get(dev.Serial); hasHID {
			if res, err := tryAXAudit(); err == nil {
				return res, nil
			}
		}
		if res, err := tryATIA(); err == nil {
			return res, nil
		}
		wRes, wErr := tryWDA()
		if wErr == nil {
			return wRes, nil
		}
		if axRes, axErr := tryAXAudit(); axErr == nil {
			return axRes, nil
		}
		return protocol.UIHierarchyResult{}, formatFriendlyIOSUIDumpError(wErr)
	}
}

func formatFriendlyIOSUIDumpError(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "deadline exceeded") || strings.Contains(msg, "client.timeout") || strings.Contains(msg, "timeout") {
		return errors.New("当前 iOS 页面控件层级较深（如桌面多页组件或复杂列表），抓取控件树超时，请切换至目标 App 页面后重试。")
	}
	if strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "127.0.0.1:8100") ||
		strings.Contains(msg, "wda client not configured") ||
		strings.Contains(msg, "dial tcp") {
		return errors.New("当前 iOS 设备尚未运行控制服务（WDA / ATIA），且零 WDA 控件树服务暂不可用。请先启动 WDA/ATIA，或在手机开启「开发者模式」并挂载对应版本 DDI 后重试。")
	}
	return err
}

// CaptureScreenshot captures a raw PNG/JPEG screenshot using the best available ScreenProvider
// with automatic zero-WDA fallback (CoreDevice -> ATIA -> WDA -> DVT -> screenshotr -> axAudit).
func (c *IOSController) CaptureScreenshot(ctx context.Context, dev protocol.DeviceSnapshot) ([]byte, string, error) {
	if IsSimulatorSnapshot(dev) {
		raw, err := SimulatorScreenshot(ctx, dev.Serial, "png")
		return raw, "image/png", err
	}

	pref := c.cfg.Prefs.Get(dev.Serial)
	hasExplicitWDAURL := strings.TrimSpace(dev.WDAURL) != ""

	tryCoreDevice := func() ([]byte, string, error) {
		ep, info, ok := c.resolveRSDHandshake(ctx, dev.Serial)
		if !ok {
			return nil, "", errors.New("rsd tunnel unavailable")
		}
		if c.cfg.DialCoreDeviceScreenFunc != nil {
			sp, closeFn, err := c.cfg.DialCoreDeviceScreenFunc(ctx, dev.Serial, ep, info)
			if err != nil {
				return nil, "", err
			}
			if closeFn != nil {
				defer closeFn()
			}
			return sp.CaptureScreenshot(ctx)
		}
		sc, err := DialCoreDeviceScreen(ctx, dev.Serial, ep, info)
		if err != nil {
			return nil, "", err
		}
		defer sc.Close()
		return sc.CaptureScreenshot(ctx)
	}

	tryATIA := func() ([]byte, string, error) {
		nc := c.getNativeClient(dev.Serial, dev.Width, dev.Height)
		if _, ok := nc.ProbeStatus(ctx); !ok {
			return nil, "", errors.New("atia native agent unavailable")
		}
		return nc.CaptureScreenshot(ctx)
	}

	tryWDA := func() ([]byte, string, error) {
		wda := c.getWDAClient(dev.Serial, dev.WDAURL)
		if wda == nil {
			return nil, "", errors.New("wda client not configured")
		}
		b64, err := wda.Screenshot(ctx)
		if err != nil {
			return nil, "", err
		}
		raw, dErr := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
		if dErr != nil {
			return nil, "", dErr
		}
		return raw, detectImageMIME(raw), nil
	}

	tryZeroWDAFallbacks := func() ([]byte, string, error) {
		if c.cfg.EnableCMIO && dev.EffectiveConnectionType() != protocol.ConnectionWiFi {
			if raw, mime, err := CaptureCMIOSnapshot(ctx, dev.Serial, dev.Model, c.cfg.CMIOHelperPath, 720); err == nil && len(raw) > 0 {
				return raw, mime, nil
			}
		}
		if c.cfg.CaptureDVTScreenshotFunc != nil {
			if raw, mime, err := c.cfg.CaptureDVTScreenshotFunc(ctx, dev.Serial); err == nil && len(raw) > 0 {
				return raw, mime, nil
			}
		} else if raw, mime, err := CaptureDVTScreenshot(ctx, dev.Serial, c.cfg.USBMux, c.cfg.RSDRegistry); err == nil && len(raw) > 0 {
			return raw, mime, nil
		}
		if c.cfg.CaptureScreenshotrFunc != nil {
			if raw, mime, err := c.cfg.CaptureScreenshotrFunc(ctx, dev.Serial); err == nil && len(raw) > 0 {
				return raw, mime, nil
			}
		} else if raw, mime, err := CaptureScreenshotrFromUSBMux(ctx, dev.Serial, c.cfg.USBMux); err == nil && len(raw) > 0 {
			return raw, mime, nil
		}
		if c.cfg.DialAXAuditFunc != nil {
			if _, sp, closeFn, err := c.cfg.DialAXAuditFunc(ctx, dev.Serial); err == nil && sp != nil {
				if closeFn != nil {
					defer closeFn()
				}
				if raw, mime, sErr := sp.CaptureScreenshot(ctx); sErr == nil && len(raw) > 0 {
					return raw, mime, nil
				}
			}
		} else if ax, err := DialAXAudit(ctx, dev.Serial, c.cfg.USBMux, c.cfg.RSDRegistry); err == nil {
			defer ax.Close()
			if raw, mime, sErr := ax.CaptureScreenshot(ctx); sErr == nil && len(raw) > 0 {
				return raw, mime, nil
			}
		}
		return nil, "", errors.New("no zero-WDA screenshot provider succeeded")
	}

	order := []func() ([]byte, string, error){tryCoreDevice, tryATIA, tryWDA, tryZeroWDAFallbacks}
	switch {
	case pref == protocol.IOSControlEngineWDA || (pref == protocol.IOSControlEngineAuto && hasExplicitWDAURL):
		order = []func() ([]byte, string, error){tryWDA, tryZeroWDAFallbacks}
	case pref == protocol.IOSControlEngineHIDHybrid:
		order = []func() ([]byte, string, error){tryCoreDevice, tryATIA, tryZeroWDAFallbacks, tryWDA}
	case pref == protocol.IOSControlEngineATIANative:
		order = []func() ([]byte, string, error){tryATIA, tryZeroWDAFallbacks}
	}

	var lastErr error
	for _, fn := range order {
		raw, mime, err := fn()
		if err == nil && len(raw) > 0 {
			return raw, mime, nil
		}
		if err != nil {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = errors.New("ios screenshot failed")
	}
	return nil, "", lastErr
}

// ExecuteAction routes any discrete automation action (tap/doubleTap/longPress/swipe/key/input/clear/screenshot)
// through the highest-priority active iOS engine.
func (c *IOSController) ExecuteAction(ctx context.Context, dev protocol.DeviceSnapshot, pl protocol.AutomationActionPayload) (protocol.AutomationActionResult, error) {
	action := strings.TrimSpace(pl.Action)
	if action == protocol.AutomationActionScreenshot {
		raw, _, err := c.CaptureScreenshot(ctx, dev)
		if err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{
			ScreenshotBase64: base64.StdEncoding.EncodeToString(raw),
		}, nil
	}

	pref := c.cfg.Prefs.Get(dev.Serial)
	hasExplicitWDAURL := strings.TrimSpace(dev.WDAURL) != ""

	runTouch := func(tp TouchProvider) (protocol.AutomationActionResult, error) {
		switch action {
		case protocol.AutomationActionTap:
			return protocol.AutomationActionResult{}, tp.Tap(ctx, float64(pl.X), float64(pl.Y))
		case protocol.AutomationActionDoubleTap:
			return protocol.AutomationActionResult{}, tp.DoubleTap(ctx, float64(pl.X), float64(pl.Y))
		case protocol.AutomationActionLongPress:
			dur := time.Duration(pl.DurationMs) * time.Millisecond
			if dur <= 0 {
				dur = 800 * time.Millisecond
			}
			return protocol.AutomationActionResult{}, tp.LongPress(ctx, float64(pl.X), float64(pl.Y), dur)
		case protocol.AutomationActionSwipe:
			dur := time.Duration(pl.DurationMs) * time.Millisecond
			if dur <= 0 {
				dur = 300 * time.Millisecond
			}
			return protocol.AutomationActionResult{}, tp.Drag(ctx, float64(pl.X), float64(pl.Y), float64(pl.EndX), float64(pl.EndY), dur)
		case protocol.AutomationActionInputText:
			return protocol.AutomationActionResult{}, tp.InputText(ctx, pl.Text)
		case protocol.AutomationActionClearText:
			return protocol.AutomationActionResult{}, tp.ClearText(ctx)
		case protocol.AutomationActionKeyEvent:
			return protocol.AutomationActionResult{}, tp.PressKey(ctx, uint32(pl.KeyCode))
		default:
			return protocol.AutomationActionResult{}, fmt.Errorf("unsupported automation action %q", pl.Action)
		}
	}

	tryCoreDeviceHID := func() (protocol.AutomationActionResult, bool, error) {
		ep, info, ok := c.resolveRSDHandshake(ctx, dev.Serial)
		if !ok {
			return protocol.AutomationActionResult{}, false, nil
		}
		if _, hasUHID := info.HasAnyService(RSDServiceUniversalHID, RSDServiceUniversalHIDAlt); !hasUHID {
			return protocol.AutomationActionResult{}, false, nil
		}
		if c.cfg.DialCoreDeviceHIDFunc != nil {
			tp, closeFn, err := c.cfg.DialCoreDeviceHIDFunc(ctx, dev.Serial, ep, info, dev.Width, dev.Height)
			if err != nil {
				return protocol.AutomationActionResult{}, false, err
			}
			if closeFn != nil {
				defer closeFn()
			}
			res, rErr := runTouch(tp)
			return res, true, rErr
		}
		uhid, err := DialUniversalHID(ctx, dev.Serial, ep, info, dev.Width, dev.Height)
		if err != nil {
			return protocol.AutomationActionResult{}, false, err
		}
		defer uhid.Close()
		res, rErr := runTouch(uhid)
		return res, true, rErr
	}

	tryHIDBridge := func() (protocol.AutomationActionResult, bool, error) {
		ep, hasHID := c.cfg.HIDRegistry.Get(dev.Serial)
		if !hasHID {
			return protocol.AutomationActionResult{}, false, nil
		}
		tp, _, err := c.getOrCreateHID(dev.Serial, ep, dev.Width, dev.Height)
		if err != nil {
			return protocol.AutomationActionResult{}, false, err
		}
		res, rErr := runTouch(tp)
		return res, true, rErr
	}

	tryATIA := func() (protocol.AutomationActionResult, bool, error) {
		nc := c.getNativeClient(dev.Serial, dev.Width, dev.Height)
		if _, ok := nc.ProbeStatus(ctx); !ok {
			return protocol.AutomationActionResult{}, false, nil
		}
		res, rErr := runTouch(nc)
		return res, true, rErr
	}

	tryWDA := func() (protocol.AutomationActionResult, error) {
		wda := c.getWDAClient(dev.Serial, dev.WDAURL)
		if wda == nil {
			return protocol.AutomationActionResult{}, errors.New("wda client not configured")
		}
		runOnce := func(cli *WDAClient) (protocol.AutomationActionResult, error) {
			switch action {
			case protocol.AutomationActionTap:
				ptX, ptY := cli.ScalePixelsToPoints(ctx, pl.X, pl.Y, dev.Width, dev.Height)
				return protocol.AutomationActionResult{}, cli.Tap(ctx, ptX, ptY)
			case protocol.AutomationActionDoubleTap:
				ptX, ptY := cli.ScalePixelsToPoints(ctx, pl.X, pl.Y, dev.Width, dev.Height)
				return protocol.AutomationActionResult{}, cli.DoubleTap(ctx, ptX, ptY)
			case protocol.AutomationActionLongPress:
				durSec := float64(pl.DurationMs) / 1000.0
				if durSec <= 0 {
					durSec = 0.8
				}
				ptX, ptY := cli.ScalePixelsToPoints(ctx, pl.X, pl.Y, dev.Width, dev.Height)
				return protocol.AutomationActionResult{}, cli.TouchAndHold(ctx, ptX, ptY, durSec)
			case protocol.AutomationActionSwipe:
				durSec := float64(pl.DurationMs) / 1000.0
				if durSec <= 0 {
					durSec = 0.3
				}
				fx, fy := cli.ScalePixelsToPoints(ctx, pl.X, pl.Y, dev.Width, dev.Height)
				tx, ty := cli.ScalePixelsToPoints(ctx, pl.EndX, pl.EndY, dev.Width, dev.Height)
				return protocol.AutomationActionResult{}, cli.Drag(ctx, fx, fy, tx, ty, durSec)
			case protocol.AutomationActionInputText:
				return protocol.AutomationActionResult{}, cli.SendKeys(ctx, pl.Text)
			case protocol.AutomationActionClearText:
				return protocol.AutomationActionResult{}, cli.ClearText(ctx)
			case protocol.AutomationActionKeyEvent:
				return protocol.AutomationActionResult{}, cli.PressKey(ctx, pl.KeyCode)
			default:
				return protocol.AutomationActionResult{}, fmt.Errorf("unsupported automation action %q", pl.Action)
			}
		}
		res, err := runOnce(wda)
		if err != nil && !hasExplicitWDAURL && c.cfg.EnsureWDAReadyFunc != nil {
			if ensured := c.cfg.EnsureWDAReadyFunc(ctx, dev.Serial, dev.WDAURL); ensured != nil {
				res, err = runOnce(ensured)
			}
		}
		return res, err
	}

	switch pref {
	case protocol.IOSControlEngineCoreDevice:
		res, handled, err := tryCoreDeviceHID()
		if handled {
			return res, err
		}
		if err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{}, errors.New("coredevice-native preferred but iOS 27+ universalhidservice is unavailable")

	case protocol.IOSControlEngineHIDHybrid:
		res, handled, err := tryHIDBridge()
		if handled {
			return res, err
		}
		if err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{}, errors.New("hid-hybrid preferred but no HID bridge endpoint is configured")

	case protocol.IOSControlEngineATIANative:
		res, handled, err := tryATIA()
		if handled {
			return res, err
		}
		return protocol.AutomationActionResult{}, errors.New("atia-native preferred but AeroTest-iOS-Agent is unreachable")

	case protocol.IOSControlEngineWDA:
		return tryWDA()

	default: // auto
		if hasExplicitWDAURL {
			return tryWDA()
		}
		if res, handled, err := tryCoreDeviceHID(); handled {
			return res, err
		}
		if res, handled, err := tryHIDBridge(); handled && err == nil {
			return res, nil
		}
		if res, handled, err := tryATIA(); handled {
			return res, err
		}
		return tryWDA()
	}
}

// StartZeroWDASession attempts to start a live CompositeSession using CoreDevice (iOS 27+) or
// HID Hybrid (iOS 13.4–26) when preferred or available in auto mode. Returns (nil, "", false, nil)
// when control should fall through to ATIA native H.264 or WDA MJPEG sessions.
func (c *IOSController) StartZeroWDASession(
	ctx context.Context,
	dev protocol.DeviceSnapshot,
	sessionID string,
	physW, physH uint16,
	quality protocol.QualityConfig,
	pipe protocol.StreamPipe,
	onExit func(error),
) (*CompositeSession, string, bool, error) {
	pref := c.cfg.Prefs.Get(dev.Serial)
	if pref == protocol.IOSControlEngineWDA || pref == protocol.IOSControlEngineATIANative || pref == protocol.IOSControlEngineSimulator {
		return nil, "", false, nil
	}
	if pref == protocol.IOSControlEngineAuto && strings.TrimSpace(dev.WDAURL) != "" {
		return nil, "", false, nil
	}

	// Path 1: iOS 27+ CoreDevice native (universalhidservice + screencaptureservice/DVT)
	if ep, info, ok := c.resolveRSDHandshake(ctx, dev.Serial); ok {
		if _, hasUHID := info.HasAnyService(RSDServiceUniversalHID, RSDServiceUniversalHIDAlt); hasUHID {
			var (
				tp       TouchProvider
				closeTP  func() error
				err      error
				sp       ScreenProvider
				closeSP  func() error
			)
			if c.cfg.DialCoreDeviceHIDFunc != nil {
				tp, closeTP, err = c.cfg.DialCoreDeviceHIDFunc(ctx, dev.Serial, ep, info, int(physW), int(physH))
			} else {
				var uhid *UniversalHIDClient
				uhid, err = DialUniversalHID(ctx, dev.Serial, ep, info, int(physW), int(physH))
				if err == nil {
					tp = uhid
					closeTP = uhid.Close
				}
			}
			if err == nil && tp != nil {
				if c.cfg.DialCoreDeviceScreenFunc != nil {
					sp, closeSP, _ = c.cfg.DialCoreDeviceScreenFunc(ctx, dev.Serial, ep, info)
				} else if sc, sErr := DialCoreDeviceScreen(ctx, dev.Serial, ep, info); sErr == nil {
					sp = sc
					closeSP = sc.Close
				}
				if sp == nil {
					sp = &controllerScreenAdapter{ctrl: c, dev: dev}
				}
				sess, sErr := StartCompositeSession(ctx, CompositeSessionConfig{
					SessionID:      sessionID,
					Serial:         dev.Serial,
					DeviceName:     dev.Model,
					EngineName:     protocol.IOSControlEngineCoreDevice,
					PhysicalWidth:  physW,
					PhysicalHeight: physH,
					Quality:        quality,
					Screen:         sp,
					Touch:          tp,
					Pipe:           pipe,
					EnableCMIO:     c.cfg.EnableCMIO && dev.EffectiveConnectionType() != protocol.ConnectionWiFi,
					CMIOHelperPath: c.cfg.CMIOHelperPath,
					OnExit: func(e error) {
						if closeSP != nil {
							_ = closeSP()
						}
						if closeTP != nil {
							_ = closeTP()
						}
						if onExit != nil {
							onExit(e)
						}
					},
				})
				if sErr == nil {
					return sess, protocol.IOSControlEngineCoreDevice, true, nil
				}
				if closeSP != nil {
					_ = closeSP()
				}
				if closeTP != nil {
					_ = closeTP()
				}
			}
		}
	}
	if pref == protocol.IOSControlEngineCoreDevice {
		return nil, "", true, errors.New("coredevice-native preferred but iOS 27+ CoreDevice HID service is unavailable")
	}

	// Path 2: Hardware HID zero-signing hybrid (HIDTouchProvider + zero-WDA ScreenProvider)
	if hidEP, hasHID := c.cfg.HIDRegistry.Get(dev.Serial); hasHID {
		tp, probeFn, err := c.getOrCreateHID(dev.Serial, hidEP, int(physW), int(physH))
		if err == nil && tp != nil {
			pCtx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
			_, pErr := probeFn(pCtx)
			cancel()
			if pErr == nil {
				sp := &controllerScreenAdapter{ctrl: c, dev: dev}
				sess, sErr := StartCompositeSession(ctx, CompositeSessionConfig{
					SessionID:      sessionID,
					Serial:         dev.Serial,
					DeviceName:     dev.Model,
					EngineName:     protocol.IOSControlEngineHIDHybrid,
					PhysicalWidth:  physW,
					PhysicalHeight: physH,
					Quality:        quality,
					Screen:         sp,
					Touch:          tp,
					Pipe:           pipe,
					EnableCMIO:     c.cfg.EnableCMIO && dev.EffectiveConnectionType() != protocol.ConnectionWiFi,
					CMIOHelperPath: c.cfg.CMIOHelperPath,
					OnExit:         onExit,
				})
				if sErr == nil {
					return sess, protocol.IOSControlEngineHIDHybrid, true, nil
				}
			}
		}
		if pref == protocol.IOSControlEngineHIDHybrid {
			return nil, "", true, fmt.Errorf("hid-hybrid preferred but HID bridge %q is unreachable", hidEP)
		}
	} else if pref == protocol.IOSControlEngineHIDHybrid {
		return nil, "", true, errors.New("hid-hybrid preferred but no HID bridge endpoint is configured")
	}

	return nil, "", false, nil
}

type controllerScreenAdapter struct {
	ctrl *IOSController
	dev  protocol.DeviceSnapshot
}

func (a *controllerScreenAdapter) Name() string { return "zero-wda-screen" }
func (a *controllerScreenAdapter) CaptureScreenshot(ctx context.Context) ([]byte, string, error) {
	return a.ctrl.CaptureScreenshot(ctx, a.dev)
}

// --- CompositeSession: Full-duplex live stream + control session for zero-WDA engines ---

// CompositeSessionConfig configures a live remote session combining any ScreenProvider + TouchProvider.
type CompositeSessionConfig struct {
	SessionID      string
	Serial         string
	DeviceName     string
	EngineName     string
	PhysicalWidth  uint16
	PhysicalHeight uint16
	Quality        protocol.QualityConfig
	Screen         ScreenProvider
	Touch          TouchProvider
	Pipe           protocol.StreamPipe
	EnableCMIO     bool
	CMIOHelperPath string
	OnExit         func(err error)
}

// CompositeSession implements agentcore.ActiveSession by streaming hardware H.264 frames from macOS
// CoreMediaIO (when available) or JPEG frames from ScreenProvider and dispatching downstream binary
// canvas control frames to TouchProvider.
type CompositeSession struct {
	id             string
	serial         string
	deviceName     string
	engineName     string
	physW          uint16
	physH          uint16
	screen         ScreenProvider
	touch          TouchProvider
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
	mu          sync.RWMutex
	quality     protocol.QualityConfig
	cmio        *CMIOStream
	lastMeta    protocol.ScreenMeta
	lastJPEG    []byte
}

// StartCompositeSession launches a live zero-WDA remote streaming and control session.
func StartCompositeSession(ctx context.Context, cfg CompositeSessionConfig) (*CompositeSession, error) {
	if cfg.Pipe == nil {
		return nil, errors.New("composite ios session: Pipe must not be nil")
	}
	if cfg.Screen == nil {
		return nil, errors.New("composite ios session: ScreenProvider must not be nil")
	}
	if cfg.Touch == nil {
		return nil, errors.New("composite ios session: TouchProvider must not be nil")
	}
	physW := cfg.PhysicalWidth
	physH := cfg.PhysicalHeight
	if physW == 0 {
		physW = 750
	}
	if physH == 0 {
		physH = 1334
	}
	q := cfg.Quality
	if q.MaxFPS == 0 {
		q.MaxFPS = 15
	}

	sCtx, sCancel := context.WithCancel(context.Background())
	s := &CompositeSession{
		id:             strings.TrimSpace(cfg.SessionID),
		serial:         strings.TrimSpace(cfg.Serial),
		deviceName:     strings.TrimSpace(cfg.DeviceName),
		engineName:     cfg.EngineName,
		physW:          physW,
		physH:          physH,
		screen:         cfg.Screen,
		touch:          cfg.Touch,
		pipe:           cfg.Pipe,
		enableCMIO:     cfg.EnableCMIO,
		cmioHelperPath: cfg.CMIOHelperPath,
		onExit:         cfg.OnExit,
		ctx:            sCtx,
		cancel:         sCancel,
		quality:        q,
	}

	s.wg.Add(2)
	go s.runVideoLoop()
	go s.runControlLoop()
	return s, nil
}

func (s *CompositeSession) ID() string         { return s.id }
func (s *CompositeSession) Serial() string     { return s.serial }
func (s *CompositeSession) EngineName() string { return s.engineName }

func (s *CompositeSession) UpdateQuality(_ context.Context, quality protocol.QualityConfig) error {
	s.mu.Lock()
	s.quality = quality
	cmio := s.cmio
	s.mu.Unlock()
	if cmio != nil {
		return cmio.UpdateQuality(quality)
	}
	return nil
}

func (s *CompositeSession) RequestKeyframe(ctx context.Context) error {
	s.mu.RLock()
	cmio := s.cmio
	meta := s.lastMeta
	jpegBytes := s.lastJPEG
	s.mu.RUnlock()
	if cmio != nil {
		return cmio.RequestKeyframe(func(frame []byte) error {
			return s.sendFrame(ctx, frame)
		})
	}
	if len(jpegBytes) == 0 {
		return nil
	}
	nowUs := uint64(time.Now().UnixMicro())
	if meta.CodedWidth > 0 && meta.CodedHeight > 0 {
		if err := s.sendFrame(ctx, protocol.EncodeScreenMetaFrame(nowUs, meta)); err != nil {
			return err
		}
	}
	return s.sendFrame(ctx, protocol.EncodeJPEGFrame(nowUs, jpegBytes))
}

func (s *CompositeSession) Stop() error {
	s.stoppedByCaller.Store(true)
	s.shutdown(nil)
	s.wg.Wait()
	return nil
}

func (s *CompositeSession) shutdown(unexpectedErr error) {
	s.closeOnce.Do(func() {
		s.cancel()
		s.mu.Lock()
		cmio := s.cmio
		s.cmio = nil
		s.mu.Unlock()
		if cmio != nil {
			_ = cmio.Close()
		}
		_ = s.pipe.Close()
		if unexpectedErr != nil && !s.stoppedByCaller.Load() && s.onExit != nil {
			go s.onExit(unexpectedErr)
		}
	})
}

func (s *CompositeSession) sendFrame(ctx context.Context, frame []byte) error {
	s.pipeWriteMu.Lock()
	defer s.pipeWriteMu.Unlock()
	return s.pipe.SendBinaryFrame(ctx, frame)
}

func (s *CompositeSession) runCMIOStream() {
	s.mu.RLock()
	q := s.quality
	s.mu.RUnlock()
	if q.MaxFPS <= 24 {
		// CompositeSession defaults to 15fps for screenshot polling; let CoreMediaIO run full 60fps unless explicitly capped.
		q.MaxFPS = defaultCMIOFPS
	}

	cmio, err := StartCMIOStream(s.ctx, CMIOStreamConfig{
		Serial:     s.serial,
		DeviceName: s.deviceName,
		HelperPath: s.cmioHelperPath,
		Quality:    q,
		OnFrame: func(rawFrame []byte, hdr protocol.FrameHeader, payload []byte) error {
			if hdr.Type == protocol.FrameScreenMeta {
				if meta, decErr := protocol.DecodeScreenMeta(hdr, payload); decErr == nil {
					s.mu.Lock()
					s.lastMeta = meta
					s.mu.Unlock()
				}
			}
			return s.sendFrame(s.ctx, rawFrame)
		},
	})
	if err != nil {
		if !errors.Is(err, ErrCMIOUnavailable) && s.ctx.Err() == nil {
			log.Printf("[ios-cmio] %s composite fallback to %s: %v", s.serial, s.screen.Name(), err)
		}
		return
	}

	log.Printf("[ios-cmio] active 60fps VideoToolbox H.264 stream for %s (%s)", s.serial, s.engineName)
	s.mu.Lock()
	s.cmio = cmio
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.cmio == cmio {
			s.cmio = nil
		}
		s.mu.Unlock()
		_ = cmio.Close()
	}()

	select {
	case <-cmio.Done():
		if s.ctx.Err() == nil && cmio.Err() != nil {
			log.Printf("[ios-cmio] %s stream ended (%v); falling back to %s", s.serial, cmio.Err(), s.screen.Name())
		}
	case <-s.ctx.Done():
	}
}

func (s *CompositeSession) runVideoLoop() {
	defer s.wg.Done()
	if s.enableCMIO {
		s.runCMIOStream()
		if s.ctx.Err() != nil {
			return
		}
	}
	var (
		lastDigest   uint64
		lastSentAt   time.Time
		sentMeta     bool
		consecErrors int
	)

	for {
		if s.ctx.Err() != nil {
			return
		}
		s.mu.RLock()
		fps := int(s.quality.MaxFPS)
		s.mu.RUnlock()
		if fps <= 0 {
			fps = 12
		}
		if fps > 24 {
			fps = 24
		}
		frameInterval := time.Second / time.Duration(fps)
		started := time.Now()

		capCtx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
		raw, mime, err := s.screen.CaptureScreenshot(capCtx)
		cancel()
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			consecErrors++
			if consecErrors >= 15 {
				s.shutdown(fmt.Errorf("composite ios stream (%s): %w", s.engineName, err))
				return
			}
			select {
			case <-time.After(150 * time.Millisecond):
			case <-s.ctx.Done():
				return
			}
			continue
		}
		consecErrors = 0

		jpegBytes, w, h, convErr := normalizeToJPEG(raw, mime)
		if convErr != nil || len(jpegBytes) == 0 {
			continue
		}

		hasher := fnv.New64a()
		_, _ = hasher.Write(jpegBytes)
		digest := hasher.Sum64()

		if sentMeta && digest == lastDigest && time.Since(lastSentAt) < 2*time.Second {
			sleepRem(s.ctx, frameInterval-time.Since(started))
			continue
		}

		nowUs := uint64(time.Now().UnixMicro())
		cw := uint16(w)
		ch := uint16(h)
		if cw == 0 {
			cw = s.physW
		}
		if ch == 0 {
			ch = s.physH
		}
		meta := protocol.ScreenMeta{
			CodedWidth:     cw,
			CodedHeight:    ch,
			PhysicalWidth:  s.physW,
			PhysicalHeight: s.physH,
		}
		if cw > ch {
			meta.Rotation = 90
		}

		s.mu.Lock()
		prevMeta := s.lastMeta
		s.lastMeta = meta
		s.lastJPEG = jpegBytes
		s.mu.Unlock()

		if !sentMeta || prevMeta != meta {
			if err := s.sendFrame(s.ctx, protocol.EncodeScreenMetaFrame(nowUs, meta)); err != nil {
				s.shutdown(err)
				return
			}
			sentMeta = true
		}
		if err := s.sendFrame(s.ctx, protocol.EncodeJPEGFrame(nowUs, jpegBytes)); err != nil {
			s.shutdown(err)
			return
		}
		lastDigest = digest
		lastSentAt = time.Now()
		sleepRem(s.ctx, frameInterval-time.Since(started))
	}
}

func (s *CompositeSession) runControlLoop() {
	defer s.wg.Done()
	for {
		raw, err := s.pipe.RecvBinaryFrame(s.ctx)
		if err != nil {
			s.shutdown(err)
			return
		}
		hdr, payload, decErr := protocol.DecodeFrame(raw)
		if decErr != nil {
			continue
		}
		switch hdr.Type {
		case protocol.FramePing:
			_ = s.sendFrame(s.ctx, protocol.EncodePongFrame(hdr.TimestampUs))
		case protocol.FrameSetQuality:
			if len(payload) == 6 {
				q := protocol.QualityConfig{
					MaxSize: uint16(payload[0])<<8 | uint16(payload[1]),
					BitRate: uint32(payload[2])<<24 | uint32(payload[3])<<16 | uint32(payload[4])<<8 | uint32(payload[5]),
					MaxFPS:  hdr.Flags,
				}
				_ = s.UpdateQuality(s.ctx, q)
			}
		default:
			cCtx, cancel := context.WithTimeout(s.ctx, 4*time.Second)
			_ = s.touch.HandleLiveBinaryFrame(cCtx, hdr.Type, hdr.Flags, payload)
			cancel()
		}
	}
}

func normalizeToJPEG(raw []byte, mime string) ([]byte, int, int, error) {
	if mime == "image/jpeg" || bytes.HasPrefix(raw, []byte{0xff, 0xd8, 0xff}) {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
		if err == nil {
			return raw, cfg.Width, cfg.Height, nil
		}
		return raw, 0, 0, nil
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, 0, 0, err
	}
	b := img.Bounds()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 78}); err != nil {
		return nil, 0, 0, err
	}
	return buf.Bytes(), b.Dx(), b.Dy(), nil
}

func sleepRem(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
