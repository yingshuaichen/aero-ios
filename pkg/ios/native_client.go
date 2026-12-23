package ios

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

// NativeAgentStatus describes the `/status` metadata reported by AeroTest-iOS-Agent (ATIA v2) on port 8100.
type NativeAgentStatus struct {
	Ready           bool     `json:"ready"`
	Engine          string   `json:"engine"`
	ProtocolVersion int      `json:"protocolVersion"`
	Message         string   `json:"message"`
	Capabilities    []string `json:"capabilities"`
	OSVersion       string   `json:"osVersion"`
	ScreenWidthPt   int      `json:"screenWidthPt"`
	ScreenHeightPt  int      `json:"screenHeightPt"`
}

// NativeAgentClient talks to AeroTest-iOS-Agent (ATIA v2) port 8100 HTTP automation/inspection surface
// over usbmuxd (or an explicit baseURL in tests), implementing ScreenProvider, TouchProvider, and UITreeProvider.
type NativeAgentClient struct {
	serial     string
	baseURL    string
	httpClient *http.Client
	physW      int
	physH      int

	mu      sync.RWMutex
	ptW     int
	ptH     int
	tracker *liveTouchState
}

// NewNativeAgentClient creates a client targeting AeroTest-iOS-Agent's port 8100 HTTP endpoint.
// When baseURL is empty and usbmux != nil, requests tunnel directly over usbmuxd to device port 8100.
func NewNativeAgentClient(serial string, usbmux *USBMuxClient, baseURL string, physW, physH int) *NativeAgentClient {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if physW <= 0 {
		physW = 750
	}
	if physH <= 0 {
		physH = 1334
	}
	tr := &http.Transport{
		MaxIdleConns:        8,
		IdleConnTimeout:     30 * time.Second,
		DisableCompression:  false,
		TLSHandshakeTimeout: 4 * time.Second,
	}
	if trimmed == "" {
		trimmed = "http://usbmuxd.local:8100"
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if usbmux != nil && strings.TrimSpace(serial) != "" {
				if conn, err := usbmux.DialSerialPort(ctx, serial, uint16(DefaultWDAPort)); err == nil {
					return conn, nil
				}
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", DefaultWDAPort))
		}
	}
	return &NativeAgentClient{
		serial:  strings.TrimSpace(serial),
		baseURL: trimmed,
		httpClient: &http.Client{
			Transport: tr,
			Timeout:   10 * time.Second,
		},
		physW:   physW,
		physH:   physH,
		tracker: newLiveTouchState(),
	}
}

func (c *NativeAgentClient) Name() string { return "atia-native" }

// ProbeStatus queries GET /status and confirms the remote server is specifically AeroTest-iOS-Agent (ATIA v2).
func (c *NativeAgentClient) ProbeStatus(ctx context.Context) (NativeAgentStatus, bool) {
	pCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()

	var env struct {
		SessionID string `json:"sessionId"`
		Value     struct {
			Ready           bool     `json:"ready"`
			Engine          string   `json:"engine"`
			ProtocolVersion int      `json:"protocolVersion"`
			Message         string   `json:"message"`
			Capabilities    []string `json:"capabilities"`
			OS              struct {
				Version string `json:"version"`
			} `json:"os"`
			ScreenSize struct {
				Width  int `json:"width"`
				Height int `json:"height"`
			} `json:"screenSize"`
		} `json:"value"`
	}
	if err := c.doJSON(pCtx, http.MethodGet, "/status", nil, &env); err != nil {
		return NativeAgentStatus{}, false
	}

	isATIA := strings.HasPrefix(strings.ToLower(env.Value.Engine), "atia") ||
		strings.HasPrefix(strings.ToLower(env.SessionID), "atia") ||
		strings.Contains(strings.ToLower(env.Value.Message), "aerotest-ios-agent")
	if !isATIA || !env.Value.Ready {
		return NativeAgentStatus{}, false
	}

	if env.Value.ScreenSize.Width > 0 && env.Value.ScreenSize.Height > 0 {
		c.mu.Lock()
		c.ptW = env.Value.ScreenSize.Width
		c.ptH = env.Value.ScreenSize.Height
		c.mu.Unlock()
	}

	return NativeAgentStatus{
		Ready:           env.Value.Ready,
		Engine:          env.Value.Engine,
		ProtocolVersion: env.Value.ProtocolVersion,
		Message:         env.Value.Message,
		Capabilities:    env.Value.Capabilities,
		OSVersion:       env.Value.OS.Version,
		ScreenWidthPt:   env.Value.ScreenSize.Width,
		ScreenHeightPt:  env.Value.ScreenSize.Height,
	}, true
}

func (c *NativeAgentClient) toPoints(ctx context.Context, px, py float64) (float64, float64) {
	c.mu.RLock()
	ptW, ptH := c.ptW, c.ptH
	c.mu.RUnlock()

	if ptW <= 0 || ptH <= 0 {
		var env struct {
			Value struct {
				ScreenSize struct {
					Width  int `json:"width"`
					Height int `json:"height"`
				} `json:"screenSize"`
			} `json:"value"`
		}
		if err := c.doJSON(ctx, http.MethodGet, "/wda/screen", nil, &env); err == nil && env.Value.ScreenSize.Width > 0 && env.Value.ScreenSize.Height > 0 {
			ptW = env.Value.ScreenSize.Width
			ptH = env.Value.ScreenSize.Height
			c.mu.Lock()
			c.ptW = ptW
			c.ptH = ptH
			c.mu.Unlock()
		}
	}

	if ptW <= 0 || ptH <= 0 || c.physW <= 0 || c.physH <= 0 {
		return px, py
	}
	return px * float64(ptW) / float64(c.physW), py * float64(ptH) / float64(c.physH)
}

