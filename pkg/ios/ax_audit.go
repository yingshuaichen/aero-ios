package ios

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

const (
	axAuditDefaultMaxNodes     = 250
	axAuditDefaultDumpTimeout  = 6 * time.Second
	axAuditDefaultStepWait     = 350 * time.Millisecond
	axAuditDirectionPrevious   = int64(3)
	axAuditDirectionNext       = int64(4)
	axAuditDirectionFirst      = int64(5)
	axAuditDirectionLast       = int64(6)
	axAuditActionActivate      = "AXAction-2010"
)

var cgRectPattern = regexp.MustCompile(`\{\{\s*(-?\d+(?:\.\d+)?)\s*,\s*(-?\d+(?:\.\d+)?)\s*\}\s*,\s*\{\s*(-?\d+(?:\.\d+)?)\s*,\s*(-?\d+(?:\.\d+)?)\s*\}\}`)

// AXAuditElement represents one normalized accessibility node emitted by Apple's axAuditDaemon.
type AXAuditElement struct {
	Label       string
	Identifier  string
	Value       string
	Hint        string
	ClassName   string
	BundleID    string
	X           float64
	Y           float64
	Width       float64
	Height      float64
	Enabled     bool
	Selected    bool
	Clickable   bool
	RawElement  []byte
	Fingerprint string
}

// AXAuditClient communicates with Apple's on-device `com.apple.accessibility.axAuditDaemon.remoteserver`
// over either Lockdown DTX (iOS <= 16) or CoreDevice RSD DTX (iOS 17–27+) with zero WDA/XCTest signing.
type AXAuditClient struct {
	serial    string
	transport string // "rsd" | "lockdown" | "direct"
	dtx       atomic.Pointer[dtxConn]

	focusMu   sync.Mutex
	focusCh   chan AXAuditElement
	maxNodes  int
	stepWait  time.Duration
	closeOnce sync.Once
}

// NewAXAuditClientFromConn wraps an established DTX transport connection to axAuditDaemon.
func NewAXAuditClientFromConn(ctx context.Context, conn net.Conn, serial, transport string) (*AXAuditClient, error) {
	if conn == nil {
		return nil, errors.New("ax_audit: conn must not be nil")
	}
	c := &AXAuditClient{
		serial:    strings.TrimSpace(serial),
		transport: transport,
		focusCh:   make(chan AXAuditElement, 64),
		maxNodes:  axAuditDefaultMaxNodes,
		stepWait:  axAuditDefaultStepWait,
	}
	d := newDTXConn(ctx, conn, c.handleDaemonCallback)
	c.dtx.Store(d)
	if err := d.NotifyCapabilities(ctx); err != nil {
		_ = d.Close()
		return nil, fmt.Errorf("ax_audit: notify DTX capabilities: %w", err)
	}
	return c, nil
}

// DialAXAudit connects to axAuditDaemon on `serial`, preferring iOS 17–27+ RSD tunnel and
// automatically falling back to classic iOS <= 16 Lockdown usbmuxd DTX.
func DialAXAudit(ctx context.Context, serial string, usbmux *USBMuxClient, rsdRegistry *RSDTunnelRegistry) (*AXAuditClient, error) {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return nil, errors.New("ax_audit: serial must not be empty")
	}

	var rsdErr error
	if rsdRegistry != nil {
		ep, ok := rsdRegistry.Get(serial)
		if !ok {
			discCtx, discCancel := context.WithTimeout(ctx, 700*time.Millisecond)
			_ = DiscoverLocalCoreDeviceTunnels(discCtx, nil, DefaultRSDPort, rsdRegistry)
			discCancel()
			ep, ok = rsdRegistry.Get(serial)
		}
		if ok {
			rsdClient := NewRSDClient(ep)
			hsCtx, hsCancel := context.WithTimeout(ctx, 3*time.Second)
			info, hErr := rsdClient.Handshake(hsCtx)
			hsCancel()
			if hErr == nil {
				if svcName, hasSvc := info.HasAnyService(RSDServiceAXAudit, RSDServiceAXAuditLegacy); hasSvc {
					conn, dErr := rsdClient.DialService(ctx, info, svcName)
					if dErr == nil {
						client, cErr := NewAXAuditClientFromConn(ctx, conn, serial, "rsd")
						if cErr == nil {
							return client, nil
						}
						rsdErr = cErr
					} else {
						rsdErr = dErr
					}
				} else {
					rsdErr = fmt.Errorf("ax_audit: RSD tunnel active on %s but axAuditDaemon not advertised", ep.Address)
				}
			} else {
				rsdErr = hErr
			}
		}
	}

	if usbmux != nil {
		conn, err := usbmux.DialService(ctx, serial, RSDServiceAXAuditLegacy)
		if err == nil {
			client, cErr := NewAXAuditClientFromConn(ctx, conn, serial, "lockdown")
			if cErr == nil {
				return client, nil
			}
			return nil, cErr
		}
		if rsdErr != nil {
			return nil, fmt.Errorf("ax_audit: RSD failed (%v) and lockdown failed (%w)", rsdErr, err)
		}
		return nil, fmt.Errorf("ax_audit: lockdown dial %s: %w", RSDServiceAXAuditLegacy, err)
	}

	if rsdErr != nil {
		return nil, rsdErr
	}
	return nil, errors.New("ax_audit: neither RSD tunnel nor usbmuxd transport is available")
}

