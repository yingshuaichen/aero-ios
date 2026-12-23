package ios

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

const (
	DefaultWDAPort              = 8100
	DefaultWDAMJPEGPort         = 9100
	defaultWDARequestTimeout    = 8 * time.Second
	defaultWDAScreenshotTimeout = 5 * time.Second
	maxMJPEGFrameBytes          = 16 << 20 // 16 MiB
	touchTapMaxDispPx           = 12.0
	touchLongPressMinDur        = 500 * time.Millisecond
	touchSampleMinInterval      = 24 * time.Millisecond
	touchSampleMinDispPx        = 16.0
	touchMaxSamplesPerFinger    = 16
	curveDeviationMinPt         = 10.0
	scrollCoalesceWindow        = 55 * time.Millisecond
	staticFrameKeepalivePeriod  = 1500 * time.Millisecond
)

// WDAEndpoint describes user-configured or auto-discovered WDA HTTP & MJPEG endpoints for an iOS device.
type WDAEndpoint struct {
	WDAURL    string
	MJPEGPort int
	MJPEGURL  string
}

// EndpointRegistry stores per-UDID WDA endpoint overrides thread-safely.
type EndpointRegistry struct {
	mu        sync.RWMutex
	endpoints map[string]WDAEndpoint
}

// NewEndpointRegistry creates an empty WDA EndpointRegistry.
func NewEndpointRegistry() *EndpointRegistry {
	return &EndpointRegistry{
		endpoints: make(map[string]WDAEndpoint),
	}
}

// Set stores or updates the configured WDA endpoint for serial.
func (r *EndpointRegistry) Set(serial string, ep WDAEndpoint) WDAEndpoint {
	key := strings.ToLower(strings.TrimSpace(serial))
	ep.WDAURL = strings.TrimRight(strings.TrimSpace(ep.WDAURL), "/")
	if ep.MJPEGPort <= 0 {
		ep.MJPEGPort = DefaultWDAMJPEGPort
	}
	r.mu.Lock()
	r.endpoints[key] = ep
	r.mu.Unlock()
	return ep
}

// Delete removes any user-configured WDA endpoint override for serial, reverting back to automatic usbmuxd mode.
func (r *EndpointRegistry) Delete(serial string) {
	if r == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(serial))
	r.mu.Lock()
	delete(r.endpoints, key)
	r.mu.Unlock()
}

// Get retrieves any user-configured WDA endpoint for serial.
func (r *EndpointRegistry) Get(serial string) (WDAEndpoint, bool) {
	if r == nil {
		return WDAEndpoint{}, false
	}
	r.mu.RLock()
	ep, ok := r.endpoints[strings.ToLower(strings.TrimSpace(serial))]
	r.mu.RUnlock()
	return ep, ok
}

// ValidateWDAURL validates a custom WDA HTTP(S) endpoint URL and rejects link-local / cloud metadata SSRF targets.
func ValidateWDAURL(rawURL string) error {
	_, err := protocol.ValidateCustomEndpointURL(rawURL)
	if err != nil {
		return fmt.Errorf("wda: invalid wdaUrl: %w", err)
	}
	return nil
}

func newSSRFSafeTransport() *http.Transport {
	var dialer net.Dialer
	return &http.Transport{
		MaxIdleConnsPerHost: 4,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
				if protocol.IsBlockedSSRFAddr(ip) {
					return nil, fmt.Errorf("ssrf guard: dial to link-local / metadata IP %s is blocked", host)
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			if len(addrs) == 0 {
				return nil, fmt.Errorf("no IP addresses resolved for %s", host)
			}
			for _, ip := range addrs {
				if protocol.IsBlockedSSRFAddr(ip) {
					return nil, fmt.Errorf("ssrf guard: host %s resolved to blocked link-local / metadata IP %s", host, ip.String())
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(addrs[0].String(), port))
		},
	}
}

func ssrfSafeCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("stopped after 5 redirects")
	}
	if _, err := protocol.ValidateCustomEndpointURL(req.URL.String()); err != nil {
		return fmt.Errorf("ssrf guard: redirect blocked: %w", err)
	}
	return nil
}

var defaultWindowSizeRetryDelays = []time.Duration{
	200 * time.Millisecond,
	400 * time.Millisecond,
}

// WDAClient talks to WebDriverAgent over explicit HTTP URL, direct usbmuxd port 8100/9100, or localhost:8100.
type WDAClient struct {
	serial                string
	usbmux                *USBMuxClient
	endpoint              WDAEndpoint
	cmdClient             *http.Client
	streamTrans           http.RoundTripper
	baseURL               string
	viaUSBMux             bool
	windowSizeRetryDelays []time.Duration // optional override for tests; nil uses defaultWindowSizeRetryDelays

	mu                sync.RWMutex
	wdaSessionID      string
	windowWidthPt     float64
	windowHeightPt    float64
	statusBarHeightPt float64
}

// NewWDAClient creates a WDA client for `serial`, automatically wiring usbmuxd port dialing when no explicit WDAURL is provided.
func NewWDAClient(serial string, usbmux *USBMuxClient, ep WDAEndpoint) *WDAClient {
	ep.WDAURL = strings.TrimRight(strings.TrimSpace(ep.WDAURL), "/")
	if ep.MJPEGPort <= 0 {
		ep.MJPEGPort = DefaultWDAMJPEGPort
	}

	c := &WDAClient{
		serial:   strings.TrimSpace(serial),
		usbmux:   usbmux,
		endpoint: ep,
	}

	if ep.WDAURL != "" {
		c.baseURL = ep.WDAURL
		safeTrans := newSSRFSafeTransport()
		c.cmdClient = &http.Client{
			Transport:     safeTrans,
			Timeout:       defaultWDARequestTimeout,
			CheckRedirect: ssrfSafeCheckRedirect,
		}
		c.streamTrans = safeTrans
		return c
	}

	// Smart hybrid dialer: attempts direct usbmuxd port tunnel on the USB iPhone first (zero iproxy required!),
	// falling back transparently to host TCP 127.0.0.1:<port>.
	dialFn := func(ctx context.Context, network, addr string) (net.Conn, error) {
		_, portStr, err := net.SplitHostPort(addr)
		portNum := DefaultWDAPort
		if err == nil {
			if p, pErr := strconv.Atoi(portStr); pErr == nil && p > 0 && p <= 65535 {
				portNum = p
			}
		}
		if usbmux != nil && c.serial != "" {
			if conn, muxErr := usbmux.DialSerialPort(ctx, c.serial, uint16(portNum)); muxErr == nil {
				if tc, ok := conn.(*net.TCPConn); ok {
					_ = tc.SetNoDelay(true)
				}
				return conn, nil
			}
		}
		var d net.Dialer
		conn, dErr := d.DialContext(ctx, network, addr)
		if dErr == nil {
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.SetNoDelay(true)
			}
		}
		return conn, dErr
	}

	trans := &http.Transport{
		DialContext:         dialFn,
		MaxIdleConnsPerHost: 4,
	}
	c.baseURL = fmt.Sprintf("http://127.0.0.1:%d", DefaultWDAPort)
	c.viaUSBMux = usbmux != nil
	c.cmdClient = &http.Client{
		Transport: trans,
		Timeout:   defaultWDARequestTimeout,
	}
	c.streamTrans = trans
	return c
}

// BaseURL returns the effective WDA HTTP endpoint URL.
func (c *WDAClient) BaseURL() string {
	return c.baseURL
}

// CloseIdleConnections releases any pooled keep-alive HTTP or usbmuxd connections held by this client.
func (c *WDAClient) CloseIdleConnections() {
	if c == nil {
		return
	}
	if c.cmdClient != nil {
		c.cmdClient.CloseIdleConnections()
	}
	if tr, ok := c.streamTrans.(interface{ CloseIdleConnections() }); ok && tr != nil {
		tr.CloseIdleConnections()
	}
}

// ResolveMJPEGURL computes the candidate MJPEG stream URL (explicit MJPEGURL, or WDA host on MJPEGPort).
func (c *WDAClient) ResolveMJPEGURL() string {
	if explicit := strings.TrimSpace(c.endpoint.MJPEGURL); explicit != "" {
		return explicit
	}
	parsed, err := url.Parse(c.baseURL)
	if err != nil || parsed.Host == "" {
		return fmt.Sprintf("http://127.0.0.1:%d", c.endpoint.MJPEGPort)
	}
	host := parsed.Hostname()
	if host == "" {
		host = "127.0.0.1"
	}
	parsed.Host = net.JoinHostPort(host, strconv.Itoa(c.endpoint.MJPEGPort))
	parsed.Path = "/"
	parsed.RawQuery = ""
	return parsed.String()
}