// CaptureScreenshot fetches a PNG frame from ATIA v2 `GET /screenshot`.
func (c *NativeAgentClient) CaptureScreenshot(ctx context.Context) ([]byte, string, error) {
	var env struct {
		Value string `json:"value"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/screenshot", nil, &env); err != nil {
		return nil, "", fmt.Errorf("atia screenshot: %w", err)
	}
	if strings.TrimSpace(env.Value) == "" {
		return nil, "", errors.New("atia screenshot returned empty base64 value")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(env.Value))
	if err != nil {
		return nil, "", fmt.Errorf("atia screenshot decode base64: %w", err)
	}
	return raw, detectImageMIME(raw), nil
}

// DumpUIHierarchy fetches the foreground app hierarchy from ATIA v2 `GET /source?format=json`.
func (c *NativeAgentClient) DumpUIHierarchy(ctx context.Context, fallbackWidth, fallbackHeight int) (protocol.UIHierarchyResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/source?format=json", nil)
	if err != nil {
		return protocol.UIHierarchyResult{}, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return protocol.UIHierarchyResult{}, fmt.Errorf("atia dump ui: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return protocol.UIHierarchyResult{}, fmt.Errorf("atia dump ui HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return protocol.UIHierarchyResult{}, err
	}
	res, err := ParseWDAJSONSource(c.serial, raw, fallbackWidth, fallbackHeight)
	if err != nil {
		return protocol.UIHierarchyResult{}, err
	}
	res.DumpSource = protocol.UIDumpSourceATIA
	return res, nil
}

func (c *NativeAgentClient) Tap(ctx context.Context, x, y float64) error {
	ptX, ptY := c.toPoints(ctx, x, y)
	return c.postAction(ctx, map[string]any{"action": "tap", "x": ptX, "y": ptY})
}

func (c *NativeAgentClient) DoubleTap(ctx context.Context, x, y float64) error {
	ptX, ptY := c.toPoints(ctx, x, y)
	return c.postAction(ctx, map[string]any{"action": "doubleTap", "x": ptX, "y": ptY})
}

func (c *NativeAgentClient) LongPress(ctx context.Context, x, y float64, duration time.Duration) error {
	if duration <= 0 {
		duration = 800 * time.Millisecond
	}
	ptX, ptY := c.toPoints(ctx, x, y)
	return c.postAction(ctx, map[string]any{
		"action":     "longPress",
		"x":          ptX,
		"y":          ptY,
		"durationMs": int64(duration / time.Millisecond),
	})
}

func (c *NativeAgentClient) Drag(ctx context.Context, fromX, fromY, toX, toY float64, duration time.Duration) error {
	if duration <= 0 {
		duration = 300 * time.Millisecond
	}
	fx, fy := c.toPoints(ctx, fromX, fromY)
	tx, ty := c.toPoints(ctx, toX, toY)
	return c.postAction(ctx, map[string]any{
		"action":     "drag",
		"fromX":      fx,
		"fromY":      fy,
		"toX":        tx,
		"toY":        ty,
		"durationMs": int64(duration / time.Millisecond),
	})
}

func (c *NativeAgentClient) PressKey(ctx context.Context, keyCode uint32) error {
	return c.postAction(ctx, map[string]any{
		"action":  "pressKey",
		"keyCode": keyCode,
	})
}

func (c *NativeAgentClient) InputText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	return c.postAction(ctx, map[string]any{
		"action": "typeText",
		"text":   text,
	})
}

func (c *NativeAgentClient) ClearText(ctx context.Context) error {
	return c.postAction(ctx, map[string]any{
		"action": "clearText",
	})
}

func (c *NativeAgentClient) HandleLiveBinaryFrame(ctx context.Context, frameType protocol.FrameType, flags uint16, payload []byte) error {
	return dispatchBinaryFrameToTouchProvider(ctx, c, c.tracker, c.physW, c.physH, frameType, flags, payload)
}

func (c *NativeAgentClient) postAction(ctx context.Context, payload map[string]any) error {
	var resp struct {
		Value map[string]any `json:"value"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/atia/action", payload, &resp); err != nil {
		return fmt.Errorf("atia action %v: %w", payload["action"], err)
	}
	if errMsg, ok := resp.Value["error"].(string); ok && strings.TrimSpace(errMsg) != "" {
		return fmt.Errorf("atia action %v rejected: %s", payload["action"], errMsg)
	}
	return nil
}

func (c *NativeAgentClient) doJSON(ctx context.Context, method, path string, body any, out any) error {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}
	if out != nil && len(rawResp) > 0 {
		if err := json.Unmarshal(rawResp, out); err != nil {
			return err
		}
	}
	return nil
}
