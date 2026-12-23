package ios

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

const (
	DefaultWebKitProxyURL = "http://127.0.0.1:9222"
	webKitSocketName      = "ios_webkit_proxy"
	defaultWebKitEvalTTL  = 10 * time.Second
	maxWebKitCDPFrameSize = 16 << 20
)

var safeWebKitTargetIDRe = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)

func resolveWebKitProxyURL(explicit string) string {
	if s := strings.TrimRight(strings.TrimSpace(explicit), "/"); s != "" {
		return s
	}
	for _, key := range []string{"AERO_IOS_WEBKIT_PROXY_URL", "AEROTEST_IOS_WEBKIT_PROXY_URL"} {
		if env := strings.TrimRight(strings.TrimSpace(os.Getenv(key)), "/"); env != "" {
			return env
		}
	}
	return DefaultWebKitProxyURL
}

type rawWebKitTarget struct {
	ID                   string `json:"id"`
	AppID                string `json:"appId"`
	DeviceID             string `json:"deviceId"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	DevToolsFrontendURL  string `json:"devtoolsFrontendUrl"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func extractWebKitTargetID(rt rawWebKitTarget) string {
	id := strings.TrimSpace(rt.ID)
	if id == "" && rt.WebSocketDebuggerURL != "" {
		if idx := strings.LastIndexByte(rt.WebSocketDebuggerURL, '/'); idx >= 0 {
			id = strings.TrimSpace(rt.WebSocketDebuggerURL[idx+1:])
		}
	}
	return id
}

func fetchRawWebKitTargets(ctx context.Context, base string) ([]rawWebKitTarget, bool, error) {
	if _, err := protocol.ValidateCustomEndpointURL(base); err != nil {
		return nil, false, fmt.Errorf("webkit: blocked proxy URL: %w", err)
	}
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tr := newSSRFSafeTransport()
	defer tr.CloseIdleConnections()
	hc := &http.Client{Timeout: 2 * time.Second, Transport: tr}
	req, err := http.NewRequestWithContext(qCtx, http.MethodGet, base+"/json", nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("webkit proxy /json HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, false, err
	}
	var raw []rawWebKitTarget
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

// ListWebViews queries a local iOS WebKit Debug Proxy (`ios_webkit_debug_proxy`) for
// inspectable Safari / WKWebView pages on `serial`. Returns an empty slice when no proxy is running.
func ListWebViews(ctx context.Context, serial, proxyBaseURL string) ([]protocol.WebViewTarget, error) {
	base := resolveWebKitProxyURL(proxyBaseURL)
	raw, ok, _ := fetchRawWebKitTargets(ctx, base)
	if !ok {
		return []protocol.WebViewTarget{}, nil
	}
	serialTrim := strings.TrimSpace(serial)
	out := make([]protocol.WebViewTarget, 0, len(raw))
	for _, rt := range raw {
		devID := strings.TrimSpace(rt.DeviceID)
		if devID != "" && serialTrim != "" && !strings.EqualFold(devID, serialTrim) {
			continue
		}
		id := extractWebKitTargetID(rt)
		if id == "" {
			continue
		}
		typ := strings.TrimSpace(rt.Type)
		if typ == "" {
			typ = "page"
		}
		out = append(out, protocol.WebViewTarget{
			ID:                   id,
			SocketName:           webKitSocketName,
			PackageName:          strings.TrimSpace(rt.AppID),
			Type:                 typ,
			Title:                rt.Title,
			URL:                  rt.URL,
			DevToolsFrontendURL:  rt.DevToolsFrontendURL,
			WebSocketDebuggerURL: rt.WebSocketDebuggerURL,
			Inspectable:          true,
		})
	}
	return out, nil
}

// EvalWebViewJS evaluates JavaScript inside an inspectable iOS WKWebView / Safari page target.
func EvalWebViewJS(ctx context.Context, serial, proxyBaseURL, targetID, expression string) (protocol.WebViewEvalResult, error) {
	tid := strings.TrimSpace(targetID)
	if tid == "" || tid == "." || tid == ".." || strings.Contains(tid, "..") || !safeWebKitTargetIDRe.MatchString(tid) {
		return protocol.WebViewEvalResult{}, fmt.Errorf("webkit: invalid targetId %q", targetID)
	}
	expr := strings.TrimSpace(expression)
	if expr == "" {
		return protocol.WebViewEvalResult{}, errors.New("webkit: expression must not be empty")
	}

	base := resolveWebKitProxyURL(proxyBaseURL)
	if _, err := protocol.ValidateCustomEndpointURL(base); err != nil {
		return protocol.WebViewEvalResult{}, fmt.Errorf("webkit: blocked proxy URL: %w", err)
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" {
		return protocol.WebViewEvalResult{}, errors.New("webkit: invalid proxy URL")
	}

	// Verify target ownership if deviceId metadata is exposed by the proxy, and prefer its exact ws URL if safe.
	discoveredWSURL := ""
	if raw, ok, _ := fetchRawWebKitTargets(ctx, base); ok {
		found := false
		for _, rt := range raw {
			if extractWebKitTargetID(rt) != tid {
				continue
			}
			found = true
			if devID := strings.TrimSpace(rt.DeviceID); devID != "" && strings.TrimSpace(serial) != "" && !strings.EqualFold(devID, strings.TrimSpace(serial)) {
				return protocol.WebViewEvalResult{}, fmt.Errorf("webkit: target %q belongs to device %q, not %q", tid, devID, serial)
			}
			if cand := strings.TrimSpace(rt.WebSocketDebuggerURL); cand != "" {
				if cu, uErr := url.Parse(cand); uErr == nil && (cu.Scheme == "ws" || cu.Scheme == "wss") && strings.EqualFold(cu.Hostname(), parsed.Hostname()) {
					discoveredWSURL = cand
				}
			}
		}
		if !found {
			return protocol.WebViewEvalResult{}, fmt.Errorf("webkit: target %q not found on proxy %s", tid, base)
		}
	}

	eCtx, cancel := context.WithTimeout(ctx, defaultWebKitEvalTTL)
	defer cancel()

	wsScheme := "ws"
	if parsed.Scheme == "https" || parsed.Scheme == "wss" {
		wsScheme = "wss"
	}
	wsURL := discoveredWSURL
	if wsURL == "" {
		wsURL = fmt.Sprintf("%s://%s/devtools/page/%s", wsScheme, parsed.Host, tid)
	}
	tr := newSSRFSafeTransport()
	defer tr.CloseIdleConnections()
	conn, _, err := websocket.Dial(eCtx, wsURL, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: tr},
	})
	if err != nil {
		return protocol.WebViewEvalResult{}, fmt.Errorf("webkit: dial %s: %w", wsURL, err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxWebKitCDPFrameSize)

	reqBytes, _ := json.Marshal(map[string]any{
		"id":     1,
		"method": "Runtime.evaluate",
		"params": map[string]any{
			"expression":    expr,
			"returnByValue": true,
			"awaitPromise":  true,
		},
	})
	if err := conn.Write(eCtx, websocket.MessageText, reqBytes); err != nil {
		return protocol.WebViewEvalResult{}, fmt.Errorf("webkit: send Runtime.evaluate: %w", err)
	}

	for {
		_, data, err := conn.Read(eCtx)
		if err != nil {
			return protocol.WebViewEvalResult{}, fmt.Errorf("webkit: read CDP response: %w", err)
		}
		var env struct {
			ID     int `json:"id"`
			Result struct {
				Result struct {
					Type        string          `json:"type"`
					Value       json.RawMessage `json:"value"`
					Description string          `json:"description"`
				} `json:"result"`
				ExceptionDetails *struct {
					Text      string `json:"text"`
					Exception *struct {
						Description string `json:"description"`
					} `json:"exception"`
				} `json:"exceptionDetails"`
			} `json:"result"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &env); err != nil || env.ID != 1 {
			continue
		}
		if env.Error != nil {
			return protocol.WebViewEvalResult{Result: env.Error.Message, IsError: true}, nil
		}
		if env.Result.ExceptionDetails != nil {
			msg := env.Result.ExceptionDetails.Text
			if env.Result.ExceptionDetails.Exception != nil && env.Result.ExceptionDetails.Exception.Description != "" {
				msg = env.Result.ExceptionDetails.Exception.Description
			}
			return protocol.WebViewEvalResult{Result: msg, Type: "exception", IsError: true}, nil
		}
		r := env.Result.Result
		valStr := r.Description
		if len(r.Value) > 0 && string(r.Value) != "null" {
			var s string
			if json.Unmarshal(r.Value, &s) == nil {
				valStr = s
			} else {
				valStr = string(r.Value)
			}
		}
		return protocol.WebViewEvalResult{Result: valStr, Type: r.Type}, nil
	}
}