// ProbeStatus queries WDA GET /status and returns structured readiness diagnostics.
func (c *WDAClient) ProbeStatus(ctx context.Context) (protocol.IOSWDAStatus, error) {
	st := protocol.IOSWDAStatus{
		Serial:    c.serial,
		WDAURL:    c.baseURL,
		MJPEGPort: c.endpoint.MJPEGPort,
	}
	var raw struct {
		SessionID string `json:"sessionId"`
		Value     struct {
			SessionID string `json:"sessionId"`
			Ready     *bool  `json:"ready"`
			Message   string `json:"message"`
			OS        struct {
				Version string `json:"version"`
			} `json:"os"`
		} `json:"value"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/status", nil, &raw); err != nil {
		st.Reachable = false
		st.Message = err.Error()
		return st, err
	}
	st.OSVersion = strings.TrimSpace(raw.Value.OS.Version)
	st.Message = strings.TrimSpace(raw.Value.Message)

	// Explicitly reject WDA responses where value.ready is false (e.g. host app shell booted
	// without active XCTest runner). Older WDA builds omitting "ready" (nil) remain compatible.
	if raw.Value.Ready != nil && !*raw.Value.Ready {
		st.Reachable = false
		if st.Message == "" {
			st.Message = "WebDriverAgent is not ready (status ready=false)"
		}
		return st, fmt.Errorf("wda status not ready: %s", st.Message)
	}

	sessID := strings.TrimSpace(raw.SessionID)
	if sessID == "" {
		sessID = strings.TrimSpace(raw.Value.SessionID)
	}
	if sessID != "" {
		c.mu.Lock()
		c.wdaSessionID = sessID
		c.mu.Unlock()
	}
	st.Reachable = true
	st.SessionID = sessID
	return st, nil
}

// EnsureSession reuses an active WDA session from /status or creates a new one via POST /session,
// and caches logical UIKit window dimensions from GET /session/{id}/window/size.
func (c *WDAClient) EnsureSession(ctx context.Context) (string, error) {
	st, err := c.ProbeStatus(ctx)
	if err != nil {
		return "", fmt.Errorf("wda unreachable at %s: %w", c.baseURL, err)
	}
	sessID := st.SessionID
	if sessID == "" {
		reqBody := map[string]any{
			"capabilities": map[string]any{
				"alwaysMatch": map[string]any{},
				"firstMatch":  []any{map[string]any{}},
			},
		}
		var createResp struct {
			SessionID string `json:"sessionId"`
			Value     struct {
				SessionID string `json:"sessionId"`
			} `json:"value"`
		}
		if err := c.doJSON(ctx, http.MethodPost, "/session", reqBody, &createResp); err != nil {
			return "", fmt.Errorf("wda create session: %w", err)
		}
		sessID = strings.TrimSpace(createResp.SessionID)
		if sessID == "" {
			sessID = strings.TrimSpace(createResp.Value.SessionID)
		}
		if sessID == "" {
			sessID = "default"
		}
		c.mu.Lock()
		c.wdaSessionID = sessID
		c.mu.Unlock()
	}

	// Best-effort logical window & status-bar size discovery for Retina point scaling and edge gestures.
	// Retry up to 3 attempts with short backoff when /wda/screen and /window/size fail or return 0x0,
	// avoiding premature fallback to hardcoded 375x667 on Pro Max / iPad devices.
	c.discoverWindowSizeWithRetry(ctx, sessID)
	return sessID, nil
}

func (c *WDAClient) discoverWindowSizeWithRetry(ctx context.Context, sessID string) bool {
	delays := c.windowSizeRetryDelays
	if delays == nil {
		delays = defaultWindowSizeRetryDelays
	}
	const maxAttempts = 3
	escapedSID := url.PathEscape(sessID)

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := 200 * time.Millisecond
			if idx := attempt - 1; idx < len(delays) {
				delay = delays[idx]
			} else if len(delays) > 0 {
				delay = delays[len(delays)-1]
			}
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return false
				case <-timer.C:
				}
			} else if ctx.Err() != nil {
				return false
			}
		}

		// Prefer GET /wda/screen (single call returning both screenSize & statusBarSize).
		var screenResp struct {
			Value struct {
				ScreenSize struct {
					Width  float64 `json:"width"`
					Height float64 `json:"height"`
				} `json:"screenSize"`
				StatusBarSize struct {
					Width  float64 `json:"width"`
					Height float64 `json:"height"`
				} `json:"statusBarSize"`
			} `json:"value"`
		}
		if err := c.doJSON(ctx, http.MethodGet, "/wda/screen", nil, &screenResp); err == nil &&
			screenResp.Value.ScreenSize.Width > 0 && screenResp.Value.ScreenSize.Height > 0 {
			c.mu.Lock()
			c.windowWidthPt = screenResp.Value.ScreenSize.Width
			c.windowHeightPt = screenResp.Value.ScreenSize.Height
			if screenResp.Value.StatusBarSize.Height > 0 {
				c.statusBarHeightPt = screenResp.Value.StatusBarSize.Height
			}
			c.mu.Unlock()
			return true
		}

		// Fall back to GET /session/{id}/window/size.
		var winResp struct {
			Value struct {
				Width  float64 `json:"width"`
				Height float64 `json:"height"`
			} `json:"value"`
		}
		if err := c.doJSON(ctx, http.MethodGet, "/session/"+escapedSID+"/window/size", nil, &winResp); err == nil &&
			winResp.Value.Width > 0 && winResp.Value.Height > 0 {
			c.mu.Lock()
			c.windowWidthPt = winResp.Value.Width
			c.windowHeightPt = winResp.Value.Height
			c.mu.Unlock()
			return true
		}

		if ctx.Err() != nil {
			return false
		}
	}
	return false
}

func (c *WDAClient) sessionID(ctx context.Context) string {
	c.mu.RLock()
	id := c.wdaSessionID
	c.mu.RUnlock()
	if id != "" {
		return id
	}
	id, _ = c.EnsureSession(ctx)
	if id == "" {
		return "default"
	}
	return id
}

func (c *WDAClient) logicalWindowSize() (widthPt, heightPt, statusBarPt float64) {
	c.mu.RLock()
	widthPt = c.windowWidthPt
	heightPt = c.windowHeightPt
	statusBarPt = c.statusBarHeightPt
	c.mu.RUnlock()
	if widthPt <= 0 || heightPt <= 0 {
		widthPt = 375
		heightPt = 667
	}
	if statusBarPt <= 0 {
		if math.Max(widthPt, heightPt) >= 812 {
			statusBarPt = 44
		} else {
			statusBarPt = 20
		}
	}
	return widthPt, heightPt, statusBarPt
}

func (c *WDAClient) syncWindowOrientation(landscape bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.windowWidthPt > 0 && c.windowHeightPt > 0 {
		if (c.windowWidthPt > c.windowHeightPt) != landscape {
			c.windowWidthPt, c.windowHeightPt = c.windowHeightPt, c.windowWidthPt
		}
	}
}

func (c *WDAClient) clampLogicalPoint(ptX, ptY float64) (float64, float64) {
	c.mu.RLock()
	winW := c.windowWidthPt
	winH := c.windowHeightPt
	c.mu.RUnlock()
	if winW <= 8 || winH <= 8 {
		return ptX, ptY
	}
	// Keep gesture points strictly inside [2, winW-2] x [2, winH-2] so WDA W3C /actions
	// never rejects boundary coordinates (e.g. x == winW after rounding) as out-of-bounds.
	const margin = 2.0
	if ptX < margin {
		ptX = margin
	} else if ptX > winW-margin {
		ptX = winW - margin
	}
	if ptY < margin {
		ptY = margin
	} else if ptY > winH-margin {
		ptY = winH - margin
	}
	return math.Round(ptX*10) / 10, math.Round(ptY*10) / 10
}

func (c *WDAClient) scaleToLogicalPoints(x, y, screenW, screenH uint16) (float64, float64) {
	c.mu.RLock()
	winW := c.windowWidthPt
	winH := c.windowHeightPt
	c.mu.RUnlock()

	if winW > 0 && winH > 0 && screenW > 0 && screenH > 0 {
		// Handle landscape rotation if frame ScreenWidth/ScreenHeight orientation is transposed vs portrait window size.
		if (screenW > screenH) != (winW > winH) {
			winW, winH = winH, winW
		}
		px := math.Round((float64(x)*winW/float64(screenW))*10) / 10
		py := math.Round((float64(y)*winH/float64(screenH))*10) / 10
		if winW > 8 && winH > 8 {
			const margin = 2.0
			px = math.Min(winW-margin, math.Max(margin, px))
			py = math.Min(winH-margin, math.Max(margin, py))
		}
		return px, py
	}
	return float64(x), float64(y)
}

type wdaHTTPError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

func (e *wdaHTTPError) Error() string {
	return fmt.Errorf("wda %s %s HTTP %d: %s", e.Method, e.Path, e.StatusCode, summarizeText(e.Body)).Error()
}

func isInvalidWDASessionError(err error) bool {
	var httpErr *wdaHTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	if httpErr.StatusCode != http.StatusNotFound && httpErr.StatusCode != http.StatusBadRequest && httpErr.StatusCode != http.StatusInternalServerError {
		return false
	}
	lower := strings.ToLower(httpErr.Body)
	return strings.Contains(lower, "invalid session id") ||
		strings.Contains(lower, "session does not exist") ||
		strings.Contains(lower, "nosuchsession") ||
		strings.Contains(lower, "session is not started")
}

func (c *WDAClient) invalidateSession() {
	c.mu.Lock()
	c.wdaSessionID = ""
	c.mu.Unlock()
}

// doSessionJSON executes a /session/{id}<suffix> request and automatically recreates the WDA session
// once if WDA responds with InvalidSessionId (e.g. after WDA restarts or reclaims an idle session).
func (c *WDAClient) doSessionJSON(ctx context.Context, method, suffix string, reqPayload any, respOut any) error {
	sid := url.PathEscape(c.sessionID(ctx))
	err := c.doJSON(ctx, method, "/session/"+sid+suffix, reqPayload, respOut)
	if err == nil || !isInvalidWDASessionError(err) || ctx.Err() != nil {
		return err
	}
	c.invalidateSession()
	newSID, renewErr := c.EnsureSession(ctx)
	if renewErr != nil || strings.TrimSpace(newSID) == "" {
		return err
	}
	return c.doJSON(ctx, method, "/session/"+url.PathEscape(newSID)+suffix, reqPayload, respOut)
}

func (c *WDAClient) doJSON(ctx context.Context, method, path string, reqPayload any, respOut any) error {
	return c.doJSONWithClient(ctx, c.cmdClient, method, path, reqPayload, respOut)
}

func isTransientWDATransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "eof") ||
		strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "use of closed network connection") ||
		strings.Contains(lower, "connect: connection refused") ||
		strings.Contains(lower, "usbmuxd")
}

func (c *WDAClient) doJSONWithClient(ctx context.Context, hc *http.Client, method, path string, reqPayload any, respOut any) error {
	var bodyBytes []byte
	if reqPayload != nil {
		b, err := json.Marshal(reqPayload)
		if err != nil {
			return err
		}
		bodyBytes = b
	}
	fullURL := c.baseURL + path
	if hc == nil {
		hc = c.cmdClient
	}

	var resp *http.Response
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		var bodyReader io.Reader
		if bodyBytes != nil {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		req, reqErr := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
		if reqErr != nil {
			return reqErr
		}
		if bodyBytes != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/json")

		resp, err = hc.Do(req)
		if err == nil {
			break
		}
		// macOS CoreMediaIO USB Config 4 <-> 5 switch can reset pooled keep-alive usbmuxd sockets once;
		// evict idle connections and retry cleanly on a fresh usbmuxd tunnel.
		if attempt == 0 && ctx.Err() == nil && c.viaUSBMux && isTransientWDATransportError(err) {
			c.CloseIdleConnections()
			select {
			case <-time.After(180 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		return err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &wdaHTTPError{
			Method:     method,
			Path:       path,
			StatusCode: resp.StatusCode,
			Body:       string(respBytes),
		}
	}
	if respOut != nil && len(bytes.TrimSpace(respBytes)) > 0 {
		if err := json.Unmarshal(respBytes, respOut); err != nil {
			return fmt.Errorf("wda decode %s response: %w", path, err)
		}
	}
	return nil
}

// isATIABackend reports whether the connected port-8100 server is AeroTest-iOS-Agent (ATIA v2),
// whose HTTP surface handles /wda/tap/0, /wda/touchAndHold, /wda/dragfromtoforduration, /wda/pressButton,
// and /atia/action directly (and returns 200 OK no-op on unrecognized W3C /actions in older builds).
func (c *WDAClient) isATIABackend(ctx context.Context) bool {
	c.mu.RLock()
	sid := c.wdaSessionID
	c.mu.RUnlock()
	if sid == "" {
		sid = c.sessionID(ctx)
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(sid)), "atia")
}

// Tap executes an immediate tap at logical point (ptX, ptY) via W3C /session/{id}/actions
// (works across WDA v4-v9 without 404 roundtrips), falling back to legacy /session/{id}/wda/tap/0.
func (c *WDAClient) Tap(ctx context.Context, ptX, ptY float64) error {
	if !c.isATIABackend(ctx) {
		if err := c.doSessionJSON(ctx, http.MethodPost, "/actions", buildW3CTapActions(ptX, ptY), nil); err == nil {
			return nil
		}
	}
	return c.doSessionJSON(ctx, http.MethodPost, "/wda/tap/0", map[string]any{
		"x": ptX,
		"y": ptY,
	}, nil)
}

// TouchAndHold executes a long-press gesture, preferring W3C /session/{id}/actions
// (compatible with WDA >= 7.0) and falling back to legacy /session/{id}/wda/touchAndHold.
func (c *WDAClient) TouchAndHold(ctx context.Context, ptX, ptY, durationSec float64) error {
	if durationSec < 0.5 {
		durationSec = 0.5
	}
	durMs := int(math.Round(durationSec * 1000))
	if !c.isATIABackend(ctx) {
		if err := c.doSessionJSON(ctx, http.MethodPost, "/actions", buildW3CLongPressActions(ptX, ptY, durMs), nil); err == nil {
			return nil
		} else if ctx.Err() != nil {
			return err
		}
	}
	return c.doSessionJSON(ctx, http.MethodPost, "/wda/touchAndHold", map[string]any{
		"x":        ptX,
		"y":        ptY,
		"duration": math.Round(durationSec*100) / 100,
	}, nil)
}

// Drag executes a low-latency swipe/drag gesture via W3C /session/{id}/actions (nearly 2x faster than
// legacy /wda/dragfromtoforduration which sleeps `duration` before moving), falling back to dragfromtoforduration.
func (c *WDAClient) Drag(ctx context.Context, fromX, fromY, toX, toY, durationSec float64) error {
	fromX, fromY = c.clampLogicalPoint(fromX, fromY)
	toX, toY = c.clampLogicalPoint(toX, toY)
	if !c.isATIABackend(ctx) {
		durMs := int(math.Round(durationSec * 1000))
		if durMs < 80 {
			durMs = 110
		} else if durMs > 280 {
			durMs = 280
		}
		w3cPayload := map[string]any{
			"actions": []any{
				map[string]any{
					"type":       "pointer",
					"id":         "finger1",
					"parameters": map[string]any{"pointerType": "touch"},
					"actions": []any{
						map[string]any{"type": "pointerMove", "duration": 0, "x": math.Round(fromX), "y": math.Round(fromY)},
						map[string]any{"type": "pointerDown", "button": 0},
						map[string]any{"type": "pointerMove", "duration": durMs, "x": math.Round(toX), "y": math.Round(toY)},
						map[string]any{"type": "pointerUp", "button": 0},
					},
				},
			},
		}
		if err := c.doSessionJSON(ctx, http.MethodPost, "/actions", w3cPayload, nil); err == nil {
			return nil
		}
	}

	if durationSec < 0.05 {
		durationSec = 0.14
	} else if durationSec > 1.5 {
		durationSec = 0.28
	}
	return c.doSessionJSON(ctx, http.MethodPost, "/wda/dragfromtoforduration", map[string]any{
		"fromX":    fromX,
		"fromY":    fromY,
		"toX":      toX,
		"toY":      toY,
		"duration": math.Round(durationSec*100) / 100,
	}, nil)
}

// Scroll performs a fast W3C pointer scroll gesture around (ptX, ptY).
func (c *WDAClient) Scroll(ctx context.Context, ptX, ptY, deltaX, deltaY float64) error {
	toX := math.Max(10, ptX+deltaX)
	toY := math.Max(10, ptY+deltaY)
	if !c.isATIABackend(ctx) {
		actions := map[string]any{
			"actions": []any{
				map[string]any{
					"type":       "pointer",
					"id":         "finger1",
					"parameters": map[string]any{"pointerType": "touch"},
					"actions": []any{
						map[string]any{"type": "pointerMove", "duration": 0, "x": math.Round(ptX), "y": math.Round(ptY)},
						map[string]any{"type": "pointerDown", "button": 0},
						map[string]any{"type": "pointerMove", "duration": 110, "x": math.Round(toX), "y": math.Round(toY)},
						map[string]any{"type": "pointerUp", "button": 0},
					},
				},
			},
		}
		if err := c.doSessionJSON(ctx, http.MethodPost, "/actions", actions, nil); err == nil {
			return nil
		}
	}
	return c.Drag(ctx, ptX, ptY, toX, toY, 0.15)
}

// Homescreen navigates to the iOS SpringBoard home screen, preferring fast pressButton("home") (~40-100ms)
// and falling back to POST /wda/homescreen (~1s) for older WDA builds.
func (c *WDAClient) Homescreen(ctx context.Context) error {
	if err := c.PressButton(ctx, "home"); err == nil {
		return nil
	}
	return c.doJSON(ctx, http.MethodPost, "/wda/homescreen", map[string]any{}, nil)
}

// PressButton presses a hardware button ("home", "volumeUp", "volumeDown") via WDA.
func (c *WDAClient) PressButton(ctx context.Context, name string) error {
	sid := url.PathEscape(c.sessionID(ctx))
	body := map[string]any{"name": name}
	if err := c.doJSON(ctx, http.MethodPost, "/session/"+sid+"/wda/pressButton", body, nil); err == nil {
		return nil
	}
	return c.doJSON(ctx, http.MethodPost, "/wda/pressButton", body, nil)
}

// Lock locks the iOS device screen.
func (c *WDAClient) Lock(ctx context.Context) error {
	if err := c.doJSON(ctx, http.MethodPost, "/wda/lock", map[string]any{}, nil); err == nil {
		return nil
	}
	sid := url.PathEscape(c.sessionID(ctx))
	return c.doJSON(ctx, http.MethodPost, "/session/"+sid+"/wda/lock", map[string]any{}, nil)
}

// Unlock wakes and unlocks the iOS device screen. Fast-returns in ~2ms when the screen is already unlocked
// instead of paying WDA's ~2.2s unconditional unlock wait.
func (c *WDAClient) Unlock(ctx context.Context) error {
	if locked, err := c.IsLocked(ctx); err == nil && !locked {
		return nil
	}
	if err := c.doJSON(ctx, http.MethodPost, "/wda/unlock", map[string]any{}, nil); err == nil {
		return nil
	}
	sid := url.PathEscape(c.sessionID(ctx))
	return c.doJSON(ctx, http.MethodPost, "/session/"+sid+"/wda/unlock", map[string]any{}, nil)
}

// IsLocked queries GET /wda/locked (fallback /session/{id}/wda/locked).
func (c *WDAClient) IsLocked(ctx context.Context) (bool, error) {
	var resp struct {
		Value bool `json:"value"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/wda/locked", nil, &resp); err == nil {
		return resp.Value, nil
	}
	sid := url.PathEscape(c.sessionID(ctx))
	if err := c.doJSON(ctx, http.MethodGet, "/session/"+sid+"/wda/locked", nil, &resp); err != nil {
		return false, err
	}
	return resp.Value, nil
}

