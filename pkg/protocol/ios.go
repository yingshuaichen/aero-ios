package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

const (
	DefaultWorkspaceID = "default"

	PlatformIOS = "ios"

	ConnectionUSB  = "usb"
	ConnectionWiFi = "wifi"

	IOSControlEngineAuto       = "auto"
	IOSControlEngineCoreDevice = "coredevice-native"
	IOSControlEngineHIDHybrid  = "hid-hybrid"
	IOSControlEngineATIANative = "atia-native"
	IOSControlEngineWDA        = "wda"
	IOSControlEngineSimulator  = "simulator"
	IOSControlEngineCMIOMirror = "cmio-mirror"

	UIDumpSourceWDA     = "wda"
	UIDumpSourceAXAudit = "ax_audit"
	UIDumpSourceATIA    = "atia_xcuitest"

	AutomationActionTap        = "tap"
	AutomationActionDoubleTap  = "doubleTap"
	AutomationActionLongPress  = "longPress"
	AutomationActionSwipe      = "swipe"
	AutomationActionInputText  = "inputText"
	AutomationActionClearText  = "clearText"
	AutomationActionKeyEvent   = "keyEvent"
	AutomationActionScreenshot = "screenshot"
	AutomationActionLock       = "lock"
	AutomationActionUnlock     = "unlock"
)

// StreamPipe represents one bidirectional binary frame stream for live screen/audio & control.
type StreamPipe interface {
	SessionID() string
	SendBinaryFrame(ctx context.Context, frame []byte) error
	RecvBinaryFrame(ctx context.Context) ([]byte, error)
	Close() error
}

type DeviceState string

const (
	DeviceStateOffline DeviceState = "OFFLINE"
	DeviceStateIdle    DeviceState = "IDLE"
	DeviceStateBusy    DeviceState = "BUSY"
)

type DeviceSupervisorState string

const (
	SupervisorStateProbing      DeviceSupervisorState = "probing"
	SupervisorStateUnauthorized DeviceSupervisorState = "unauthorized"
	SupervisorStateWarmingUp    DeviceSupervisorState = "warming_up"
	SupervisorStateReady        DeviceSupervisorState = "ready"
	SupervisorStateDegraded     DeviceSupervisorState = "degraded"
	SupervisorStateRecovering   DeviceSupervisorState = "recovering"
)

type DeviceSnapshot struct {
	Serial           string                `json:"serial"`
	WorkspaceID      string                `json:"workspaceId,omitempty"`
	Alias            string                `json:"alias,omitempty"`
	Platform         string                `json:"platform"`
	ConnectionType   string                `json:"connectionType,omitempty"`
	WDAURL           string                `json:"wdaUrl,omitempty"`
	IOSControlEngine string                `json:"iosControlEngine,omitempty"`
	Brand            string                `json:"brand"`
	Model            string                `json:"model"`
	AndroidVersion   string                `json:"androidVersion,omitempty"`
	OSVersion        string                `json:"osVersion,omitempty"`
	SDKInt           int                   `json:"sdkInt,omitempty"`
	ABI              string                `json:"abi,omitempty"`
	Width            int                   `json:"width"`
	Height           int                   `json:"height"`
	Battery          int                   `json:"battery"`
	SupervisorState  DeviceSupervisorState `json:"supervisorState,omitempty"`
	SupervisorReason string                `json:"supervisorReason,omitempty"`
	State            DeviceState           `json:"state"`
	LastOnlineAt     int64                 `json:"lastOnlineAt"`
}

func (d DeviceSnapshot) EffectiveOSVersion() string {
	if strings.TrimSpace(d.OSVersion) != "" {
		return strings.TrimSpace(d.OSVersion)
	}
	return strings.TrimSpace(d.AndroidVersion)
}

func (d DeviceSnapshot) EffectiveConnectionType() string {
	switch strings.ToLower(strings.TrimSpace(d.ConnectionType)) {
	case ConnectionWiFi, "network":
		return ConnectionWiFi
	default:
		return ConnectionUSB
	}
}

type QualityPresetName string

const (
	QualityFluent   QualityPresetName = "fluent"
	QualityHD       QualityPresetName = "hd"
	QualityOriginal QualityPresetName = "original"
)

type QualityConfig struct {
	MaxSize uint16 `json:"maxSize"`
	BitRate uint32 `json:"bitRate"`
	MaxFPS  uint16 `json:"maxFps"`
}

