package ios

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

const (
	DefaultXctraceTimeout     = 5 * time.Second
	DefaultXctraceMinInterval = 20 * time.Second
)

var (
	osVersionPattern = regexp.MustCompile(`^\d+(\.\d+)*$`)
	iosUDIDPattern   = regexp.MustCompile(`^([0-9a-fA-F]{40}|[0-9a-fA-F]{8}-[0-9a-fA-F]{16})$`)
)

// XctraceDevice represents an active iOS/iPadOS physical device parsed from `xcrun xctrace list devices`.
type XctraceDevice struct {
	Name      string
	OSVersion string
	UDID      string
}

// DiscoverConfig configures dual-stack iOS discovery (usbmuxd + macOS xctrace).
type DiscoverConfig struct {
	USBMux             *USBMuxClient
	XctraceRunner      func(ctx context.Context) (string, error)
	DisableXctrace     bool
	XctraceMinInterval time.Duration
	// IncludeXctraceOnly opts in to surfacing nearby Wi-Fi/CoreDevice paired iOS devices
	// reported by xctrace even when usbmuxd reports no attached device. Default false so
	// unpaired/nearby Continuity iPhones never show up as fake plugged-in USB devices.
	IncludeXctraceOnly bool
	DisableSimulators  bool
	SimulatorRunner    func(ctx context.Context) ([]protocol.DeviceSnapshot, error)
}

// Discoverer merges pure-Go usbmuxd + lockdownd inspection with throttled macOS `xcrun xctrace list devices`
// and booted Xcode iOS Simulators (`xcrun simctl list devices booted -j`).
type Discoverer struct {
	usbmux             *USBMuxClient
	xctraceRunner      func(ctx context.Context) (string, error)
	simulatorRunner    func(ctx context.Context) ([]protocol.DeviceSnapshot, error)
	disableXctrace     bool
	disableSimulators  bool
	includeXctraceOnly bool
	xctraceMinInterval time.Duration

	xcMu           sync.Mutex
	lastXctraceAt  time.Time
	lastXcDevs     []XctraceDevice
	lastMuxSerials map[string]bool
}

// NewDiscoverer creates a dual-stack iOS device discoverer.
func NewDiscoverer(cfg DiscoverConfig) *Discoverer {
	mux := cfg.USBMux
	if mux == nil {
		mux = NewUSBMuxClient("")
	}
	runner := cfg.XctraceRunner
	if runner == nil && !cfg.DisableXctrace && runtime.GOOS == "darwin" {
		runner = defaultXctraceRunner
	}
	minInterval := cfg.XctraceMinInterval
	if minInterval == 0 {
		minInterval = DefaultXctraceMinInterval
	} else if minInterval < 0 {
		minInterval = 0
	}
	includeXctraceOnly := cfg.IncludeXctraceOnly
	if !includeXctraceOnly {
		for _, envKey := range []string{"AERO_IOS_INCLUDE_WIFI_PAIRED", "AEROTEST_IOS_INCLUDE_WIFI_PAIRED"} {
			if envVal := strings.TrimSpace(strings.ToLower(os.Getenv(envKey))); envVal != "" {
				if envVal == "1" || envVal == "true" || envVal == "yes" {
					includeXctraceOnly = true
				}
				break
			}
		}
	}
	simRunner := cfg.SimulatorRunner
	if simRunner == nil {
		simRunner = DiscoverBootedSimulators
	}
	return &Discoverer{
		usbmux:             mux,
		xctraceRunner:      runner,
		simulatorRunner:    simRunner,
		disableXctrace:     cfg.DisableXctrace,
		disableSimulators:  cfg.DisableSimulators,
		includeXctraceOnly: includeXctraceOnly,
		xctraceMinInterval: minInterval,
		lastMuxSerials:     make(map[string]bool),
	}
}

// USBMux returns the underlying pure-Go usbmuxd client.
func (d *Discoverer) USBMux() *USBMuxClient {
	return d.usbmux
}