// ToggleLock locks an unlocked screen or unlocks a locked screen via /wda/locked + /wda/lock|/wda/unlock.
func (c *WDAClient) ToggleLock(ctx context.Context) error {
	if locked, err := c.IsLocked(ctx); err == nil && locked {
		if err := c.doJSON(ctx, http.MethodPost, "/wda/unlock", map[string]any{}, nil); err == nil {
			return nil
		}
		sid := url.PathEscape(c.sessionID(ctx))
		return c.doJSON(ctx, http.MethodPost, "/session/"+sid+"/wda/unlock", map[string]any{}, nil)
	}
	return c.Lock(ctx)
}

// GetOrientation queries the current UIKit interface orientation ("PORTRAIT" or "LANDSCAPE").
func (c *WDAClient) GetOrientation(ctx context.Context) (string, error) {
	sid := url.PathEscape(c.sessionID(ctx))
	var resp struct {
		Value string `json:"value"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/session/"+sid+"/orientation", nil, &resp); err != nil {
		return "", err
	}
	return strings.ToUpper(strings.TrimSpace(resp.Value)), nil
}

// SetOrientation requests WDA to rotate the iOS device to "PORTRAIT" or "LANDSCAPE".
// Handles WDA's known iOS 15 quirk where POST /orientation can return HTTP 500 immediately while the
// rotation animation still succeeds ~150ms later.
func (c *WDAClient) SetOrientation(ctx context.Context, orientation string) error {
	target := strings.ToUpper(strings.TrimSpace(orientation))
	if target != "LANDSCAPE" && target != "PORTRAIT" {
		return fmt.Errorf("wda: unsupported orientation %q", orientation)
	}
	sid := url.PathEscape(c.sessionID(ctx))
	postErr := c.doJSON(ctx, http.MethodPost, "/session/"+sid+"/orientation", map[string]any{
		"orientation": target,
	}, nil)
	if postErr == nil {
		c.syncWindowOrientation(target == "LANDSCAPE")
		return nil
	}

	// Verify whether rotation actually succeeded asynchronously despite WDA's eager HTTP 500 check.
	timer := time.NewTimer(180 * time.Millisecond)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
	}
	if actual, err := c.GetOrientation(ctx); err == nil && strings.HasPrefix(actual, target) {
		c.syncWindowOrientation(target == "LANDSCAPE")
		return nil
	}
	return postErr
}

// ToggleOrientation flips the iOS device between PORTRAIT and LANDSCAPE and returns the requested target orientation.
func (c *WDAClient) ToggleOrientation(ctx context.Context) (string, error) {
	isLandscape := false
	if cur, err := c.GetOrientation(ctx); err == nil && cur != "" {
		isLandscape = strings.HasPrefix(cur, "LANDSCAPE")
	} else {
		w, h, _ := c.logicalWindowSize()
		isLandscape = w > h
	}
	target := "LANDSCAPE"
	if isLandscape {
		target = "PORTRAIT"
	}
	return target, c.SetOrientation(ctx, target)
}

type w3cSwipeWaypoint struct {
	X          float64
	Y          float64
	DurationMs int
}

func (c *WDAClient) performW3CSwipe(ctx context.Context, waypoints []w3cSwipeWaypoint, holdEndMs int) error {
	if len(waypoints) < 2 {
		return errors.New("wda: swipe requires at least 2 waypoints")
	}
	actions := make([]any, 0, len(waypoints)+3)
	actions = append(actions,
		map[string]any{"type": "pointerMove", "duration": 0, "x": math.Round(waypoints[0].X), "y": math.Round(waypoints[0].Y)},
		map[string]any{"type": "pointerDown", "button": 0},
	)
	for _, wp := range waypoints[1:] {
		dur := wp.DurationMs
		if dur < 10 {
			dur = 60
		}
		actions = append(actions, map[string]any{
			"type":     "pointerMove",
			"duration": dur,
			"x":        math.Round(wp.X),
			"y":        math.Round(wp.Y),
		})
	}
	if holdEndMs > 0 {
		actions = append(actions, map[string]any{"type": "pause", "duration": holdEndMs})
	}
	actions = append(actions, map[string]any{"type": "pointerUp", "button": 0})

	payload := map[string]any{
		"actions": []any{
			map[string]any{
				"type":       "pointer",
				"id":         "finger1",
				"parameters": map[string]any{"pointerType": "touch"},
				"actions":    actions,
			},
		},
	}
	if !c.isATIABackend(ctx) {
		if err := c.doSessionJSON(ctx, http.MethodPost, "/actions", payload, nil); err == nil {
			return nil
		}
	}
	first := waypoints[0]
	last := waypoints[len(waypoints)-1]
	return c.Drag(ctx, first.X, first.Y, last.X, last.Y, 0.2)
}

// PerformMultiTouch executes simultaneous multi-finger gestures (e.g. pinch-to-zoom or two-finger pan)
// in a single atomic W3C /session/{id}/actions call with parallel pointer sources (finger1, finger2, ...).
func (c *WDAClient) PerformMultiTouch(ctx context.Context, fingerPaths [][]w3cSwipeWaypoint) error {
	if c.isATIABackend(ctx) {
		for _, path := range fingerPaths {
			if len(path) >= 2 {
				return c.Drag(ctx, path[0].X, path[0].Y, path[len(path)-1].X, path[len(path)-1].Y, 0.2)
			}
		}
		return errors.New("wda: multi-touch requires at least one valid finger path")
	}
	sources := make([]any, 0, len(fingerPaths))
	for idx, path := range fingerPaths {
		if len(path) < 2 {
			continue
		}
		acts := make([]any, 0, len(path)+2)
		acts = append(acts,
			map[string]any{"type": "pointerMove", "duration": 0, "x": math.Round(path[0].X), "y": math.Round(path[0].Y)},
			map[string]any{"type": "pointerDown", "button": 0},
		)
		for _, wp := range path[1:] {
			dur := wp.DurationMs
			if dur < 16 {
				dur = 24
			} else if dur > 450 {
				dur = 450
			}
			acts = append(acts, map[string]any{
				"type":     "pointerMove",
				"duration": dur,
				"x":        math.Round(wp.X),
				"y":        math.Round(wp.Y),
			})
		}
		acts = append(acts, map[string]any{"type": "pointerUp", "button": 0})
		sources = append(sources, map[string]any{
			"type":       "pointer",
			"id":         fmt.Sprintf("finger%d", idx+1),
			"parameters": map[string]any{"pointerType": "touch"},
			"actions":    acts,
		})
	}
	if len(sources) == 0 {
		return errors.New("wda: multi-touch requires at least one valid finger path")
	}
	return c.doSessionJSON(ctx, http.MethodPost, "/actions", map[string]any{"actions": sources}, nil)
}

// SwipeBack executes a multi-step left-edge pan gesture that reliably triggers UIKit's
// UIScreenEdgePanGestureRecognizer to pop back to the previous iOS screen.
func (c *WDAClient) SwipeBack(ctx context.Context) error {
	w, h, _ := c.logicalWindowSize()
	midY := h * 0.50
	step1X := math.Min(40, w*0.12)
	return c.performW3CSwipe(ctx, []w3cSwipeWaypoint{
		{X: 2, Y: midY, DurationMs: 0},
		{X: step1X, Y: midY, DurationMs: 60},
		{X: w * 0.50, Y: midY, DurationMs: 100},
		{X: w * 0.86, Y: midY, DurationMs: 100},
	}, 0)
}

// ExpandNotifications pulls down the iOS Notification Center from the top screen edge.
func (c *WDAClient) ExpandNotifications(ctx context.Context) error {
	w, h, _ := c.logicalWindowSize()
	midX := w * 0.50
	return c.performW3CSwipe(ctx, []w3cSwipeWaypoint{
		{X: midX, Y: 1, DurationMs: 0},
		{X: midX, Y: math.Min(44, h*0.08), DurationMs: 50},
		{X: midX, Y: h * 0.42, DurationMs: 100},
		{X: midX, Y: h * 0.78, DurationMs: 110},
	}, 0)
}

// OpenAppSwitcherOrControlCenter opens the native iOS App Switcher on Face ID / full-screen iPhones
// (bottom-edge swipe up and hold) or pulls up Control Center on physical Home-button iPhones
// (where XCUITest cannot synthesize sub-150ms hardware double-Home clicks).
func (c *WDAClient) OpenAppSwitcherOrControlCenter(ctx context.Context) error {
	w, h, statusBarH := c.logicalWindowSize()
	midX := w * 0.50
	isFullScreenFaceID := statusBarH > 20 || math.Max(w, h) >= 812
	if isFullScreenFaceID {
		return c.performW3CSwipe(ctx, []w3cSwipeWaypoint{
			{X: midX, Y: h - 1, DurationMs: 0},
			{X: midX, Y: h - 36, DurationMs: 50},
			{X: midX, Y: h * 0.62, DurationMs: 150},
		}, 360)
	}
	return c.performW3CSwipe(ctx, []w3cSwipeWaypoint{
		{X: midX, Y: h - 1, DurationMs: 0},
		{X: midX, Y: h - 46, DurationMs: 50},
		{X: midX, Y: h * 0.68, DurationMs: 100},
		{X: midX, Y: h * 0.45, DurationMs: 100},
	}, 0)
}

// SendKeys injects UTF-8 text via POST /session/{id}/wda/keys at high typing frequency (60 keys/s).
func (c *WDAClient) SendKeys(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	chars := make([]string, 0, len(text))
	for _, r := range text {
		chars = append(chars, string(r))
	}
	sid := url.PathEscape(c.sessionID(ctx))
	return c.doJSON(ctx, http.MethodPost, "/session/"+sid+"/wda/keys", map[string]any{
		"value":     chars,
		"frequency": 60,
	}, nil)
}

// SetClipboard writes plaintext UTF-8 to the iOS pasteboard via POST /wda/setPasteboard.
func (c *WDAClient) SetClipboard(ctx context.Context, text string) error {
	encoded := base64.StdEncoding.EncodeToString([]byte(text))
	payload := map[string]any{
		"content":     encoded,
		"contentType": "plaintext",
	}
	if err := c.doSessionJSON(ctx, http.MethodPost, "/wda/setPasteboard", payload, nil); err == nil {
		return nil
	}
	return c.doJSON(ctx, http.MethodPost, "/wda/setPasteboard", payload, nil)
}

// GetClipboard reads plaintext UTF-8 from the iOS pasteboard via POST /wda/getPasteboard.
func (c *WDAClient) GetClipboard(ctx context.Context) (string, error) {
	payload := map[string]any{"contentType": "plaintext"}
	var resp struct {
		Value string `json:"value"`
	}
	if err := c.doSessionJSON(ctx, http.MethodPost, "/wda/getPasteboard", payload, &resp); err != nil {
		if err2 := c.doJSON(ctx, http.MethodPost, "/wda/getPasteboard", payload, &resp); err2 != nil {
			return "", err
		}
	}
	if strings.TrimSpace(resp.Value) == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(resp.Value))
	if err != nil {
		return resp.Value, nil
	}
	return string(raw), nil
}

// CaptureScreenshotJPEG fetches GET /screenshot (falling back to /session/{id}/screenshot on legacy WDA)
// and guarantees valid JPEG bytes (transcoding PNG -> JPEG if required).
func (c *WDAClient) CaptureScreenshotJPEG(ctx context.Context) ([]byte, error) {
	sCtx, cancel := context.WithTimeout(ctx, defaultWDAScreenshotTimeout)
	defer cancel()

	var resp struct {
		Value string `json:"value"`
	}
	if err := c.doJSON(sCtx, http.MethodGet, "/screenshot", nil, &resp); err != nil {
		if sCtx.Err() != nil {
			return nil, err
		}
		sid := url.PathEscape(c.sessionID(sCtx))
		if err2 := c.doJSON(sCtx, http.MethodGet, "/session/"+sid+"/screenshot", nil, &resp); err2 != nil {
			return nil, err
		}
	}
	cleanB64 := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, resp.Value)
	rawBytes, err := base64.StdEncoding.DecodeString(cleanB64)
	if err != nil {
		return nil, fmt.Errorf("wda decode base64 screenshot: %w", err)
	}
	if len(rawBytes) >= 2 && rawBytes[0] == 0xff && rawBytes[1] == 0xd8 {
		return rawBytes, nil
	}
	if bytes.HasPrefix(rawBytes, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		img, err := png.Decode(bytes.NewReader(rawBytes))
		if err != nil {
			return nil, fmt.Errorf("wda decode png screenshot: %w", err)
		}
		var out bytes.Buffer
		if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 80}); err != nil {
			return nil, fmt.Errorf("wda transcode png screenshot to jpeg: %w", err)
		}
		return out.Bytes(), nil
	}
	return nil, errors.New("wda screenshot payload is neither JPEG nor PNG")
}

// --- iOS WDA UI Hierarchy Inspector ---

type wdaSourceEnvelope struct {
	Value json.RawMessage `json:"value"`
}

type wdaRawNode struct {
	Type         string       `json:"type"`
	Name         *string      `json:"name"`
	Label        *string      `json:"label"`
	Value        any          `json:"value"`
	RawID        string       `json:"rawIdentifier"`
	BundleID     string       `json:"bundleId"`
	IsEnabled    any          `json:"isEnabled"`
	IsVisible    any          `json:"isVisible"`
	IsFocused    any          `json:"isFocused"`
	IsSelected   any          `json:"isSelected"`
	IsAccessible any          `json:"isAccessible"`
	Rect         wdaRect      `json:"rect"`
	Children     []wdaRawNode `json:"children"`
}

type wdaRect struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

// DumpUIHierarchy fetches WDA `GET /source?format=json` (or lightweight `/wda/accessibleSource` on
// SpringBoard Home screen / Jetsam-constrained pages) and converts the XCUITest hierarchy into
// our unified protocol.UIHierarchyResult with XCUIElementType* classes, safe XPaths, and semanticFingerprints.
func (c *WDAClient) DumpUIHierarchy(ctx context.Context, fallbackWidth, fallbackHeight int) (protocol.UIHierarchyResult, error) {
	// Quick 800ms check: on iOS SpringBoard (Home screen with multi-page widgets/icons), full `/source?format=json`
	// frequently exceeds low-RAM iOS Jetsam limits (e.g. iPhone 6s 2GB) and OOM-kills WDA. Using lightweight
	// `/wda/accessibleSource` avoids crashing WDA and returns the live SpringBoard icon hierarchy cleanly.
	isSpringBoard := false
	appCtx, appCancel := context.WithTimeout(ctx, 800*time.Millisecond)
	var activeApp struct {
		Value struct {
			BundleID string `json:"bundleId"`
		} `json:"value"`
	}
	if err := c.doJSON(appCtx, http.MethodGet, "/wda/activeAppInfo", nil, &activeApp); err == nil {
		if strings.EqualFold(strings.TrimSpace(activeApp.Value.BundleID), "com.apple.springboard") {
			isSpringBoard = true
		}
	}
	appCancel()

	// Best-effort disable WDA idle-wait & cap snapshot depth so live animations don't stall /source.
	c.mu.RLock()
	cachedSID := c.wdaSessionID
	c.mu.RUnlock()
	if cachedSID == "" {
		stCtx, stCancel := context.WithTimeout(ctx, 800*time.Millisecond)
		var stResp struct {
			SessionID string `json:"sessionId"`
		}
		if err := c.doJSON(stCtx, http.MethodGet, "/status", nil, &stResp); err == nil && strings.TrimSpace(stResp.SessionID) != "" {
			cachedSID = strings.TrimSpace(stResp.SessionID)
		}
		stCancel()
	}
	if cachedSID != "" {
		sCtx, sCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		_ = c.doJSON(sCtx, http.MethodPost, "/session/"+url.PathEscape(cachedSID)+"/appium/settings", map[string]any{
			"settings": map[string]any{
				"waitForIdleTimeout":       0,
				"animationCoolOffTimeout":  0,
				"shouldUseCompactResponses": true,
				"snapshotMaxDepth":         32,
				"snapshotTimeout":          10,
			},
		}, nil)
		sCancel()
	}

	dumpClient := &http.Client{
		Transport:     c.cmdClient.Transport,
		Timeout:       16 * time.Second,
		CheckRedirect: c.cmdClient.CheckRedirect,
	}

	var rawBody json.RawMessage
	if isSpringBoard {
		if err := c.doJSONWithClient(ctx, dumpClient, http.MethodGet, "/wda/accessibleSource", nil, &rawBody); err == nil && len(rawBody) > 2 {
			return ParseWDAJSONSource(c.serial, rawBody, fallbackWidth, fallbackHeight)
		}
	}

	if err := c.doJSONWithClient(ctx, dumpClient, http.MethodGet, "/source?format=json", nil, &rawBody); err != nil {
		// On timeout, EOF, or server error on complex pages, fall back to lightweight /wda/accessibleSource
		// before giving up; on HTTP 404/405 try legacy /session/{id}/source.
		var httpErr *wdaHTTPError
		if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusMethodNotAllowed) {
			sid := url.PathEscape(c.sessionID(ctx))
			if err2 := c.doJSONWithClient(ctx, dumpClient, http.MethodGet, "/session/"+sid+"/source?format=json", nil, &rawBody); err2 == nil {
				return ParseWDAJSONSource(c.serial, rawBody, fallbackWidth, fallbackHeight)
			}
		}
		if ctx.Err() == nil {
			accCtx, accCancel := context.WithTimeout(ctx, 8*time.Second)
			accErr := c.doJSONWithClient(accCtx, dumpClient, http.MethodGet, "/wda/accessibleSource", nil, &rawBody)
			accCancel()
			if accErr == nil && len(rawBody) > 2 {
				return ParseWDAJSONSource(c.serial, rawBody, fallbackWidth, fallbackHeight)
			}
		}
		return protocol.UIHierarchyResult{}, err
	}
	return ParseWDAJSONSource(c.serial, rawBody, fallbackWidth, fallbackHeight)
}

// ParseWDAJSONSource converts a raw WDA `/source?format=json` response into a locator-enriched UIHierarchyResult.
func ParseWDAJSONSource(serial string, rawJSON []byte, fallbackWidth, fallbackHeight int) (protocol.UIHierarchyResult, error) {
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) == 0 {
		return protocol.UIHierarchyResult{}, errors.New("wda source JSON is empty")
	}

	nodePayload := trimmed
	var env wdaSourceEnvelope
	if err := json.Unmarshal(trimmed, &env); err == nil && len(bytes.TrimSpace(env.Value)) > 0 {
		valTrim := bytes.TrimSpace(env.Value)
		if valTrim[0] == '{' {
			nodePayload = valTrim
		} else if valTrim[0] == '"' {
			// Some WDA builds double-encode `value` as a JSON string containing JSON.
			var innerStr string
			if err := json.Unmarshal(valTrim, &innerStr); err == nil && strings.HasPrefix(strings.TrimSpace(innerStr), "{") {
				nodePayload = []byte(innerStr)
			}
		}
	}

	var wdaRoot wdaRawNode
	if err := json.Unmarshal(nodePayload, &wdaRoot); err != nil {
		return protocol.UIHierarchyResult{}, fmt.Errorf("parse wda JSON hierarchy: %w", err)
	}
	if strings.TrimSpace(wdaRoot.Type) == "" && len(wdaRoot.Children) == 0 {
		return protocol.UIHierarchyResult{}, errors.New("wda JSON hierarchy contains empty root node")
	}

	if wdaRoot.Rect.Width > 0 && wdaRoot.Rect.Height > 0 && fallbackWidth > 0 && fallbackHeight > 0 {
		if (wdaRoot.Rect.Width > wdaRoot.Rect.Height) != (fallbackWidth > fallbackHeight) {
			fallbackWidth, fallbackHeight = fallbackHeight, fallbackWidth
		}
	}

	scale := 1.0
	if wdaRoot.Rect.Width > 0 && fallbackWidth > 0 {
		ratio := float64(fallbackWidth) / wdaRoot.Rect.Width
		if ratio >= 1.75 {
			scale = math.Round(ratio)
		}
	}

	pkg := strings.TrimSpace(wdaRoot.BundleID)
	if pkg == "" && wdaRoot.Name != nil {
		pkg = strings.TrimSpace(*wdaRoot.Name)
	}

	root := convertWDANode(wdaRoot, pkg, scale, "0", 0)
	PopulateNodeLocators(&root)

	width := fallbackWidth
	height := fallbackHeight
	if root.Bounds.Right > width {
		width = root.Bounds.Right
	}
	if root.Bounds.Bottom > height {
		height = root.Bounds.Bottom
	}
	if width <= 0 {
		width = 750
	}
	if height <= 0 {
		height = 1334
	}

	winTitle := pkg
	if wdaRoot.Label != nil && strings.TrimSpace(*wdaRoot.Label) != "" {
		winTitle = strings.TrimSpace(*wdaRoot.Label)
	}

	return protocol.UIHierarchyResult{
		Serial:      serial,
		WindowTitle: winTitle,
		Width:       width,
		Height:      height,
		DumpSource:  protocol.UIDumpSourceWDA,
		CapturedAt:  time.Now().UnixMilli(),
		Root:        root,
	}, nil
}

func convertWDANode(wn wdaRawNode, pkg string, scale float64, id string, idx int) protocol.UINode {
	cls := normalizeXCUIElementType(wn.Type)
	if strings.TrimSpace(wn.BundleID) != "" {
		pkg = strings.TrimSpace(wn.BundleID)
	}

	nameStr := derefTrim(wn.Name)
	if wn.RawID != "" && nameStr == "" {
		nameStr = strings.TrimSpace(wn.RawID)
	}
	labelStr := derefTrim(wn.Label)
	valStr := stringifyWDAValue(wn.Value)

	text := labelStr
	if valStr != "" && isValueBearingXCUIType(cls) {
		text = valStr
	} else if text == "" {
		text = valStr
	}

	contentDesc := labelStr
	if contentDesc == "" {
		contentDesc = nameStr
	}

	enabled := parseWDABool(wn.IsEnabled, true)
	focused := parseWDABool(wn.IsFocused, false)
	selected := parseWDABool(wn.IsSelected, false)

	left := int(math.Round(wn.Rect.X * scale))
	top := int(math.Round(wn.Rect.Y * scale))
	right := int(math.Round((wn.Rect.X + wn.Rect.Width) * scale))
	bottom := int(math.Round((wn.Rect.Y + wn.Rect.Height) * scale))

	isSwitch := cls == "XCUIElementTypeSwitch"
	checked := isSwitch && (valStr == "1" || strings.EqualFold(valStr, "true"))

	node := protocol.UINode{
		ID:          id,
		Index:       idx,
		ClassName:   cls,
		PackageName: pkg,
		ResourceID:  nameStr,
		Text:        text,
		ContentDesc: contentDesc,
		Checkable:   isSwitch,
		Checked:     checked,
		Clickable:   enabled && isInteractiveXCUIType(cls),
		Enabled:     enabled,
		Focusable:   enabled && isFocusableXCUIType(cls),
		Scrollable:  isScrollableXCUIType(cls),
		Selected:    selected || focused,
		Bounds: protocol.UIBounds{
			Left:   left,
			Top:    top,
			Right:  right,
			Bottom: bottom,
		},
	}

	if len(wn.Children) > 0 {
		node.Children = make([]protocol.UINode, 0, len(wn.Children))
		for i, child := range wn.Children {
			childID := fmt.Sprintf("%s.%d", id, len(node.Children))
			node.Children = append(node.Children, convertWDANode(child, pkg, scale, childID, len(node.Children)))
			_ = i
		}
	}
	return node
}

func normalizeXCUIElementType(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" {
		return "XCUIElementTypeOther"
	}
	if strings.HasPrefix(t, "XCUIElementType") {
		return t
	}
	return "XCUIElementType" + t
}

func isInteractiveXCUIType(cls string) bool {
	switch cls {
	case "XCUIElementTypeButton",
		"XCUIElementTypeCell",
		"XCUIElementTypeLink",
		"XCUIElementTypeSwitch",
		"XCUIElementTypeTextField",
		"XCUIElementTypeSecureTextField",
		"XCUIElementTypeSearchField",
		"XCUIElementTypeTextView",
		"XCUIElementTypeTab",
		"XCUIElementTypeSegmentedControl",
		"XCUIElementTypeSlider",
		"XCUIElementTypeStepper",
		"XCUIElementTypeMenuItem",
		"XCUIElementTypeIcon":
		return true
	default:
		return false
	}
}

func isFocusableXCUIType(cls string) bool {
	switch cls {
	case "XCUIElementTypeTextField",
		"XCUIElementTypeSecureTextField",
		"XCUIElementTypeSearchField",
		"XCUIElementTypeTextView":
		return true
	default:
		return false
	}
}

func isValueBearingXCUIType(cls string) bool {
	return isFocusableXCUIType(cls)
}

func isScrollableXCUIType(cls string) bool {
	switch cls {
	case "XCUIElementTypeScrollView",
		"XCUIElementTypeTable",
		"XCUIElementTypeCollectionView",
		"XCUIElementTypeWebView":
		return true
	default:
		return false
	}
}

func parseWDABool(v any, defaultVal bool) bool {
	switch b := v.(type) {
	case nil:
		return defaultVal
	case bool:
		return b
	case string:
		s := strings.TrimSpace(b)
		if s == "1" || strings.EqualFold(s, "true") {
			return true
		}
		if s == "0" || strings.EqualFold(s, "false") {
			return false
		}
		return defaultVal
	case float64:
		return b != 0
	default:
		return defaultVal
	}
}

func stringifyWDAValue(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return val
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	case bool:
		if val {
			return "true"
		}
		return "false"
	default:
		return ""
	}
}

func derefTrim(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func buildW3CTapActions(ptX, ptY float64) map[string]any {
	return map[string]any{
		"actions": []any{
			map[string]any{
				"type":       "pointer",
				"id":         "finger1",
				"parameters": map[string]any{"pointerType": "touch"},
				"actions": []any{
					map[string]any{"type": "pointerMove", "duration": 0, "x": ptX, "y": ptY},
					map[string]any{"type": "pointerDown", "button": 0},
					map[string]any{"type": "pause", "duration": 20},
					map[string]any{"type": "pointerUp", "button": 0},
				},
			},
		},
	}
}

func buildW3CLongPressActions(ptX, ptY float64, durationMs int) map[string]any {
	return map[string]any{
		"actions": []any{
			map[string]any{
				"type":       "pointer",
				"id":         "finger1",
				"parameters": map[string]any{"pointerType": "touch"},
				"actions": []any{
					map[string]any{"type": "pointerMove", "duration": 0, "x": ptX, "y": ptY},
					map[string]any{"type": "pointerDown", "button": 0},
					map[string]any{"type": "pause", "duration": durationMs},
					map[string]any{"type": "pointerUp", "button": 0},
				},
			},
		},
	}
}

// --- Active iOS WDA Remote Streaming & Control Session ---

// SessionConfig configures an active iOS WDA streaming & remote control session.
type SessionConfig struct {
	SessionID      string
	Serial         string
	DeviceName     string
	PhysicalWidth  uint16
	PhysicalHeight uint16
	Quality        protocol.QualityConfig
	Client         *WDAClient
	Pipe           protocol.StreamPipe
	EnableCMIO     bool
	CMIOHelperPath string
	OnExit         func(err error)
}

// Session implements agentcore.ActiveSession for iOS physical devices via macOS CoreMediaIO H.264
// (Engine 0 when USB-attached on macOS) or WebDriverAgent MJPEG + W3C/WDA control.
type Session struct {
	id             string
	serial         string
	deviceName     string
	physWidth      uint16
	physHeight     uint16
	client         *WDAClient
	pipe           protocol.StreamPipe
	enableCMIO     bool
	cmioHelperPath string
	onExit         func(err error)

	ctx             context.Context
	cancel          context.CancelFunc
	stoppedByCaller atomic.Bool
	closeOnce       sync.Once
	wg              sync.WaitGroup

	pipeWriteMu       sync.Mutex
	mu                sync.RWMutex
	quality           protocol.QualityConfig
	cmio              *CMIOStream
	lastMeta          protocol.ScreenMeta
	lastJPEGBytes     []byte
	lastJPEGHash      uint64
	lastJPEGLen       int
	lastJPEGEmittedAt time.Time

	actionCh chan func(context.Context)

	// Coalesce rapid single-character live keyboard strokes into one batched WDA /wda/keys call (cuts typing lag 5-10x).
	textBatchMu    sync.Mutex
	textBatchBuf   strings.Builder
	textBatchTimer *time.Timer

	// Coalesce high-frequency trackpad/mouse wheel scroll bursts into a single smooth W3C pointer scroll.
	scrollBatchMu      sync.Mutex
	scrollBatchActive  bool
	scrollBatchX       uint16
	scrollBatchY       uint16
	scrollBatchScreenW uint16
	scrollBatchScreenH uint16
	scrollBatchH       float64
	scrollBatchV       float64
	scrollBatchTimer   *time.Timer
}

type touchSample struct {
	x  uint16
	y  uint16
	at time.Time
}

type fingerTrack struct {
	pointerID   uint32
	active      bool
	downX       uint16
	downY       uint16
	lastX       uint16
	lastY       uint16
	screenW     uint16
	screenH     uint16
	downAt      time.Time
	lastMovedAt time.Time
	upAt        time.Time
	samples     []touchSample
}

type multiTouchTracker struct {
	fingers        map[uint32]*fingerTrack
	gestureFingers map[uint32]*fingerTrack
}

func newMultiTouchTracker() *multiTouchTracker {
	return &multiTouchTracker{
		fingers:        make(map[uint32]*fingerTrack),
		gestureFingers: make(map[uint32]*fingerTrack),
	}
}

// StartSession establishes a WDA control session and launches upstream MJPEG (with /screenshot fallback)
// and downstream 12-byte binary frame translation goroutines.
func StartSession(ctx context.Context, cfg SessionConfig) (*Session, error) {
	if cfg.Client == nil {
		return nil, errors.New("ios wda: Client must not be nil")
	}
	if cfg.Pipe == nil {
		return nil, errors.New("ios wda: StreamPipe must not be nil")
	}

	initCtx, initCancel := context.WithTimeout(ctx, defaultWDARequestTimeout)
	_, err := cfg.Client.EnsureSession(initCtx)
	initCancel()
	if err != nil {
		return nil, fmt.Errorf("ios wda session start failed for %s (%s): %w", cfg.Serial, cfg.Client.BaseURL(), err)
	}

	physW := cfg.PhysicalWidth
	physH := cfg.PhysicalHeight
	if physW == 0 {
		physW = 750
	}
	if physH == 0 {
		physH = 1334
	}

	sCtx, sCancel := context.WithCancel(context.Background())
	s := &Session{
		id:             strings.TrimSpace(cfg.SessionID),
		serial:         strings.TrimSpace(cfg.Serial),
		deviceName:     strings.TrimSpace(cfg.DeviceName),
		physWidth:      physW,
		physHeight:     physH,
		client:         cfg.Client,
		pipe:           cfg.Pipe,
		enableCMIO:     cfg.EnableCMIO,
		cmioHelperPath: cfg.CMIOHelperPath,
		onExit:         cfg.OnExit,
		ctx:            sCtx,
		cancel:         sCancel,
		quality:        cfg.Quality,
		actionCh:       make(chan func(context.Context), 64),
	}

	_ = s.applyWDAMJPEGSettings(ctx, cfg.Quality)

	s.wg.Add(3)
	go s.runActionWorker()
	go s.runVideoLoop()
	go s.runControlLoop()

	return s, nil
}

func (s *Session) ID() string     { return s.id }
func (s *Session) Serial() string { return s.serial }

// UpdateQuality dynamically tunes active CoreMediaIO H.264 encoder or WDA MJPEG settings.
func (s *Session) UpdateQuality(ctx context.Context, q protocol.QualityConfig) error {
	s.mu.Lock()
	s.quality = q
	cmio := s.cmio
	s.mu.Unlock()
	if cmio != nil {
		return cmio.UpdateQuality(q)
	}
	_ = s.applyWDAMJPEGSettings(ctx, q)
	return nil
}

func (s *Session) sendPipeFrame(ctx context.Context, frame []byte) error {
	s.pipeWriteMu.Lock()
	defer s.pipeWriteMu.Unlock()
	return s.pipe.SendBinaryFrame(ctx, frame)
}

// RequestKeyframe replays the active CoreMediaIO H.264 SPS/PPS+IDR (or latest WDA JPEG frame) immediately.
func (s *Session) RequestKeyframe(ctx context.Context) error {
	s.mu.RLock()
	cmio := s.cmio
	meta := s.lastMeta
	jpegBytes := s.lastJPEGBytes
	s.mu.RUnlock()

	if cmio != nil {
		return cmio.RequestKeyframe(func(frame []byte) error {
			return s.sendPipeFrame(ctx, frame)
		})
	}
	if len(jpegBytes) == 0 {
		return nil
	}
	nowUs := uint64(time.Now().UnixMicro())
	if meta.CodedWidth > 0 && meta.CodedHeight > 0 {
		if err := s.sendPipeFrame(ctx, protocol.EncodeScreenMetaFrame(nowUs, meta)); err != nil {
			return err
		}
	}
	return s.sendPipeFrame(ctx, protocol.EncodeJPEGFrame(nowUs, jpegBytes))
}

func (s *Session) shutdown(unexpectedErr error) {
	s.closeOnce.Do(func() {
		s.textBatchMu.Lock()
		if s.textBatchTimer != nil {
			s.textBatchTimer.Stop()
			s.textBatchTimer = nil
		}
		s.textBatchBuf.Reset()
		s.textBatchMu.Unlock()
		s.scrollBatchMu.Lock()
		if s.scrollBatchTimer != nil {
			s.scrollBatchTimer.Stop()
			s.scrollBatchTimer = nil
		}
		s.scrollBatchActive = false
		s.scrollBatchMu.Unlock()
		s.cancel()
		s.mu.Lock()
		cmio := s.cmio
		s.cmio = nil
		s.mu.Unlock()
		if cmio != nil {
			_ = cmio.Close()
		}
		_ = s.pipe.Close()
		if s.client != nil {
			s.client.CloseIdleConnections()
		}
		if !s.stoppedByCaller.Load() && s.onExit != nil {
			go s.onExit(unexpectedErr)
		}
	})
}

// Stop terminates the WDA streaming and control loops cleanly.
func (s *Session) Stop() error {
	s.stoppedByCaller.Store(true)
	s.shutdown(nil)
	s.wg.Wait()
	return nil
}

func resolveWDAMJPEGSettings(q protocol.QualityConfig) (fps, jpegQual, scale int) {
	fps = int(q.MaxFPS)
	if fps <= 0 || fps > 60 {
		fps = 30
	}
	// With mjpegFixOrientation=true enabled in WDA, FBMJPEGServer applies mjpegScalingFactor twice
	// (effective scale = (scale/100)^2), so 60 -> 36%, 75 -> 56%, 90 -> 81% crisp Retina resolution.
	switch {
	case q.MaxSize > 0 && q.MaxSize <= 560:
		// QualityFluent (~540p): ultra-light bandwidth & CPU
		scale = 60
		jpegQual = 58
	case q.MaxSize > 750:
		// QualityOriginal: high-detail Retina inspection
		scale = 90
		jpegQual = 82
	default:
		// QualityHD (default): balanced clarity (~422x751 / 751x422) at 30-50fps
		scale = 75
		jpegQual = 70
	}
	return fps, jpegQual, scale
}

func (s *Session) applyWDAMJPEGSettings(ctx context.Context, q protocol.QualityConfig) error {
	fps, jpegQual, scale := resolveWDAMJPEGSettings(q)
	sid := url.PathEscape(s.client.sessionID(ctx))
	sCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return s.client.doJSON(sCtx, http.MethodPost, "/session/"+sid+"/appium/settings", map[string]any{
		"settings": map[string]any{
			"waitForIdleTimeout":                        0,
			"animationCoolOffTimeout":                   0,
			"shouldUseCompactResponses":                 true,
			"shouldUseTestManagerForVisibilityDetection": false,
			"maxTypingFrequency":                        60,
			"keyboardAutocorrection":                    false,
			"keyboardPrediction":                        false,
			"mjpegFixOrientation":                       true,
			"mjpegServerFramerate":                      fps,
			"mjpegServerScreenshotQuality":              jpegQual,
			"mjpegScalingFactor":                        scale,
		},
	}, nil)
}

// parseJPEGDimensions scans JPEG SOF markers in-place (zero allocations) to extract coded width & height.
func parseJPEGDimensions(data []byte) (uint16, uint16, bool) {
	n := len(data)
	if n < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return 0, 0, false
	}
	i := 2
	for i+4 <= n {
		for i < n && data[i] != 0xff {
			i++
		}
		for i < n && data[i] == 0xff {
			i++
		}
		if i >= n {
			return 0, 0, false
		}
		marker := data[i]
		i++
		// Standalone markers without length field
		if marker == 0xd8 || marker == 0xd9 || marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
			continue
		}
		// Start of Scan: image data follows, no SOF after SOS
		if marker == 0xda {
			return 0, 0, false
		}
		if i+2 > n {
			return 0, 0, false
		}
		segLen := int(binary.BigEndian.Uint16(data[i : i+2]))
		if segLen < 2 || i+segLen > n {
			return 0, 0, false
		}
		// SOF0..SOF3, SOF5..SOF7, SOF9..SOF11, SOF13..SOF15
		if (marker >= 0xc0 && marker <= 0xc3) ||
			(marker >= 0xc5 && marker <= 0xc7) ||
			(marker >= 0xc9 && marker <= 0xcb) ||
			(marker >= 0xcd && marker <= 0xcf) {
			if segLen >= 7 && i+7 <= n {
				h := binary.BigEndian.Uint16(data[i+3 : i+5])
				w := binary.BigEndian.Uint16(data[i+5 : i+7])
				if w > 0 && h > 0 {
					return w, h, true
				}
			}
			return 0, 0, false
		}
		i += segLen
	}
	return 0, 0, false
}

func hashJPEGBytes(data []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(data)
	return h.Sum64()
}

func (s *Session) emitJPEGFrame(jpegBytes []byte) error {
	if len(jpegBytes) < 4 {
		return nil
	}
	codedW := s.physWidth
	codedH := s.physHeight
	if w, h, ok := parseJPEGDimensions(jpegBytes); ok {
		codedW = w
		codedH = h
	} else if cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpegBytes)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		codedW = uint16(cfg.Width)
		codedH = uint16(cfg.Height)
	}

	rot := uint16(0)
	if codedW > codedH && s.physHeight > s.physWidth {
		rot = 90
	}
	meta := protocol.ScreenMeta{
		Rotation:       rot,
		CodedWidth:     codedW,
		CodedHeight:    codedH,
		PhysicalWidth:  s.physWidth,
		PhysicalHeight: s.physHeight,
	}

	frameHash := hashJPEGBytes(jpegBytes)
	now := time.Now()

	s.mu.Lock()
	metaChanged := s.lastMeta != meta
	// Skip pushing byte-identical static frames within the keepalive window to save bandwidth & GPU decodes.
	if !metaChanged &&
		len(s.lastJPEGBytes) > 0 &&
		s.lastJPEGLen == len(jpegBytes) &&
		s.lastJPEGHash == frameHash &&
		now.Sub(s.lastJPEGEmittedAt) < staticFrameKeepalivePeriod {
		s.mu.Unlock()
		return nil
	}
	s.lastMeta = meta
	s.lastJPEGBytes = bytes.Clone(jpegBytes)
	s.lastJPEGHash = frameHash
	s.lastJPEGLen = len(jpegBytes)
	s.lastJPEGEmittedAt = now
	s.mu.Unlock()

	nowUs := uint64(now.UnixMicro())
	if metaChanged {
		s.client.syncWindowOrientation(codedW > codedH)
		if err := s.sendPipeFrame(s.ctx, protocol.EncodeScreenMetaFrame(nowUs, meta)); err != nil {
			return err
		}
	}
	return s.sendPipeFrame(s.ctx, protocol.EncodeJPEGFrame(nowUs, jpegBytes))
}

func (s *Session) streamFromCMIO() (started bool, err error) {
	s.mu.RLock()
	q := s.quality
	s.mu.RUnlock()

	cmio, startErr := StartCMIOStream(s.ctx, CMIOStreamConfig{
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
					s.client.syncWindowOrientation(meta.CodedWidth > meta.CodedHeight)
				}
			}
			return s.sendPipeFrame(s.ctx, rawFrame)
		},
	})
	if startErr != nil {
		return false, startErr
	}

	log.Printf("[ios-cmio] active 60fps VideoToolbox H.264 stream for %s (WDA touch/UI mode)", s.serial)
	// CoreMediaIO capture switches iOS USB Configuration (Config 4 -> 5), invalidating pre-existing keep-alive
	// usbmuxd sockets held by WDAClient. Evict idle connections immediately so the next touch dials a fresh 8ms socket!
	if s.client != nil {
		s.client.CloseIdleConnections()
	}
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
		return true, cmio.Err()
	case <-s.ctx.Done():
		return true, nil
	}
}

func (s *Session) runVideoLoop() {
	defer s.wg.Done()

	mjpegClient := &http.Client{
		Transport:     s.client.streamTrans,
		CheckRedirect: ssrfSafeCheckRedirect,
	}

	cmioDisabled := !s.enableCMIO
	for {
		if s.ctx.Err() != nil {
			return
		}

		// Engine 0: macOS USB CoreMediaIO 60fps Hardware VideoToolbox H.264 (zero-signing, zero on-device MJPEG CPU load)
		if !cmioDisabled {
			started, cmioErr := s.streamFromCMIO()
			if s.ctx.Err() != nil {
				return
			}
			if !started {
				cmioDisabled = true
				if cmioErr != nil && !errors.Is(cmioErr, ErrCMIOUnavailable) {
					log.Printf("[ios-cmio] %s unavailable (%v); falling back to WDA MJPEG", s.serial, cmioErr)
				}
			} else if cmioErr != nil {
				log.Printf("[ios-cmio] %s stream interrupted (%v); falling back to WDA MJPEG", s.serial, cmioErr)
			}
		}

		// Primary WDA Engine: WDA MJPEG multipart stream (port 9100 or configured MJPEGURL)
		err := s.streamFromMJPEG(mjpegClient)
		if s.ctx.Err() != nil {
			return
		}

		// Automatic Fallback Engine: WDA GET /screenshot base64 polling
		if fbErr := s.pollScreenshotsFallback(err); fbErr != nil && s.ctx.Err() == nil {
			s.shutdown(fbErr)
			return
		}
	}
}

func (s *Session) streamFromMJPEG(hc *http.Client) error {
	mjpegURL := s.client.ResolveMJPEGURL()
	mjpegCtx, cancelMJPEG := context.WithCancel(s.ctx)
	defer cancelMJPEG()

	// Bound TCP connect + HTTP response headers so a blackholed or hung MJPEG port falls back quickly to /screenshot.
	connectTimer := time.AfterFunc(2500*time.Millisecond, cancelMJPEG)

	req, err := http.NewRequestWithContext(mjpegCtx, http.MethodGet, mjpegURL, nil)
	if err != nil {
		connectTimer.Stop()
		return err
	}

	resp, err := hc.Do(req)
	connectTimer.Stop()
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("mjpeg HTTP %d", resp.StatusCode)
	}

	// Guard against legacy WDA builds that accept port 9100 and send 200 OK headers but stall before emitting a single JPEG frame.
	// Only cancel mjpegCtx here so the owning goroutine's defer closes resp.Body without concurrent Read/Close races.
	var gotFirstFrame atomic.Bool
	firstFrameTimer := time.AfterFunc(2500*time.Millisecond, func() {
		if !gotFirstFrame.Load() {
			cancelMJPEG()
		}
	})
	defer firstFrameTimer.Stop()

	return ReadMJPEGMultipartStream(mjpegCtx, resp.Header.Get("Content-Type"), resp.Body, func(jpegBytes []byte) error {
		if gotFirstFrame.CompareAndSwap(false, true) {
			firstFrameTimer.Stop()
		}
		return s.emitJPEGFrame(jpegBytes)
	})
}

func (s *Session) pollScreenshotsFallback(_ error) error {
	consecutiveFailures := 0
	for i := 0; i < 100; i++ {
		if s.ctx.Err() != nil {
			return nil
		}
		t0 := time.Now()
		jpegBytes, err := s.client.CaptureScreenshotJPEG(s.ctx)
		if err != nil {
			if s.ctx.Err() != nil {
				return nil
			}
			consecutiveFailures++
			if consecutiveFailures >= 5 {
				return fmt.Errorf("wda screenshot stream lost: %w", err)
			}
		} else {
			consecutiveFailures = 0
			if emitErr := s.emitJPEGFrame(jpegBytes); emitErr != nil {
				return emitErr
			}
		}

		s.mu.RLock()
		fps := int(s.quality.MaxFPS)
		s.mu.RUnlock()
		if fps <= 0 || fps > 10 {
			fps = 10
		}
		interval := time.Second / time.Duration(fps)
		wait := interval - time.Since(t0)
		if wait < 15*time.Millisecond {
			wait = 15 * time.Millisecond
		}

		timer := time.NewTimer(wait)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
	return nil
}

func (s *Session) runActionWorker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case fn := <-s.actionCh:
			if fn != nil {
				aCtx, cancel := context.WithTimeout(s.ctx, defaultWDARequestTimeout)
				fn(aCtx)
				cancel()
			}
		}
	}
}

func (s *Session) enqueueAction(fn func(context.Context)) {
	select {
	case <-s.ctx.Done():
	case s.actionCh <- fn:
	default:
		// Drop oldest backlog only under extreme saturation to keep live remote input responsive
	}
}

func (s *Session) flushTextBatch() {
	s.textBatchMu.Lock()
	if s.textBatchTimer != nil {
		s.textBatchTimer.Stop()
		s.textBatchTimer = nil
	}
	batched := s.textBatchBuf.String()
	s.textBatchBuf.Reset()
	s.textBatchMu.Unlock()

	if batched != "" {
		s.enqueueAction(func(aCtx context.Context) {
			kCtx, cancel := context.WithTimeout(aCtx, 3500*time.Millisecond)
			defer cancel()
			_ = s.client.SendKeys(kCtx, batched)
		})
	}
}

func (s *Session) enqueueTextInject(text string) {
	if text == "" {
		return
	}
	// Multi-rune injection (e.g. text-box submit / paste) flushes any buffered keystrokes immediately in order.
	if len([]rune(text)) > 1 {
		s.textBatchMu.Lock()
		if s.textBatchTimer != nil {
			s.textBatchTimer.Stop()
			s.textBatchTimer = nil
		}
		s.textBatchBuf.WriteString(text)
		combined := s.textBatchBuf.String()
		s.textBatchBuf.Reset()
		s.textBatchMu.Unlock()
		s.enqueueAction(func(aCtx context.Context) {
			kCtx, cancel := context.WithTimeout(aCtx, 4500*time.Millisecond)
			defer cancel()
			_ = s.client.SendKeys(kCtx, combined)
		})
		return
	}

	// Single-rune live keystroke: coalesce rapid typing bursts within 75ms into ONE WDA /wda/keys request.
	s.textBatchMu.Lock()
	s.textBatchBuf.WriteString(text)
	if s.textBatchTimer != nil {
		s.textBatchTimer.Stop()
	}
	s.textBatchTimer = time.AfterFunc(75*time.Millisecond, s.flushTextBatch)
	s.textBatchMu.Unlock()
}

func (s *Session) runControlLoop() {
	defer s.wg.Done()

	touch := newMultiTouchTracker()

	for {
		raw, err := s.pipe.RecvBinaryFrame(s.ctx)
		if err != nil {
			if s.ctx.Err() == nil {
				s.shutdown(err)
			}
			return
		}
		hdr, payload, decErr := protocol.DecodeFrame(raw)
		if decErr != nil {
			continue
		}

		switch hdr.Type {
		case protocol.FramePing:
			// Immediate sub-millisecond Pong echo without waiting behind WDA HTTP requests!
			_ = s.sendPipeFrame(s.ctx, protocol.EncodePongFrame(hdr.TimestampUs))

		case protocol.FrameTouchEvent:
			ev, err := protocol.DecodeTouchEvent(hdr, payload)
			if err != nil {
				continue
			}
			s.handleTouchEvent(touch, ev)

		case protocol.FrameScrollEvent:
			ev, err := protocol.DecodeScrollEvent(hdr, payload)
			if err != nil {
				continue
			}
			s.handleScrollEvent(ev)

		case protocol.FrameKeyEvent:
			ev, err := protocol.DecodeKeyEvent(hdr, payload)
			if err != nil {
				continue
			}
			s.handleKeyEvent(ev)

		case protocol.FrameTextInject:
			text, err := protocol.DecodeTextInject(hdr, payload)
			if err != nil || text == "" {
				continue
			}
			s.enqueueTextInject(text)

		case protocol.FrameSetClipboard:
			_, text, err := protocol.DecodeSetClipboard(hdr, payload)
			if err != nil {
				continue
			}
			s.enqueueAction(func(aCtx context.Context) {
				_ = s.client.SetClipboard(aCtx, text)
			})

		case protocol.FrameSetQuality:
			q, err := protocol.DecodeSetQuality(hdr, payload)
			if err != nil {
				continue
			}
			s.enqueueAction(func(aCtx context.Context) {
				_ = s.UpdateQuality(aCtx, q)
			})

		case protocol.FrameDeviceCommand:
			cmd, err := protocol.DecodeDeviceCommand(hdr, payload)
			if err != nil {
				continue
			}
			s.handleDeviceCommand(cmd)
		}
	}
}

func (s *Session) handleTouchEvent(tr *multiTouchTracker, ev protocol.TouchEvent) {
	pid := ev.PointerID
	now := time.Now()

	switch ev.Action {
	case protocol.TouchActionDown:
		ft := &fingerTrack{
			pointerID:   pid,
			active:      true,
			downX:       ev.X,
			downY:       ev.Y,
			lastX:       ev.X,
			lastY:       ev.Y,
			screenW:     ev.ScreenWidth,
			screenH:     ev.ScreenHeight,
			downAt:      now,
			lastMovedAt: now,
			samples:     []touchSample{{x: ev.X, y: ev.Y, at: now}},
		}
		tr.fingers[pid] = ft
		tr.gestureFingers[pid] = ft

	case protocol.TouchActionMove:
		ft, ok := tr.fingers[pid]
		if !ok || !ft.active {
			return
		}
		stepDist := math.Hypot(float64(int(ev.X)-int(ft.lastX)), float64(int(ev.Y)-int(ft.lastY)))
		if stepDist >= 4.0 {
			ft.lastMovedAt = now
		}
		ft.lastX = ev.X
		ft.lastY = ev.Y
		if ev.ScreenWidth > 0 {
			ft.screenW = ev.ScreenWidth
		}
		if ev.ScreenHeight > 0 {
			ft.screenH = ev.ScreenHeight
		}
		if len(ft.samples) < touchMaxSamplesPerFinger {
			prev := ft.samples[len(ft.samples)-1]
			dist := math.Hypot(float64(int(ev.X)-int(prev.x)), float64(int(ev.Y)-int(prev.y)))
			if now.Sub(prev.at) >= touchSampleMinInterval && dist >= touchSampleMinDispPx {
				ft.samples = append(ft.samples, touchSample{x: ev.X, y: ev.Y, at: now})
			}
		}

	case protocol.TouchActionCancel:
		ft, hadFinger := tr.fingers[pid]
		delete(tr.fingers, pid)
		if len(tr.fingers) == 0 {
			clear(tr.gestureFingers)
		}
		// If a single finger had already dragged across the screen (>= 24px) before Cancel fired
		// (e.g. cursor dragged past the browser/bezel edge), commit the swipe instead of discarding it.
		if hadFinger && len(tr.fingers) == 0 {
			disp := math.Hypot(float64(int(ft.lastX)-int(ft.downX)), float64(int(ft.lastY)-int(ft.downY)))
			if disp >= 24.0 {
				fromPtX, fromPtY := s.client.scaleToLogicalPoints(ft.downX, ft.downY, ft.screenW, ft.screenH)
				toPtX, toPtY := s.client.scaleToLogicalPoints(ft.lastX, ft.lastY, ft.screenW, ft.screenH)
				durSec := ft.lastMovedAt.Sub(ft.downAt).Seconds()
				if durSec <= 0 {
					durSec = 0.14
				}
				s.enqueueAction(func(aCtx context.Context) {
					if err := s.client.Drag(aCtx, fromPtX, fromPtY, toPtX, toPtY, durSec); err != nil {
						log.Printf("[ios-wda] %s cancel-promoted drag failed: %v", s.serial, err)
					}
				})
			}
		}

	case protocol.TouchActionUp:
		ft, ok := tr.fingers[pid]
		if !ok {
			// Single synthetic Up without prior Down: treat as immediate Tap.
			toPtX, toPtY := s.client.scaleToLogicalPoints(ev.X, ev.Y, ev.ScreenWidth, ev.ScreenHeight)
			s.enqueueAction(func(aCtx context.Context) {
				_ = s.client.Tap(aCtx, toPtX, toPtY)
			})
			return
		}
		ft.active = false
		if math.Hypot(float64(int(ev.X)-int(ft.lastX)), float64(int(ev.Y)-int(ft.lastY))) >= 4.0 {
			ft.lastMovedAt = now
		}
		ft.lastX = ev.X
		ft.lastY = ev.Y
		if ev.ScreenWidth > 0 {
			ft.screenW = ev.ScreenWidth
		}
		if ev.ScreenHeight > 0 {
			ft.screenH = ev.ScreenHeight
		}
		ft.upAt = now
		if len(ft.samples) == 0 || math.Hypot(float64(int(ev.X)-int(ft.samples[len(ft.samples)-1].x)), float64(int(ev.Y)-int(ft.samples[len(ft.samples)-1].y))) >= 4.0 {
			ft.samples = append(ft.samples, touchSample{x: ev.X, y: ev.Y, at: ft.lastMovedAt})
		}
		delete(tr.fingers, pid)

		// Wait until all active fingers in a multi-touch gesture lift before dispatching.
		if len(tr.fingers) > 0 {
			return
		}

		// Snapshot completed gesture fingers and reset state.
		completed := make([]*fingerTrack, 0, len(tr.gestureFingers))
		for _, f := range tr.gestureFingers {
			completed = append(completed, f)
		}
		clear(tr.gestureFingers)

		if len(completed) >= 2 {
			sort.Slice(completed, func(i, j int) bool {
				return completed[i].pointerID < completed[j].pointerID
			})
			paths := make([][]w3cSwipeWaypoint, 0, len(completed))
			for _, f := range completed {
				paths = append(paths, s.buildWaypointsFromTrack(f))
			}
			s.enqueueAction(func(aCtx context.Context) {
				_ = s.client.PerformMultiTouch(aCtx, paths)
			})
			return
		}

		f := completed[0]
		dur := f.upAt.Sub(f.downAt)
		dx := float64(int(f.lastX) - int(f.downX))
		dy := float64(int(f.lastY) - int(f.downY))
		disp := math.Hypot(dx, dy)

		fromPtX, fromPtY := s.client.scaleToLogicalPoints(f.downX, f.downY, f.screenW, f.screenH)
		toPtX, toPtY := s.client.scaleToLogicalPoints(f.lastX, f.lastY, f.screenW, f.screenH)

		if disp < touchTapMaxDispPx {
			if dur >= touchLongPressMinDur {
				durSec := dur.Seconds()
				s.enqueueAction(func(aCtx context.Context) {
					if err := s.client.TouchAndHold(aCtx, fromPtX, fromPtY, durSec); err != nil {
						log.Printf("[ios-wda] %s touchAndHold(%.1f,%.1f) failed: %v", s.serial, fromPtX, fromPtY, err)
					}
				})
			} else {
				s.enqueueAction(func(aCtx context.Context) {
					if err := s.client.Tap(aCtx, toPtX, toPtY); err != nil {
						log.Printf("[ios-wda] %s tap(%.1f,%.1f) failed: %v", s.serial, toPtX, toPtY, err)
					}
				})
			}
			return
		}

		// Preserve non-linear curved trajectories (e.g. pattern unlock, curved drag) via multi-waypoint W3C swipe.
		waypoints := s.buildWaypointsFromTrack(f)
		if hasSignificantCurveDeviation(waypoints, curveDeviationMinPt) {
			s.enqueueAction(func(aCtx context.Context) {
				if err := s.client.performW3CSwipe(aCtx, waypoints, 0); err != nil {
					log.Printf("[ios-wda] %s curveSwipe failed: %v", s.serial, err)
				}
			})
			return
		}

		// Use active motion duration (down -> last real move) rather than total hold time outside the bezel,
		// so overshooting past the phone frame still delivers a crisp iOS flick with natural momentum.
		activeDur := f.lastMovedAt.Sub(f.downAt)
		if activeDur <= 0 {
			activeDur = dur
		}
		durSec := activeDur.Seconds()
		s.enqueueAction(func(aCtx context.Context) {
			if err := s.client.Drag(aCtx, fromPtX, fromPtY, toPtX, toPtY, durSec); err != nil {
				log.Printf("[ios-wda] %s drag(%.1f,%.1f -> %.1f,%.1f) failed: %v", s.serial, fromPtX, fromPtY, toPtX, toPtY, err)
			}
		})
	}
}

func (s *Session) buildWaypointsFromTrack(f *fingerTrack) []w3cSwipeWaypoint {
	if len(f.samples) < 2 {
		x1, y1 := s.client.scaleToLogicalPoints(f.downX, f.downY, f.screenW, f.screenH)
		x2, y2 := s.client.scaleToLogicalPoints(f.lastX, f.lastY, f.screenW, f.screenH)
		activeDur := f.lastMovedAt.Sub(f.downAt)
		if activeDur <= 0 {
			activeDur = f.upAt.Sub(f.downAt)
		}
		durMs := int(activeDur.Milliseconds())
		if durMs < 60 {
			durMs = 110
		} else if durMs > 280 {
			durMs = 280
		}
		return []w3cSwipeWaypoint{
			{X: x1, Y: y1, DurationMs: 0},
			{X: x2, Y: y2, DurationMs: durMs},
		}
	}
	wps := make([]w3cSwipeWaypoint, 0, len(f.samples))
	totalMs := 0
	for i, smp := range f.samples {
		ptX, ptY := s.client.scaleToLogicalPoints(smp.x, smp.y, f.screenW, f.screenH)
		durMs := 0
		if i > 0 {
			durMs = int(smp.at.Sub(f.samples[i-1].at).Milliseconds())
			if durMs < 14 {
				durMs = 20
			} else if durMs > 120 {
				durMs = 120
			}
			totalMs += durMs
		}
		wps = append(wps, w3cSwipeWaypoint{X: ptX, Y: ptY, DurationMs: durMs})
	}
	// Cap total curved swipe duration to <= 320ms so overshooting outside the screen edge never crawls slowly.
	if totalMs > 320 && len(wps) > 1 {
		scale := 320.0 / float64(totalMs)
		for i := 1; i < len(wps); i++ {
			wps[i].DurationMs = max(14, int(math.Round(float64(wps[i].DurationMs)*scale)))
		}
	}
	return wps
}

func hasSignificantCurveDeviation(wps []w3cSwipeWaypoint, minDevPt float64) bool {
	if len(wps) <= 2 {
		return false
	}
	first := wps[0]
	last := wps[len(wps)-1]
	lineDX := last.X - first.X
	lineDY := last.Y - first.Y
	lineLen := math.Hypot(lineDX, lineDY)
	if lineLen < 1 {
		return false
	}
	for _, mid := range wps[1 : len(wps)-1] {
		// Perpendicular distance from mid to segment first->last
		dist := math.Abs(lineDY*mid.X-lineDX*mid.Y+last.X*first.Y-last.Y*first.X) / lineLen
		if dist >= minDevPt {
			return true
		}
	}
	return false
}

func (s *Session) flushScrollBatch() {
	s.scrollBatchMu.Lock()
	if s.scrollBatchTimer != nil {
		s.scrollBatchTimer.Stop()
		s.scrollBatchTimer = nil
	}
	if !s.scrollBatchActive {
		s.scrollBatchMu.Unlock()
		return
	}
	x := s.scrollBatchX
	y := s.scrollBatchY
	sw := s.scrollBatchScreenW
	sh := s.scrollBatchScreenH
	deltaX := clampFloat(s.scrollBatchH, -280, 280)
	deltaY := clampFloat(s.scrollBatchV, -360, 360)
	s.scrollBatchActive = false
	s.scrollBatchH = 0
	s.scrollBatchV = 0
	s.scrollBatchMu.Unlock()

	if deltaX == 0 && deltaY == 0 {
		return
	}
	ptX, ptY := s.client.scaleToLogicalPoints(x, y, sw, sh)
	s.enqueueAction(func(aCtx context.Context) {
		_ = s.client.Scroll(aCtx, ptX, ptY, deltaX, deltaY)
	})
}

func (s *Session) handleScrollEvent(ev protocol.ScrollEvent) {
	dX := float64(ev.HScroll) * 2.0
	dY := float64(ev.VScroll) * 2.0
	if dX == 0 && dY == 0 {
		return
	}

	s.scrollBatchMu.Lock()
	s.scrollBatchActive = true
	s.scrollBatchX = ev.X
	s.scrollBatchY = ev.Y
	s.scrollBatchScreenW = ev.ScreenWidth
	s.scrollBatchScreenH = ev.ScreenHeight
	s.scrollBatchH += dX
	s.scrollBatchV += dY
	if s.scrollBatchTimer == nil {
		s.scrollBatchTimer = time.AfterFunc(scrollCoalesceWindow, s.flushScrollBatch)
	}
	s.scrollBatchMu.Unlock()
}

func (s *Session) handleKeyEvent(ev protocol.KeyEvent) {
	// Only act on Click or Down so paired Down+Up keyboard strokes don't double-fire hardware buttons.
	if ev.Action == protocol.KeyActionUp {
		return
	}
	switch ev.KeyCode {
	case 3: // AndroidKeyCode.Home
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.Homescreen(aCtx)
		})
	case 4: // AndroidKeyCode.Back -> iOS left-edge swipe back gesture
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.SwipeBack(aCtx)
		})
	case 24: // AndroidKeyCode.VolumeUp
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.PressButton(aCtx, "volumeUp")
		})
	case 25: // AndroidKeyCode.VolumeDown
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.PressButton(aCtx, "volumeDown")
		})
	case 26: // AndroidKeyCode.Power
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.ToggleLock(aCtx)
		})
	case 187: // AndroidKeyCode.AppSwitch -> iOS App Switcher (Face ID) or Control Center (Home button)
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.OpenAppSwitcherOrControlCenter(aCtx)
		})
	case 224: // AndroidKeyCode.Wakeup
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.Unlock(aCtx)
		})
	case 66: // Enter
		s.flushTextBatch()
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.SendKeys(aCtx, "\n")
		})
	case 67: // Backspace
		s.flushTextBatch()
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.SendKeys(aCtx, "\b")
		})
	}
}

func (s *Session) handleDeviceCommand(cmd protocol.DeviceCommandType) {
	switch cmd {
	case protocol.DeviceCmdRotate:
		s.enqueueAction(func(aCtx context.Context) {
			_, _ = s.client.ToggleOrientation(aCtx)
		})
	case protocol.DeviceCmdExpandNotifications:
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.ExpandNotifications(aCtx)
		})
	case protocol.DeviceCmdScreenPowerOff:
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.Lock(aCtx)
		})
	case protocol.DeviceCmdScreenPowerOn:
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.Unlock(aCtx)
		})
	case protocol.DeviceCmdVolumeUp:
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.PressButton(aCtx, "volumeUp")
		})
	case protocol.DeviceCmdVolumeDown:
		s.enqueueAction(func(aCtx context.Context) {
			_ = s.client.PressButton(aCtx, "volumeDown")
		})
	}
}

// --- Multipart MJPEG Stream Reader (Supports WDA FBWebServer `boundary=--BoundaryString` & SOI..EOI scanning) ---

var mjpegReadBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 256*1024)
		return &b
	},
}

// ReadMJPEGMultipartStream parses a WDA `multipart/x-mixed-replace` MJPEG stream (both Content-Length
// framed parts and raw FFD8..FFD9 JPEG marker scanning) and invokes onFrame for each complete JPEG image.
// Uses a pooled frame buffer to minimize per-frame heap allocations at 30-60fps.
func ReadMJPEGMultipartStream(
	ctx context.Context,
	contentType string,
	r io.Reader,
	onFrame func(jpegBytes []byte) error,
) error {
	boundary := extractMJPEGBoundary(contentType)
	br := bufio.NewReaderSize(r, 128*1024)
	tp := textproto.NewReader(br)

	bufPtr := mjpegReadBufPool.Get().(*[]byte)
	defer func() {
		if cap(*bufPtr) <= 2<<20 {
			*bufPtr = (*bufPtr)[:0]
			mjpegReadBufPool.Put(bufPtr)
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		line, err := br.ReadString('\n')
		if err != nil {
			return err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !isMJPEGBoundaryLine(trimmed, boundary) {
			continue
		}
		if isMJPEGClosingBoundary(trimmed, boundary) {
			return io.EOF
		}

		hdrs, err := tp.ReadMIMEHeader()
		if err != nil {
			return err
		}

		if clStr := strings.TrimSpace(hdrs.Get("Content-Length")); clStr != "" {
			n, parseErr := strconv.Atoi(clStr)
			if parseErr != nil || n <= 0 || n > maxMJPEGFrameBytes {
				return fmt.Errorf("mjpeg invalid Content-Length %q", clStr)
			}
			buf := *bufPtr
			if cap(buf) < n {
				buf = make([]byte, n)
			} else {
				buf = buf[:n]
			}
			*bufPtr = buf
			if _, err := io.ReadFull(br, buf); err != nil {
				return err
			}
			if len(buf) >= 2 && buf[0] == 0xff && buf[1] == 0xd8 {
				if err := onFrame(buf); err != nil {
					return err
				}
			}
			continue
		}

		// Fallback when Content-Length header is omitted: scan JPEG SOI (FF D8) .. EOI (FF D9)
		frame, err := scanSingleJPEGMakerStream(br)
		if err != nil {
			return err
		}
		if err := onFrame(frame); err != nil {
			return err
		}
	}
}

func extractMJPEGBoundary(contentType string) string {
	for _, part := range strings.Split(contentType, ";") {
		kv := strings.TrimSpace(part)
		if len(kv) >= 9 && strings.EqualFold(kv[:9], "boundary=") {
			val := strings.Trim(strings.TrimSpace(kv[9:]), `"`)
			return strings.TrimPrefix(val, "--")
		}
	}
	return "BoundaryString"
}