func ResolveQualityPreset(preset QualityPresetName) QualityConfig {
	switch preset {
	case QualityFluent:
		return QualityConfig{MaxSize: 544, BitRate: 1_500_000, MaxFPS: 30}
	case QualityOriginal:
		return QualityConfig{MaxSize: 1088, BitRate: 6_000_000, MaxFPS: 60}
	case QualityHD:
		fallthrough
	default:
		return QualityConfig{MaxSize: 720, BitRate: 3_000_000, MaxFPS: 60}
	}
}

type LocatorStrategy string

const (
	LocatorID              LocatorStrategy = "id"
	LocatorAccessibilityID LocatorStrategy = "accessibilityId"
	LocatorText            LocatorStrategy = "text"
	LocatorXPath           LocatorStrategy = "xpath"
)

type UIBounds struct {
	Left   int `json:"left"`
	Top    int `json:"top"`
	Right  int `json:"right"`
	Bottom int `json:"bottom"`
}

type UILocators struct {
	ByID                string `json:"byId,omitempty"`
	ByAccessibilityID   string `json:"byAccessibilityId,omitempty"`
	ByText              string `json:"byText,omitempty"`
	XPath               string `json:"xpath"`
	SemanticFingerprint string `json:"semanticFingerprint"`
}

type UINode struct {
	ID          string     `json:"id"`
	Index       int        `json:"index"`
	ClassName   string     `json:"className"`
	PackageName string     `json:"packageName"`
	ResourceID  string     `json:"resourceId"`
	Text        string     `json:"text"`
	ContentDesc string     `json:"contentDesc"`
	Checkable   bool       `json:"checkable"`
	Checked     bool       `json:"checked"`
	Clickable   bool       `json:"clickable"`
	Enabled     bool       `json:"enabled"`
	Focusable   bool       `json:"focusable"`
	Scrollable  bool       `json:"scrollable"`
	Selected    bool       `json:"selected"`
	Bounds      UIBounds   `json:"bounds"`
	Locators    UILocators `json:"locators"`
	Children    []UINode   `json:"children,omitempty"`
}

type CompactUIElement struct {
	Ref                 string          `json:"ref"`
	Alias               string          `json:"alias,omitempty"`
	NodeID              string          `json:"nodeId,omitempty"`
	Text                string          `json:"text,omitempty"`
	ContentDesc         string          `json:"contentDesc,omitempty"`
	ResourceID          string          `json:"resourceId,omitempty"`
	ClassName           string          `json:"className,omitempty"`
	Clickable           bool            `json:"clickable"`
	Editable            bool            `json:"editable"`
	Scrollable          bool            `json:"scrollable"`
	Bounds              UIBounds        `json:"bounds"`
	CenterX             int             `json:"centerX"`
	CenterY             int             `json:"centerY"`
	RecommendedStrategy LocatorStrategy `json:"recommendedStrategy,omitempty"`
	RecommendedSelector string          `json:"recommendedSelector,omitempty"`
	RecommendedUnique   bool            `json:"recommendedUnique,omitempty"`
}

type UIHierarchyResult struct {
	Serial          string             `json:"serial"`
	WindowTitle     string             `json:"windowTitle,omitempty"`
	Width           int                `json:"width"`
	Height          int                `json:"height"`
	DumpSource      string             `json:"dumpSource"`
	CapturedAt      int64              `json:"capturedAt"`
	SnapshotID      string             `json:"snapshotId,omitempty"`
	CompactElements []CompactUIElement `json:"compactElements,omitempty"`
	Root            UINode             `json:"root"`
}

type AppPackageInfo struct {
	PackageName string `json:"packageName"`
	AppName     string `json:"appName,omitempty"`
	VersionName string `json:"versionName,omitempty"`
	IconBase64  string `json:"iconBase64,omitempty"`
	IsSystem    bool   `json:"isSystem"`
	IsRunning   bool   `json:"isRunning"`
}

type FilePushResult struct {
	RemotePath string `json:"remotePath"`
	SizeBytes  int64  `json:"sizeBytes"`
}

type DeviceFileEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsDir     bool   `json:"isDir"`
	SizeBytes int64  `json:"sizeBytes"`
	ModTime   string `json:"modTime,omitempty"`
}

type WebViewTarget struct {
	ID                   string `json:"id"`
	SocketName           string `json:"socketName"`
	PackageName          string `json:"packageName,omitempty"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	DevToolsFrontendURL  string `json:"devtoolsFrontendUrl,omitempty"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl,omitempty"`
	Inspectable          bool   `json:"inspectable"`
}

type WebViewEvalResult struct {
	Result  string `json:"result"`
	Type    string `json:"type,omitempty"`
	IsError bool   `json:"isError"`
}

// MaxCDPPreEnableDomains bounds how many CDP domains can be pre-enabled before a single command.
const MaxCDPPreEnableDomains = 6

