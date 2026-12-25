package ios

import (
	"bytes"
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
	DefaultWebKitProxyURL            = "http://127.0.0.1:9222"
	webKitSocketName                 = "ios_webkit_proxy"
	defaultWebKitEvalTTL             = 10 * time.Second
	maxWebKitCDPFrameSize            = 16 << 20 // 16 MiB
	maxWebKitCDPCommandResultBytes   = 2 << 20  // 2 MiB bounded CDP response payload
)

var safeWebKitTargetIDRe = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)

func validateWebKitTargetID(targetID string) (string, error) {
	tid := strings.TrimSpace(targetID)
	if tid == "" || tid == "." || tid == ".." || strings.Contains(tid, "..") || !safeWebKitTargetIDRe.MatchString(tid) {
		return "", fmt.Errorf("webkit: invalid targetId %q", targetID)
	}
	return tid, nil
}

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

// DialWebViewCDPTarget dials an iOS WebKit Debug Proxy WebSocket endpoint (`ws://<proxyHost>/devtools/page/<targetID>`),
// enforcing SSRF validation and verifying that targetID belongs to serial when deviceId metadata is exposed.
func DialWebViewCDPTarget(ctx context.Context, serial, proxyBaseURL, targetID string) (*websocket.Conn, error) {
	tid, err := validateWebKitTargetID(targetID)
	if err != nil {
		return nil, err
	}
	base := resolveWebKitProxyURL(proxyBaseURL)
	if _, err := protocol.ValidateCustomEndpointURL(base); err != nil {
		return nil, fmt.Errorf("webkit: blocked proxy URL: %w", err)
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" {
		return nil, errors.New("webkit: invalid proxy URL")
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
				return nil, fmt.Errorf("webkit: target %q belongs to device %q, not %q", tid, devID, serial)
			}
			if cand := strings.TrimSpace(rt.WebSocketDebuggerURL); cand != "" {
				if cu, uErr := url.Parse(cand); uErr == nil && (cu.Scheme == "ws" || cu.Scheme == "wss") && strings.EqualFold(cu.Hostname(), parsed.Hostname()) {
					discoveredWSURL = cand
				}
			}
		}
		if !found {
			return nil, fmt.Errorf("webkit: target %q not found on proxy %s", tid, base)
		}
	}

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
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: tr},
	})
	if err != nil {
		return nil, fmt.Errorf("webkit: dial %s: %w", wsURL, err)
	}
	conn.SetReadLimit(maxWebKitCDPFrameSize)
	return conn, nil
}

// EvalWebViewJS evaluates JavaScript inside an inspectable iOS WKWebView / Safari page target.
// Also supports `__cdp__:Page.reload` / `Page.reload` and `__cdp__:Page.navigate:<url>` shortcuts.
func EvalWebViewJS(ctx context.Context, serial, proxyBaseURL, targetID, expression string) (protocol.WebViewEvalResult, error) {
	expr := strings.TrimSpace(expression)
	if expr == "" {
		return protocol.WebViewEvalResult{}, errors.New("webkit: expression must not be empty")
	}

	eCtx, cancel := context.WithTimeout(ctx, defaultWebKitEvalTTL)
	defer cancel()

	conn, err := DialWebViewCDPTarget(eCtx, serial, proxyBaseURL, targetID)
	if err != nil {
		return protocol.WebViewEvalResult{}, err
	}
	defer conn.CloseNow()

	return evalOverWebKitCDPConn(eCtx, conn, expression)
}

// ExecuteWebViewCDPCommand dials an iOS WebKit Debug Proxy WebSocket target and executes a single structured
// CDP / WebKit Inspector JSON-RPC command (with optional pre-enabled domains).
func ExecuteWebViewCDPCommand(
	ctx context.Context,
	serial string,
	proxyBaseURL string,
	targetID string,
	method string,
	params json.RawMessage,
	preEnableDomains []string,
) (protocol.WebViewCDPCommandResult, error) {
	if err := validateWebKitCDPCommandArgs(method, params, preEnableDomains); err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	cCtx, cancel := context.WithTimeout(ctx, defaultWebKitEvalTTL)
	defer cancel()

	conn, err := DialWebViewCDPTarget(cCtx, serial, proxyBaseURL, targetID)
	if err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	defer conn.CloseNow()

	return executeWebKitCDPCommandOverConn(cCtx, conn, strings.TrimSpace(method), params, preEnableDomains)
}

