package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/ios"
	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

const (
	MCPProtocolVersion        = "2024-11-05"
	maxStdioLineBytes         = 32 << 20
	maxPushFileBase64Decoded  = 20 << 20 // 20 MiB decoded cap (matches pull_file)
)

// Backend defines the iOS operations invoked by the built-in MCP Server.
// `*ios.Manager` implements Backend directly; unit tests can supply a lightweight fake.
type Backend interface {
	DiscoverDevices(ctx context.Context) ([]protocol.DeviceSnapshot, error)
	InspectControlStatus(ctx context.Context, serial string) (protocol.IOSControlStatus, error)
	Screenshot(ctx context.Context, serial string) ([]byte, string, error)
	DumpUI(ctx context.Context, serial string) (protocol.UIHierarchyResult, error)
	TapRef(ctx context.Context, serial, ref, expectedSnapshotID string) (protocol.CompactUIElement, error)
	ExecuteAction(ctx context.Context, pl protocol.AutomationActionPayload) (protocol.AutomationActionResult, error)
	ListApps(ctx context.Context, serial string, includeSystem bool) ([]protocol.AppPackageInfo, error)
	InstallApp(ctx context.Context, serial, localPath string) error
	LaunchApp(ctx context.Context, serial, bundleID string) error
	TerminateApp(ctx context.Context, serial, bundleID string) error
	UninstallApp(ctx context.Context, serial, bundleID string) error
	DumpLogs(ctx context.Context, serial string, maxLines int, window time.Duration) ([]string, error)
	ListFiles(ctx context.Context, serial, remoteDir string) ([]string, error)
	PushFile(ctx context.Context, serial, localPath, targetDir string) (protocol.FilePushResult, error)
	PullFile(ctx context.Context, serial, remotePath string) ([]byte, error)
	ListCrashes(ctx context.Context, serial string, maxItems int) ([]ios.CrashReportSummary, error)
	ReadCrash(ctx context.Context, serial, name string) (string, error)
	ListWebViews(ctx context.Context, serial, proxyURL string) ([]protocol.WebViewTarget, error)
	EvalWebViewJS(ctx context.Context, serial, proxyURL, targetID, expression string) (protocol.WebViewEvalResult, error)
	WDAStatus(ctx context.Context, serial string) (protocol.IOSWDAStatus, error)
	LaunchWDA(ctx context.Context, pl protocol.IOSWDALaunchPayload) (protocol.IOSWDALaunchResult, error)
	Doctor(ctx context.Context) []ios.DoctorReportItem
}

type RPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type RPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type ToolContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

type ToolCallResult struct {
	Content []ToolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// Server serves aero-ios MCP tools over both headless stdio (`aero-ios mcp`) and
// Streamable HTTP (`POST /api/v1/mcp`).
type Server struct {
	version string
	backend Backend
	tools   []ToolDefinition
}

// NewServer constructs an iOS MCP Server backed by `backend`.
func NewServer(version string, backend Backend) *Server {
	if strings.TrimSpace(version) == "" {
		version = "0.3.3"
	}
	return &Server{
		version: version,
		backend: backend,
		tools:   buildToolCatalog(),
	}
}

// Tools returns the full list of built-in iOS MCP tools.
func (s *Server) Tools() []ToolDefinition {
	out := make([]ToolDefinition, len(s.tools))
	copy(out, s.tools)
	return out
}

// HandleRPC processes one JSON-RPC 2.0 MCP request. Returns (nil, nil) for notifications.
func (s *Server) HandleRPC(ctx context.Context, req RPCRequest) (*RPCResponse, error) {
	isNotification := len(bytes.TrimSpace(req.ID)) == 0
	resp := func(result any) *RPCResponse {
		if isNotification {
			return nil
		}
		return &RPCResponse{JSONRPC: "2.0", ID: normalizeID(req.ID), Result: result}
	}
	fail := func(code int, msg string) *RPCResponse {
		if isNotification {
			return nil
		}
		return &RPCResponse{JSONRPC: "2.0", ID: normalizeID(req.ID), Error: &RPCError{Code: code, Message: msg}}
	}

	switch strings.TrimSpace(req.Method) {
	case "initialize":
		return resp(map[string]any{
			"protocolVersion": MCPProtocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    "aero-ios",
				"version": s.version,
			},
		}), nil
	case "notifications/initialized", "notifications/cancelled":
		return nil, nil
	case "ping":
		return resp(map[string]any{}), nil
	case "tools/list":
		return resp(map[string]any{"tools": s.tools}), nil
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return fail(-32602, "invalid tools/call params: "+err.Error()), nil
		}
		result := s.callTool(ctx, strings.TrimSpace(params.Name), params.Arguments)
		return resp(result), nil
	default:
		return fail(-32601, fmt.Sprintf("method not found: %s", req.Method)), nil
	}
}