// Name returns the UITreeProvider identifier for axAuditDaemon.
func (c *AXAuditClient) Name() string {
	return "ax-audit-daemon"
}

// Transport returns "rsd", "lockdown", or "direct".
func (c *AXAuditClient) Transport() string {
	if c == nil {
		return ""
	}
	return c.transport
}

// Close closes the underlying DTX connection.
func (c *AXAuditClient) Close() error {
	var err error
	c.closeOnce.Do(func() {
		if d := c.dtx.Load(); d != nil {
			err = d.Close()
		}
	})
	return err
}

func (c *AXAuditClient) handleDaemonCallback(msg dtxIncomingMsg) {
	if strings.Contains(msg.Selector, "hostInspectorCurrentElementChanged") {
		var raw any
		if len(msg.AuxArgs) > 0 {
			raw = msg.AuxArgs[0]
		} else if msg.Object != nil {
			raw = msg.Object
		}
		if elem, ok := parseAXAuditFocusObject(raw); ok {
			select {
			case c.focusCh <- elem:
			default:
			}
		}
	}
	if msg.ExpectsReply {
		if d := c.dtx.Load(); d != nil {
			_ = d.SendReply(msg, nil)
		}
	}
}

func axPassthrough(v any) map[string]any {
	return map[string]any{
		"ObjectType": "passthrough",
		"Value":      v,
	}
}