func defaultXctraceRunner(ctx context.Context) (string, error) {
	tCtx, cancel := context.WithTimeout(ctx, DefaultXctraceTimeout)
	defer cancel()

	xcrunBin, err := ResolveBinary("xcrun")
	if err != nil {
		xcrunBin = "xcrun"
	}
	cmd := exec.CommandContext(tCtx, xcrunBin, "xctrace", "list", "devices")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// ParseXctraceDevices extracts active physical iOS/iPadOS devices exclusively from the `== Devices ==` section
// of `xcrun xctrace list devices`, ignoring the Mac host, `== Devices Offline ==`, and `== Simulators ==`.
func ParseXctraceDevices(output string) []XctraceDevice {
	var results []XctraceDevice
	seen := make(map[string]bool)
	inActiveDevicesSection := false

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "==") && strings.HasSuffix(line, "==") {
			section := strings.TrimSpace(strings.Trim(line, "="))
			inActiveDevicesSection = strings.EqualFold(section, "Devices")
			continue
		}
		if !inActiveDevicesSection {
			continue
		}

		dev, ok := parseSingleXctraceDeviceLine(line)
		if !ok {
			continue
		}
		key := strings.ToLower(dev.UDID)
		if !seen[key] {
			seen[key] = true
			results = append(results, dev)
		}
	}
	return results
}

func parseSingleXctraceDeviceLine(line string) (XctraceDevice, bool) {
	// Expected active iOS device line format: "<Name> (<OSVersion>) (<UDID>)"
	// Parse from the right so device names containing parentheses are preserved accurately.
	if !strings.HasSuffix(line, ")") {
		return XctraceDevice{}, false
	}
	lastOpen := strings.LastIndexByte(line, '(')
	if lastOpen <= 0 {
		return XctraceDevice{}, false
	}
	udid := strings.TrimSpace(line[lastOpen+1 : len(line)-1])
	prefix := strings.TrimSpace(line[:lastOpen])

	if !strings.HasSuffix(prefix, ")") {
		// Mac host line has only one trailing "(UUID)" without an "(OSVersion)" group.
		return XctraceDevice{}, false
	}
	verOpen := strings.LastIndexByte(prefix, '(')
	if verOpen <= 0 {
		return XctraceDevice{}, false
	}
	osVer := strings.TrimSpace(prefix[verOpen+1 : len(prefix)-1])
	name := strings.TrimSpace(prefix[:verOpen])

	if name == "" || !osVersionPattern.MatchString(osVer) {
		return XctraceDevice{}, false
	}
	if isMacHostModelName(name) {
		return XctraceDevice{}, false
	}
	if !iosUDIDPattern.MatchString(udid) {
		return XctraceDevice{}, false
	}
	return XctraceDevice{
		Name:      name,
		OSVersion: osVer,
		UDID:      udid,
	}, true
}

func isMacHostModelName(name string) bool {
	lower := strings.ToLower(name)
	for _, macKeyword := range []string{"macbook", "imac", "mac mini", "mac studio", "mac pro"} {
		if strings.Contains(lower, macKeyword) {
			return true
		}
	}
	return false
}

type muxInspectedDevice struct {
	mux      USBMuxDevice
	lockdown LockdownValues
	battery  int
	hasBat   bool
}