type webKitEvalRPCResponse struct {
	ID    int `json:"id"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Result struct {
		FrameID string `json:"frameId,omitempty"`
		Result  struct {
			Type        string          `json:"type"`
			Subtype     string          `json:"subtype,omitempty"`
			ClassName   string          `json:"className,omitempty"`
			Description string          `json:"description,omitempty"`
			Value       json.RawMessage `json:"value,omitempty"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
				Value       any    `json:"value"`
			} `json:"exception,omitempty"`
		} `json:"exceptionDetails,omitempty"`
	} `json:"result"`
}

func evalOverWebKitCDPConn(ctx context.Context, conn *websocket.Conn, expression string) (protocol.WebViewEvalResult, error) {
	trimmed := strings.TrimSpace(expression)
	if trimmed == "" {
		return protocol.WebViewEvalResult{}, errors.New("webkit: expression must not be empty")
	}

	const reqID = 1
	var rpcReq map[string]any
	switch {
	case trimmed == "__cdp__:Page.reload" || trimmed == "Page.reload":
		rpcReq = map[string]any{"id": reqID, "method": "Page.reload", "params": map[string]any{}}
	case strings.HasPrefix(trimmed, "__cdp__:Page.navigate:"):
		navURL := strings.TrimSpace(strings.TrimPrefix(trimmed, "__cdp__:Page.navigate:"))
		rpcReq = map[string]any{"id": reqID, "method": "Page.navigate", "params": map[string]any{"url": navURL}}
	default:
		rpcReq = map[string]any{
			"id":     reqID,
			"method": "Runtime.evaluate",
			"params": map[string]any{
				"expression":    expression,
				"returnByValue": true,
				"awaitPromise":  true,
				"userGesture":   true,
			},
		}
	}

	reqBytes, err := json.Marshal(rpcReq)
	if err != nil {
		return protocol.WebViewEvalResult{}, err
	}
	if err := conn.Write(ctx, websocket.MessageText, reqBytes); err != nil {
		return protocol.WebViewEvalResult{}, fmt.Errorf("webkit: write CDP request: %w", err)
	}

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return protocol.WebViewEvalResult{}, fmt.Errorf("webkit: read CDP response: %w", err)
		}
		var env webKitEvalRPCResponse
		if err := json.Unmarshal(data, &env); err != nil || env.ID != reqID {
			continue
		}
		if env.Error != nil {
			return protocol.WebViewEvalResult{Result: env.Error.Message, Type: "error", IsError: true}, nil
		}
		if ex := env.Result.ExceptionDetails; ex != nil {
			detail := strings.TrimSpace(ex.Text)
			if ex.Exception != nil && strings.TrimSpace(ex.Exception.Description) != "" {
				if detail != "" && !strings.Contains(ex.Exception.Description, detail) {
					detail = detail + ": " + strings.TrimSpace(ex.Exception.Description)
				} else {
					detail = strings.TrimSpace(ex.Exception.Description)
				}
			}
			if detail == "" {
				detail = "Uncaught JavaScript exception"
			}
			return protocol.WebViewEvalResult{Result: detail, Type: "exception", IsError: true}, nil
		}
		if rpcReq["method"] != "Runtime.evaluate" {
			if env.Result.FrameID != "" {
				return protocol.WebViewEvalResult{Result: env.Result.FrameID, Type: "navigation", IsError: false}, nil
			}
			return protocol.WebViewEvalResult{Result: "ok", Type: "command", IsError: false}, nil
		}
		r := env.Result.Result
		return formatWebKitCDPRemoteObject(r.Type, r.Subtype, r.Description, r.Value), nil
	}
}

func formatWebKitCDPRemoteObject(typ, subtype, desc string, rawVal json.RawMessage) protocol.WebViewEvalResult {
	if typ == "undefined" {
		return protocol.WebViewEvalResult{Result: "undefined", Type: "undefined"}
	}
	if subtype == "null" {
		return protocol.WebViewEvalResult{Result: "null", Type: "null"}
	}
	trimmed := bytes.TrimSpace(rawVal)
	if len(trimmed) > 0 {
		if typ == "string" && trimmed[0] == '"' {
			var s string
			if err := json.Unmarshal(trimmed, &s); err == nil {
				return protocol.WebViewEvalResult{Result: s, Type: typ}
			}
		}
		var pretty bytes.Buffer
		if (trimmed[0] == '{' || trimmed[0] == '[') && json.Indent(&pretty, trimmed, "", "  ") == nil {
			return protocol.WebViewEvalResult{Result: pretty.String(), Type: typ}
		}
		return protocol.WebViewEvalResult{Result: string(trimmed), Type: typ}
	}
	if desc != "" {
		return protocol.WebViewEvalResult{Result: desc, Type: typ}
	}
	return protocol.WebViewEvalResult{Result: "", Type: typ}
}