// ServeStdio runs a headless line-delimited JSON-RPC 2.0 MCP server directly over stdin/stdout.
func (s *Server) ServeStdio(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error {
	if stdin == nil || stdout == nil {
		return errors.New("mcp: stdin and stdout must not be nil")
	}
	if stderr == nil {
		stderr = io.Discard
	}
	br := bufio.NewReaderSize(stdin, 64*1024)
	outW := bufio.NewWriter(stdout)
	defer outW.Flush()

	for {
		if ctx.Err() != nil {
			return nil
		}
		line, readErr := readLineBounded(br, maxStdioLineBytes)
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var req RPCRequest
			if err := json.Unmarshal(trimmed, &req); err != nil {
				errResp := &RPCResponse{
					JSONRPC: "2.0",
					ID:      json.RawMessage("null"),
					Error:   &RPCError{Code: -32700, Message: "parse error: " + err.Error()},
				}
				_ = writeSingleLineJSON(outW, errResp)
			} else {
				resp, _ := s.HandleRPC(ctx, req)
				if resp != nil {
					if err := writeSingleLineJSON(outW, resp); err != nil {
						return err
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			_, _ = fmt.Fprintf(stderr, "[aero-ios mcp] read error: %v\n", readErr)
			return readErr
		}
	}
}

// ServeHTTP handles Streamable HTTP MCP requests (`POST /api/v1/mcp`).
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxStdioLineBytes))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	var req RPCRequest
	if err := json.Unmarshal(bytes.TrimSpace(body), &req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(RPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &RPCError{Code: -32700, Message: "parse error: " + err.Error()},
		})
		return
	}
	resp, _ := s.HandleRPC(r.Context(), req)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) callTool(ctx context.Context, name string, args map[string]any) ToolCallResult {
	if s.backend == nil {
		return errToolResult("backend is not configured")
	}
	if args == nil {
		args = map[string]any{}
	}
	serial := firstNonEmptyStr(strArg(args, "serial"), strArg(args, "udid"), strArg(args, "deviceId"))

	switch name {
	case "list_devices":
		list, err := s.backend.DiscoverDevices(ctx)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"devices": list, "count": len(list)})

	case "doctor":
		return jsonToolResult(map[string]any{"checks": s.backend.Doctor(ctx)})

	case "get_device_status":
		st, err := s.backend.InspectControlStatus(ctx, serial)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(st)

	case "capture_screenshot":
		raw, mime, err := s.backend.Screenshot(ctx, serial)
		if err != nil {
			return errToolResult(err.Error())
		}
		if mime == "" {
			mime = "image/png"
		}
		return ToolCallResult{
			Content: []ToolContent{
				{Type: "image", Data: base64.StdEncoding.EncodeToString(raw), MimeType: mime},
				{Type: "text", Text: fmt.Sprintf("Captured %d bytes (%s)", len(raw), mime)},
			},
		}

	case "dump_ui_hierarchy":
		tree, err := s.backend.DumpUI(ctx, serial)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{
			"serial":          tree.Serial,
			"width":           tree.Width,
			"height":          tree.Height,
			"dumpSource":      tree.DumpSource,
			"snapshotId":      tree.SnapshotID,
			"compactElements": tree.CompactElements,
		})

	case "tap":
		ref := strArg(args, "ref")
		expectedSnap := strArg(args, "expectedSnapshotId")
		if ref != "" {
			el, err := s.backend.TapRef(ctx, serial, ref, expectedSnap)
			if err != nil {
				if errors.Is(err, ios.ErrStaleSnapshot) {
					return errToolResult("STALE_SNAPSHOT: " + err.Error() + " — call dump_ui_hierarchy to refresh refs before tapping.")
				}
				return errToolResult(err.Error())
			}
			return jsonToolResult(map[string]any{"ok": true, "tapped": el})
		}
		x, hasX := intArg(args, "x")
		y, hasY := intArg(args, "y")
		if !hasX || !hasY {
			return errToolResult("provide either `ref` (e.g. \"#E1\") or (`x`, `y`) coordinates")
		}
		res, err := s.backend.ExecuteAction(ctx, protocol.AutomationActionPayload{
			Serial: serial,
			Action: protocol.AutomationActionTap,
			X:      x,
			Y:      y,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "x": x, "y": y, "message": res.Message})

	case "long_press":
		x, hasX := intArg(args, "x")
		y, hasY := intArg(args, "y")
		dur, _ := intArg(args, "durationMs")
		if dur <= 0 {
			dur = 800
		}
		if !hasX || !hasY {
			return errToolResult("long_press requires `x` and `y`")
		}
		res, err := s.backend.ExecuteAction(ctx, protocol.AutomationActionPayload{
			Serial:     serial,
			Action:     protocol.AutomationActionLongPress,
			X:          x,
			Y:          y,
			DurationMs: dur,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "message": res.Message})

	case "swipe":
		x1, ok1 := intArg(args, "startX")
		y1, ok2 := intArg(args, "startY")
		x2, ok3 := intArg(args, "endX")
		y2, ok4 := intArg(args, "endY")
		dur, _ := intArg(args, "durationMs")
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return errToolResult("swipe requires startX, startY, endX, endY")
		}
		if dur <= 0 {
			dur = 300
		}
		res, err := s.backend.ExecuteAction(ctx, protocol.AutomationActionPayload{
			Serial:     serial,
			Action:     protocol.AutomationActionSwipe,
			X:          x1,
			Y:          y1,
			EndX:       x2,
			EndY:       y2,
			DurationMs: dur,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "message": res.Message})

	case "input_text":
		text, _ := args["text"].(string)
		if text == "" {
			return errToolResult("text must not be empty")
		}
		expectedSnap := strArg(args, "expectedSnapshotId")
		if ref := strArg(args, "ref"); ref != "" {
			if _, err := s.backend.TapRef(ctx, serial, ref, expectedSnap); err != nil {
				if errors.Is(err, ios.ErrStaleSnapshot) {
					return errToolResult("STALE_SNAPSHOT: " + err.Error())
				}
				return errToolResult(err.Error())
			}
		} else if expectedSnap != "" {
			fresh, err := s.backend.DumpUI(ctx, serial)
			if err != nil {
				return errToolResult(err.Error())
			}
			if fresh.SnapshotID != expectedSnap {
				return errToolResult(fmt.Sprintf("STALE_SNAPSHOT: expected %s, current is %s", expectedSnap, fresh.SnapshotID))
			}
		}
		res, err := s.backend.ExecuteAction(ctx, protocol.AutomationActionPayload{
			Serial: serial,
			Action: protocol.AutomationActionInputText,
			Text:   text,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "message": res.Message})

	case "press_key":
		key := strings.ToLower(strArg(args, "key"))
		var code int
		switch key {
		case "home":
			code = 3
		case "volume_up", "volumeup", "vol_up":
			code = 24
		case "volume_down", "volumedown", "vol_down":
			code = 25
		case "lock", "power":
			code = 26
		case "enter", "return":
			code = 66
		case "backspace", "delete", "del":
			code = 67
		case "":
			if n, ok := intArg(args, "keyCode"); ok {
				code = n
			} else {
				code = 3
			}
		default:
			if n, ok := intArg(args, "keyCode"); ok {
				code = n
			} else {
				return errToolResult(fmt.Sprintf("unsupported iOS key %q (expected home, volume_up, volume_down, lock, enter, backspace, or integer keyCode)", key))
			}
		}
		res, err := s.backend.ExecuteAction(ctx, protocol.AutomationActionPayload{
			Serial:  serial,
			Action:  protocol.AutomationActionKeyEvent,
			KeyCode: code,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "keyCode": code, "message": res.Message})

	case "list_apps":
		includeSys, _ := args["includeSystem"].(bool)
		apps, err := s.backend.ListApps(ctx, serial, includeSys)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"apps": apps, "count": len(apps)})

	case "install_app":
		p := strArg(args, "filePath")
		if p == "" {
			return errToolResult("filePath (.ipa or .app path) is required")
		}
		if err := s.backend.InstallApp(ctx, serial, p); err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "filePath": p})

	case "launch_app":
		b := strArg(args, "bundleId")
		if b == "" {
			return errToolResult("bundleId is required")
		}
		if err := s.backend.LaunchApp(ctx, serial, b); err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "bundleId": b})

	case "terminate_app":
		b := strArg(args, "bundleId")
		if b == "" {
			return errToolResult("bundleId is required")
		}
		if err := s.backend.TerminateApp(ctx, serial, b); err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "bundleId": b})

	case "uninstall_app":
		b := strArg(args, "bundleId")
		if b == "" {
			return errToolResult("bundleId is required")
		}
		if err := s.backend.UninstallApp(ctx, serial, b); err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "bundleId": b})

	case "read_device_logs":
		maxLines, _ := intArg(args, "maxLines")
		if maxLines <= 0 {
			maxLines = 100
		}
		lines, err := s.backend.DumpLogs(ctx, serial, maxLines, 2*time.Second)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"lines": lines, "count": len(lines)})

	case "list_files":
		dir := strArg(args, "path")
		entries, err := s.backend.ListFiles(ctx, serial, dir)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"path": dir, "entries": entries})

	case "push_file":
		localPath := strArg(args, "localPath")
		b64 := firstNonEmptyStr(strArg(args, "base64"), strArg(args, "dataBase64"))
		targetDir := firstNonEmptyStr(strArg(args, "targetDir"), strArg(args, "remoteDir"))
		if targetDir != "" && (strings.Contains(targetDir, "..") || strings.ContainsAny(targetDir, "\x00\r\n")) {
			return errToolResult("push_file targetDir must not contain '..' or control characters")
		}
		if localPath == "" && b64 == "" {
			return errToolResult("push_file requires either `localPath` or `base64`")
		}
		if localPath != "" {
			if strings.ContainsAny(localPath, "\x00\r\n") {
				return errToolResult("push_file localPath must not contain control characters")
			}
			if info, statErr := os.Lstat(localPath); statErr == nil {
				if !info.Mode().IsRegular() {
					return errToolResult("push_file localPath must be a regular non-symlink file")
				}
			}
			res, err := s.backend.PushFile(ctx, serial, localPath, targetDir)
			if err != nil {
				return errToolResult(err.Error())
			}
			return jsonToolResult(res)
		}
		if len(b64) > base64.StdEncoding.EncodedLen(maxPushFileBase64Decoded)+4 {
			return errToolResult(fmt.Sprintf("push_file base64 payload exceeds maximum decoded size (%d bytes)", maxPushFileBase64Decoded))
		}
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return errToolResult("push_file invalid base64 payload: " + err.Error())
		}
		if len(decoded) > maxPushFileBase64Decoded {
			return errToolResult(fmt.Sprintf("push_file decoded payload exceeds maximum size (%d bytes)", maxPushFileBase64Decoded))
		}
		fileName := strArg(args, "fileName")
		if fileName == "" {
			fileName = "upload.bin"
		}
		if fileName == "." || fileName == ".." || strings.Contains(fileName, "..") || strings.ContainsAny(fileName, `/\`+"\x00\r\n") {
			return errToolResult(fmt.Sprintf("push_file invalid fileName %q", fileName))
		}
		tmpDir, err := os.MkdirTemp("", "aero-ios-mcp-push-*")
		if err != nil {
			return errToolResult("push_file create staging dir: " + err.Error())
		}
		defer os.RemoveAll(tmpDir)
		stagedPath := filepath.Join(tmpDir, fileName)
		if err := os.WriteFile(stagedPath, decoded, 0o600); err != nil {
			return errToolResult("push_file stage decoded bytes: " + err.Error())
		}
		res, err := s.backend.PushFile(ctx, serial, stagedPath, targetDir)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)

	case "pull_file":
		remotePath := strArg(args, "remotePath")
		if remotePath == "" {
			return errToolResult("remotePath is required")
		}
		raw, err := s.backend.PullFile(ctx, serial, remotePath)
		if err != nil {
			return errToolResult(err.Error())
		}
		encoded := base64.StdEncoding.EncodeToString(raw)
		return jsonToolResult(map[string]any{
			"remotePath": remotePath,
			"sizeBytes":  len(raw),
			"base64":     encoded,
			"dataBase64": encoded,
		})

	case "list_crashes":
		maxItems, _ := intArg(args, "maxItems")
		list, err := s.backend.ListCrashes(ctx, serial, maxItems)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"crashes": list, "count": len(list)})

	case "read_crash":
		name := strArg(args, "name")
		if name == "" {
			return errToolResult("name (crash report filename) is required")
		}
		content, err := s.backend.ReadCrash(ctx, serial, name)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"name": name, "content": content})

	case "list_webviews":
		targets, err := s.backend.ListWebViews(ctx, serial, strArg(args, "proxyUrl"))
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"webviews": targets, "count": len(targets)})

	case "eval_webview_js":
		targetID := strArg(args, "targetId")
		expr := strArg(args, "expression")
		if targetID == "" || expr == "" {
			return errToolResult("targetId and expression are required")
		}
		res, err := s.backend.EvalWebViewJS(ctx, serial, strArg(args, "proxyUrl"), targetID, expr)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)

	case "launch_wda":
		res, err := s.backend.LaunchWDA(ctx, protocol.IOSWDALaunchPayload{
			Serial:      serial,
			ProjectPath: strArg(args, "projectPath"),
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)

	default:
		return errToolResult("unknown tool: " + name)
	}
}

func buildToolCatalog() []ToolDefinition {
	serialProp := map[string]any{"type": "string", "description": "iOS UDID or Simulator UUID (optional when exactly 1 device is online)"}
	return []ToolDefinition{
		{
			Name:        "list_devices",
			Description: "List all attached physical iOS devices (iOS 15–27+) and booted Xcode simulators.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "doctor",
			Description: "Diagnose local usbmuxd, macOS CoreMediaIO 60fps helper, xcrun, and connected iOS devices.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "get_device_status",
			Description: "Inspect active iOS control engine (CoreDevice UniversalHID, axAudit, CoreMediaIO, ATIA, WDA, Simulator).",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serial": serialProp}},
		},
		{
			Name:        "dump_ui_hierarchy",
			Description: "Dump compact interactive iOS UI tree with `#E1..#En` refs and `snapshotId` stale-page guard. Prefer this over blind screenshots.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serial": serialProp}},
		},
		{
			Name:        "capture_screenshot",
			Description: "Capture a visual PNG/JPEG screenshot (zero-WDA CoreMediaIO / screenshotr / DTX / WDA / Simulator).",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serial": serialProp}},
		},
		{
			Name:        "tap",
			Description: "Tap an element by compact `ref` (e.g. `#E1`) with optional `expectedSnapshotId` anti-popup guard, or by pixel `(x, y)`.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":             serialProp,
					"ref":                map[string]any{"type": "string", "description": "Compact element ref from dump_ui_hierarchy, e.g. #E1"},
					"expectedSnapshotId": map[string]any{"type": "string", "description": "Snapshot ID guard; aborts with STALE_SNAPSHOT if screen changed"},
					"x":                  map[string]any{"type": "integer"},
					"y":                  map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "long_press",
			Description: "Long press at pixel `(x, y)` for `durationMs` milliseconds.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":     serialProp,
					"x":          map[string]any{"type": "integer"},
					"y":          map[string]any{"type": "integer"},
					"durationMs": map[string]any{"type": "integer"},
				},
				"required": []string{"x", "y"},
			},
		},
		{
			Name:        "swipe",
			Description: "Swipe from `(startX, startY)` to `(endX, endY)` over `durationMs` milliseconds.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":     serialProp,
					"startX":     map[string]any{"type": "integer"},
					"startY":     map[string]any{"type": "integer"},
					"endX":       map[string]any{"type": "integer"},
					"endY":       map[string]any{"type": "integer"},
					"durationMs": map[string]any{"type": "integer"},
				},
				"required": []string{"startX", "startY", "endX", "endY"},
			},
		},
		{
			Name:        "input_text",
			Description: "Type text into the focused field (optionally focusing compact `ref` first).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":             serialProp,
					"text":               map[string]any{"type": "string"},
					"ref":                map[string]any{"type": "string"},
					"expectedSnapshotId": map[string]any{"type": "string"},
				},
				"required": []string{"text"},
			},
		},
		{
			Name:        "press_key",
			Description: "Press hardware key: `home`, `volume_up`, `volume_down`, or `lock`.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial": serialProp,
					"key":    map[string]any{"type": "string", "enum": []string{"home", "volume_up", "volume_down", "lock"}},
				},
			},
		},
		{
			Name:        "list_apps",
			Description: "List installed iOS apps (bundle IDs, display names, versions).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":        serialProp,
					"includeSystem": map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "install_app",
			Description: "Install a local `.ipa` (physical device) or `.app` (simulator) onto iOS.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":   serialProp,
					"filePath": map[string]any{"type": "string"},
				},
				"required": []string{"filePath"},
			},
		},
		{
			Name:        "launch_app",
			Description: "Launch an iOS app by bundleId.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":   serialProp,
					"bundleId": map[string]any{"type": "string"},
				},
				"required": []string{"bundleId"},
			},
		},
		{
			Name:        "terminate_app",
			Description: "Terminate a running iOS app by bundleId.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":   serialProp,
					"bundleId": map[string]any{"type": "string"},
				},
				"required": []string{"bundleId"},
			},
		},
		{
			Name:        "uninstall_app",
			Description: "Uninstall an iOS app by bundleId.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":   serialProp,
					"bundleId": map[string]any{"type": "string"},
				},
				"required": []string{"bundleId"},
			},
		},
		{
			Name:        "read_device_logs",
			Description: "Capture recent iOS syslog lines via pure-Go usbmuxd syslog_relay.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":   serialProp,
					"maxLines": map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "list_files",
			Description: "List files in the iOS Media AFC container.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial": serialProp,
					"path":   map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "push_file",
			Description: "Upload a local file (via `localPath`) or inline base64 payload (via `base64` + `fileName`, max 20 MiB) into the iOS Media AFC container.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":    serialProp,
					"udid":      map[string]any{"type": "string", "description": "Alias for serial (iOS UDID)"},
					"deviceId":  map[string]any{"type": "string", "description": "Alias for serial (device ID)"},
					"localPath": map[string]any{"type": "string", "description": "Local regular file path to upload (provide either localPath or base64)"},
					"base64":    map[string]any{"type": "string", "description": "Optional base64-encoded file content when uploading inline without localPath (capped at 20 MiB)"},
					"fileName":  map[string]any{"type": "string", "description": "Target filename when uploading via base64 (defaults to upload.bin)"},
					"targetDir": map[string]any{"type": "string", "description": "Optional target directory in the iOS Media AFC container (defaults to /Downloads)"},
				},
			},
		},
		{
			Name:        "pull_file",
			Description: "Download a file from the iOS Media AFC container as base64.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":     serialProp,
					"remotePath": map[string]any{"type": "string"},
				},
				"required": []string{"remotePath"},
			},
		},
		{
			Name:        "list_crashes",
			Description: "List recent `.ips` / `.crash` crash reports on the physical iOS device via crashreportcopymobile.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":   serialProp,
					"maxItems": map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "read_crash",
			Description: "Read the text contents of a specific `.ips` or `.crash` report from the iOS device.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial": serialProp,
					"name":   map[string]any{"type": "string"},
				},
				"required": []string{"name"},
			},
		},
		{
			Name:        "list_webviews",
			Description: "List inspectable Safari / WKWebView H5 pages on iOS via WebKit Debug Proxy.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":   serialProp,
					"proxyUrl": map[string]any{"type": "string", "description": "Optional ios_webkit_debug_proxy URL (default http://127.0.0.1:9222)"},
				},
			},
		},
		{
			Name:        "eval_webview_js",
			Description: "Evaluate JavaScript inside an inspectable iOS WKWebView / Safari target.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":     serialProp,
					"targetId":   map[string]any{"type": "string"},
					"expression": map[string]any{"type": "string"},
					"proxyUrl":   map[string]any{"type": "string"},
				},
				"required": []string{"targetId", "expression"},
			},
		},
		{
			Name:        "launch_wda",
			Description: "Launch managed WebDriverAgent via xcodebuild / xcrun devicectl on macOS.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":      serialProp,
					"projectPath": map[string]any{"type": "string"},
				},
			},
		},
	}
}