// DiscoverDevices runs usbmuxd + lockdownd inspection and (on macOS) bounded `xcrun xctrace list devices`
// to return online iOS DeviceSnapshots.
//
// When usbmuxd is reachable (muxErr == nil), usbmuxd is authoritative for physically attached devices and
// xctrace is used only to enrich device model/OS metadata (unless IncludeXctraceOnly is enabled). This
// prevents nearby macOS Continuity / CoreDevice Wi-Fi paired iPhones from showing up as phantom USB devices.
func (d *Discoverer) DiscoverDevices(ctx context.Context) ([]protocol.DeviceSnapshot, error) {
	var (
		muxList []USBMuxDevice
		muxErr  error
		muxDevs []muxInspectedDevice
		xcDevs  []XctraceDevice
		xcErr   error
	)

	// 1. Probe usbmuxd first (~1-2ms local socket). If healthy and empty (and Wi-Fi paired opt-in is off),
	// skip spawning xctrace — but still fall through to discover booted macOS Xcode Simulators!
	skipPhysicalProbe := false
	if d.usbmux != nil {
		muxList, muxErr = d.usbmux.ListDevices(ctx)
		if muxErr == nil && len(muxList) == 0 && !d.includeXctraceOnly {
			d.xcMu.Lock()
			d.lastMuxSerials = make(map[string]bool)
			d.lastXcDevs = nil
			d.xcMu.Unlock()
			skipPhysicalProbe = true
		}
	}

	var wg sync.WaitGroup
	if !skipPhysicalProbe && d.usbmux != nil && muxErr == nil && len(muxList) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inspected := make([]muxInspectedDevice, len(muxList))
			var iwg sync.WaitGroup
			for i, item := range muxList {
				iwg.Add(1)
				go func(idx int, dev USBMuxDevice) {
					defer iwg.Done()
					entry := muxInspectedDevice{mux: dev}
					if ld, ldErr := d.usbmux.QueryLockdowndValues(ctx, dev.DeviceID); ldErr == nil {
						entry.lockdown = ld
					}
					if bat, bErr := d.usbmux.ReadBattery(ctx, dev.DeviceID); bErr == nil {
						entry.battery = bat
						entry.hasBat = true
					}
					inspected[idx] = entry
				}(i, item)
			}
			iwg.Wait()
			muxDevs = inspected
		}()
	}

	if !skipPhysicalProbe && d.xctraceRunner != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			xcDevs, xcErr = d.discoverXctraceThrottled(ctx)
		}()
	}

	wg.Wait()

	// Evict any cached xctrace entry for a USB device that was previously seen on usbmuxd and just unplugged,
	// so fast usbmuxd unplug detection stays immediate without needing to spawn xctrace early.
	if d.usbmux != nil && muxErr == nil {
		curMuxSet := make(map[string]bool, len(muxDevs))
		for _, md := range muxDevs {
			curMuxSet[strings.ToLower(md.mux.SerialNumber)] = true
		}
		d.xcMu.Lock()
		var evicted map[string]bool
		for prevKey := range d.lastMuxSerials {
			if !curMuxSet[prevKey] {
				if evicted == nil {
					evicted = make(map[string]bool)
				}
				evicted[prevKey] = true
			}
		}
		d.lastMuxSerials = curMuxSet
		if len(evicted) > 0 && len(d.lastXcDevs) > 0 {
			filtered := d.lastXcDevs[:0]
			for _, xd := range d.lastXcDevs {
				if !evicted[strings.ToLower(xd.UDID)] {
					filtered = append(filtered, xd)
				}
			}
			d.lastXcDevs = append([]XctraceDevice(nil), filtered...)
		}
		d.xcMu.Unlock()

		if len(evicted) > 0 && len(xcDevs) > 0 {
			filtered := make([]XctraceDevice, 0, len(xcDevs))
			for _, xd := range xcDevs {
				if !evicted[strings.ToLower(xd.UDID)] {
					filtered = append(filtered, xd)
				}
			}
			xcDevs = filtered
		}
	}

	if len(muxDevs) == 0 && len(xcDevs) == 0 && d.disableSimulators {
		if muxErr != nil && xcErr != nil {
			return nil, muxErr
		}
		return nil, nil
	}

	xcByKey := make(map[string]XctraceDevice, len(xcDevs))
	for _, xd := range xcDevs {
		xcByKey[strings.ToLower(xd.UDID)] = xd
	}

	merged := make(map[string]protocol.DeviceSnapshot)

	for _, md := range muxDevs {
		key := strings.ToLower(md.mux.SerialNumber)
		xd, hasXC := xcByKey[key]

		osVer := md.lockdown.ProductVersion
		if osVer == "" && hasXC {
			osVer = xd.OSVersion
		}
		nameHint := ""
		if hasXC {
			nameHint = xd.Name
		}
		if nameHint == "" {
			nameHint = md.lockdown.DeviceName
		}

		spec := LookupIOSModel(md.lockdown.ProductType, nameHint)
		modelName := spec.Name
		if md.lockdown.ProductType == "" && md.lockdown.DeviceName != "" && modelName == "iPhone" {
			modelName = md.lockdown.DeviceName
		}

		abi := md.lockdown.CPUArchitecture
		if abi == "" {
			abi = "arm64"
		}

		connType := protocol.ConnectionUSB
		if strings.EqualFold(md.mux.ConnectionType, "Network") || strings.EqualFold(md.mux.ConnectionType, "wifi") {
			connType = protocol.ConnectionWiFi
		}

		battery := 100
		if md.hasBat {
			battery = md.battery
		}

		merged[key] = protocol.DeviceSnapshot{
			Serial:         md.mux.SerialNumber,
			WorkspaceID:    protocol.DefaultWorkspaceID,
			Platform:       protocol.PlatformIOS,
			ConnectionType: connType,
			Brand:          "Apple",
			Model:          modelName,
			OSVersion:      osVer,
			AndroidVersion: osVer,
			SDKInt:         parseMajorVersion(osVer),
			ABI:            abi,
			Width:          spec.Width,
			Height:         spec.Height,
			Battery:        battery,
			State:          protocol.DeviceStateIdle,
			LastOnlineAt:   time.Now().UnixMilli(),
		}
	}

	// Only synthesize xctrace-only entries when usbmuxd is unavailable (fallback) or the user explicitly
	// opted into discovering nearby Wi-Fi/CoreDevice paired devices.
	muxAuthoritative := d.usbmux != nil && muxErr == nil
	if !muxAuthoritative || d.includeXctraceOnly {
		xcConnType := protocol.ConnectionUSB
		if muxAuthoritative {
			// Device was NOT present in usbmuxd, so it is a Wi-Fi/CoreDevice paired device — never fake USB.
			xcConnType = protocol.ConnectionWiFi
		}
		for _, xd := range xcDevs {
			key := strings.ToLower(xd.UDID)
			if _, exists := merged[key]; exists {
				continue
			}
			spec := LookupIOSModel("", xd.Name)
			merged[key] = protocol.DeviceSnapshot{
				Serial:         xd.UDID,
				WorkspaceID:    protocol.DefaultWorkspaceID,
				Platform:       protocol.PlatformIOS,
				ConnectionType: xcConnType,
				Brand:          "Apple",
				Model:          spec.Name,
				OSVersion:      xd.OSVersion,
				AndroidVersion: xd.OSVersion,
				SDKInt:         parseMajorVersion(xd.OSVersion),
				ABI:            "arm64",
				Width:          spec.Width,
				Height:         spec.Height,
				Battery:        100,
				State:          protocol.DeviceStateIdle,
				LastOnlineAt:   time.Now().UnixMilli(),
			}
		}
	}

	// Merge booted Xcode iOS Simulators on macOS (non-intrusive: never overrides physical USB devices).
	if !d.disableSimulators && d.simulatorRunner != nil {
		if sims, simErr := d.simulatorRunner(ctx); simErr == nil {
			for _, sim := range sims {
				key := strings.ToLower(sim.Serial)
				if _, exists := merged[key]; !exists {
					merged[key] = sim
				}
			}
		}
	}

	if len(merged) == 0 && muxErr != nil && xcErr != nil {
		return nil, muxErr
	}

	out := make([]protocol.DeviceSnapshot, 0, len(merged))
	for _, snap := range merged {
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Serial < out[j].Serial
	})
	return out, nil
}

func (d *Discoverer) discoverXctraceThrottled(ctx context.Context) ([]XctraceDevice, error) {
	now := time.Now()
	d.xcMu.Lock()
	if d.xctraceMinInterval > 0 && !d.lastXctraceAt.IsZero() && now.Sub(d.lastXctraceAt) < d.xctraceMinInterval {
		cached := make([]XctraceDevice, len(d.lastXcDevs))
		copy(cached, d.lastXcDevs)
		d.xcMu.Unlock()
		return cached, nil
	}
	d.xcMu.Unlock()

	out, err := d.xctraceRunner(ctx)
	if err != nil {
		return nil, err
	}
	parsed := ParseXctraceDevices(out)

	d.xcMu.Lock()
	d.lastXctraceAt = time.Now()
	d.lastXcDevs = make([]XctraceDevice, len(parsed))
	copy(d.lastXcDevs, parsed)
	d.xcMu.Unlock()

	return parsed, nil
}

func parseMajorVersion(ver string) int {
	ver = strings.TrimSpace(ver)
	if ver == "" {
		return 0
	}
	head := ver
	if dot := strings.IndexByte(ver, '.'); dot > 0 {
		head = ver[:dot]
	}
	n, _ := strconv.Atoi(head)
	return n
}