func isMJPEGBoundaryLine(line, coreBoundary string) bool {
	if !strings.HasPrefix(line, "--") {
		return false
	}
	stripped := strings.TrimLeft(line, "-")
	stripped = strings.TrimSuffix(stripped, "--")
	return strings.EqualFold(stripped, coreBoundary)
}

func isMJPEGClosingBoundary(line, coreBoundary string) bool {
	// e.g. "--BoundaryString--" or "----BoundaryString--"
	return strings.HasPrefix(line, "--") &&
		strings.HasSuffix(line, "--") &&
		strings.EqualFold(strings.Trim(line, "-"), coreBoundary)
}

func scanSingleJPEGMakerStream(br *bufio.Reader) ([]byte, error) {
	var out bytes.Buffer
	inJPEG := false
	var prev byte

	for out.Len() < maxMJPEGFrameBytes {
		b, err := br.ReadByte()
		if err != nil {
			return nil, err
		}
		if !inJPEG {
			if prev == 0xff && b == 0xd8 {
				inJPEG = true
				out.WriteByte(0xff)
				out.WriteByte(0xd8)
				prev = 0
				continue
			}
			prev = b
			continue
		}
		out.WriteByte(b)
		if prev == 0xff && b == 0xd9 {
			return out.Bytes(), nil
		}
		prev = b
	}
	return nil, errors.New("mjpeg frame exceeded maximum 16 MiB size without EOI marker")
}