// DumpUIHierarchy traverses the active iOS screen via axAuditDaemon focus navigation,
// with strict cycle detection, bounded node caps, and guaranteed teardown cleanup.
func (c *AXAuditClient) DumpUIHierarchy(ctx context.Context, fallbackWidth, fallbackHeight int) (protocol.UIHierarchyResult, error) {
	if c == nil {
		return protocol.UIHierarchyResult{}, errors.New("ax_audit: client not initialized")
	}
	d := c.dtx.Load()
	if d == nil {
		return protocol.UIHierarchyResult{}, errors.New("ax_audit: client not initialized")
	}

	dumpCtx, cancel := context.WithTimeout(ctx, axAuditDefaultDumpTimeout)
	defer cancel()

	// Drain any stale focus callbacks from prior invocations.
	for {
		select {
		case <-c.focusCh:
		default:
			goto drained
		}
	}
drained:

	// Enable inspector event streaming and guarantee cleanup on return so the device never keeps an AX highlight box.
	if _, err := d.Invoke(dumpCtx, 0, "deviceInspectorSetMonitoredEventType:", false, dtxObjArg(int64(1))); err != nil {
		return protocol.UIHierarchyResult{}, fmt.Errorf("ax_audit: enable inspector: %w", err)
	}
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
		defer cleanCancel()
		_, _ = d.Invoke(cleanCtx, 0, "deviceInspectorSetMonitoredEventType:", false, dtxObjArg(int64(0)))
	}()

	moveOpts := func(direction int64) map[string]any {
		return axPassthrough(map[string]any{
			"allowNonAX":        axPassthrough(int64(0)),
			"direction":         axPassthrough(direction),
			"includeContainers": axPassthrough(int64(1)),
		})
	}

	maxNodes := c.maxNodes
	if maxNodes <= 0 {
		maxNodes = axAuditDefaultMaxNodes
	}
	stepWait := c.stepWait
	if stepWait <= 0 {
		stepWait = axAuditDefaultStepWait
	}

	var (
		collected    []AXAuditElement
		seen         = make(map[string]struct{})
		firstFP      string
		dupStreak    int
	)

	for step := 0; step < maxNodes; step++ {
		dir := axAuditDirectionNext
		if step == 0 {
			dir = axAuditDirectionFirst
		}
		if _, err := d.Invoke(dumpCtx, 0, "deviceInspectorMoveWithOptions:", false, dtxObjArg(moveOpts(dir))); err != nil {
			if len(collected) > 0 {
				break
			}
			return protocol.UIHierarchyResult{}, fmt.Errorf("ax_audit: move focus step %d: %w", step, err)
		}

		timer := time.NewTimer(stepWait)
		var (
			elem AXAuditElement
			got  bool
		)
		select {
		case elem = <-c.focusCh:
			got = true
		case <-timer.C:
		case <-dumpCtx.Done():
		case <-d.Done():
		}
		timer.Stop()

		if !got {
			break
		}

		if step == 0 {
			firstFP = elem.Fingerprint
		} else if elem.Fingerprint != "" && elem.Fingerprint == firstFP {
			// Completed a full traversal cycle back to the first element.
			break
		}

		if elem.Fingerprint != "" {
			if _, exists := seen[elem.Fingerprint]; exists {
				dupStreak++
				if dupStreak >= 2 {
					break
				}
				continue
			}
			seen[elem.Fingerprint] = struct{}{}
			dupStreak = 0
		}
		collected = append(collected, elem)
	}

	if len(collected) == 0 {
		return protocol.UIHierarchyResult{}, errors.New("ax_audit: no accessibility elements returned by device")
	}

	return BuildUIHierarchyFromAXAudit(c.serial, collected, fallbackWidth, fallbackHeight), nil
}

// CaptureScreenshot requests a zero-WDA PNG/JPEG frame from axAuditDaemon (`deviceCaptureScreenshot`).
func (c *AXAuditClient) CaptureScreenshot(ctx context.Context) ([]byte, string, error) {
	if c == nil {
		return nil, "", errors.New("ax_audit: client not initialized")
	}
	d := c.dtx.Load()
	if d == nil {
		return nil, "", errors.New("ax_audit: client not initialized")
	}
	msg, err := d.Invoke(ctx, 0, "deviceCaptureScreenshot", true)
	if err != nil {
		return nil, "", fmt.Errorf("ax_audit: deviceCaptureScreenshot: %w", err)
	}
	raw, mime := extractImageBytesAndMIME(msg.Object)
	if len(raw) == 0 && len(msg.AuxArgs) > 0 {
		raw, mime = extractImageBytesAndMIME(msg.AuxArgs[0])
	}
	if len(raw) == 0 {
		return nil, "", errors.New("ax_audit: deviceCaptureScreenshot returned no image payload")
	}
	return raw, mime, nil
}

// PerformElementAction invokes an accessibility action (e.g., AXAction-2010 to activate/tap) on an element.
func (c *AXAuditClient) PerformElementAction(ctx context.Context, rawElement []byte, actionName string) error {
	if c == nil {
		return errors.New("ax_audit: client not initialized")
	}
	d := c.dtx.Load()
	if d == nil {
		return errors.New("ax_audit: client not initialized")
	}
	if len(rawElement) == 0 {
		return errors.New("ax_audit: rawElement must not be empty")
	}
	if strings.TrimSpace(actionName) == "" {
		actionName = axAuditActionActivate
	}
	elemObj := map[string]any{
		"ObjectType": "AXAuditElement_v1",
		"Value": axPassthrough(map[string]any{
			"PlatformElementValue_v1": axPassthrough(rawElement),
		}),
	}
	_, err := d.Invoke(ctx, 0, "deviceElement:performAction:withValue:", true,
		dtxObjArg(elemObj),
		dtxObjArg(actionName),
		dtxObjArg(nil),
	)
	if err != nil {
		return fmt.Errorf("ax_audit: performAction %s: %w", actionName, err)
	}
	return nil
}