var (
	cdpMethodPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}\.[A-Za-z][A-Za-z0-9_]{0,63}$`)
	cdpDomainPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
)

// ValidateCDPMethod validates that method has canonical "<Domain>.<Command>" syntax with no control chars.
func ValidateCDPMethod(method string) error {
	m := strings.TrimSpace(method)
	if !cdpMethodPattern.MatchString(m) {
		return fmt.Errorf("invalid CDP method %q (expected Domain.command format)", method)
	}
	return nil
}

// ValidateCDPDomain validates a single CDP domain name (e.g. "DOM", "CSS", "Page", "Runtime").
func ValidateCDPDomain(domain string) error {
	d := strings.TrimSpace(domain)
	if !cdpDomainPattern.MatchString(d) {
		return fmt.Errorf("invalid CDP domain %q", domain)
	}
	return nil
}

// WebViewCDPCommandResult returns the raw JSON-RPC result or error from a WebView CDP command.
type WebViewCDPCommandResult struct {
	Method       string          `json:"method"`
	Result       json.RawMessage `json:"result,omitempty"`
	IsError      bool            `json:"isError"`
	ErrorCode    int             `json:"errorCode,omitempty"`
	ErrorMessage string          `json:"errorMessage,omitempty"`
}

type AutomationActionPayload struct {
	Serial     string `json:"serial"`
	Action     string `json:"action"`
	X          int    `json:"x,omitempty"`
	Y          int    `json:"y,omitempty"`
	EndX       int    `json:"endX,omitempty"`
	EndY       int    `json:"endY,omitempty"`
	DurationMs int    `json:"durationMs,omitempty"`
	KeyCode    int    `json:"keyCode,omitempty"`
	Text       string `json:"text,omitempty"`
}

type AutomationActionResult struct {
	ScreenshotBase64 string `json:"screenshotBase64,omitempty"`
	Message          string `json:"message,omitempty"`
}

type IOSWDAStatus struct {
	Serial         string            `json:"serial"`
	WDAURL         string            `json:"wdaUrl"`
	MJPEGPort      int               `json:"mjpegPort"`
	Reachable      bool              `json:"reachable"`
	SessionID      string            `json:"sessionId,omitempty"`
	OSVersion      string            `json:"osVersion,omitempty"`
	Message        string            `json:"message,omitempty"`
	HostOS         string            `json:"hostOs,omitempty"`
	XcodeAvailable bool              `json:"xcodeAvailable"`
	WDAProjectPath string            `json:"wdaProjectPath,omitempty"`
	ManagedRunning bool              `json:"managedRunning"`
	RecommendedCmd string            `json:"recommendedCmd,omitempty"`
	RecentLogs     []string          `json:"recentLogs,omitempty"`
	ControlStatus  *IOSControlStatus `json:"controlStatus,omitempty"`
}

type IOSWDALaunchPayload struct {
	Serial      string `json:"serial"`
	ProjectPath string `json:"projectPath,omitempty"`
	MJPEGPort   int    `json:"mjpegPort,omitempty"`
}

type IOSWDALaunchResult struct {
	Started        bool              `json:"started"`
	AlreadyRunning bool              `json:"alreadyRunning"`
	Reachable      bool              `json:"reachable"`
	WDAProjectPath string            `json:"wdaProjectPath,omitempty"`
	Message        string            `json:"message,omitempty"`
	RecommendedCmd string            `json:"recommendedCmd,omitempty"`
	RecentLogs     []string          `json:"recentLogs,omitempty"`
	ControlStatus  *IOSControlStatus `json:"controlStatus,omitempty"`
}

type IOSDDIStatus struct {
	Serial         string `json:"serial"`
	ProductVersion string `json:"productVersion"`
	Ready          bool   `json:"ready"`
	Source         string `json:"source,omitempty"`
	Path           string `json:"path,omitempty"`
	CoreDevice     bool   `json:"coreDevice,omitempty"`
	Message        string `json:"message,omitempty"`
}

type IOSControlConfigPayload struct {
	Serial          string `json:"serial"`
	PreferredEngine string `json:"preferredEngine,omitempty"`
	HIDEndpoint     string `json:"hidEndpoint,omitempty"`
	ClearHID        bool   `json:"clearHid,omitempty"`
	ProbeOnly       bool   `json:"probeOnly,omitempty"`
}

type IOSControlStatus struct {
	Serial             string `json:"serial"`
	OSVersion          string `json:"osVersion,omitempty"`
	ActiveEngine       string `json:"activeEngine"`
	PreferredEngine    string `json:"preferredEngine"`
	ScreenEngine       string `json:"screenEngine"`
	TouchEngine        string `json:"touchEngine"`
	UITreeEngine       string `json:"uiTreeEngine"`
	ZeroWDAReady       bool   `json:"zeroWdaReady"`
	RSDTunnelActive    bool   `json:"rsdTunnelActive"`
	AXAuditReady       bool   `json:"axAuditReady"`
	CoreDeviceHIDReady bool   `json:"coreDeviceHidReady"`
	ATIAReady          bool   `json:"atiaReady"`
	HIDBridgeEndpoint  string `json:"hidBridgeEndpoint,omitempty"`
	HIDBridgeReady     bool   `json:"hidBridgeReady"`
	WDAReachable       bool   `json:"wdaReachable"`
	Message            string `json:"message,omitempty"`
	Remediation        string `json:"remediation,omitempty"`
}

var (
	safeSerialDevicePathPattern = regexp.MustCompile(`^(/dev/(tty|cu)\.[A-Za-z0-9._-]+|/dev/tty(USB|ACM)[0-9]+|COM[1-9][0-9]*)$`)
	linkLocalIPv4Prefix         = netip.MustParsePrefix("169.254.0.0/16")
	linkLocalIPv6Prefix         = netip.MustParsePrefix("fe80::/10")
)

func IsBlockedSSRFAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	clean := addr.WithZone("").Unmap()
	if clean.IsUnspecified() || clean.IsLinkLocalUnicast() || clean.IsLinkLocalMulticast() {
		return true
	}
	if linkLocalIPv4Prefix.Contains(clean) || linkLocalIPv6Prefix.Contains(addr.WithZone("")) {
		return true
	}
	return false
}

func ValidateCustomEndpointURL(rawURL string) (isLoopback bool, err error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false, errors.New("url must not be empty")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return false, errors.New("url must be a valid http:// or https:// URL")
	}
	if parsed.User != nil {
		return false, errors.New("url must not contain userinfo credentials")
	}
	host := strings.TrimSpace(parsed.Hostname())
	if host == "" {
		return false, errors.New("url must specify a valid host")
	}
	lowerHost := strings.ToLower(strings.TrimSuffix(host, "."))
	switch lowerHost {
	case "metadata.google.internal", "metadata.goog", "metadata", "instance-data":
		return false, fmt.Errorf("url host %q is blocked by SSRF policy", host)
	}
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		if IsBlockedSSRFAddr(addr) {
			return false, fmt.Errorf("url address %q is blocked by SSRF policy (link-local / metadata IP)", host)
		}
		return addr.WithZone("").Unmap().IsLoopback(), nil
	}
	if lowerHost == "localhost" {
		return true, nil
	}
	return false, nil
}

func ValidateIOSControlEngine(engine string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(engine))
	if norm == "" {
		return IOSControlEngineAuto, nil
	}
	switch norm {
	case IOSControlEngineAuto,
		IOSControlEngineCoreDevice,
		IOSControlEngineHIDHybrid,
		IOSControlEngineATIANative,
		IOSControlEngineWDA,
		IOSControlEngineSimulator:
		return norm, nil
	default:
		return "", fmt.Errorf("ios control: unsupported preferredEngine %q", engine)
	}
}

func ValidateIOSHIDEndpoint(raw string) (string, error) {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return "", errors.New("ios hid: endpoint must not contain control characters")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "serial://") {
		devPath := strings.TrimSpace(trimmed[len("serial://"):])
		if strings.Contains(devPath, "..") || !safeSerialDevicePathPattern.MatchString(devPath) {
			return "", fmt.Errorf("ios hid: invalid serial device path %q", devPath)
		}
		return "serial://" + devPath, nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return "", fmt.Errorf("ios hid: invalid endpoint %q (expected tcp://, ws://, wss://, or serial://)", raw)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "tcp", "ws", "wss":
		mappedScheme := "http"
		if strings.EqualFold(parsed.Scheme, "wss") {
			mappedScheme = "https"
		}
		synthetic := *parsed
		synthetic.Scheme = mappedScheme
		if _, vErr := ValidateCustomEndpointURL(synthetic.String()); vErr != nil {
			return "", fmt.Errorf("ios hid: %w", vErr)
		}
		if strings.EqualFold(parsed.Scheme, "tcp") && parsed.Port() == "" {
			return "", fmt.Errorf("ios hid: tcp endpoint %q must include an explicit port", raw)
		}
		return trimmed, nil
	default:
		return "", fmt.Errorf("ios hid: unsupported endpoint scheme %q (expected tcp, ws, wss, or serial)", parsed.Scheme)
	}
}