func clampFloat(v, minV, maxV float64) float64 {
	if v < minV {
		return minV
	}
	if v > maxV {
		return maxV
	}
	return v
}

func summarizeText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 160 {
		return s[:160] + "..."
	}
	return s
}

// --- Headless Automation Helpers for WDAClient ---

// ScalePixelsToPoints ensures an active WDA session (warming logical window size if needed)
// and scales physical pixel coordinates (x, y) on a (screenW x screenH) display into logical UIKit points.
func (c *WDAClient) ScalePixelsToPoints(ctx context.Context, x, y, screenW, screenH int) (float64, float64) {
	_ = c.sessionID(ctx)
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	var sw, sh uint16
	if screenW > 0 && screenW <= 65535 {
		sw = uint16(screenW)
	}
	if screenH > 0 && screenH <= 65535 {
		sh = uint16(screenH)
	}
	return c.scaleToLogicalPoints(uint16(min(x, 65535)), uint16(min(y, 65535)), sw, sh)
}

// DoubleTap performs a double-tap gesture at logical point (ptX, ptY) via /session/{id}/wda/doubleTap (fallback two Taps).
func (c *WDAClient) DoubleTap(ctx context.Context, ptX, ptY float64) error {
	sid := url.PathEscape(c.sessionID(ctx))
	err := c.doJSON(ctx, http.MethodPost, "/session/"+sid+"/wda/doubleTap", map[string]any{
		"x": ptX,
		"y": ptY,
	}, nil)
	if err == nil {
		return nil
	}
	if tapErr := c.Tap(ctx, ptX, ptY); tapErr != nil {
		return tapErr
	}
	time.Sleep(60 * time.Millisecond)
	return c.Tap(ctx, ptX, ptY)
}