// BuildUIHierarchyFromAXAudit normalizes collected axAuditDaemon nodes into AeroTest's
// unified protocol.UIHierarchyResult with physical pixel bounds and multi-strategy locators.
func BuildUIHierarchyFromAXAudit(serial string, elements []AXAuditElement, fallbackWidth, fallbackHeight int) protocol.UIHierarchyResult {
	maxPtW := 0.0
	maxPtH := 0.0
	bundleID := ""
	for _, el := range elements {
		if r := el.X + el.Width; r > maxPtW {
			maxPtW = r
		}
		if b := el.Y + el.Height; b > maxPtH {
			maxPtH = b
		}
		if bundleID == "" && strings.TrimSpace(el.BundleID) != "" {
			bundleID = strings.TrimSpace(el.BundleID)
		}
	}

	width := fallbackWidth
	height := fallbackHeight
	if width <= 0 {
		if maxPtW > 0 {
			width = int(math.Round(maxPtW))
		} else {
			width = 750
		}
	}
	if height <= 0 {
		if maxPtH > 0 {
			height = int(math.Round(maxPtH))
		} else {
			height = 1334
		}
	}

	scale := 1.0
	if maxPtW > 0 && fallbackWidth > 0 {
		ratio := float64(fallbackWidth) / maxPtW
		if ratio >= 1.75 && ratio <= 4.0 {
			scale = math.Round(ratio)
		}
	}

	// Deterministic top-to-bottom, left-to-right ordering for consistent #E1/#E2 refs.
	sorted := append([]AXAuditElement(nil), elements...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if math.Abs(sorted[i].Y-sorted[j].Y) > 6 {
			return sorted[i].Y < sorted[j].Y
		}
		return sorted[i].X < sorted[j].X
	})

	children := make([]protocol.UINode, 0, len(sorted))
	for i, el := range sorted {
		left := int(math.Round(el.X * scale))
		top := int(math.Round(el.Y * scale))
		right := int(math.Round((el.X + el.Width) * scale))
		bottom := int(math.Round((el.Y + el.Height) * scale))
		if right < left {
			right = left
		}
		if bottom < top {
			bottom = top
		}
		cls := normalizeAXAuditClassName(el.ClassName, el.Clickable)
		text := strings.TrimSpace(el.Label)
		if text == "" {
			text = strings.TrimSpace(el.Value)
		}
		desc := strings.TrimSpace(el.Hint)
		if desc == "" && text != "" && strings.TrimSpace(el.Label) != "" && strings.TrimSpace(el.Value) != "" && el.Label != el.Value {
			desc = strings.TrimSpace(el.Value)
		}
		nodePkg := strings.TrimSpace(el.BundleID)
		if nodePkg == "" {
			nodePkg = bundleID
		}
		children = append(children, protocol.UINode{
			ID:          fmt.Sprintf("0.%d", i),
			Index:       i,
			ClassName:   cls,
			PackageName: nodePkg,
			ResourceID:  strings.TrimSpace(el.Identifier),
			Text:        text,
			ContentDesc: desc,
			Clickable:   el.Clickable || cls == "XCUIElementTypeButton" || cls == "XCUIElementTypeLink" || cls == "XCUIElementTypeTextField" || cls == "XCUIElementTypeCell",
			Enabled:     el.Enabled,
			Focusable:   el.Enabled,
			Selected:    el.Selected,
			Bounds: protocol.UIBounds{
				Left:   left,
				Top:    top,
				Right:  right,
				Bottom: bottom,
			},
		})
	}

	root := protocol.UINode{
		ID:          "0",
		Index:       0,
		ClassName:   "XCUIElementTypeApplication",
		PackageName: bundleID,
		Enabled:     true,
		Bounds: protocol.UIBounds{
			Left:   0,
			Top:    0,
			Right:  width,
			Bottom: height,
		},
		Children: children,
	}
	PopulateNodeLocators(&root)

	return protocol.UIHierarchyResult{
		Serial:      serial,
		WindowTitle: bundleID,
		Width:       width,
		Height:      height,
		DumpSource:  protocol.UIDumpSourceAXAudit,
		CapturedAt:  time.Now().UnixMilli(),
		Root:        root,
	}
}

