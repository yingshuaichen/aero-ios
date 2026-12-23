package server

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/yingshuaichen/aero-ios/pkg/ios"
	"github.com/yingshuaichen/aero-ios/pkg/mcp"
	"github.com/yingshuaichen/aero-ios/pkg/protocol"
	"github.com/yingshuaichen/aero-ios/pkg/streampool"
)

//go:embed web/*
var embeddedWebFS embed.FS

// Config configures the aero-ios local HTTP + WebSocket multi-tab remote & MCP server.
type Config struct {
	Version   string
	Manager   *ios.Manager
	Pool      *streampool.Pool
	MCPServer *mcp.Server
}

// Server serves the embedded 60fps WebCodecs + 48kHz audio remote Web UI, multi-tab WebSocket
// stream pool, REST APIs, and Streamable HTTP MCP endpoint.
type Server struct {
	version string
	mgr     *ios.Manager
	pool    *streampool.Pool
	mcpSrv  *mcp.Server
	mux     *http.ServeMux
}

// New constructs a Server wired with a shared multi-tab streampool.Pool and embedded Web UI.
func New(cfg Config) (*Server, error) {
	mgr := cfg.Manager
	if mgr == nil {
		mgr = ios.NewManager(ios.ManagerConfig{})
	}
	pool := cfg.Pool
	if pool == nil {
		var err error
		pool, err = streampool.NewPool(streampool.PoolConfig{
			DefaultQuality:  protocol.ResolveQualityPreset(protocol.QualityOriginal),
			IdleGracePeriod: streampool.DefaultIdleGracePeriod,
			Starter: func(ctx context.Context, serial string, quality protocol.QualityConfig, pipe protocol.StreamPipe) (streampool.UpstreamHandle, error) {
				h, _, err := mgr.StartStream(ctx, serial, quality, pipe, nil)
				return h, err
			},
		})
		if err != nil {
			return nil, err
		}
	}
	ver := strings.TrimSpace(cfg.Version)
	if ver == "" {
		ver = "0.3.1"
	}
	mcpSrv := cfg.MCPServer
	if mcpSrv == nil {
		mcpSrv = mcp.NewServer(ver, mgr)
	}

	s := &Server{
		version: ver,
		mgr:     mgr,
		pool:    pool,
		mcpSrv:  mcpSrv,
		mux:     http.NewServeMux(),
	}
	s.registerRoutes()
	return s, nil
}

// Pool returns the underlying multi-tab hardware stream pool.
func (s *Server) Pool() *streampool.Pool { return s.pool }

// Close tears down all active shared hardware streams and managed WDA processes.
func (s *Server) Close() error {
	var firstErr error
	if s.pool != nil {
		if err := s.pool.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.mgr != nil {
		if err := s.mgr.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") && !isAllowedLocalRequest(r) {
		writeErr(w, http.StatusForbidden, "cross-origin request blocked")
		return
	}
	s.mux.ServeHTTP(w, r)
}

func isAllowedOrigin(origin, reqHost string) bool {
	if strings.TrimSpace(origin) == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, reqHost) {
		return true
	}
	h := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func isAllowedLocalRequest(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		if !isAllowedOrigin(origin, r.Host) {
			return false
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
			if !strings.HasPrefix(ct, "application/json") {
				return false
			}
		}
	}
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs == "cross-site" {
		return false
	}
	return true
}

func allowedWSOriginPatterns(reqHost string) []string {
	patterns := []string{"localhost:*", "127.0.0.1:*", "[::1]:*", "localhost", "127.0.0.1", "[::1]"}
	if h := strings.TrimSpace(reqHost); h != "" {
		patterns = append(patterns, h)
		if hostOnly, _, err := net.SplitHostPort(h); err == nil && hostOnly != "" {
			patterns = append(patterns, hostOnly+":*", hostOnly)
		}
	}
	return patterns
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/doctor", s.handleDoctor)
	s.mux.HandleFunc("GET /api/v1/devices", s.handleListDevices)
	s.mux.HandleFunc("GET /api/v1/streams", s.handleListStreams)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/status", s.handleDeviceStatus)
	s.mux.HandleFunc("POST /api/v1/devices/{serial}/engine", s.handleConfigureEngine)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/screenshot", s.handleScreenshot)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/ui-tree", s.handleDumpUI)
	s.mux.HandleFunc("POST /api/v1/devices/{serial}/action", s.handleAction)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/apps", s.handleListApps)
	s.mux.HandleFunc("POST /api/v1/devices/{serial}/apps/launch", s.handleLaunchApp)
	s.mux.HandleFunc("POST /api/v1/devices/{serial}/apps/stop", s.handleStopApp)
	s.mux.HandleFunc("POST /api/v1/devices/{serial}/wda/launch", s.handleLaunchWDA)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/crashes", s.handleListCrashes)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/crashes/{name}", s.handleReadCrash)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/webviews", s.handleListWebViews)
	s.mux.HandleFunc("POST /api/v1/devices/{serial}/webviews/eval", s.handleEvalWebView)
	s.mux.HandleFunc("GET /api/v1/devices/{serial}/stream", s.handleDeviceStreamWS)
	s.mux.Handle("POST /api/v1/mcp", s.mcpSrv)

	sub, err := fs.Sub(embeddedWebFS, "web")
	if err == nil {
		s.mux.Handle("/", http.FileServer(http.FS(sub)))
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"name":          "aero-ios",
		"version":       s.version,
		"activeStreams": len(s.pool.ActiveStats()),
	})
}

func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"version": s.version,
		"checks":  s.mgr.Doctor(r.Context()),
	})
}