// ClearText clears text in the currently focused iOS input field via repeated backspace strokes.
func (c *WDAClient) ClearText(ctx context.Context) error {
	return c.SendKeys(ctx, strings.Repeat("\b", 32))
}

// PressKey maps AeroTest / Android keyCodes onto iOS WDA hardware button & keyboard actions.
func (c *WDAClient) PressKey(ctx context.Context, keyCode int) error {
	switch keyCode {
	case 3: // Home
		return c.Homescreen(ctx)
	case 4: // Back -> iOS left-edge swipe back gesture
		return c.SwipeBack(ctx)
	case 24: // VolumeUp
		return c.PressButton(ctx, "volumeUp")
	case 25: // VolumeDown
		return c.PressButton(ctx, "volumeDown")
	case 26: // Power
		return c.ToggleLock(ctx)
	case 187: // AppSwitch -> iOS App Switcher / Control Center
		return c.OpenAppSwitcherOrControlCenter(ctx)
	case 224: // Wakeup
		return c.Unlock(ctx)
	case 66: // Enter
		return c.SendKeys(ctx, "\n")
	case 67: // Backspace
		return c.SendKeys(ctx, "\b")
	default:
		return nil
	}
}

// Screenshot retrieves a live screenshot from WDA and returns base64-encoded image bytes.
func (c *WDAClient) Screenshot(ctx context.Context) (string, error) {
	jpegBytes, err := c.CaptureScreenshotJPEG(ctx)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(jpegBytes), nil
}