func parseAXAuditFocusObject(raw any) (AXAuditElement, bool) {
	m := unwrapAXValueMap(raw)
	if len(m) == 0 {
		return AXAuditElement{}, false
	}

	var el AXAuditElement
	el.Enabled = true
	el.Label = firstAXString(m,
		"CaptionText_v1", "CaptionText", "Label", "label",
		"SpokenDescription_v1", "SpokenDescription", "Title",
	)
	el.Identifier = firstAXString(m,
		"ElementIdentifier_v1", "Identifier", "identifier", "AccessibilityIdentifier", "name",
	)
	el.Value = firstAXString(m, "ElementValue_v1", "Value_v1", "value")
	el.Hint = firstAXString(m, "Hint_v1", "Hint", "ElementDescription_v1", "ElementDescription")
	el.ClassName = firstAXString(m, "ElementType_v1", "ElementType", "ClassName", "type", "Role")
	el.BundleID = firstAXString(m, "BundleID", "bundleId", "ApplicationBundleID")

	if rawB, ok := m["Enabled"]; ok {
		if b, ok := rawB.(bool); ok {
			el.Enabled = b
		}
	}
	if rawS, ok := m["Selected"]; ok {
		if b, ok := rawS.(bool); ok {
			el.Selected = b
		}
	}
	if rawC, ok := m["Clickable"]; ok {
		if b, ok := rawC.(bool); ok {
			el.Clickable = b
		}
	}

	// Extract CGRect frame from string "{{x, y}, {w, h}}" or nested rect dict.
	for _, fk := range []string{"ElementFrame_v1", "ElementFrame", "Frame_v1", "Frame", "Rect", "rect", "bounds"} {
		if fv, ok := m[fk]; ok {
			if x, y, w, h, okRect := parseAXRect(fv); okRect {
				el.X, el.Y, el.Width, el.Height = x, y, w, h
				break
			}
		}
	}

	// Extract raw PlatformElementValue_v1 token bytes when present.
	if elemRef, ok := m["Element_v1"]; ok {
		el.RawElement = extractAXPlatformBytes(elemRef)
	} else if elemRef, ok := m["Element"]; ok {
		el.RawElement = extractAXPlatformBytes(elemRef)
	}

	if el.Label == "" && el.Identifier == "" && el.Value == "" && el.Width <= 0 && el.Height <= 0 && len(el.RawElement) == 0 {
		return AXAuditElement{}, false
	}

	// Compute stable fingerprint for cycle detection.
	h := sha1.New()
	if len(el.RawElement) > 0 {
		h.Write(el.RawElement)
	} else {
		_, _ = fmt.Fprintf(h, "%s|%s|%s|%.1f,%.1f,%.1f,%.1f", el.ClassName, el.Identifier, el.Label, el.X, el.Y, el.Width, el.Height)
	}
	el.Fingerprint = hex.EncodeToString(h.Sum(nil))
	return el, true
}

func unwrapAXValueMap(v any) map[string]any {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	if inner, hasVal := m["Value"]; hasVal {
		if innerMap, ok := inner.(map[string]any); ok {
			if inner2, hasVal2 := innerMap["Value"]; hasVal2 {
				if inner2Map, ok := inner2.(map[string]any); ok {
					return inner2Map
				}
			}
			return innerMap
		}
	}
	return m
}

func firstAXString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		val, ok := m[k]
		if !ok || val == nil {
			continue
		}
		if innerMap, ok := val.(map[string]any); ok {
			if v2, has := innerMap["Value"]; has {
				val = v2
			}
		}
		if s, ok := val.(string); ok {
			if t := strings.TrimSpace(s); t != "" {
				return t
			}
		}
	}
	return ""
}

func extractAXPlatformBytes(v any) []byte {
	if b, ok := v.([]byte); ok && len(b) > 0 {
		return b
	}
	m := unwrapAXValueMap(v)
	if m == nil {
		return nil
	}
	for _, k := range []string{"PlatformElementValue_v1", "PlatformElementValue", "Value", "NS.data"} {
		if raw, ok := m[k]; ok {
			if b, ok := raw.([]byte); ok && len(b) > 0 {
				return b
			}
			if sub, ok := raw.(map[string]any); ok {
				if b := extractAXPlatformBytes(sub); len(b) > 0 {
					return b
				}
			}
		}
	}
	return nil
}