func jsonToolResult(v any) ToolCallResult {
	raw, _ := json.Marshal(v)
	return ToolCallResult{Content: []ToolContent{{Type: "text", Text: string(raw)}}}
}

func errToolResult(msg string) ToolCallResult {
	return ToolCallResult{IsError: true, Content: []ToolContent{{Type: "text", Text: msg}}}
}

func normalizeID(raw json.RawMessage) json.RawMessage {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return json.RawMessage("null")
	}
	return t
}

func strArg(args map[string]any, key string) string {
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(fmt.Sprintf("%v", v))
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func intArg(args map[string]any, key string) (int, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	default:
		return 0, false
	}
}

func readLineBounded(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var line []byte
	for {
		frag, isPrefix, err := br.ReadLine()
		if len(frag) > 0 {
			if len(line)+len(frag) > maxBytes {
				for isPrefix && err == nil {
					_, isPrefix, err = br.ReadLine()
				}
				return nil, fmt.Errorf("mcp: input line exceeded %d bytes", maxBytes)
			}
			line = append(line, frag...)
		}
		if err != nil {
			return line, err
		}
		if !isPrefix {
			return line, nil
		}
	}
}

func writeSingleLineJSON(w *bufio.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := w.Write(raw); err != nil {
		return err
	}
	if err := w.WriteByte('\n'); err != nil {
		return err
	}
	return w.Flush()
}