// LaunchApp launches an iOS app bundle via POST /session/{id}/wda/apps/launch.
func (c *WDAClient) LaunchApp(ctx context.Context, bundleID string) error {
	sid := url.PathEscape(c.sessionID(ctx))
	return c.doJSON(ctx, http.MethodPost, "/session/"+sid+"/wda/apps/launch", map[string]any{
		"bundleId": strings.TrimSpace(bundleID),
	}, nil)
}

// TerminateApp terminates an iOS app bundle via POST /session/{id}/wda/apps/terminate.
func (c *WDAClient) TerminateApp(ctx context.Context, bundleID string) error {
	sid := url.PathEscape(c.sessionID(ctx))
	return c.doJSON(ctx, http.MethodPost, "/session/"+sid+"/wda/apps/terminate", map[string]any{
		"bundleId": strings.TrimSpace(bundleID),
	}, nil)
}

// ActiveAppInfo queries lightweight `GET /wda/activeAppInfo` (falling back to `/session/{id}/wda/activeAppInfo`)
// without dumping the UIKit view tree, returning the foreground app `bundleId` and round-trip probe latency in ms.
func (c *WDAClient) ActiveAppInfo(ctx context.Context) (bundleID string, probeLatencyMs float64, err error) {
	pCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()

	var resp struct {
		BundleID string `json:"bundleId"`
		Value    struct {
			BundleID string `json:"bundleId"`
		} `json:"value"`
	}

	start := time.Now()
	err = c.doJSON(pCtx, http.MethodGet, "/wda/activeAppInfo", nil, &resp)
	elapsedMs := math.Round(float64(time.Since(start).Microseconds())/10.0) / 100.0
	if err != nil {
		if pCtx.Err() != nil {
			return "", 0, err
		}
		sid := url.PathEscape(c.sessionID(pCtx))
		startFallback := time.Now()
		if err2 := c.doJSON(pCtx, http.MethodGet, "/session/"+sid+"/wda/activeAppInfo", nil, &resp); err2 != nil {
			return "", 0, err
		}
		elapsedMs = math.Round(float64(time.Since(startFallback).Microseconds())/10.0) / 100.0
	}

	bid := strings.TrimSpace(resp.Value.BundleID)
	if bid == "" {
		bid = strings.TrimSpace(resp.BundleID)
	}
	return bid, elapsedMs, nil
}