func (s *Server) handleListDevices(w http.ResponseWriter, r *http.Request) {
	list, err := s.mgr.DiscoverDevices(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": list, "count": len(list)})
}

func (s *Server) handleListStreams(w http.ResponseWriter, r *http.Request) {
	stats := s.pool.ActiveStats()
	writeJSON(w, http.StatusOK, map[string]any{"streams": stats, "count": len(stats)})
}

func (s *Server) handleDeviceStatus(w http.ResponseWriter, r *http.Request) {
	serial := r.PathValue("serial")
	st, err := s.mgr.InspectControlStatus(r.Context(), serial)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleConfigureEngine(w http.ResponseWriter, r *http.Request) {
	serial := r.PathValue("serial")
	var pl protocol.IOSControlConfigPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&pl); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	pl.Serial = serial
	st, err := s.mgr.ConfigureControl(r.Context(), pl)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleScreenshot(w http.ResponseWriter, r *http.Request) {
	serial := r.PathValue("serial")
	raw, mime, err := s.mgr.Screenshot(r.Context(), serial)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if mime == "" {
		mime = "image/png"
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleDumpUI(w http.ResponseWriter, r *http.Request) {
	serial := r.PathValue("serial")
	tree, err := s.mgr.DumpUI(r.Context(), serial)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, tree)
}

func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	serial := r.PathValue("serial")
	var pl protocol.AutomationActionPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&pl); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	pl.Serial = serial
	res, err := s.mgr.ExecuteAction(r.Context(), pl)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListApps(w http.ResponseWriter, r *http.Request) {
	serial := r.PathValue("serial")
	includeSys := strings.EqualFold(r.URL.Query().Get("includeSystem"), "true") || r.URL.Query().Get("includeSystem") == "1"
	apps, err := s.mgr.ListApps(r.Context(), serial, includeSys)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"apps": apps, "count": len(apps)})
}

func (s *Server) handleLaunchApp(w http.ResponseWriter, r *http.Request) {
	serial := r.PathValue("serial")
	var body struct {
		BundleID string `json:"bundleId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil || strings.TrimSpace(body.BundleID) == "" {
		writeErr(w, http.StatusBadRequest, "bundleId is required")
		return
	}
	if err := s.mgr.LaunchApp(r.Context(), serial, body.BundleID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStopApp(w http.ResponseWriter, r *http.Request) {
	serial := r.PathValue("serial")
	var body struct {
		BundleID string `json:"bundleId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil || strings.TrimSpace(body.BundleID) == "" {
		writeErr(w, http.StatusBadRequest, "bundleId is required")
		return
	}
	if err := s.mgr.TerminateApp(r.Context(), serial, body.BundleID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLaunchWDA(w http.ResponseWriter, r *http.Request) {
	serial := r.PathValue("serial")
	var pl protocol.IOSWDALaunchPayload
	_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&pl)
	pl.Serial = serial
	res, err := s.mgr.LaunchWDA(r.Context(), pl)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListCrashes(w http.ResponseWriter, r *http.Request) {
	serial := r.PathValue("serial")
	list, err := s.mgr.ListCrashes(r.Context(), serial, 50)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"crashes": list, "count": len(list)})
}

func (s *Server) handleReadCrash(w http.ResponseWriter, r *http.Request) {
	serial := r.PathValue("serial")
	name := r.PathValue("name")
	content, err := s.mgr.ReadCrash(r.Context(), serial, name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "content": content})
}

func (s *Server) handleListWebViews(w http.ResponseWriter, r *http.Request) {
	serial := r.PathValue("serial")
	targets, err := s.mgr.ListWebViews(r.Context(), serial, r.URL.Query().Get("proxyUrl"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"webviews": targets, "count": len(targets)})
}

func (s *Server) handleEvalWebView(w http.ResponseWriter, r *http.Request) {
	serial := r.PathValue("serial")
	var body struct {
		TargetID   string `json:"targetId"`
		Expression string `json:"expression"`
		ProxyURL   string `json:"proxyUrl"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	res, err := s.mgr.EvalWebViewJS(r.Context(), serial, body.ProxyURL, body.TargetID, body.Expression)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeviceStreamWS(w http.ResponseWriter, r *http.Request) {
	serial := strings.TrimSpace(r.PathValue("serial"))
	if serial == "" {
		writeErr(w, http.StatusBadRequest, "serial is required")
		return
	}
	readOnly := strings.EqualFold(r.URL.Query().Get("readonly"), "true") || r.URL.Query().Get("readonly") == "1"

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: allowedWSOriginPatterns(r.Host),
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(16 << 20)

	pipe := &wsStreamPipe{
		id:   fmt.Sprintf("ws-%s-%d", serial, time.Now().UnixNano()),
		conn: conn,
	}
	defer pipe.Close()

	_ = s.pool.AttachViewer(r.Context(), serial, pipe, readOnly)
}

type wsStreamPipe struct {
	id        string
	conn      *websocket.Conn
	writeMu   sync.Mutex
	closeOnce sync.Once
}

func (p *wsStreamPipe) SessionID() string { return p.id }

func (p *wsStreamPipe) SendBinaryFrame(ctx context.Context, frame []byte) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	wCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return p.conn.Write(wCtx, websocket.MessageBinary, frame)
}

func (p *wsStreamPipe) RecvBinaryFrame(ctx context.Context) ([]byte, error) {
	typ, data, err := p.conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageBinary {
		return nil, nil
	}
	return data, nil
}

func (p *wsStreamPipe) Close() error {
	p.closeOnce.Do(func() {
		_ = p.conn.CloseNow()
	})
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": msg})
}