func parseAXRect(v any) (x, y, w, h float64, ok bool) {
	if innerMap, isMap := v.(map[string]any); isMap {
		if val, has := innerMap["Value"]; has {
			return parseAXRect(val)
		}
		if xv, hasX := asFloat64OK(innerMap["x"]); hasX {
			yv, _ := asFloat64OK(innerMap["y"])
			wv, _ := asFloat64OK(innerMap["width"])
			hv, _ := asFloat64OK(innerMap["height"])
			return xv, yv, wv, hv, true
		}
		if orig, hasOrig := innerMap["origin"].(map[string]any); hasOrig {
			sz, _ := innerMap["size"].(map[string]any)
			xv, _ := asFloat64OK(orig["x"])
			yv, _ := asFloat64OK(orig["y"])
			wv, _ := asFloat64OK(sz["width"])
			hv, _ := asFloat64OK(sz["height"])
			return xv, yv, wv, hv, true
		}
	}
	if s, isStr := v.(string); isStr {
		matches := cgRectPattern.FindStringSubmatch(s)
		if len(matches) == 5 {
			x, _ = strconv.ParseFloat(matches[1], 64)
			y, _ = strconv.ParseFloat(matches[2], 64)
			w, _ = strconv.ParseFloat(matches[3], 64)
			h, _ = strconv.ParseFloat(matches[4], 64)
			return x, y, w, h, true
		}
	}
	return 0, 0, 0, 0, false
}

func asFloat64OK(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func normalizeAXAuditClassName(raw string, clickable bool) string {
	t := strings.TrimSpace(raw)
	if strings.HasPrefix(t, "XCUIElementType") {
		return t
	}
	low := strings.ToLower(t)
	switch {
	case strings.Contains(low, "button"):
		return "XCUIElementTypeButton"
	case strings.Contains(low, "textfield") || strings.Contains(low, "input"):
		return "XCUIElementTypeTextField"
	case strings.Contains(low, "search"):
		return "XCUIElementTypeSearchField"
	case strings.Contains(low, "switch") || strings.Contains(low, "toggle"):
		return "XCUIElementTypeSwitch"
	case strings.Contains(low, "link"):
		return "XCUIElementTypeLink"
	case strings.Contains(low, "image") || strings.Contains(low, "icon"):
		return "XCUIElementTypeImage"
	case strings.Contains(low, "cell"):
		return "XCUIElementTypeCell"
	case strings.Contains(low, "statictext") || strings.Contains(low, "text") || strings.Contains(low, "label"):
		return "XCUIElementTypeStaticText"
	case clickable:
		return "XCUIElementTypeButton"
	default:
		return "XCUIElementTypeOther"
	}
}

func extractImageBytesAndMIME(v any) ([]byte, string) {
	switch val := v.(type) {
	case []byte:
		if len(val) > 8 {
			return val, detectImageMIME(val)
		}
	case map[string]any:
		for _, k := range []string{"imageData", "ImageData", "pngData", "PNGData", "ScreenshotData", "ScreenShotData", "data", "frame", "NS.data", "Value"} {
			if sub, ok := val[k]; ok {
				if raw, mime := extractImageBytesAndMIME(sub); len(raw) > 8 {
					return raw, mime
				}
			}
		}
		for _, sub := range val {
			if b, ok := sub.([]byte); ok && len(b) > 8 && isRecognizedImageMagic(b) {
				return b, detectImageMIME(b)
			}
		}
	}
	return nil, ""
}

func isRecognizedImageMagic(raw []byte) bool {
	if len(raw) < 4 {
		return false
	}
	return bytes.HasPrefix(raw, []byte{0x89, 0x50, 0x4e, 0x47}) || // PNG
		bytes.HasPrefix(raw, []byte{0xff, 0xd8, 0xff}) || // JPEG
		bytes.HasPrefix(raw, []byte("MM\x00\x2a")) || // TIFF BE
		bytes.HasPrefix(raw, []byte("II\x2a\x00")) // TIFF LE
}

func detectImageMIME(raw []byte) string {
	switch {
	case bytes.HasPrefix(raw, []byte{0x89, 0x50, 0x4e, 0x47}):
		return "image/png"
	case bytes.HasPrefix(raw, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(raw, []byte("MM\x00\x2a")), bytes.HasPrefix(raw, []byte("II\x2a\x00")):
		return "image/tiff"
	default:
		return "application/octet-stream"
	}
}