func validateWebKitCDPCommandArgs(method string, params json.RawMessage, preEnableDomains []string) error {
	if err := protocol.ValidateCDPMethod(method); err != nil {
		return fmt.Errorf("webkit: %w", err)
	}
	if len(preEnableDomains) > protocol.MaxCDPPreEnableDomains {
		return fmt.Errorf("webkit: too many preEnableDomains (%d > %d)", len(preEnableDomains), protocol.MaxCDPPreEnableDomains)
	}
	for _, d := range preEnableDomains {
		if err := protocol.ValidateCDPDomain(d); err != nil {
			return fmt.Errorf("webkit: %w", err)
		}
	}
	trimmed := bytes.TrimSpace(params)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if !json.Valid(trimmed) || trimmed[0] != '{' {
			return errors.New("webkit: CDP params must be a valid JSON object")
		}
	}
	return nil
}

type rawWebKitCDPCommandRPCResponse struct {
	ID    int `json:"id"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

func sendSingleWebKitCDPJSONRPC(
	ctx context.Context,
	conn *websocket.Conn,
	reqID int,
	method string,
	params json.RawMessage,
) (rawWebKitCDPCommandRPCResponse, error) {
	p := bytes.TrimSpace(params)
	if len(p) == 0 || bytes.Equal(p, []byte("null")) {
		p = json.RawMessage("{}")
	}
	rawReq, err := json.Marshal(struct {
		ID     int             `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}{
		ID:     reqID,
		Method: method,
		Params: p,
	})
	if err != nil {
		return rawWebKitCDPCommandRPCResponse{}, err
	}
	if err := conn.Write(ctx, websocket.MessageText, rawReq); err != nil {
		return rawWebKitCDPCommandRPCResponse{}, fmt.Errorf("webkit: write CDP command %s: %w", method, err)
	}
	for {
		_, msgBytes, err := conn.Read(ctx)
		if err != nil {
			return rawWebKitCDPCommandRPCResponse{}, fmt.Errorf("webkit: read CDP response for %s: %w", method, err)
		}
		var resp rawWebKitCDPCommandRPCResponse
		if err := json.Unmarshal(msgBytes, &resp); err != nil {
			continue
		}
		if resp.ID != reqID {
			continue
		}
		return resp, nil
	}
}

func executeWebKitCDPCommandOverConn(
	ctx context.Context,
	conn *websocket.Conn,
	method string,
	params json.RawMessage,
	preEnableDomains []string,
) (protocol.WebViewCDPCommandResult, error) {
	nextID := 1
	seenDomain := make(map[string]bool, len(preEnableDomains))
	for _, rawDom := range preEnableDomains {
		dom := strings.TrimSpace(rawDom)
		if dom == "" || seenDomain[dom] {
			continue
		}
		seenDomain[dom] = true
		_, err := sendSingleWebKitCDPJSONRPC(ctx, conn, nextID, dom+".enable", json.RawMessage("{}"))
		nextID++
		if err != nil {
			return protocol.WebViewCDPCommandResult{}, err
		}
	}

	resp, err := sendSingleWebKitCDPJSONRPC(ctx, conn, nextID, method, params)
	if err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	if resp.Error != nil {
		return protocol.WebViewCDPCommandResult{
			Method:       method,
			IsError:      true,
			ErrorCode:    resp.Error.Code,
			ErrorMessage: resp.Error.Message,
		}, nil
	}
	if len(resp.Result) > maxWebKitCDPCommandResultBytes {
		return protocol.WebViewCDPCommandResult{
			Method:       method,
			IsError:      true,
			ErrorMessage: fmt.Sprintf("CDP result exceeded maximum size (%d bytes > %d bytes)", len(resp.Result), maxWebKitCDPCommandResultBytes),
		}, nil
	}
	resCopy := bytes.TrimSpace(resp.Result)
	if len(resCopy) == 0 {
		resCopy = json.RawMessage("{}")
	}
	return protocol.WebViewCDPCommandResult{
		Method:  method,
		Result:  append(json.RawMessage(nil), resCopy...),
		IsError: false,
	}, nil
}
